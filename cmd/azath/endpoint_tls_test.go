package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maruina/azath/internal/config"
	"github.com/maruina/azath/internal/testutil"
	kms "github.com/siderolabs/kms-client/api/kms"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func TestEndpointTargetTLS(t *testing.T) {
	t.Parallel()
	server := grpc.NewServer()
	kms.RegisterKMSServiceServer(server, &fakeUnsealer{plaintext: []byte("test-passphrase")})
	defer server.Stop()
	https := httptest.NewUnstartedServer(server)
	https.EnableHTTP2 = true
	https.StartTLS()
	defer https.Close()
	roots := x509.NewCertPool()
	roots.AddCert(https.Certificate())
	target, err := config.EndpointTarget(https.URL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13})))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := kms.NewKMSServiceClient(conn).Unseal(ctx, &kms.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Data) != "test-passphrase" {
		t.Fatal("unexpected unseal response")
	}
}

// startFakeKMSServiceTLS serves the given KMS service over TLS whose certificate
// is signed only by the supplied test CA.
func startFakeKMSServiceTLS(t *testing.T, svc kms.KMSServiceServer, leaf tls.Certificate) (target string, cleanup func()) {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("creating listener: %v", err)
	}
	srv := grpc.NewServer()
	kms.RegisterKMSServiceServer(srv, svc)
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{leaf},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{"h2"},
	}
	go func() {
		_ = srv.Serve(tls.NewListener(lis, tlsCfg))
	}()
	return lis.Addr().String(), func() { srv.Stop() }
}

// startFakeKMSServiceWithTestCA serves svc over TLS with a certificate signed
// by a fresh test CA and returns the target plus that CA's PEM bundle path.
func startFakeKMSServiceWithTestCA(t *testing.T, svc kms.KMSServiceServer) (target, caBundle string, cleanup func()) {
	t.Helper()
	ca, caKey := generateTestCA(t, "azath-test-root")
	leafCert, leafKey, leafDER := generateTestLeaf(t, ca, caKey, []net.IP{net.ParseIP("127.0.0.1")})
	leaf := tls.Certificate{Certificate: [][]byte{leafDER, ca.Raw}, PrivateKey: leafKey, Leaf: leafCert}
	target, cleanup = startFakeKMSServiceTLS(t, svc, leaf)
	return target, writeCABundle(t, ca), cleanup
}

// writeTLSClientConfig writes a client config with a tls.ca_file section.
func writeTLSClientConfig(t *testing.T, deviceUUID, endpoint, caFile string) string {
	t.Helper()
	return testutil.WriteConfig(t, fmt.Sprintf("device:\n  name: test-device\n  uuid: %s\nendpoints:\n  - %s\ntls:\n  ca_file: %s\n", deviceUUID, endpoint, caFile))
}

func TestEndpointTargetTLSWithCAPool(t *testing.T) {
	t.Parallel()
	target, bundle, cleanup := startFakeKMSServiceWithTestCA(t, &fakeUnsealer{plaintext: []byte("test-passphrase")})
	defer cleanup()

	pool, err := loadCAPool(bundle)
	if err != nil {
		t.Fatalf("loadCAPool failed: %v", err)
	}
	conn, err := grpc.NewClient(target, buildDialOptions(false, pool)...)
	if err != nil {
		t.Fatalf("creating gRPC client: %v", err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := kms.NewKMSServiceClient(conn).Unseal(ctx, &kms.Request{})
	if err != nil {
		t.Fatalf("unseal with pinned CA failed: %v", err)
	}
	if string(resp.Data) != "test-passphrase" {
		t.Fatalf("unexpected unseal response %q", resp.Data)
	}
}

func TestEndpointTargetTLSUnrelatedCA(t *testing.T) {
	t.Parallel()
	target, _, cleanup := startFakeKMSServiceWithTestCA(t, &fakeUnsealer{plaintext: []byte("test-passphrase")})
	defer cleanup()

	otherCA, _ := generateTestCA(t, "unrelated-root")
	otherPool, err := loadCAPool(writeCABundle(t, otherCA))
	if err != nil {
		t.Fatalf("loadCAPool failed: %v", err)
	}
	conn, err := grpc.NewClient(target, buildDialOptions(false, otherPool)...)
	if err != nil {
		t.Fatalf("creating gRPC client: %v", err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = kms.NewKMSServiceClient(conn).Unseal(ctx, &kms.Request{})
	if err == nil {
		t.Fatal("unseal with unrelated CA bundle succeeded")
	}
	if !strings.Contains(err.Error(), "certificate") {
		t.Errorf("err = %v, want an x509 certificate verification failure", err)
	}
}

func TestSealCmdWithPinnedTLS(t *testing.T) {
	// Cannot use t.Parallel — manipulates os.Stdin.
	target, bundle, cleanup := startFakeKMSServiceWithTestCA(t, &fakeSealer{})
	defer cleanup()

	oldStdin := os.Stdin
	r, w, _ := os.Pipe()
	os.Stdin = r
	defer func() { os.Stdin = oldStdin }()
	go func() {
		_, _ = w.Write([]byte("super-secret-passphrase"))
		_ = w.Close()
	}()

	outPath := filepath.Join(t.TempDir(), "sealed.b64")
	cfgPath := writeTLSClientConfig(t, e2eDeviceUUID, target, bundle)
	if err := runSeal(t.Context(), cfgPath, nil, outPath, false, false); err != nil {
		t.Fatalf("runSeal with pinned CA failed: %v", err)
	}
	data, err := os.ReadFile(outPath) // #nosec G304 -- path is from test temp dir
	if err != nil {
		t.Fatalf("reading output file: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("output file is empty")
	}
}

func TestSealCmdWithUnrelatedTLS(t *testing.T) {
	// Cannot use t.Parallel — manipulates os.Stdin.
	target, _, cleanup := startFakeKMSServiceWithTestCA(t, &fakeSealer{})
	defer cleanup()

	oldStdin := os.Stdin
	r, w, _ := os.Pipe()
	os.Stdin = r
	defer func() { os.Stdin = oldStdin }()
	go func() {
		_, _ = w.Write([]byte("super-secret-passphrase"))
		_ = w.Close()
	}()

	otherCA, _ := generateTestCA(t, "unrelated-root")
	cfgPath := writeTLSClientConfig(t, e2eDeviceUUID, target, writeCABundle(t, otherCA))
	err := runSeal(t.Context(), cfgPath, nil, "", false, false)
	if err == nil {
		t.Fatal("runSeal with unrelated CA bundle succeeded")
	}
	if !strings.Contains(err.Error(), "certificate") {
		t.Errorf("err = %v, want an x509 certificate verification failure", err)
	}
}

func TestSynologyWithPinnedTLS(t *testing.T) {
	t.Parallel()
	target, bundle, cleanup := startFakeKMSServiceWithTestCA(t, &fakeUnsealer{plaintext: []byte("pinned-passphrase")})
	defer cleanup()

	cfg := writeTLSClientConfig(t, e2eDeviceUUID, target, bundle)
	appendShares(t, cfg, writeSealedBlob(t, bytes.Repeat([]byte{1}, 40)))

	mounted := ""
	cmd := newSynologyCmdWithDeps(synologyTestDeps(func(_ context.Context, name string, secret []byte) error {
		mounted = name
		if string(secret) != "pinned-passphrase" {
			t.Errorf("wrong secret %q", secret)
		}
		return nil
	}))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--config", cfg, "--timeout", "30s"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("synology with pinned CA failed: %v", err)
	}
	if mounted != "media" {
		t.Errorf("last mount = %q, want media", mounted)
	}
}

func TestSynologyWithUnrelatedTLS(t *testing.T) {
	t.Parallel()
	target, _, cleanup := startFakeKMSServiceWithTestCA(t, &fakeUnsealer{plaintext: []byte("pinned-passphrase")})
	defer cleanup()

	otherCA, _ := generateTestCA(t, "unrelated-root")
	cfg := writeTLSClientConfig(t, e2eDeviceUUID, target, writeCABundle(t, otherCA))
	appendShares(t, cfg, writeSealedBlob(t, bytes.Repeat([]byte{1}, 40)))

	cmd := newSynologyCmdWithDeps(synologyTestDeps(func(context.Context, string, []byte) error { t.Error("mounted with wrong CA"); return nil }))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--config", cfg, "--timeout", "30s"})
	if err := cmd.ExecuteContext(t.Context()); err == nil {
		t.Fatal("synology with unrelated CA bundle succeeded")
	}
}

func TestCommandsRejectInsecureDevWithTLS(t *testing.T) {
	t.Parallel()
	ca, _ := generateTestCA(t, "azath-test-root")
	bundle := writeCABundle(t, ca)

	sealCfg := writeTLSClientConfig(t, e2eDeviceUUID, "127.0.0.1:7800", bundle)
	sealCmd := newSealCmd()
	sealCmd.SetOut(io.Discard)
	sealCmd.SetErr(io.Discard)
	sealCmd.SetArgs([]string{"--config", sealCfg, "--insecure-dev"})
	if err := sealCmd.ExecuteContext(t.Context()); err == nil {
		t.Fatal("seal accepted --insecure-dev with tls.ca_file")
	} else if !strings.Contains(err.Error(), "--insecure-dev") || !strings.Contains(err.Error(), "tls.ca_file") {
		t.Errorf("seal err = %q, want it to name both options", err.Error())
	}

	synoCfg := writeTLSClientConfig(t, e2eDeviceUUID, "127.0.0.1:7800", bundle)
	synoCmd := newSynologyCmdWithDeps(synologyTestDeps(func(context.Context, string, []byte) error { t.Error("mounted during fail-fast"); return nil }))
	synoCmd.SetOut(io.Discard)
	synoCmd.SetErr(io.Discard)
	synoCmd.SetArgs([]string{"--config", synoCfg, "--insecure-dev"})
	if err := synoCmd.ExecuteContext(t.Context()); err == nil {
		t.Fatal("synology accepted --insecure-dev with tls.ca_file")
	} else if !strings.Contains(err.Error(), "--insecure-dev") || !strings.Contains(err.Error(), "tls.ca_file") {
		t.Errorf("synology err = %q, want it to name both options", err.Error())
	}
}

func TestCommandsWithMissingBundleFailBeforeRPC(t *testing.T) {
	t.Parallel()
	blob := writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))
	sealCfg := writeTLSClientConfig(t, e2eDeviceUUID, "127.0.0.1:7800", filepath.Join(t.TempDir(), "missing.pem"))
	synoCfg := writeTLSClientConfig(t, e2eDeviceUUID, "127.0.0.1:7800", filepath.Join(t.TempDir(), "missing.pem"))
	appendShares(t, synoCfg, blob)

	sealCmd := newSealCmd()
	sealCmd.SetOut(io.Discard)
	sealCmd.SetErr(io.Discard)
	sealCmd.SetArgs([]string{"--config", sealCfg})
	if err := sealCmd.ExecuteContext(t.Context()); err == nil {
		t.Fatal("seal accepted a missing CA bundle")
	} else if !strings.HasPrefix(err.Error(), "loading CA bundle:") {
		t.Errorf("seal err = %q, want 'loading CA bundle:' prefix", err.Error())
	}

	synoCmd := newSynologyCmdWithDeps(synologyTestDeps(func(context.Context, string, []byte) error { t.Error("mounted with missing bundle"); return nil }))
	synoCmd.SetOut(io.Discard)
	synoCmd.SetErr(io.Discard)
	synoCmd.SetArgs([]string{"--config", synoCfg, "--timeout", "30s"})
	if err := synoCmd.ExecuteContext(t.Context()); err == nil {
		t.Fatal("synology accepted a missing CA bundle")
	} else if !strings.HasPrefix(err.Error(), "loading CA bundle:") {
		t.Errorf("synology err = %q, want 'loading CA bundle:' prefix", err.Error())
	}
}
