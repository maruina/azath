package gate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	callbackApprovedRegexp = `^Approved at \d{2}:\d{2} UTC · synology$`
	callbackDeniedRegexp   = `^Denied at \d{2}:\d{2} UTC · synology$`
)

func newFeedbackGate(t *testing.T, f *fakeTelegram, ttl, cache time.Duration, logger *slog.Logger, opts ...Option) *TelegramGate {
	t.Helper()
	options := []Option{WithAPIBase(f.server.URL), WithPromptRateLimit(0)}
	options = append(options, opts...)
	g, err := NewTelegramGate("test", []byte(testBotToken), testChatID, testUserID, ttl, cache, logger, options...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func latestPromptText(t *testing.T, f *fakeTelegram) string {
	t.Helper()
	messages := f.sentMessages()
	if len(messages) == 0 {
		t.Fatal("no sent prompt")
	}
	return messages[len(messages)-1]
}

func injectCallbackUpdates(f *fakeTelegram, updates ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, update := range updates {
		f.nextUpdateID++
		f.updates = append(f.updates, update)
	}
}

func callbackUpdate(user, chat int64, callbackID, data string, messageID int64, text string) map[string]any {
	return map[string]any{
		"update_id": 0,
		"callback_query": map[string]any{
			"id":   callbackID,
			"from": map[string]any{"id": user},
			"message": map[string]any{
				"message_id": messageID,
				"text":       text,
				"chat":       map[string]any{"id": chat},
			},
			"data": data,
		},
	}
}

func waitForAnswers(t *testing.T, f *fakeTelegram, count int) []recordedAnswer {
	t.Helper()
	waitFor(t, 5*time.Second, func() bool { return len(f.sentAnswers()) >= count })
	return f.sentAnswers()
}

func waitForEdits(t *testing.T, f *fakeTelegram, count int) []recordedEdit {
	t.Helper()
	waitFor(t, 5*time.Second, func() bool { return len(f.sentEdits()) >= count })
	return f.sentEdits()
}

func assertEmptyInlineKeyboard(t *testing.T, edit recordedEdit) {
	t.Helper()
	var markup map[string]json.RawMessage
	if err := json.Unmarshal(edit.ReplyMarkup, &markup); err != nil {
		t.Fatalf("decode reply_markup %q: %v", edit.ReplyMarkup, err)
	}
	raw, ok := markup["inline_keyboard"]
	if !ok {
		t.Fatalf("reply_markup missing inline_keyboard: %s", edit.ReplyMarkup)
	}
	var keyboard [][]any
	if err := json.Unmarshal(raw, &keyboard); err != nil {
		t.Fatalf("decode inline_keyboard %s: %v", raw, err)
	}
	if keyboard == nil || len(keyboard) != 0 {
		t.Fatalf("inline_keyboard = %s, want empty array", raw)
	}
}

func signedCallbackData(t *testing.T, g *TelegramGate, uuid, action string, timestamp int64) string {
	t.Helper()
	data := callbackData{DeviceUUID: uuid, Action: action, Timestamp: timestamp}
	data.Token = g.signCallbackData(data)
	encoded := g.encodeCallbackData(data)
	if encoded == "" {
		t.Fatal("encoding callback data failed")
	}
	return encoded
}

func TestCallbackFeedbackApproveAndDeny(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		approve     bool
		action      string
		answer      string
		outcomeExpr *regexp.Regexp
		wantCache   bool
	}{
		{"approve", true, "approve", "Approved ✓ · synology", regexp.MustCompile(callbackApprovedRegexp), true},
		{"deny", false, "deny", "Denied ✗ · synology", regexp.MustCompile(callbackDeniedRegexp), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTelegram(t)
			g := newFeedbackGate(t, f, time.Minute, time.Minute, nil)
			result := startCheck(t, g, t.Context())
			waitForApprovalMessage(t, f)
			promptText := latestPromptText(t, f)
			cb := callback(t, g, f, tt.approve)
			encoded := g.encodeCallbackData(cb)
			injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb-1", encoded, 101, promptText))
			if tt.approve {
				awaitDecision(t, result, Approved)
			} else {
				awaitDecision(t, result, Denied)
			}
			answers := waitForAnswers(t, f, 1)
			if got := answers[0]; got.CallbackQueryID != "cb-1" || got.Text != tt.answer {
				t.Fatalf("answer = %+v, want id cb-1 text %q", got, tt.answer)
			}
			edits := waitForEdits(t, f, 1)
			edit := edits[0]
			if edit.ChatID != testChatID || edit.MessageID != 101 {
				t.Fatalf("edit target = chat %q message %d, want %q 101", edit.ChatID, edit.MessageID, testChatID)
			}
			if !strings.HasPrefix(edit.Text, promptText+"\n\n") {
				t.Fatalf("edit text %q does not append to prompt %q", edit.Text, promptText)
			}
			suffix := strings.TrimPrefix(edit.Text, promptText+"\n\n")
			if !tt.outcomeExpr.MatchString(suffix) {
				t.Fatalf("outcome = %q, want %s", suffix, tt.outcomeExpr)
			}
			assertEmptyInlineKeyboard(t, edit)
			g.mu.RLock()
			entry, cached := g.approvedCache[testUUID]
			history := g.decisionHistory[decisionKey{uuid: testUUID, timestamp: cb.Timestamp}]
			g.mu.RUnlock()
			if tt.wantCache {
				if !cached || !entry.expiresAt.After(time.Now()) {
					t.Fatalf("approval cache = %+v, %v; want unexpired entry", entry, cached)
				}
			} else if cached {
				t.Fatal("deny callback cached an approval")
			}
			if history.outcome != suffix || history.name != testDeviceName {
				t.Fatalf("history = %+v, want outcome %q name %q", history, suffix, testDeviceName)
			}
			if len(f.sentApprovals()) != 1 {
				t.Fatal("callback triggered another prompt")
			}
		})
	}
}

func TestCallbackFeedbackHostileCallbacksAreSilent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		user int64
		chat int64
	}{
		{"wrong user", 999, 111},
		{"wrong chat", testUserID, 999},
		{"missing chat", testUserID, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTelegram(t)
			g := newFeedbackGate(t, f, time.Minute, time.Minute, nil)
			result := startCheck(t, g, t.Context())
			waitForApprovalMessage(t, f)
			promptText := latestPromptText(t, f)
			cb := callback(t, g, f, true)
			encoded := g.encodeCallbackData(cb)
			injectCallbackUpdates(f,
				callbackUpdate(tt.user, tt.chat, "cb-hostile", encoded, 101, promptText),
				callbackUpdate(testUserID, 111, "cb-valid", encoded, 101, promptText),
			)
			awaitDecision(t, result, Approved)
			answers := waitForAnswers(t, f, 1)
			edits := waitForEdits(t, f, 1)
			if got := answers[0]; got.CallbackQueryID != "cb-valid" || got.Text != "Approved ✓ · synology" {
				t.Fatalf("answer = %+v, want only valid callback answer", got)
			}
			if len(answers) != 1 || len(edits) != 1 || edits[0].MessageID != 101 {
				t.Fatalf("counts answers=%d edits=%d, want 1/1", len(answers), len(edits))
			}
		})
	}
}

func TestCallbackFeedbackDuplicateIsIdempotentAndDoesNotExtendCache(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	buf := &syncBuffer{}
	g := newFeedbackGate(t, f, time.Minute, 20*time.Millisecond, slog.New(slog.NewTextHandler(buf, nil)))
	result := startCheck(t, g, t.Context())
	waitForApprovalMessage(t, f)
	promptText := latestPromptText(t, f)
	cb := callback(t, g, f, true)
	encoded := g.encodeCallbackData(cb)
	injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb-1", encoded, 101, promptText))
	awaitDecision(t, result, Approved)
	firstEdit := waitForEdits(t, f, 1)[0]
	waitForAnswers(t, f, 1)

	g.mu.RLock()
	firstEntry, ok := g.approvedCache[testUUID]
	g.mu.RUnlock()
	if !ok {
		t.Fatal("first approval did not cache")
	}

	// Telegram supplies the edited message text on the repeated callback.
	injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb-2", encoded, 101, firstEdit.Text))
	waitForAnswers(t, f, 2)
	secondEdit := waitForEdits(t, f, 2)[1]
	answers := f.sentAnswers()
	if got := answers[1]; got.CallbackQueryID != "cb-2" || !strings.HasPrefix(got.Text, "Already decided") {
		t.Fatalf("duplicate answer = %+v", got)
	}
	if secondEdit.Text != firstEdit.Text {
		t.Fatalf("duplicate edit changed text:\nfirst:  %q\nsecond: %q", firstEdit.Text, secondEdit.Text)
	}
	assertEmptyInlineKeyboard(t, secondEdit)
	g.mu.RLock()
	entry, ok := g.approvedCache[testUUID]
	g.mu.RUnlock()
	if !ok || !entry.expiresAt.Equal(firstEntry.expiresAt) {
		t.Fatalf("duplicate changed cache expiry: first %v now %+v (%v)", firstEntry.expiresAt, entry, ok)
	}
	if count := strings.Count(buf.String(), "gate: unseal approved"); count != 1 {
		t.Fatalf("approved log count = %d, want 1; logs: %s", count, buf.String())
	}

	waitFor(t, time.Second, func() bool { return !time.Now().Before(firstEntry.expiresAt) })
	injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb-3", encoded, 101, secondEdit.Text))
	waitForAnswers(t, f, 3)
	thirdEdit := waitForEdits(t, f, 3)[2]
	if thirdEdit.Text != firstEdit.Text {
		t.Fatalf("post-expiry duplicate edit = %q, want %q", thirdEdit.Text, firstEdit.Text)
	}
	g.mu.RLock()
	entry, ok = g.approvedCache[testUUID]
	g.mu.RUnlock()
	if ok && entry.expiresAt.After(time.Now()) {
		t.Fatalf("post-expiry duplicate recreated cache until %v", entry.expiresAt)
	}
	if count := strings.Count(buf.String(), "gate: unseal approved"); count != 1 {
		t.Fatalf("post-expiry duplicate wrote approval log; logs: %s", buf.String())
	}
}

func TestCallbackFeedbackLateApprovalAndDenial(t *testing.T) {
	t.Parallel()
	t.Run("late approval caches", func(t *testing.T) {
		t.Parallel()
		f := newFakeTelegram(t)
		buf := &syncBuffer{}
		g := newFeedbackGate(t, f, time.Minute, time.Minute, slog.New(slog.NewTextHandler(buf, nil)),
			WithDeviceNames(map[string]string{testUUID: "configured-name"}))
		timestamp := time.Now().UnixNano()
		encoded := signedCallbackData(t, g, testUUID, "approve", timestamp)
		injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb-late", encoded, 77, "old prompt"))
		answers := waitForAnswers(t, f, 1)
		if got := answers[0].Text; got != "Approved ✓ · configured-name" {
			t.Fatalf("answer = %q", got)
		}
		edit := waitForEdits(t, f, 1)[0]
		suffix := strings.TrimPrefix(edit.Text, "old prompt\n\n")
		if !regexp.MustCompile(`^Approved at \d{2}:\d{2} UTC · configured-name$`).MatchString(suffix) {
			t.Fatalf("late approval outcome = %q", suffix)
		}
		g.mu.RLock()
		entry, cached := g.approvedCache[testUUID]
		record := g.decisionHistory[decisionKey{uuid: testUUID, timestamp: timestamp}]
		g.mu.RUnlock()
		if !cached || !entry.expiresAt.After(time.Now()) {
			t.Fatal("late approval did not add cache")
		}
		if record.name != "configured-name" || record.outcome != suffix {
			t.Fatalf("decision history = %+v", record)
		}
		logs := buf.String()
		if !strings.Contains(logs, "gate: unseal approved") || !strings.Contains(logs, "device_name=configured-name") {
			t.Fatalf("approval log missing configured name: %s", logs)
		}
	})

	t.Run("late approval preserves unexpired cache", func(t *testing.T) {
		t.Parallel()
		f := newFakeTelegram(t)
		buf := &syncBuffer{}
		g := newFeedbackGate(t, f, time.Minute, time.Minute, slog.New(slog.NewTextHandler(buf, nil)),
			WithDeviceNames(map[string]string{testUUID: "configured-name"}))
		fixed := time.Now().Add(2 * time.Minute)
		g.mu.Lock()
		g.approvedCache[testUUID] = approvedCacheEntry{expiresAt: fixed}
		g.mu.Unlock()
		encoded := signedCallbackData(t, g, testUUID, "approve", time.Now().UnixNano())
		injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb-late", encoded, 77, "old prompt"))
		waitForAnswers(t, f, 1)
		waitForEdits(t, f, 1)
		g.mu.RLock()
		entry := g.approvedCache[testUUID]
		g.mu.RUnlock()
		if !entry.expiresAt.Equal(fixed) {
			t.Fatalf("late approval overwrote unexpired cache expiry: got %v want %v", entry.expiresAt, fixed)
		}
		if !strings.Contains(buf.String(), "device_name=configured-name") {
			t.Fatalf("cache-hit approval log missing configured name: %s", buf.String())
		}
	})

	t.Run("late approval without cache TTL", func(t *testing.T) {
		t.Parallel()
		f := newFakeTelegram(t)
		g := newFeedbackGate(t, f, time.Minute, 0, nil)
		encoded := signedCallbackData(t, g, testUUID, "approve", time.Now().UnixNano())
		injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb-late", encoded, 77, "old prompt"))
		waitForAnswers(t, f, 1)
		waitForEdits(t, f, 1)
		g.mu.RLock()
		_, cached := g.approvedCache[testUUID]
		g.mu.RUnlock()
		if cached {
			t.Fatal("zero cache TTL cached late approval")
		}
	})

	t.Run("late denial records history without cache", func(t *testing.T) {
		t.Parallel()
		f := newFakeTelegram(t)
		buf := &syncBuffer{}
		g := newFeedbackGate(t, f, time.Minute, time.Minute, slog.New(slog.NewTextHandler(buf, nil)),
			WithDeviceNames(map[string]string{testUUID: "configured-name"}))
		timestamp := time.Now().UnixNano()
		encoded := signedCallbackData(t, g, testUUID, "deny", timestamp)
		injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb-late", encoded, 78, "old prompt"))
		answers := waitForAnswers(t, f, 1)
		if got := answers[0].Text; got != "Request no longer pending · configured-name" {
			t.Fatalf("answer = %q", got)
		}
		edit := waitForEdits(t, f, 1)[0]
		if got := strings.TrimPrefix(edit.Text, "old prompt\n\n"); got != "Request no longer pending · configured-name" {
			t.Fatalf("late denial outcome = %q", got)
		}
		g.mu.RLock()
		_, cached := g.approvedCache[testUUID]
		record := g.decisionHistory[decisionKey{uuid: testUUID, timestamp: timestamp}]
		g.mu.RUnlock()
		if cached {
			t.Fatal("late denial cached approval")
		}
		if record.outcome != "Request no longer pending · configured-name" {
			t.Fatalf("late denial history = %+v", record)
		}
		if logs := buf.String(); !strings.Contains(logs, "gate: unseal denied") || !strings.Contains(logs, "device_name=configured-name") {
			t.Fatalf("late denial log = %s", logs)
		}
	})
}

func TestCallbackFeedbackReplacementRemainsPending(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	buf := &syncBuffer{}
	g := newFeedbackGate(t, f, time.Minute, time.Minute, slog.New(slog.NewTextHandler(buf, nil)))
	firstCtx, firstCancel := context.WithCancel(t.Context())
	first := startCheck(t, g, firstCtx)
	waitForApprovalMessage(t, f)
	oldPromptText := latestPromptText(t, f)
	oldCb := callback(t, g, f, true)
	oldEncoded := g.encodeCallbackData(oldCb)
	firstCancel()
	awaitDecision(t, first, Denied)

	second := startCheck(t, g, t.Context())
	waitFor(t, 5*time.Second, func() bool {
		g.mu.RLock()
		defer g.mu.RUnlock()
		p := g.pendingRequests[testUUID]
		return p != nil && p.createdAt.UnixNano() != oldCb.Timestamp
	})
	waitFor(t, 5*time.Second, func() bool { return len(f.sentApprovals()) == 2 })
	secondPromptText := latestPromptText(t, f)

	injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb-stale", oldEncoded, 202, oldPromptText))
	answers := waitForAnswers(t, f, 1)
	if got := answers[0].Text; got != "Request no longer pending · synology" {
		t.Fatalf("stale callback answer = %q", got)
	}
	edit := waitForEdits(t, f, 1)[0]
	if edit.MessageID != 202 || edit.Text != oldPromptText+"\n\nRequest no longer pending · synology" {
		t.Fatalf("stale callback edit = %+v", edit)
	}
	select {
	case d := <-second:
		t.Fatalf("stale callback completed replacement request: %v", d)
	default:
	}
	g.mu.RLock()
	_, cached := g.approvedCache[testUUID]
	_, pending := g.pendingRequests[testUUID]
	_, recorded := g.decisionHistory[decisionKey{uuid: testUUID, timestamp: oldCb.Timestamp}]
	g.mu.RUnlock()
	if cached || !pending || recorded {
		t.Fatalf("stale callback changed state: cached=%v pending=%v recorded=%v", cached, pending, recorded)
	}
	if logs := buf.String(); strings.Contains(logs, "gate: unseal") {
		t.Fatalf("stale callback wrote decision log: %s", logs)
	}

	newCb := callback(t, g, f, true)
	newEncoded := g.encodeCallbackData(newCb)
	injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb-new", newEncoded, 203, secondPromptText))
	awaitDecision(t, second, Approved)
	waitForAnswers(t, f, 2)
	edits := waitForEdits(t, f, 2)
	if edits[1].MessageID != 203 || !strings.HasPrefix(edits[1].Text, secondPromptText+"\n\nApproved at ") {
		t.Fatalf("replacement approval edit = %+v", edits[1])
	}
}

func TestCallbackFeedbackExpiredAndUnverifiable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		configure    func(t *testing.T, g *TelegramGate, cb callbackData) string
		wantAnswer   string
		wantEditText string
	}{
		{
			name: "expired",
			configure: func(_ *testing.T, g *TelegramGate, cb callbackData) string {
				cb.Timestamp = time.Now().Add(-time.Hour).UnixNano()
				cb.Token = g.signCallbackData(cb)
				return g.encodeCallbackData(cb)
			},
			wantAnswer:   "Request expired · synology",
			wantEditText: "callback prompt\n\nRequest expired · synology",
		},
		{
			name: "tampered",
			configure: func(_ *testing.T, g *TelegramGate, cb callbackData) string {
				cb.Token = strings.Repeat("A", 22)
				return g.encodeCallbackData(cb)
			},
			wantAnswer: "Request no longer pending",
		},
		{
			name: "malformed",
			configure: func(_ *testing.T, _ *TelegramGate, _ callbackData) string {
				return "bad"
			},
			wantAnswer: "Request no longer pending",
		},
		{
			name: "unsigned",
			configure: func(_ *testing.T, _ *TelegramGate, _ callbackData) string {
				raw := make([]byte, 41)
				raw[24] = 1
				return base64.RawURLEncoding.EncodeToString(raw)
			},
			wantAnswer: "Request no longer pending",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTelegram(t)
			g := newFeedbackGate(t, f, time.Minute, time.Minute, nil)
			result := startCheck(t, g, t.Context())
			waitForApprovalMessage(t, f)
			cb := callback(t, g, f, true)
			encoded := tt.configure(t, g, cb)
			injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb", encoded, 303, "callback prompt"))
			answers := waitForAnswers(t, f, 1)
			if got := answers[0].Text; got != tt.wantAnswer {
				t.Fatalf("answer = %q, want %q", got, tt.wantAnswer)
			}
			if tt.wantEditText == "" {
				if len(f.sentEdits()) != 0 {
					t.Fatalf("unverifiable callback edited prompt: %+v", f.sentEdits())
				}
			} else {
				edits := waitForEdits(t, f, 1)
				if edits[0].MessageID != 303 || edits[0].Text != tt.wantEditText {
					t.Fatalf("edit = %+v, want %q", edits[0], tt.wantEditText)
				}
			}
			g.mu.RLock()
			_, cached := g.approvedCache[testUUID]
			_, pending := g.pendingRequests[testUUID]
			historyLen := len(g.decisionHistory)
			g.mu.RUnlock()
			if cached || !pending || historyLen != 0 {
				t.Fatalf("feedback changed state: cached=%v pending=%v history=%d", cached, pending, historyLen)
			}
			select {
			case d := <-result:
				t.Fatalf("callback completed request: %v", d)
			default:
			}
		})
	}
}

func TestCallbackFeedbackDeviceNameLookupAndFallback(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	buf := &syncBuffer{}
	names := map[string]string{testUUID: "configured-name"}
	g := newFeedbackGate(t, f, time.Minute, time.Minute, slog.New(slog.NewTextHandler(buf, nil)), WithDeviceNames(names))
	names[testUUID] = "mutated-after-construction"
	result := startCheck(t, g, t.Context())
	waitForApprovalMessage(t, f)
	promptText := latestPromptText(t, f)
	cb := callback(t, g, f, true)
	encoded := g.encodeCallbackData(cb)
	injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb-1", encoded, 101, promptText))
	awaitDecision(t, result, Approved)
	answers := waitForAnswers(t, f, 1)
	if got := answers[0].Text; got != "Approved ✓ · configured-name" {
		t.Fatalf("answer = %q, want configured name", got)
	}
	edit := waitForEdits(t, f, 1)[0]
	if !regexp.MustCompile(`^Approved at \d{2}:\d{2} UTC · configured-name$`).MatchString(strings.TrimPrefix(edit.Text, promptText+"\n\n")) {
		t.Fatalf("edit = %q, want configured name", edit.Text)
	}
	logs := buf.String()
	if !strings.Contains(logs, "device_name=configured-name") || strings.Contains(logs, "mutated-after-construction") {
		t.Fatalf("log did not use copied lookup: %s", logs)
	}

	otherUUID := "550e8400-e29b-41d4-a716-446655440001"
	otherEncoded := signedCallbackData(t, g, otherUUID, "approve", time.Now().UnixNano())
	injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb-other", otherEncoded, 102, "other prompt"))
	allAnswers := waitForAnswers(t, f, 2)
	wantFallback := "Approved ✓ · " + otherUUID[:8]
	if got := allAnswers[1].Text; got != wantFallback {
		t.Fatalf("fallback answer = %q, want %q", got, wantFallback)
	}
	allEdits := waitForEdits(t, f, 2)
	if got := allEdits[1].Text; got != "other prompt\n\nApproved at "+extractTimeSuffix(t, allEdits[1].Text)+" UTC · "+otherUUID[:8] {
		t.Fatalf("fallback edit = %q", got)
	}
	if !strings.Contains(buf.String(), "device_name="+otherUUID[:8]) {
		t.Fatalf("fallback log missing UUID prefix: %s", buf.String())
	}
}

func extractTimeSuffix(t *testing.T, text string) string {
	t.Helper()
	matches := regexp.MustCompile(`Approved at (\d{2}:\d{2}) UTC`).FindStringSubmatch(text)
	if len(matches) != 2 {
		t.Fatalf("edit %q has no approval timestamp", text)
	}
	return matches[1]
}

func TestCallbackFeedbackMissingMessageFieldsSkipsEdit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		messageID int64
		text      string
	}{
		{"missing message id", 0, "prompt"},
		{"missing message text", 101, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTelegram(t)
			g := newFeedbackGate(t, f, time.Minute, 0, nil)
			result := startCheck(t, g, t.Context())
			waitForApprovalMessage(t, f)
			cb := callback(t, g, f, true)
			injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb", g.encodeCallbackData(cb), tt.messageID, tt.text))
			awaitDecision(t, result, Approved)
			answers := waitForAnswers(t, f, 1)
			if answers[0].Text != "Approved ✓ · synology" {
				t.Fatalf("answer = %q", answers[0].Text)
			}
			_ = g.Close()
			if len(f.sentEdits()) != 0 {
				t.Fatalf("edit sent with missing fields: %+v", f.sentEdits())
			}
		})
	}
}

func TestCallbackFeedbackTextLimits(t *testing.T) {
	t.Parallel()
	t.Run("oversized device name", func(t *testing.T) {
		t.Parallel()
		f := newFakeTelegram(t)
		hugeName := strings.Repeat("n", maxEditMessageRunes+100)
		g := newFeedbackGate(t, f, time.Minute, 0, nil, WithDeviceNames(map[string]string{testUUID: hugeName}))
		result := startCheck(t, g, t.Context())
		waitForApprovalMessage(t, f)
		promptText := latestPromptText(t, f)
		cb := callback(t, g, f, true)
		injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb", g.encodeCallbackData(cb), 101, promptText))
		awaitDecision(t, result, Approved)
		answers := waitForAnswers(t, f, 1)
		if got := answers[0].Text; got != "Approved ✓" {
			t.Fatalf("answer = %q, want oversized name omitted", got)
		}
		if utf8.RuneCountInString(answers[0].Text) > maxCallbackAnswerRunes {
			t.Fatalf("answer length = %d", utf8.RuneCountInString(answers[0].Text))
		}
		edit := waitForEdits(t, f, 1)[0]
		if utf8.RuneCountInString(edit.Text) > maxEditMessageRunes {
			t.Fatalf("edit length = %d", utf8.RuneCountInString(edit.Text))
		}
		if strings.Contains(edit.Text, hugeName) {
			t.Fatal("edit included oversized device name")
		}
		if suffix := strings.TrimPrefix(edit.Text, promptText+"\n\n"); !regexp.MustCompile(`^Approved at \d{2}:\d{2} UTC$`).MatchString(suffix) {
			t.Fatalf("fallback outcome = %q", suffix)
		}
	})

	t.Run("oversized prompt text skips edit", func(t *testing.T) {
		t.Parallel()
		f := newFakeTelegram(t)
		buf := &syncBuffer{}
		g := newFeedbackGate(t, f, time.Minute, 0, slog.New(slog.NewTextHandler(buf, nil)))
		result := startCheck(t, g, t.Context())
		waitForApprovalMessage(t, f)
		cb := callback(t, g, f, true)
		hugePrompt := strings.Repeat("b", maxEditMessageRunes)
		injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb", g.encodeCallbackData(cb), 101, hugePrompt))
		awaitDecision(t, result, Approved)
		answers := waitForAnswers(t, f, 1)
		if answers[0].Text != "Approved ✓ · synology" {
			t.Fatalf("answer = %q", answers[0].Text)
		}
		_ = g.Close()
		if len(f.sentEdits()) != 0 {
			t.Fatalf("oversized edit was sent: %d bytes", len(f.sentEdits()[0].Text))
		}
		if strings.Contains(buf.String(), testBotToken) {
			t.Fatalf("token leaked into logs: %s", buf.String())
		}
	})
}

func TestCallbackFeedbackFailuresLogWarningAndKeepDecision(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		target   string
		behavior string
		wantLog  string
	}{
		{"answer http error", "answerCallbackQuery", "status", "callback answer failed"},
		{"answer ok false", "answerCallbackQuery", "ok-false", "callback answer failed"},
		{"answer oversized response", "answerCallbackQuery", "oversized", "callback answer failed"},
		{"answer deadline", "answerCallbackQuery", "deadline", "callback answer failed"},
		{"edit http error", "editMessageText", "status", "callback edit failed"},
		{"edit ok false", "editMessageText", "ok-false", "callback edit failed"},
		{"edit oversized response", "editMessageText", "oversized", "callback edit failed"},
		{"edit deadline", "editMessageText", "deadline", "callback edit failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTelegram(t)
			buf := &syncBuffer{}
			transport := gateTransport(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/"+tt.target) {
					switch tt.behavior {
					case "status":
						return &http.Response{
							StatusCode: http.StatusInternalServerError,
							Body:       io.NopCloser(strings.NewReader("")),
							Header:     make(http.Header),
						}, nil
					case "ok-false":
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(strings.NewReader(`{"ok":false}`)),
							Header:     make(http.Header),
						}, nil
					case "oversized":
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(strings.NewReader(`{"ok":true,"padding":"` + strings.Repeat("x", 70<<10) + `"}`)),
							Header:     make(http.Header),
						}, nil
					case "deadline":
						return nil, context.DeadlineExceeded
					}
				}
				return http.DefaultTransport.RoundTrip(r)
			})
			g := newFeedbackGate(t, f, time.Minute, time.Minute, slog.New(slog.NewTextHandler(buf, nil)),
				func(g *TelegramGate) { g.httpClient.Transport = transport })
			result := startCheck(t, g, t.Context())
			waitForApprovalMessage(t, f)
			promptText := latestPromptText(t, f)
			cb := callback(t, g, f, true)
			injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb", g.encodeCallbackData(cb), 101, promptText))
			awaitDecision(t, result, Approved)
			waitFor(t, 5*time.Second, func() bool { return strings.Contains(buf.String(), tt.wantLog) })
			if tt.target == "answerCallbackQuery" {
				waitForEdits(t, f, 1)
			} else {
				waitForAnswers(t, f, 1)
			}
			if strings.Contains(buf.String(), testBotToken) || strings.Contains(buf.String(), promptText) {
				t.Fatalf("logs exposed secret or message text: %s", buf.String())
			}
			g.mu.RLock()
			_, cached := g.approvedCache[testUUID]
			g.mu.RUnlock()
			if !cached {
				t.Fatal("feedback failure changed approval decision or cache")
			}
		})
	}
}

func TestCallbackFeedbackDroppedWhenSendsFull(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	buf := &syncBuffer{}
	g := newFeedbackGate(t, f, time.Minute, 0, slog.New(slog.NewTextHandler(buf, nil)))
	result := startCheck(t, g, t.Context())
	waitForApprovalMessage(t, f)
	waitFor(t, time.Second, func() bool { return len(g.sends) == 0 })
	for range maxConcurrentSends {
		g.sends <- struct{}{}
	}
	promptText := latestPromptText(t, f)
	cb := callback(t, g, f, true)
	injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb", g.encodeCallbackData(cb), 101, promptText))
	awaitDecision(t, result, Approved)
	waitFor(t, 5*time.Second, func() bool { return strings.Contains(buf.String(), "callback feedback skipped") })
	answers, edits := f.outboundCallbackCounts()
	if answers != 0 || edits != 0 {
		t.Fatalf("dropped feedback sent requests: answers=%d edits=%d", answers, edits)
	}
	for range maxConcurrentSends {
		<-g.sends
	}
}

func TestCallbackFeedbackCloseDrainsBlockedSend(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"answerCallbackQuery", "editMessageText"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			f := newFakeTelegram(t)
			entered := make(chan struct{})
			exited := make(chan struct{})
			transport := gateTransport(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/"+target) {
					close(entered)
					<-r.Context().Done()
					close(exited)
					return nil, r.Context().Err()
				}
				return http.DefaultTransport.RoundTrip(r)
			})
			g := newFeedbackGate(t, f, time.Minute, 0, slog.New(slog.NewTextHandler(&syncBuffer{}, nil)),
				func(g *TelegramGate) { g.httpClient.Transport = transport })
			result := startCheck(t, g, t.Context())
			waitForApprovalMessage(t, f)
			promptText := latestPromptText(t, f)
			cb := callback(t, g, f, true)
			injectCallbackUpdates(f, callbackUpdate(testUserID, 111, "cb", g.encodeCallbackData(cb), 101, promptText))
			awaitDecision(t, result, Approved)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("callback feedback did not start")
			}
			done := make(chan struct{})
			go func() { _ = g.Close(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("Close did not drain callback feedback")
			}
			select {
			case <-exited:
			default:
				t.Fatal("Close did not cancel callback feedback request")
			}
			for _, b := range append(g.cfg.botToken, g.hmacKey...) {
				if b != 0 {
					t.Fatal("secret not cleared after callback drain")
				}
			}
		})
	}
}

func TestDecisionHistoryPruningAndBound(t *testing.T) {
	t.Parallel()
	t.Run("pruning", func(t *testing.T) {
		t.Parallel()
		f := newFakeTelegram(t)
		g := newFeedbackGate(t, f, 50*time.Millisecond, 0, nil)
		firstTimestamp := time.Now().UnixNano()
		g.processCallback(callbackData{DeviceUUID: testUUID, Action: "approve", Timestamp: firstTimestamp})
		firstExpiry := time.Unix(0, firstTimestamp).Add(50 * time.Millisecond)
		waitFor(t, time.Second, func() bool { return time.Now().After(firstExpiry) })
		secondTimestamp := time.Now().UnixNano()
		g.processCallback(callbackData{DeviceUUID: "550e8400-e29b-41d4-a716-446655440001", Action: "deny", Timestamp: secondTimestamp})
		g.mu.RLock()
		defer g.mu.RUnlock()
		if len(g.decisionHistory) != 1 {
			t.Fatalf("history length = %d, want 1", len(g.decisionHistory))
		}
		if _, ok := g.decisionHistory[decisionKey{uuid: testUUID, timestamp: firstTimestamp}]; ok {
			t.Fatal("expired decision history not pruned")
		}
	})

	t.Run("bound and earliest eviction", func(t *testing.T) {
		t.Parallel()
		f := newFakeTelegram(t)
		g := newFeedbackGate(t, f, time.Hour, 0, nil)
		base := time.Now().Add(time.Hour)
		earliestKey := decisionKey{uuid: "earliest", timestamp: 0}
		g.mu.Lock()
		g.decisionHistory[earliestKey] = decisionRecord{outcome: "x", expiresAt: base}
		for i := 1; i < maxTrackedDevices; i++ {
			g.decisionHistory[decisionKey{uuid: "other", timestamp: int64(i)}] = decisionRecord{
				outcome:   "x",
				expiresAt: base.Add(time.Duration(i) * time.Second),
			}
		}
		g.mu.Unlock()
		now := time.Now()
		newKey := decisionKey{uuid: "550e8400-e29b-41d4-a716-446655440001", timestamp: now.UnixNano()}
		g.processCallback(callbackData{DeviceUUID: newKey.uuid, Action: "approve", Timestamp: newKey.timestamp})
		g.mu.RLock()
		defer g.mu.RUnlock()
		if len(g.decisionHistory) != maxTrackedDevices {
			t.Fatalf("history length = %d, want %d", len(g.decisionHistory), maxTrackedDevices)
		}
		if _, ok := g.decisionHistory[earliestKey]; ok {
			t.Fatal("earliest-expiring decision was not evicted")
		}
		if _, ok := g.decisionHistory[newKey]; !ok {
			t.Fatal("new decision not recorded")
		}
	})
}
