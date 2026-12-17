package gate

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a goroutine-safe log sink for assertions under the race detector.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newLoggerGate(t *testing.T, f *fakeTelegram, buf *syncBuffer) *TelegramGate {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(buf, nil))
	g, err := NewTelegramGate(
		"test",
		[]byte(testBotToken),
		testChatID,
		testUserID,
		time.Minute,
		0,
		logger,
		WithAPIBase(f.server.URL),
		WithPromptRateLimit(0),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func TestAnnounceStartupSendsOneMessageWithoutKeyboard(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	buf := &syncBuffer{}
	g := newLoggerGate(t, f, buf)

	g.AnnounceStartup("1.2.3", "file", false)
	waitFor(t, 5*time.Second, func() bool { return len(f.sentMessages()) == 1 })

	msg := f.sentMessages()[0]
	for _, want := range []string{"test", "1.2.3", "file", "false"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q does not contain %q", msg, want)
		}
	}
	if got := f.markupSends(); got != 0 {
		t.Errorf("announcement sent reply_markup %d times, want 0", got)
	}

	// A second call is a no-op: at most one announcement per gate.
	g.AnnounceStartup("1.2.3", "file", false)
	time.Sleep(20 * time.Millisecond)
	if got := len(f.sentMessages()); got != 1 {
		t.Errorf("messages after second call = %d, want 1", got)
	}
	if strings.Contains(buf.String(), "announcement failed") {
		t.Errorf("unexpected failure log: %s", buf.String())
	}
}

func TestAnnounceStartupFailureLogsWarningAndKeepsApprovals(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	f.mu.Lock()
	f.sendError = http.StatusInternalServerError
	f.mu.Unlock()
	buf := &syncBuffer{}
	g := newLoggerGate(t, f, buf)

	g.AnnounceStartup("1.2.3", "file", false)
	waitFor(t, 5*time.Second, func() bool { return strings.Contains(buf.String(), "startup announcement failed") })
	if logs := buf.String(); strings.Contains(logs, testBotToken) {
		t.Fatalf("bot token leaked into logs: %s", logs)
	}

	// A failed announcement must not affect later approval checks.
	f.mu.Lock()
	f.sendError = 0
	f.mu.Unlock()
	result := startCheck(t, g, t.Context())
	waitForApprovalMessage(t, f)
	g.processCallback(callback(t, g, f, true))
	awaitDecision(t, result, Approved)
}

func TestAnnounceStartupReturnsBeforeSendAndCloseCancels(t *testing.T) {
	t.Parallel()
	ft := newFakeTelegram(t)
	entered := make(chan struct{})
	exited := make(chan struct{})
	transport := gateTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			close(entered)
			<-r.Context().Done()
			close(exited)
			return nil, r.Context().Err()
		}
		return http.DefaultTransport.RoundTrip(r)
	})

	logger := slog.New(slog.NewTextHandler(&syncBuffer{}, nil))
	g, err := NewTelegramGate("test", []byte(testBotToken), testChatID, testUserID, time.Minute, 0, logger,
		WithAPIBase(ft.server.URL),
		func(g *TelegramGate) { g.httpClient.Transport = transport },
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })

	returned := make(chan struct{})
	go func() {
		g.AnnounceStartup("1.2.3", "file", false)
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("AnnounceStartup blocked on the HTTP request")
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("announcement send did not start")
	}

	closed := make(chan struct{})
	go func() { _ = g.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not cancel the announcement send")
	}
	select {
	case <-exited:
	default:
		t.Fatal("Close did not drain the announcement sender")
	}
}

func TestAnnounceStartupSkipsWhenSendSlotsFull(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	buf := &syncBuffer{}
	g := newLoggerGate(t, f, buf)

	for range maxConcurrentSends {
		g.sends <- struct{}{}
	}
	done := make(chan struct{})
	go func() {
		g.AnnounceStartup("1.2.3", "file", false)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("AnnounceStartup blocked on a full send semaphore")
	}
	if got := len(f.sentMessages()); got != 0 {
		t.Fatalf("announcement sent while semaphore was full: %d", got)
	}
	if !strings.Contains(buf.String(), "startup announcement skipped") {
		t.Errorf("expected skip log, got: %s", buf.String())
	}
	for range maxConcurrentSends {
		<-g.sends
	}

	// Prove the skipped announcement did not record an attempt.
	g.mu.RLock()
	announced := g.announced
	g.mu.RUnlock()
	if announced {
		t.Error("skipped announcement marked the gate as announced")
	}
}

func TestAnnounceStartupClosedGateIsNoOp(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	buf := &syncBuffer{}
	g := newLoggerGate(t, f, buf)
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g.AnnounceStartup("1.2.3", "file", false)
	if got := len(f.sentMessages()); got != 0 {
		t.Errorf("closed gate sent %d messages, want 0", got)
	}
}
