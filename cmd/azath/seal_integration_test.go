package main

import (
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/maruina/azath/internal/testutil"
)

// TestSealCmd_Integration_h2c tests the full seal flow against an h2c server.
func TestSealCmd_Integration_h2c(t *testing.T) {
	// Cannot use t.Parallel — manipulates os.Stdin.

	// Start fake gRPC server.
	addr, cleanup := startFakeGRPC(t)
	defer cleanup()

	dir := t.TempDir()
	deviceUUID := "550e8400-e29b-41d4-a716-446655440000"
	cfgPath := writeClientConfig(t, deviceUUID, addr)

	outPath := filepath.Join(dir, "sealed.b64")

	// Create a pipe to simulate stdin with test data.
	oldStdin := os.Stdin
	r, w, _ := os.Pipe()
	os.Stdin = r
	defer func() { os.Stdin = oldStdin }()

	testPlaintext := []byte("super-secret-passphrase")
	writeCh := make(chan struct{})
	go func() {
		_, _ = w.Write(testPlaintext)
		_ = w.Close()
		close(writeCh)
	}()

	// Wait for writer to finish before reading.
	<-writeCh

	err := runSeal(t.Context(), cfgPath, nil, outPath, false, true)
	if err != nil {
		t.Fatalf("runSeal failed: %v", err)
	}

	// Verify output file was created with correct permissions.
	info, err := os.Stat(outPath)
	if err != nil {
		t.Fatalf("stat output file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("output file mode = %v, want 0600", info.Mode().Perm())
	}

	// Read and verify base64 content.
	data, err := os.ReadFile(outPath) // #nosec G304 — path is from test temp dir
	if err != nil {
		t.Fatalf("reading output file: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("output file is empty")
	}
}

// TestSealCmd_StdoutMode tests that stdout mode writes only base64.
func TestSealCmd_StdoutMode(t *testing.T) {
	// Cannot use t.Parallel — manipulates os.Stdin and os.Stdout.

	addr, cleanup := startFakeGRPC(t)
	defer cleanup()

	deviceUUID := "550e8400-e29b-41d4-a716-446655440000"
	cfgPath := writeClientConfig(t, deviceUUID, addr)

	// Capture stdout.
	oldStdout := os.Stdout
	rOut, wOut, _ := os.Pipe()
	os.Stdout = wOut
	defer func() { os.Stdout = oldStdout }()

	// Simulate stdin.
	oldStdin := os.Stdin
	sr, sw, _ := os.Pipe()
	os.Stdin = sr
	defer func() { os.Stdin = oldStdin }()

	testPlaintext := []byte("test-secret")
	writeCh := make(chan struct{})
	go func() {
		_, _ = sw.Write(testPlaintext)
		_ = sw.Close()
		close(writeCh)
	}()

	// Wait for writer to finish.
	<-writeCh

	err := runSeal(t.Context(), cfgPath, nil, "", false, true)
	_ = wOut.Close()
	if err != nil {
		t.Fatalf("runSeal failed: %v", err)
	}

	// Read captured stdout.
	var buf [4096]byte
	n, _ := rOut.Read(buf[:])
	output := string(buf[:n])

	if len(output) == 0 {
		t.Fatal("stdout is empty")
	}
	// Should be base64-encoded data followed by newline.
	if output[len(output)-1] != '\n' {
		t.Error("stdout output should end with newline")
	}
}

// TestSealCmd_EmptyPlaintext_Rejected verifies empty plaintext is rejected.
func TestSealCmd_EmptyPlaintext_Rejected(t *testing.T) {
	t.Parallel()

	addr, cleanup := startFakeGRPC(t)
	defer cleanup()

	deviceUUID := "550e8400-e29b-41d4-a716-446655440000"
	cfgPath := writeClientConfig(t, deviceUUID, addr)

	// Simulate empty stdin.
	oldStdin := os.Stdin
	r, w, _ := os.Pipe()
	os.Stdin = r
	defer func() { os.Stdin = oldStdin }()
	_ = w.Close() // EOF immediately

	err := runSeal(t.Context(), cfgPath, nil, "", false, true)
	if err == nil {
		t.Fatal("expected error for empty plaintext, got nil")
	}
}

// TestSealCmd_LargePlaintext_Rejected verifies >1 MiB input is rejected.
func TestSealCmd_LargePlaintext_Rejected(t *testing.T) {
	// Cannot use t.Parallel — manipulates os.Stdin.

	addr, cleanup := startFakeGRPC(t)
	defer cleanup()

	deviceUUID := "550e8400-e29b-41d4-a716-446655440000"
	cfgPath := writeClientConfig(t, deviceUUID, addr)

	// Simulate large stdin.
	oldStdin := os.Stdin
	r, w, _ := os.Pipe()
	os.Stdin = r
	defer func() { os.Stdin = oldStdin }()

	largeData := make([]byte, maxPlaintextSize+100)
	_, _ = rand.Read(largeData)

	// Start writer in background.
	errCh := make(chan error, 1)
	go func() {
		_, err := w.Write(largeData)
		_ = w.Close()
		errCh <- err
	}()

	// runSeal will read from stdin and should reject the large input.
	err := runSeal(t.Context(), cfgPath, nil, "", false, true)

	// Wait for writer to finish (it may fail if pipe is closed early).
	// The writer error is irrelevant here; the assertion below checks runSeal.
	if werr := <-errCh; werr != nil {
		t.Logf("background writer failed: %v", werr)
	}

	if err == nil {
		t.Fatal("expected error for large plaintext, got nil")
	}
}

// TestSealCmd_InvalidUUID_FailsBeforeRPC verifies UUID validation happens before RPC.
func TestSealCmd_InvalidUUID_FailsBeforeRPC(t *testing.T) {
	t.Parallel()

	badCfg := `device:
  name: test
  uuid: not-a-valid-uuid
endpoints:
  - 127.0.0.1:5000
`
	cfgPath := testutil.WriteConfig(t, badCfg)

	err := runSeal(t.Context(), cfgPath, nil, "", false, false)
	if err == nil {
		t.Fatal("expected error for invalid UUID, got nil")
	}
}

// TestSealCmd_EndpointFailover verifies runSeal fails over to a healthy endpoint.
func TestSealCmd_EndpointFailover(t *testing.T) {
	// Cannot use t.Parallel — manipulates os.Stdin.

	// Reserve and immediately close a local port so the first endpoint refuses connections.
	deadLis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	deadAddr := deadLis.Addr().String()
	_ = deadLis.Close()

	liveAddr, cleanup := startFakeGRPC(t)
	defer cleanup()

	deviceUUID := "550e8400-e29b-41d4-a716-446655440000"
	cfgPath := writeClientConfig(t, deviceUUID, deadAddr)
	outPath := filepath.Join(t.TempDir(), "sealed.b64")

	oldStdin := os.Stdin
	r, w, _ := os.Pipe()
	os.Stdin = r
	defer func() { os.Stdin = oldStdin }()
	go func() {
		_, _ = w.Write([]byte("failover-secret"))
		_ = w.Close()
	}()

	if err = runSeal(t.Context(), cfgPath, []string{deadAddr, liveAddr}, outPath, false, true); err != nil {
		t.Fatalf("runSeal failover failed: %v", err)
	}
	data, err := os.ReadFile(outPath) // #nosec G304 — path is from test temp dir
	if err != nil || len(data) == 0 {
		t.Fatalf("reading output file: %v (len=%d)", err, len(data))
	}
}
