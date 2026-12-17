package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maruina/azath/internal/testutil"
)

// writeDevConfig writes a minimal valid config for dev mode.
// grpcAddr and metricsAddr must be valid loopback addresses (e.g. "127.0.0.1:4050").
func writeDevConfig(t *testing.T, keyPath, grpcAddr, metricsAddr string) string {
	t.Helper()
	return writeDevConfigOptions(t, keyPath, grpcAddr, metricsAddr, false)
}

// writeDevConfigOptions writes a minimal valid dev-mode config and adds
// gate.telegram.announce_startup: true when announce is set.
func writeDevConfigOptions(t *testing.T, keyPath, grpcAddr, metricsAddr string, announce bool) string {
	t.Helper()
	announceLine := ""
	if announce {
		announceLine = "    announce_startup: true\n"
	}
	cfgYAML := fmt.Sprintf(`
server:
  listen: "%s"
  metrics_listen: "%s"
  seal_token_ref: "op://vault/azath/seal-token"
  name: dev-server
master_key:
  source: file
  path: %s
notifications:
  telegram:
    bot_token_ref: "op://vault/azath/bot-token"
    chat_id: "456"
devices:
  - name: talos-node
    uuid: 550e8400-e29b-41d4-a716-446655440000
gate:
  type: telegram
  telegram:
    authorized_user_id: "123456789"
%s`, grpcAddr, metricsAddr, keyPath, announceLine)
	return testutil.WriteConfig(t, cfgYAML)
}

// freePort finds an available TCP port on localhost and returns its string representation.
func freePort(t *testing.T) string {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("freePort: %v", err)
	}
	_, port, err := net.SplitHostPort(lis.Addr().String())
	if err != nil {
		t.Fatalf("freePort: splitting host/port: %v", err)
	}
	if err := lis.Close(); err != nil {
		t.Fatalf("freePort: closing listener: %v", err)
	}
	return port
}

func TestServeCmd_Flags(t *testing.T) {
	t.Parallel()
	cmd := newServeCmd()
	f := cmd.Flags()

	if fl := f.Lookup("config"); fl == nil {
		t.Fatal("--config flag not registered")
	} else if fl.DefValue != "/etc/azath/server.yaml" {
		t.Errorf("--config default = %q, want %q", fl.DefValue, "/etc/azath/server.yaml")
	}

	if fl := f.Lookup("dev"); fl == nil {
		t.Fatal("--dev flag not registered")
	} else if fl.DefValue != "false" {
		t.Errorf("--dev default = %q, want %q", fl.DefValue, "false")
	}
}

func TestServeCmd_MissingConfigFile(t *testing.T) {
	t.Parallel()
	err := runServe(t.Context(), "/nonexistent/server.yaml", true, "")
	if err == nil {
		t.Fatal("expected error for missing config file, got nil")
	}
	if !strings.Contains(err.Error(), "loading config") {
		t.Errorf("err = %q, want substring %q", err.Error(), "loading config")
	}
}

func TestServeCmd_InvalidConfig(t *testing.T) {
	t.Parallel()
	// Missing gate — Validate should fail.
	invalid := `
server:
  listen: "127.0.0.1:0"
  metrics_listen: "127.0.0.1:0"
master_key:
  source: file
  path: /etc/azath/master.key
devices:
  - name: talos-node
    uuid: 550e8400-e29b-41d4-a716-446655440000
`
	err := runServe(t.Context(), testutil.WriteConfig(t, invalid), true, "")
	if err == nil {
		t.Fatal("expected error for invalid config, got nil")
	}
	if !strings.Contains(err.Error(), "invalid config") {
		t.Errorf("err = %q, want substring %q", err.Error(), "invalid config")
	}
}

func TestServeCmd_MissingKeyFile(t *testing.T) {
	// t.Setenv cannot be combined with t.Parallel.
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "nonexistent.key")
	cfgPath := writeDevConfig(t, keyPath, "127.0.0.1:0", "127.0.0.1:0")

	err := runServe(t.Context(), cfgPath, true, "")
	if err == nil {
		t.Fatal("expected error for missing key file, got nil")
	}
	if !strings.Contains(err.Error(), "loading master key") {
		t.Errorf("err = %q, want substring %q", err.Error(), "loading master key")
	}
}

func TestServeCmd_DevModeBootAndShutdown(t *testing.T) {
	// t.Setenv cannot be combined with t.Parallel.
	dir := t.TempDir()

	keyPath := filepath.Join(dir, "master.key")
	testutil.WriteKeyFile(t, keyPath)

	registryPath := filepath.Join(dir, "registry.json")
	grpcAddr := "127.0.0.1:" + freePort(t)
	metricsAddr := "127.0.0.1:" + freePort(t)
	cfgPath := writeDevConfig(t, keyPath, grpcAddr, metricsAddr)
	// Obsolete state must not affect startup or a config-only rename.
	if err := os.WriteFile(registryPath, []byte(`{"devices":[{"name":"old-name","uuid":"550e8400-e29b-41d4-a716-446655440000"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(cfgPath) // #nosec G304 -- cfgPath is a test-owned temporary file
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(strings.ReplaceAll(string(data), "talos-node", "renamed-node")), 0600); err != nil { // #nosec G703 -- cfgPath is a test-owned temporary file
		t.Fatal(err)
	}

	t.Setenv("AZATH_BOT_TOKEN", "fake-bot-token-for-testing")

	ctx, cancel := context.WithCancel(t.Context())

	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	defer telegram.Close()

	errCh := make(chan error, 1)
	go func() {
		errCh <- runServe(ctx, cfgPath, true, telegram.URL)
	}()

	// Poll until the gRPC listener accepts connections (up to 5s).
	// On timeout, drain errCh to avoid leaking the runServe goroutine.
	pollCtx, pollCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer pollCancel()
	dialer := &net.Dialer{}
	for {
		conn, dialErr := dialer.DialContext(pollCtx, "tcp", grpcAddr)
		if dialErr == nil {
			if err := conn.Close(); err != nil {
				t.Logf("closing probe connection: %v", err)
			}
			break
		}
		select {
		case <-pollCtx.Done():
			cancel() // stop runServe
			// Drain to avoid a goroutine leak; the error is irrelevant on this fatal path.
			if derr := <-errCh; derr != nil {
				t.Logf("runServe returned: %v", derr)
			}
			t.Fatal("gRPC listener did not become available within 5s")
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Cancel the context to trigger graceful shutdown.
	cancel()

	shutdownTimer := time.NewTimer(15 * time.Second)
	defer shutdownTimer.Stop()
	select {
	case err := <-errCh:
		// Context cancellation is expected during the signal wait; accept it as clean.
		if err != nil && !isContextError(err) {
			t.Errorf("runServe returned unexpected error: %v", err)
		}
	case <-shutdownTimer.C:
		t.Error("runServe did not return within 15s after context cancel")
	}
}

// isContextError reports whether err wraps context.Canceled or context.DeadlineExceeded.
func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// startDevServe boots runServe in dev mode against telegramURL and returns the
// metrics/health base URL. The returned stop function cancels the run and waits
// for shutdown; it is registered as cleanup and is safe to call more than once.
func startDevServe(t *testing.T, cfgPath, metricsAddr, telegramURL string) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() { errCh <- runServe(ctx, cfgPath, true, telegramURL) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-errCh:
				if err != nil && !isContextError(err) {
					t.Errorf("runServe returned unexpected error: %v", err)
				}
			case <-time.After(15 * time.Second):
				t.Error("runServe did not return within 15s after context cancel")
			}
		})
	}
	t.Cleanup(stop)
	return "http://" + metricsAddr, stop
}

// pollHTTP GETs url until cond returns true or timeout expires, returning the
// last status and body. Connection failures are retried until the deadline.
func pollHTTP(t *testing.T, url string, timeout time.Duration, cond func(status int, body string) bool) (int, string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 5 * time.Second}
	var status int
	var body string
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatalf("creating request for %s: %v", url, err)
		}
		resp, err := client.Do(req)
		if err == nil {
			data, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr == nil {
				status, body = resp.StatusCode, string(data)
				if cond(status, body) {
					return status, body
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s; last status=%d body=%q", url, status, body)
	return status, body
}

// metricSample extracts the sample value of an unlabelled metric from
// Prometheus text exposition output.
func metricSample(t *testing.T, body, name string) (float64, bool) {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		rest, ok := strings.CutPrefix(line, name+" ")
		if !ok {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
		if err != nil {
			t.Fatalf("parsing %s sample %q: %v", name, line, err)
		}
		return v, true
	}
	return 0, false
}

// waitTCP waits until a TCP listener accepts a connection at addr.
func waitTCP(t *testing.T, addr string) {
	t.Helper()
	dialCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dialer := &net.Dialer{}
	for {
		conn, err := dialer.DialContext(dialCtx, "tcp", addr)
		if err == nil {
			if closeErr := conn.Close(); closeErr != nil {
				t.Logf("closing probe connection: %v", closeErr)
			}
			return
		}
		select {
		case <-dialCtx.Done():
			t.Fatalf("listener %s did not become available within 5s", addr)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestServeCmd_PollMetricsSuccess(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "master.key")
	testutil.WriteKeyFile(t, keyPath)
	grpcAddr := "127.0.0.1:" + freePort(t)
	metricsAddr := "127.0.0.1:" + freePort(t)
	cfgPath := writeDevConfig(t, keyPath, grpcAddr, metricsAddr)
	t.Setenv("AZATH_BOT_TOKEN", "fake-bot-token-for-testing")

	// Delay the first poll so the successful poll completion time is in a
	// later second than the gate construction baseline. The gauge must reach
	// the completion time, not stay at the baseline.
	completedAt := make(chan int64, 1)
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(1500 * time.Millisecond)
		ts := time.Now().Unix()
		select {
		case completedAt <- ts:
		default:
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	t.Cleanup(telegram.Close)

	base, _ := startDevServe(t, cfgPath, metricsAddr, telegram.URL)
	var completed int64
	select {
	case completed = <-completedAt:
	case <-time.After(10 * time.Second):
		t.Fatal("stub Telegram poll did not complete")
	}
	pollHTTP(t, base+"/metrics", 10*time.Second, func(_ int, body string) bool {
		v, ok := metricSample(t, body, "azath_gate_last_successful_poll_timestamp")
		return ok && v >= float64(completed)
	})
}

func TestServeCmd_PollMetricsFailure(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "master.key")
	testutil.WriteKeyFile(t, keyPath)
	grpcAddr := "127.0.0.1:" + freePort(t)
	metricsAddr := "127.0.0.1:" + freePort(t)
	cfgPath := writeDevConfig(t, keyPath, grpcAddr, metricsAddr)
	t.Setenv("AZATH_BOT_TOKEN", "fake-bot-token-for-testing")

	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(telegram.Close)

	base, _ := startDevServe(t, cfgPath, metricsAddr, telegram.URL)
	pollHTTP(t, base+"/metrics", 10*time.Second, func(_ int, body string) bool {
		v, ok := metricSample(t, body, "azath_gate_poll_failures_total")
		return ok && v >= 1
	})
}

func TestServeCmd_ReadyzGatePollAge(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "master.key")
	testutil.WriteKeyFile(t, keyPath)
	grpcAddr := "127.0.0.1:" + freePort(t)
	metricsAddr := "127.0.0.1:" + freePort(t)
	cfgPath := writeDevConfig(t, keyPath, grpcAddr, metricsAddr)
	t.Setenv("AZATH_BOT_TOKEN", "fake-bot-token-for-testing")

	var announcementSends atomic.Int64
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			announcementSends.Add(1)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	t.Cleanup(telegram.Close)

	base, _ := startDevServe(t, cfgPath, metricsAddr, telegram.URL)
	status, body := pollHTTP(t, base+"/readyz", 10*time.Second, func(status int, body string) bool {
		if status != http.StatusOK {
			return false
		}
		var payload map[string]any
		return json.Unmarshal([]byte(body), &payload) == nil && payload["gate_last_poll_age_seconds"] != nil
	})
	if status != http.StatusOK {
		t.Fatalf("/readyz status = %d, want 200", status)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("decoding /readyz: %v", err)
	}
	if payload["status"] != "ok" {
		t.Errorf("status = %v, want ok", payload["status"])
	}
	age, ok := payload["gate_last_poll_age_seconds"].(float64)
	if !ok {
		t.Fatalf("gate_last_poll_age_seconds = %v, want JSON number", payload["gate_last_poll_age_seconds"])
	}
	if age < 0 {
		t.Errorf("gate_last_poll_age_seconds = %v, want non-negative", age)
	}
	// announce_startup is omitted from the config, so no sendMessage may occur.
	if got := announcementSends.Load(); got != 0 {
		t.Errorf("sendMessage calls = %d with announce_startup omitted, want 0", got)
	}
}

func TestServeCmd_StartupAnnouncement(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "master.key")
	testutil.WriteKeyFile(t, keyPath)
	grpcAddr := "127.0.0.1:" + freePort(t)
	metricsAddr := "127.0.0.1:" + freePort(t)
	cfgPath := writeDevConfigOptions(t, keyPath, grpcAddr, metricsAddr, true)
	t.Setenv("AZATH_BOT_TOKEN", "fake-bot-token-for-testing")

	sendBodies := make(chan map[string]any, 4)
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			select {
			case sendBodies <- body:
			default:
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	t.Cleanup(telegram.Close)

	startDevServe(t, cfgPath, metricsAddr, telegram.URL)
	var body map[string]any
	select {
	case body = <-sendBodies:
	case <-time.After(10 * time.Second):
		t.Fatal("startup announcement was not sent")
	}
	if _, ok := body["reply_markup"]; ok {
		t.Error("startup announcement carried reply_markup")
	}
	text, _ := body["text"].(string)
	for _, want := range []string{"dev-server", "Version: dev", "file", "false"} {
		if !strings.Contains(text, want) {
			t.Errorf("announcement text %q does not contain %q", text, want)
		}
	}
}

func TestServeCmd_StartupAnnouncementDoesNotBlockListeners(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "master.key")
	testutil.WriteKeyFile(t, keyPath)
	grpcAddr := "127.0.0.1:" + freePort(t)
	metricsAddr := "127.0.0.1:" + freePort(t)
	cfgPath := writeDevConfigOptions(t, keyPath, grpcAddr, metricsAddr, true)
	t.Setenv("AZATH_BOT_TOKEN", "fake-bot-token-for-testing")

	announceEntered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			enteredOnce.Do(func() { close(announceEntered) })
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	t.Cleanup(func() {
		close(release)
		telegram.Close()
	})

	base, stop := startDevServe(t, cfgPath, metricsAddr, telegram.URL)
	select {
	case <-announceEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("startup announcement send did not start")
	}

	// The gRPC listener and /readyz must respond while the announcement is
	// still blocked in its HTTP request.
	waitTCP(t, grpcAddr)
	status, _ := pollHTTP(t, base+"/readyz", 10*time.Second, func(status int, body string) bool {
		return status == http.StatusOK && strings.Contains(body, "gate_last_poll_age_seconds")
	})
	if status != http.StatusOK {
		t.Fatalf("/readyz status = %d, want 200", status)
	}

	// Shutdown must cancel the blocked announcement send and return promptly.
	stop()
}
