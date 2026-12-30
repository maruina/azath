package main

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	kms "github.com/siderolabs/kms-client/api/kms"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/maruina/azath/internal/config"
	"github.com/maruina/azath/internal/crypto"
	"github.com/maruina/azath/internal/fsutil"
)

const maxPlaintextSize = 1 << 20 // 1 MiB

func newSealCmd() *cobra.Command {
	var (
		configPath  string
		endpoint    []string
		outPath     string
		prompt      bool
		insecureDev bool
	)

	cmd := &cobra.Command{
		Use:   "seal",
		Short: "Seal a secret against a KMS endpoint",
		Long: `Seal reads plaintext from stdin (or interactively with --prompt), calls the
KMS Seal RPC, and writes the base64-encoded sealed blob to stdout or to a file.

The device UUID from the client config identifies the target node.

Example:
  azath seal \
    --config /etc/azath/client.yaml \
    --out /etc/azath/secrets/homes.key.sealed \
    --prompt`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSeal(cmd.Context(), configPath, endpoint, outPath, prompt, insecureDev)
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "client config path")
	cmd.Flags().StringSliceVar(&endpoint, "endpoint", nil, "gRPC endpoint(s); overrides config endpoints")
	_ = cmd.MarkFlagRequired("config")
	cmd.Flags().StringVar(&outPath, "out", "", "output path; if omitted, write base64 to stdout")
	cmd.Flags().BoolVar(&prompt, "prompt", false, "read plaintext interactively with terminal echo disabled")
	cmd.Flags().BoolVar(&insecureDev, "insecure-dev", false, "use plaintext h2c for localhost/tests only")
	return cmd
}

func runSeal(ctx context.Context, configPath string, endpoints []string, outPath string, prompt, insecureDev bool) error {
	// Load and validate client config.
	clientCfg, err := loadClientConfig(configPath)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	if err = checkInsecureDevTLS(insecureDev, clientCfg); err != nil {
		return err
	}
	if len(endpoints) == 0 {
		endpoints = clientCfg.Endpoints
	}
	if len(endpoints) == 0 {
		return errors.New("at least one endpoint is required (from config or --endpoint)")
	}

	targets, err := resolveSealTargets(endpoints)
	if err != nil {
		return err
	}

	rootCAs, err := resolveCAPool(clientCfg)
	if err != nil {
		return err
	}

	// Read plaintext.
	plaintext, err := readPlaintext(prompt)
	if err != nil {
		return err
	}
	if len(plaintext) == 0 {
		return errors.New("plaintext is empty")
	}
	defer crypto.ZeroOnReturn(&plaintext)

	// Call Seal RPC, failing over across configured endpoints.
	resp, err := sealAcrossEndpoints(ctx, sealRPCRequest{
		targets:    targets,
		deviceUUID: clientCfg.Device.UUID,
		plaintext:  plaintext,
		dialOpts:   buildDialOptions(insecureDev, rootCAs),
	})
	if err != nil {
		return err
	}

	// Base64-encode the sealed response.
	encoded := base64.StdEncoding.EncodeToString(resp.Data)

	// Write output.
	if outPath != "" {
		if writeErr := fsutil.Write(outPath, []byte(encoded)); writeErr != nil {
			return fmt.Errorf("writing output: %w", writeErr)
		}
	} else {
		if _, printErr := fmt.Println(encoded); printErr != nil {
			return fmt.Errorf("writing to stdout: %w", printErr)
		}
	}

	return nil
}

type sealRPCRequest struct {
	targets    []string
	deviceUUID string
	plaintext  []byte
	dialOpts   []grpc.DialOption
}

func resolveSealTargets(endpoints []string) ([]string, error) {
	targets := make([]string, len(endpoints))
	for i, ep := range endpoints {
		target, err := config.EndpointTarget(ep)
		if err != nil {
			return nil, err
		}
		targets[i] = target
	}
	return targets, nil
}

func sealAcrossEndpoints(ctx context.Context, req sealRPCRequest) (*kms.Response, error) {
	var lastErr error
	for _, target := range req.targets {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("seal canceled: %w", ctxErr)
		}
		conn, dialErr := grpc.NewClient(target, req.dialOpts...)
		if dialErr != nil {
			lastErr = fmt.Errorf("creating gRPC client: %w", dialErr)
			continue
		}
		deadlineCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		resp, rpcErr := kms.NewKMSServiceClient(conn).Seal(deadlineCtx, &kms.Request{
			NodeUuid: req.deviceUUID,
			Data:     req.plaintext,
		})
		cancel()
		_ = conn.Close()
		if rpcErr == nil {
			return resp, nil
		}
		lastErr = fmt.Errorf("seal RPC failed: %w", rpcErr)
	}
	return nil, lastErr
}

// readPlaintext reads the secret from stdin or interactively via terminal.
func readPlaintext(prompt bool) ([]byte, error) {
	if !prompt {
		return readStdinPlaintext()
	}

	// Interactive prompt with echo disabled.
	if !term.IsTerminal(int(syscall.Stdin)) {
		return nil, errors.New("--prompt requires a terminal")
	}

	fmt.Fprint(os.Stderr, "Enter secret: ")
	first, err := term.ReadPassword(int(syscall.Stdin))
	if err != nil {
		return nil, fmt.Errorf("reading password: %w", err)
	}
	fmt.Fprintln(os.Stderr)

	fmt.Fprint(os.Stderr, "Confirm secret: ")
	second, err := term.ReadPassword(int(syscall.Stdin))
	if err != nil {
		crypto.Zero(first)
		return nil, fmt.Errorf("reading password confirmation: %w", err)
	}
	fmt.Fprintln(os.Stderr)

	if subtle.ConstantTimeCompare(first, second) != 1 {
		crypto.Zero(first)
		crypto.Zero(second)
		return nil, errors.New("passwords do not match")
	}
	crypto.Zero(second)

	if len(first) == 0 {
		crypto.Zero(first)
		return nil, errors.New("secret is empty")
	}

	return first, nil
}

func readStdinPlaintext() ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxPlaintextSize+1))
	if err != nil {
		return nil, fmt.Errorf("reading stdin: %w", err)
	}
	if len(data) > maxPlaintextSize {
		crypto.Zero(data)
		return nil, fmt.Errorf("stdin exceeds 1 MiB limit")
	}
	return data, nil
}

// buildDialOptions returns gRPC dial options based on security mode.
// A non-nil rootCAs replaces the system root pool for pin-only verification.
func buildDialOptions(insecureDev bool, rootCAs *x509.CertPool) []grpc.DialOption {
	if insecureDev {
		return []grpc.DialOption{
			grpc.WithTransportCredentials(insecure.NewCredentials()),
		}
	}
	// Enforce TLS 1.3 minimum for production use. A nil RootCAs keeps the
	// system root pool.
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: rootCAs}
	return []grpc.DialOption{
		grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)),
	}
}

type shareConfig = config.ShareConfig
type clientConfig = config.ClientConfig
type clientDeviceConfig = config.ClientDeviceConfig
type tlsClientConfig = config.TLSClientConfig

func loadClientConfig(path string) (*config.ClientConfig, error) {
	return config.LoadClientConfig(path)
}
