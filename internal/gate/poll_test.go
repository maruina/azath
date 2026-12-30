package gate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type pollRecorder struct {
	mu        sync.Mutex
	successes []time.Time
	failures  int
}

func (r *pollRecorder) onSuccess(at time.Time) {
	r.mu.Lock()
	r.successes = append(r.successes, at)
	r.mu.Unlock()
}

func (r *pollRecorder) onFailure() {
	r.mu.Lock()
	r.failures++
	r.mu.Unlock()
}

func (r *pollRecorder) successTimes() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Time(nil), r.successes...)
}

func (r *pollRecorder) failureCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failures
}

// newBlockingPollServer returns a stub whose getUpdates handler blocks until
// the request context is canceled, so no poll can succeed before Close.
func newBlockingPollServer(t *testing.T) (string, <-chan struct{}) {
	t.Helper()
	entered := make(chan struct{}, 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case strings.HasSuffix(r.URL.Path, "/answerCallbackQuery"), strings.HasSuffix(r.URL.Path, "/editMessageText"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			select {
			case entered <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(api.Close)
	return api.URL, entered
}

func newRecorderGate(t *testing.T, apiBase string, rec *pollRecorder) *TelegramGate {
	t.Helper()
	g, err := NewTelegramGate(
		"test",
		[]byte(testBotToken),
		testChatID,
		testUserID,
		time.Minute,
		0,
		nil,
		WithAPIBase(apiBase),
		WithPromptRateLimit(0),
		WithPollCallbacks(rec.onSuccess, rec.onFailure),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func TestPollCallbacksSuccess(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	rec := &pollRecorder{}
	g := newRecorderGate(t, f.server.URL, rec)

	waitFor(t, 5*time.Second, func() bool { return len(rec.successTimes()) > 0 })
	at := rec.successTimes()[0]
	if age := time.Since(at); age < 0 || age > 5*time.Second {
		t.Errorf("success timestamp is %v from now, want near now", age)
	}
	if got := rec.failureCount(); got != 0 {
		t.Errorf("failures = %d, want 0", got)
	}
	if age := g.LastPollAge(); age < 0 || age > 5*time.Second {
		t.Errorf("LastPollAge = %v, want recent", age)
	}
}

func TestPollCallbacksFailure(t *testing.T) {
	t.Parallel()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(api.Close)
	rec := &pollRecorder{}
	newRecorderGate(t, api.URL, rec)

	waitFor(t, 5*time.Second, func() bool { return rec.failureCount() > 0 })
	// Retries wait 5s, so a single failed attempt has been recorded.
	if got := rec.failureCount(); got != 1 {
		t.Errorf("failures = %d, want 1 after one failed poll", got)
	}
	if got := len(rec.successTimes()); got != 0 {
		t.Errorf("successes = %d, want 0", got)
	}
}

func TestPollCallbacksCloseCancellation(t *testing.T) {
	t.Parallel()
	apiBase, entered := newBlockingPollServer(t)
	rec := &pollRecorder{}
	g := newRecorderGate(t, apiBase, rec)

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not start")
	}

	done := make(chan struct{})
	go func() { _ = g.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not cancel the long poll")
	}
	if got := rec.failureCount(); got != 0 {
		t.Errorf("failures = %d, want 0 for shutdown cancellation", got)
	}
}

func TestLastPollAgeFromConstruction(t *testing.T) {
	t.Parallel()
	apiBase, entered := newBlockingPollServer(t)
	g := newRecorderGate(t, apiBase, &pollRecorder{})

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not start")
	}
	age := g.LastPollAge()
	if age < 0 || age > 10*time.Second {
		t.Errorf("LastPollAge before first success = %v, want age since construction", age)
	}
}

func TestLastPollAgeSyntheticLastSuccess(t *testing.T) {
	t.Parallel()
	apiBase, entered := newBlockingPollServer(t)
	g := newRecorderGate(t, apiBase, &pollRecorder{})

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not start")
	}
	g.pollMu.Lock()
	g.lastPollAt = time.Now().Add(-5 * time.Second)
	g.pollMu.Unlock()

	age := g.LastPollAge()
	if age < 5*time.Second || age > 6*time.Second {
		t.Errorf("LastPollAge = %v, want approximately 5s", age)
	}
}

func TestLastPollAgeConcurrentReadsAndUpdates(t *testing.T) {
	t.Parallel()
	apiBase, entered := newBlockingPollServer(t)
	g := newRecorderGate(t, apiBase, &pollRecorder{})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not start")
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 200 {
			g.recordPollSuccess(time.Now())
		}
	}()
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				if age := g.LastPollAge(); age < 0 {
					t.Errorf("LastPollAge = %v, want non-negative", age)
				}
			}
		}()
	}
	wg.Wait()
}

func TestLastPollAgeZeroGate(t *testing.T) {
	t.Parallel()
	g := new(TelegramGate)
	if age := g.LastPollAge(); age != 0 {
		t.Errorf("zero gate LastPollAge = %v, want 0", age)
	}
}

func newNonCallbackPollServer(t *testing.T) (string, func() []string) {
	t.Helper()
	var (
		mu      sync.Mutex
		offsets []string
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/getUpdates") {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			return
		}
		mu.Lock()
		offsets = append(offsets, r.URL.Query().Get("offset"))
		call := len(offsets)
		mu.Unlock()
		var updates []map[string]any
		if call == 1 {
			updates = []map[string]any{{"update_id": 42, "message": map[string]any{"text": "hello"}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": updates})
	}))
	t.Cleanup(api.Close)
	return api.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), offsets...)
	}
}

func TestPollAdvancesOffsetPastNonCallbackUpdates(t *testing.T) {
	t.Parallel()
	apiURL, offsets := newNonCallbackPollServer(t)
	newRecorderGate(t, apiURL, &pollRecorder{})
	waitFor(t, 5*time.Second, func() bool { return len(offsets()) >= 2 })
	if got := offsets()[1]; got != "43" {
		t.Fatalf("second getUpdates offset = %q, want %q", got, "43")
	}
}
