package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/maruina/azath/internal/config"
	"github.com/maruina/azath/internal/crypto"
	kms "github.com/siderolabs/kms-client/api/kms"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
)

type mountShare func(context.Context, string, []byte) error

type synologyDeps struct {
	mount      mountShare
	mountState func() (map[string]struct{}, error)
	now        func() time.Time
	sleep      func(context.Context, time.Duration) error
}

const (
	maxMountInfoSize  = 1 << 20
	initialRetryDelay = 2 * time.Minute
	maxRetryDelay     = time.Hour
)

func newSynologyCmd() *cobra.Command {
	return newSynologyCmdWithDeps(synologyDeps{
		mount:      mountSynologyShare,
		mountState: readMountedShares,
		now:        time.Now,
		sleep:      sleepContext,
	})
}

func newSynologyCmdWithDeps(deps synologyDeps) *cobra.Command {
	var configPath string
	var insecureDev bool
	var timeout time.Duration
	var retryFor time.Duration
	var jsonOutput bool
	var statePath string
	cmd := &cobra.Command{
		Use: "synology --config <path>", Short: "Unlock configured Synology encrypted shares sequentially",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if timeout <= 0 || timeout > 30*time.Minute {
				return errors.New("timeout must be positive and at most 30m")
			}
			if retryFor < 0 {
				return errors.New("retry-for must be non-negative")
			}
			if cmd.Flags().Changed("state-file") {
				if err := validateStatePath(statePath); err != nil {
					return err
				}
			}
			cfg, err := loadClientConfig(configPath)
			if err != nil {
				return err
			}
			if err = checkInsecureDevTLS(insecureDev, cfg); err != nil {
				return err
			}
			if len(cfg.Shares) == 0 {
				return errors.New("shares must contain at least one share")
			}
			rootCAs, err := resolveCAPool(cfg)
			if err != nil {
				return err
			}
			start := deps.now()
			deadline := start.Add(retryFor)
			retryDelay := initialRetryDelay
			statuses := make([]string, len(cfg.Shares))
			for {
				mounted, err := deps.mountState()
				if err != nil {
					return fmt.Errorf("reading mount table: %w", err)
				}
				retryable, err := runSynologyPass(cmd.Context(), deps, cfg, mounted, statuses, timeout, insecureDev, rootCAs)
				if err != nil {
					return err
				}
				if statePath != "" {
					if err := writeSynologyStateFile(statePath, cfg, statuses, deps.now()); err != nil {
						return err
					}
				}
				if retryFor == 0 || !retryable {
					break
				}
				if err := cmd.Context().Err(); err != nil {
					return fmt.Errorf("synology canceled: %w", err)
				}
				now := deps.now()
				if !now.Before(deadline) {
					break
				}
				sleepFor := retryDelay
				if remaining := deadline.Sub(now); sleepFor > remaining {
					sleepFor = remaining
				}
				if err := writeRetryProgress(cmd.ErrOrStderr(), sleepFor, cfg, statuses); err != nil {
					return err
				}
				if err := deps.sleep(cmd.Context(), sleepFor); err != nil {
					if ctxErr := cmd.Context().Err(); ctxErr != nil {
						return fmt.Errorf("synology canceled: %w", ctxErr)
					}
					return fmt.Errorf("synology canceled: %w", err)
				}
				if err := cmd.Context().Err(); err != nil {
					return fmt.Errorf("synology canceled: %w", err)
				}
				retryDelay = nextRetryDelay(retryDelay)
			}
			failed := false
			type shareResultJSON struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			}
			var jsonResults []shareResultJSON
			for i, share := range cfg.Shares {
				result := statuses[i]
				if result != "mounted" {
					failed = true
				}
				if jsonOutput {
					jsonResults = append(jsonResults, shareResultJSON{Name: share.Name, Status: result})
				} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", share.Name, result); err != nil {
					return fmt.Errorf("writing share result: %w", err)
				}
			}
			if jsonOutput {
				out := struct {
					Success bool              `json:"success"`
					Shares  []shareResultJSON `json:"shares"`
				}{
					Success: !failed,
					Shares:  jsonResults,
				}
				if err := json.NewEncoder(cmd.OutOrStdout()).Encode(out); err != nil {
					return fmt.Errorf("writing json output: %w", err)
				}
			}
			if failed {
				return errors.New("one or more shares failed")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "shared client config path")
	_ = cmd.MarkFlagRequired("config")
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "per-endpoint approval deadline (maximum 30m)")
	cmd.Flags().DurationVar(&retryFor, "retry-for", 0, "retry window for failed shares (0s disables retries)")
	cmd.Flags().BoolVar(&insecureDev, "insecure-dev", false, "use plaintext h2c for local tests")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output results in JSON format")
	cmd.Flags().StringVar(&statePath, "state-file", "", "node-exporter textfile path rewritten after each completed pass")
	return cmd
}

func runSynologyPass(ctx context.Context, deps synologyDeps, cfg *config.ClientConfig, mounted map[string]struct{}, statuses []string, timeout time.Duration, insecureDev bool, rootCAs *x509.CertPool) (bool, error) {
	retryable := false
	for i, share := range cfg.Shares {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("synology canceled: %w", err)
		}
		if statuses[i] == "invalid_blob" {
			continue
		}
		status := "mounted"
		if _, ok := mounted[share.Name]; !ok {
			var err error
			status, err = unsealAndMountShare(ctx, deps, cfg, share, timeout, insecureDev, rootCAs)
			if err != nil {
				return false, err
			}
		}
		statuses[i] = status
		if isRetryableStatus(status) {
			retryable = true
		}
	}
	return retryable, nil
}

func unsealAndMountShare(ctx context.Context, deps synologyDeps, cfg *config.ClientConfig, share config.ShareConfig, timeout time.Duration, insecureDev bool, rootCAs *x509.CertPool) (string, error) {
	blob, err := readBlob(share.SealedBlob)
	if err != nil {
		return "invalid_blob", nil
	}
	var plaintext []byte
	defer crypto.ZeroOnReturn(&plaintext)
	for _, endpoint := range cfg.Endpoints {
		if ctx.Err() != nil {
			break
		}
		plaintext, err = tryUnseal(ctx, endpoint, cfg.Device.UUID, blob, timeout, insecureDev, rootCAs)
		if err == nil && len(plaintext) != 0 {
			break
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", fmt.Errorf("synology canceled: %w", ctxErr)
	}
	switch {
	case err != nil || len(plaintext) == 0:
		return "unseal_failed", nil
	case bytes.IndexByte(plaintext, 0) >= 0 || len(plaintext) > 4096:
		return "invalid_passphrase", nil
	default:
		mountCtx, cancel := context.WithTimeout(ctx, time.Minute)
		mountErr := deps.mount(mountCtx, share.Name, plaintext)
		cancel()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", fmt.Errorf("synology canceled: %w", ctxErr)
		}
		if mountErr != nil {
			return "mount_failed", nil
		}
		return "mounted", nil
	}
}

func isRetryableStatus(status string) bool {
	switch status {
	case "unseal_failed", "invalid_passphrase", "mount_failed":
		return true
	default:
		return false
	}
}

func nextRetryDelay(delay time.Duration) time.Duration {
	delay *= 2
	if delay > maxRetryDelay {
		return maxRetryDelay
	}
	return delay
}

func writeRetryProgress(w io.Writer, delay time.Duration, cfg *config.ClientConfig, statuses []string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "retrying in %s:", delay)
	for i, share := range cfg.Shares {
		if isRetryableStatus(statuses[i]) {
			fmt.Fprintf(&b, " %s=%s", share.Name, statuses[i])
		}
	}
	b.WriteByte('\n')
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("writing retry progress: %w", err)
	}
	return nil
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("sleep interrupted: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func readMountedShares() (map[string]struct{}, error) {
	return readMountedSharesFrom("/proc/self/mountinfo")
}

func readMountedSharesFrom(path string) (map[string]struct{}, error) {
	data, err := readBounded(path, maxMountInfoSize)
	if err != nil {
		return nil, err
	}
	return parseMountedShares(data), nil
}

func parseMountedShares(data []byte) map[string]struct{} {
	mounted := make(map[string]struct{})
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		name, ok := shareFromMountPoint(decodeMountPath(fields[4]))
		if ok {
			mounted[name] = struct{}{}
		}
	}
	return mounted
}

func decodeMountPath(path string) string {
	if !strings.Contains(path, `\`) {
		return path
	}
	var b strings.Builder
	b.Grow(len(path))
	for i := 0; i < len(path); i++ {
		if path[i] == '\\' && i+3 < len(path) && isOctal(path[i+1]) && isOctal(path[i+2]) && isOctal(path[i+3]) {
			value := int(path[i+1]-'0')*64 + int(path[i+2]-'0')*8 + int(path[i+3]-'0')
			if value <= 0xff {
				b.WriteByte(byte(value)) // #nosec G115 -- value is bounded to one byte above
				i += 3
				continue
			}
		}
		b.WriteByte(path[i])
	}
	return b.String()
}

func isOctal(c byte) bool {
	return c >= '0' && c <= '7'
}

func shareFromMountPoint(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "/volume")
	if !ok {
		return "", false
	}
	digits := 0
	for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	if digits == 0 || digits == len(rest) || rest[digits] != '/' {
		return "", false
	}
	name := rest[digits+1:]
	if name == "" || strings.Contains(name, "/") {
		return "", false
	}
	return name, true
}

func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- explicit configuration-owned path
	if err != nil {
		return nil, errors.New("cannot open input file")
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("input unreadable or exceeds size limit")
	}
	return data, nil
}

func readBlob(path string) ([]byte, error) {
	data, err := readBounded(path, 16<<10)
	if err != nil {
		return nil, err
	}
	blob, err := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(data)))
	if err != nil || len(blob) < 32 || len(blob) > 4128 {
		return nil, errors.New("invalid sealed blob")
	}
	return blob, nil
}

func mountSynologyShare(ctx context.Context, name string, plaintext []byte) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("mount canceled: %w", err)
	}
	// deliberate: DSM requires an argv string, which Go cannot reliably zero. A DSM stdin API would remove this copy.
	cmd := exec.CommandContext(ctx, "/usr/syno/sbin/synoshare", "--enc_mount", name, string(plaintext)) // #nosec G204 -- fixed executable and validated share name
	// Do not attach stdout/stderr: DSM diagnostics can contain the passphrase.
	if cmd.Run() != nil {
		return errors.New("mount failed")
	}
	return nil
}

// tryUnseal transfers ownership of the decoded plaintext to its caller.
func tryUnseal(ctx context.Context, endpoint string, deviceUUID string, sealedBytes []byte, perEndpointTimeout time.Duration, insecureDev bool, rootCAs *x509.CertPool) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, perEndpointTimeout)
	defer cancel()
	target, err := config.EndpointTarget(endpoint)
	if err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient(target, buildDialOptions(insecureDev, rootCAs)...)
	if err != nil {
		return nil, fmt.Errorf("creating gRPC client: %w", err)
	}
	defer func() { _ = conn.Close() }()
	resp, err := kms.NewKMSServiceClient(conn).Unseal(ctx, &kms.Request{NodeUuid: deviceUUID, Data: sealedBytes})
	if err != nil {
		return nil, fmt.Errorf("unseal RPC failed: %w", err)
	}
	return resp.Data, nil
}
