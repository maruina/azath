package gate

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"pgregory.net/rapid"
)

type sentPrompt struct {
	approveCB string
	denyCB    string
	text      string
	messageID int64
}

type propertyTransport struct {
	mu           sync.Mutex
	failNextSend bool
	prompts      []sentPrompt
	answeredIDs  map[string]struct{}
	editedMsgIDs map[int64]struct{}
	nextMsgID    int64
}

func newPropertyTransport() *propertyTransport {
	return &propertyTransport{
		answeredIDs:  make(map[string]struct{}),
		editedMsgIDs: make(map[int64]struct{}),
		nextMsgID:    1,
	}
}

func (p *propertyTransport) SendMessage(_ context.Context, text string, keyboard map[string]any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failNextSend {
		p.failNextSend = false
		return errors.New("injected telegram send failure")
	}
	var approveCB, denyCB string
	if rows, ok := keyboard["inline_keyboard"].([][]map[string]string); ok && len(rows) > 0 && len(rows[0]) >= 2 {
		approveCB = rows[0][0]["callback_data"]
		denyCB = rows[0][1]["callback_data"]
	}
	msgID := p.nextMsgID
	p.nextMsgID++
	p.prompts = append(p.prompts, sentPrompt{
		approveCB: approveCB,
		denyCB:    denyCB,
		text:      text,
		messageID: msgID,
	})
	return nil
}

func (p *propertyTransport) AnswerCallbackQuery(_ context.Context, queryID, _ string) error {
	p.mu.Lock()
	p.answeredIDs[queryID] = struct{}{}
	p.mu.Unlock()
	return nil
}

func (p *propertyTransport) EditMessageText(_ context.Context, messageID int64, _ string) error {
	p.mu.Lock()
	p.editedMsgIDs[messageID] = struct{}{}
	p.mu.Unlock()
	return nil
}

func (p *propertyTransport) GetUpdates(ctx context.Context) ([]*telegramCallbackQuery, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (p *propertyTransport) sawUnauthorizedFeedback(queryID string, messageID int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, answered := p.answeredIDs[queryID]
	_, edited := p.editedMsgIDs[messageID]
	return answered || edited
}

type waiterResult struct {
	decision Decision
	err      error
}

type waiterHandle struct {
	device Device
	cancel context.CancelFunc
	done   chan waiterResult
}

type gateStateMachine struct {
	ctx            context.Context
	devices        []Device
	cacheTTL       time.Duration
	promptInterval time.Duration
	clk            *fakeClock
	tr             *propertyTransport
	g              *TelegramGate
	waiters        []*waiterHandle
}

func newGateStateMachine(ctx context.Context, rt *rapid.T) *gateStateMachine {
	devices := []Device{
		{Name: "nas-a", UUID: "550e8400-e29b-41d4-a716-446655440001"},
		{Name: "nas-b", UUID: "550e8400-e29b-41d4-a716-446655440002"},
		{Name: "nas-c", UUID: "550e8400-e29b-41d4-a716-446655440003"},
	}
	deviceNames := map[string]string{
		devices[0].UUID: devices[0].Name,
		devices[1].UUID: devices[1].Name,
		devices[2].UUID: devices[2].Name,
	}
	approvalTTL := rapid.SampledFrom([]time.Duration{time.Minute, 5 * time.Minute, 10 * time.Minute}).Draw(rt, "approvalTTL")
	cacheTTL := rapid.SampledFrom([]time.Duration{0, 30 * time.Second, 2 * time.Minute}).Draw(rt, "cacheTTL")
	promptInterval := rapid.SampledFrom([]time.Duration{0, time.Minute, 5 * time.Minute}).Draw(rt, "promptInterval")
	clk := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	tr := newPropertyTransport()

	g, err := NewTelegramGate(
		"prop-server", []byte(testBotToken), testChatID, testUserID, approvalTTL, cacheTTL, nil,
		WithDeviceNames(deviceNames), WithPromptRateLimit(promptInterval), withClock(clk.Now), withTransport(tr),
	)
	if err != nil {
		rt.Fatalf("NewTelegramGate: %v", err)
	}
	return &gateStateMachine{
		ctx:            ctx,
		devices:        devices,
		cacheTTL:       cacheTTL,
		promptInterval: promptInterval,
		clk:            clk,
		tr:             tr,
		g:              g,
	}
}

func (m *gateStateMachine) closeAndVerify(rt *rapid.T) {
	for _, w := range m.waiters {
		w.cancel()
	}
	if err := m.g.Close(); err != nil {
		rt.Errorf("Close: %v", err)
	}
	for _, w := range m.waiters {
		<-w.done
	}
	m.assertSecretsZeroed(rt)
	if d, err := m.g.Check(m.ctx, m.devices[0]); d != Denied || err != nil {
		rt.Errorf("Check after Close = (%v, %v), want (Denied, nil)", d, err)
	}
}

func (m *gateStateMachine) assertSecretsZeroed(rt *rapid.T) {
	for _, b := range append(m.g.cfg.botToken, m.g.hmacKey...) {
		if b != 0 {
			rt.Errorf("secret not zeroed after Close")
			return
		}
	}
}

func (m *gateStateMachine) drainCompletedWaiters() {
	remaining := m.waiters[:0]
	for _, w := range m.waiters {
		select {
		case <-w.done:
		default:
			remaining = append(remaining, w)
		}
	}
	m.waiters = remaining
}

func (m *gateStateMachine) Check(rt *rapid.T) {
	m.g.mu.RLock()
	defer m.g.mu.RUnlock()
	if len(m.g.pendingRequests) > maxPendingRequests {
		rt.Fatalf("pendingRequests = %d exceeds %d", len(m.g.pendingRequests), maxPendingRequests)
	}
	if len(m.g.approvedCache) > maxTrackedDevices || len(m.g.lastPrompt) > maxTrackedDevices || len(m.g.decisionHistory) > maxTrackedDevices {
		rt.Fatalf("tracked maps exceeded %d", maxTrackedDevices)
	}
	if m.cacheTTL == 0 && len(m.g.approvedCache) != 0 {
		rt.Fatalf("approvedCache populated with cacheTTL=0: %d entries", len(m.g.approvedCache))
	}
	for id, p := range m.g.pendingRequests {
		if p.waiters < 0 || p.waiters > maxWaitersPerDevice {
			rt.Fatalf("pending[%s].waiters = %d out of bounds", id, p.waiters)
		}
	}
}

type deviceCheckState struct {
	cached      bool
	hadPending  bool
	prevWaiters int
}

func (m *gateStateMachine) snapshotDevice(devUUID string) deviceCheckState {
	m.g.mu.RLock()
	defer m.g.mu.RUnlock()
	entry, hasCache := m.g.approvedCache[devUUID]
	pending := m.g.pendingRequests[devUUID]
	prevWaiters := 0
	if pending != nil {
		prevWaiters = pending.waiters
	}
	return deviceCheckState{
		cached:      hasCache && m.clk.Now().Before(entry.expiresAt),
		hadPending:  pending != nil,
		prevWaiters: prevWaiters,
	}
}

func (m *gateStateMachine) StartCheck(rt *rapid.T) {
	m.drainCompletedWaiters()
	dev := rapid.SampledFrom(m.devices).Draw(rt, "device")
	failSend := rapid.Bool().Draw(rt, "failSend")
	snap := m.snapshotDevice(dev.UUID)

	injectFail := failSend && !snap.cached && !snap.hadPending
	if injectFail {
		m.tr.mu.Lock()
		m.tr.failNextSend = true
		m.tr.mu.Unlock()
	}

	ctx, cancel := context.WithCancel(m.ctx)
	w := &waiterHandle{device: dev, cancel: cancel, done: make(chan waiterResult, 1)}
	go func() {
		d, err := m.g.Check(ctx, dev)
		w.done <- waiterResult{decision: d, err: err}
	}()

	if snap.cached {
		m.assertImmediateResult(rt, w, Approved, false)
		return
	}
	if injectFail {
		m.assertImmediateResult(rt, w, Denied, true)
		return
	}
	m.awaitWaiterRegistration(w, dev.UUID, snap)
}

func (m *gateStateMachine) assertImmediateResult(rt *rapid.T, w *waiterHandle, want Decision, allowErr bool) {
	res := <-w.done
	w.cancel()
	if res.decision != want || (!allowErr && res.err != nil) {
		rt.Fatalf("immediate Check(%s) = (%v, %v), want %v", w.device.UUID, res.decision, res.err, want)
	}
}

func (m *gateStateMachine) isWaiterRegistered(devUUID string, snap deviceCheckState) bool {
	m.g.mu.RLock()
	defer m.g.mu.RUnlock()
	cur := m.g.pendingRequests[devUUID]
	if cur == nil {
		return false
	}
	if snap.hadPending {
		return cur.waiters > snap.prevWaiters
	}
	return cur.waiters >= 1
}

func (m *gateStateMachine) awaitWaiterRegistration(w *waiterHandle, devUUID string, snap deviceCheckState) {
	m.waiters = append(m.waiters, w)
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case <-w.done:
			w.cancel()
			m.waiters = m.waiters[:len(m.waiters)-1]
			return
		default:
		}
		if m.isWaiterRegistered(devUUID, snap) {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func (m *gateStateMachine) CancelWaiter(rt *rapid.T) {
	m.drainCompletedWaiters()
	if len(m.waiters) == 0 {
		return
	}
	idx := rapid.IntRange(0, len(m.waiters)-1).Draw(rt, "waiterIdx")
	w := m.waiters[idx]
	m.waiters = append(m.waiters[:idx], m.waiters[idx+1:]...)

	m.g.mu.RLock()
	_, hadPrompt := m.g.lastPrompt[w.device.UUID]
	m.g.mu.RUnlock()

	w.cancel()
	res := <-w.done
	if res.decision != Denied || res.err == nil {
		rt.Fatalf("canceled waiter = (%v, %v), want (Denied, non-nil error)", res.decision, res.err)
	}
	if hadPrompt && m.promptInterval > 0 {
		m.g.mu.RLock()
		_, stillTracked := m.g.lastPrompt[w.device.UUID]
		m.g.mu.RUnlock()
		if !stillTracked {
			rt.Fatalf("canceling waiter cleared lastPrompt for %s", w.device.UUID)
		}
	}
}

func (m *gateStateMachine) pickSentPrompt(rt *rapid.T) (sentPrompt, bool) {
	m.tr.mu.Lock()
	defer m.tr.mu.Unlock()
	if len(m.tr.prompts) == 0 {
		return sentPrompt{}, false
	}
	return m.tr.prompts[rapid.IntRange(0, len(m.tr.prompts)-1).Draw(rt, "promptIdx")], true
}

func (m *gateStateMachine) willResolvePending(decoded callbackData) (approvedCacheEntry, bool, bool) {
	m.g.mu.RLock()
	defer m.g.mu.RUnlock()
	prevEntry, hadPrevCache := m.g.approvedCache[decoded.DeviceUUID]
	prevUnexpired := hadPrevCache && m.clk.Now().Before(prevEntry.expiresAt)
	pending := m.g.pendingRequests[decoded.DeviceUUID]
	_, alreadyDecided := m.g.decisionHistory[decisionKey{uuid: decoded.DeviceUUID, timestamp: decoded.Timestamp}]
	willResolve := !m.g.callbackExpired(decoded, m.clk.Now()) && !alreadyDecided && pending != nil && pending.createdAt.UnixNano() == decoded.Timestamp
	return prevEntry, prevUnexpired, willResolve
}

func (m *gateStateMachine) DeliverAuthorizedCallback(rt *rapid.T) {
	m.drainCompletedWaiters()
	chosen, ok := m.pickSentPrompt(rt)
	if !ok {
		return
	}
	approve := rapid.Bool().Draw(rt, "approve")
	encoded := chosen.denyCB
	if approve {
		encoded = chosen.approveCB
	}
	decoded, err := m.g.decodeCallbackData(encoded)
	if err != nil {
		rt.Fatalf("decoding gate-produced callback: %v", err)
	}
	prevEntry, prevUnexpired, willResolve := m.willResolvePending(decoded)

	cb := &telegramCallbackQuery{ID: "cb-auth", Data: encoded}
	cb.From.ID = testUserID
	cb.Message.MessageID = chosen.messageID
	cb.Message.Text = chosen.text
	cb.Message.Chat.ID = 111
	m.g.handleCallbackQuery(cb)

	if willResolve {
		m.assertWaitersResolved(rt, decoded.DeviceUUID, approve)
	}
	if prevUnexpired {
		m.assertCacheUnchanged(rt, decoded.DeviceUUID, prevEntry.expiresAt)
	}
}

func (m *gateStateMachine) assertCacheUnchanged(rt *rapid.T, devUUID string, wantExpiry time.Time) {
	m.g.mu.RLock()
	afterEntry, stillHas := m.g.approvedCache[devUUID]
	m.g.mu.RUnlock()
	if !stillHas || !afterEntry.expiresAt.Equal(wantExpiry) {
		rt.Fatalf("unexpired cache entry mutated: before=%v after=%v (exists=%v)", wantExpiry, afterEntry.expiresAt, stillHas)
	}
}

func (m *gateStateMachine) assertWaitersResolved(rt *rapid.T, devUUID string, approve bool) {
	wantDecision := Denied
	if approve {
		wantDecision = Approved
	}
	remaining := m.waiters[:0]
	for _, w := range m.waiters {
		if w.device.UUID != devUUID {
			remaining = append(remaining, w)
			continue
		}
		res := <-w.done
		w.cancel()
		if res.decision != wantDecision || res.err != nil {
			rt.Fatalf("resolved waiter(%s) = (%v, %v), want (%v, nil)", w.device.UUID, res.decision, res.err, wantDecision)
		}
	}
	m.waiters = remaining
}

type gateCounts struct{ pending, cache, history int }

func (m *gateStateMachine) counts() gateCounts {
	m.g.mu.RLock()
	defer m.g.mu.RUnlock()
	return gateCounts{len(m.g.pendingRequests), len(m.g.approvedCache), len(m.g.decisionHistory)}
}

func (m *gateStateMachine) DeliverHostileCallback(rt *rapid.T) {
	m.drainCompletedWaiters()
	kind := rapid.SampledFrom([]string{"wrong_user", "wrong_chat", "missing_chat", "malformed", "tampered"}).Draw(rt, "hostileKind")

	before := m.counts()
	m.g.handleCallbackQuery(m.buildHostileCallback(kind))
	after := m.counts()

	if after != before {
		rt.Fatalf("hostile callback %s mutated gate state: %+v -> %+v", kind, before, after)
	}
	if isUnauthorizedKind(kind) && m.tr.sawUnauthorizedFeedback("cb-unauth", 999999) {
		rt.Fatalf("unauthorized callback %s sent outbound feedback", kind)
	}
}

func isUnauthorizedKind(kind string) bool {
	return kind == "wrong_user" || kind == "wrong_chat" || kind == "missing_chat"
}

func (m *gateStateMachine) buildHostileCallback(kind string) *telegramCallbackQuery {
	cb := &telegramCallbackQuery{ID: "cb-unauth", Data: "not-valid-callback"}
	cb.From.ID = testUserID
	cb.Message.MessageID = 999999
	cb.Message.Text = "prompt"
	cb.Message.Chat.ID = 111
	switch kind {
	case "wrong_user":
		cb.From.ID = testUserID + 1
	case "wrong_chat":
		cb.Message.Chat.ID = 999
	case "missing_chat":
		cb.Message.Chat.ID = 0
	case "malformed":
		cb.ID = "cb-malformed"
		cb.Data = "bad"
	case "tampered":
		cb.ID = "cb-tampered"
		cb.Data = m.g.encodeCallbackData(callbackData{
			DeviceUUID: m.devices[0].UUID,
			Action:     "approve",
			Timestamp:  m.clk.Now().UnixNano(),
			Token:      strings.Repeat("A", 22),
		})
	}
	return cb
}

func (m *gateStateMachine) AdvanceClock(rt *rapid.T) {
	step := rapid.SampledFrom([]time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute}).Draw(rt, "step")
	m.clk.Advance(step)
}

func TestTelegramGateInvariants(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		sm := newGateStateMachine(t.Context(), rt)
		defer sm.closeAndVerify(rt)
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}

func TestCallbackCodecAndBoundaryLimits(t *testing.T) {
	t.Parallel()

	t.Run("formatCallbackAnswer exact 200 rune boundary", func(t *testing.T) {
		t.Parallel()
		label := "Approved ✓"
		exactNameLen := maxCallbackAnswerRunes - utf8.RuneCountInString(label) - 3
		exact := formatCallbackAnswer(label, strings.Repeat("a", exactNameLen))
		if utf8.RuneCountInString(exact) != maxCallbackAnswerRunes {
			t.Fatalf("exact boundary runes = %d, want %d", utf8.RuneCountInString(exact), maxCallbackAnswerRunes)
		}
		if over := formatCallbackAnswer(label, strings.Repeat("a", exactNameLen+1)); over != label {
			t.Fatalf("over-boundary answer = %q, want fallback %q", over, label)
		}
	})

	t.Run("buildEditedPromptText exact 4096 rune boundaries", func(t *testing.T) {
		t.Parallel()
		outcome := "Approved at 12:00 UTC · nas"
		fallback := "Approved at 12:00 UTC"

		exactBaseLen := maxEditMessageRunes - len(editOutcomeSeparator) - utf8.RuneCountInString(outcome)
		got := buildEditedPromptText(callbackFeedback{messageText: strings.Repeat("x", exactBaseLen), outcome: outcome, outcomeFallback: fallback})
		if utf8.RuneCountInString(got) != maxEditMessageRunes || !strings.HasSuffix(got, outcome) {
			t.Fatalf("exact primary boundary runes = %d, suffix ok = %v", utf8.RuneCountInString(got), strings.HasSuffix(got, outcome))
		}

		exactFallbackBaseLen := maxEditMessageRunes - len(editOutcomeSeparator) - utf8.RuneCountInString(fallback)
		gotFallback := buildEditedPromptText(callbackFeedback{messageText: strings.Repeat("x", exactFallbackBaseLen), outcome: outcome, outcomeFallback: fallback})
		if utf8.RuneCountInString(gotFallback) != maxEditMessageRunes || !strings.HasSuffix(gotFallback, fallback) {
			t.Fatalf("exact fallback boundary runes = %d, suffix ok = %v", utf8.RuneCountInString(gotFallback), strings.HasSuffix(gotFallback, fallback))
		}

		if tooLong := buildEditedPromptText(callbackFeedback{messageText: strings.Repeat("x", exactFallbackBaseLen+1), outcome: outcome, outcomeFallback: fallback}); tooLong != "" {
			t.Fatalf("over-limit edit returned %d runes, want empty", utf8.RuneCountInString(tooLong))
		}
	})

	t.Run("callbackExpired exact TTL boundary", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
		g := &TelegramGate{cfg: telegramGateConfig{approvalTTL: time.Minute}}
		data := callbackData{Timestamp: clk.Now().UnixNano()}
		if g.callbackExpired(data, clk.Now().Add(time.Minute)) {
			t.Fatal("callback at exact approvalTTL must not be expired")
		}
		if !g.callbackExpired(data, clk.Now().Add(time.Minute+time.Nanosecond)) {
			t.Fatal("callback past approvalTTL must be expired")
		}
	})

	t.Run("setApprovalCacheLocked respects maxTrackedDevices boundary", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		g := &TelegramGate{
			cfg:           telegramGateConfig{approvalCacheTTL: time.Minute},
			approvedCache: make(map[string]approvedCacheEntry, maxTrackedDevices),
		}
		for i := range maxTrackedDevices {
			g.approvedCache[string(rune(i+1))] = approvedCacheEntry{expiresAt: now.Add(time.Minute)}
		}
		g.setApprovalCacheLocked(testUUID, now)
		if _, ok := g.approvedCache[testUUID]; ok {
			t.Fatal("setApprovalCacheLocked exceeded maxTrackedDevices")
		}
		if len(g.approvedCache) != maxTrackedDevices {
			t.Fatalf("approvedCache len = %d, want %d", len(g.approvedCache), maxTrackedDevices)
		}
	})

	t.Run("encodeCallbackData rejects malformed or wrong-length token", func(t *testing.T) {
		t.Parallel()
		g := &TelegramGate{}
		if got := g.encodeCallbackData(callbackData{DeviceUUID: testUUID, Action: "approve", Token: "not!base64"}); got != "" {
			t.Fatalf("invalid base64 token encoded to %q", got)
		}
		if got := g.encodeCallbackData(callbackData{DeviceUUID: testUUID, Action: "approve", Token: "AAAA"}); got != "" {
			t.Fatalf("short token encoded to %q", got)
		}
	})
}
