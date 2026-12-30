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
	deviceUUID string
	approveCB  string
	denyCB     string
	text       string
	messageID  int64
}

type propertyTransport struct {
	mu           sync.Mutex
	failNextSend bool
	prompts      []sentPrompt
	answeredIDs  map[string]struct{}
	editedMsgIDs map[int64]struct{}
	nextMsgID    int64
	sendNotify   chan struct{}
}

func newPropertyTransport() *propertyTransport {
	return &propertyTransport{
		answeredIDs:  make(map[string]struct{}),
		editedMsgIDs: make(map[int64]struct{}),
		nextMsgID:    1,
		sendNotify:   make(chan struct{}, 64),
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
	select {
	case p.sendNotify <- struct{}{}:
	default:
	}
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

type waiterHandle struct {
	device Device
	cancel context.CancelFunc
	done   chan struct {
		decision Decision
		err      error
	}
}

func TestTelegramGateInvariants(t *testing.T) {
	t.Parallel()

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

	rapid.Check(t, func(rt *rapid.T) {
		approvalTTL := rapid.SampledFrom([]time.Duration{time.Minute, 5 * time.Minute, 10 * time.Minute}).Draw(rt, "approvalTTL")
		cacheTTL := rapid.SampledFrom([]time.Duration{0, 30 * time.Second, 2 * time.Minute}).Draw(rt, "cacheTTL")
		promptInterval := rapid.SampledFrom([]time.Duration{0, time.Minute, 5 * time.Minute}).Draw(rt, "promptInterval")

		clk := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		tr := newPropertyTransport()

		g, err := NewTelegramGate(
			"prop-server",
			[]byte(testBotToken),
			testChatID,
			testUserID,
			approvalTTL,
			cacheTTL,
			nil,
			WithDeviceNames(deviceNames),
			WithPromptRateLimit(promptInterval),
			withClock(clk.Now),
			withTransport(tr),
		)
		if err != nil {
			rt.Fatalf("NewTelegramGate: %v", err)
		}

		var waiters []*waiterHandle
		defer func() {
			for _, w := range waiters {
				w.cancel()
			}
			if closeErr := g.Close(); closeErr != nil {
				rt.Errorf("Close: %v", closeErr)
			}
			for _, w := range waiters {
				<-w.done
			}
			// Secrets must be zeroed after Close.
			for _, b := range g.cfg.botToken {
				if b != 0 {
					rt.Errorf("botToken not zeroed after Close")
					break
				}
			}
			for _, b := range g.hmacKey {
				if b != 0 {
					rt.Errorf("hmacKey not zeroed after Close")
					break
				}
			}
			// Post-Close Check must always fail closed.
			if d, cerr := g.Check(t.Context(), devices[0]); d != Denied || cerr != nil {
				rt.Errorf("Check after Close = (%v, %v), want (Denied, nil)", d, cerr)
			}
		}()

		drainCompletedWaiters := func() {
			remaining := waiters[:0]
			for _, w := range waiters {
				select {
				case <-w.done:
				default:
					remaining = append(remaining, w)
				}
			}
			waiters = remaining
		}

		checkInvariants := func(rt *rapid.T) {
			g.mu.RLock()
			defer g.mu.RUnlock()
			if len(g.pendingRequests) > maxPendingRequests {
				rt.Fatalf("pendingRequests = %d exceeds %d", len(g.pendingRequests), maxPendingRequests)
			}
			if len(g.approvedCache) > maxTrackedDevices {
				rt.Fatalf("approvedCache = %d exceeds %d", len(g.approvedCache), maxTrackedDevices)
			}
			if len(g.lastPrompt) > maxTrackedDevices {
				rt.Fatalf("lastPrompt = %d exceeds %d", len(g.lastPrompt), maxTrackedDevices)
			}
			if len(g.decisionHistory) > maxTrackedDevices {
				rt.Fatalf("decisionHistory = %d exceeds %d", len(g.decisionHistory), maxTrackedDevices)
			}
			if cacheTTL == 0 && len(g.approvedCache) != 0 {
				rt.Fatalf("approvedCache populated with cacheTTL=0: %d entries", len(g.approvedCache))
			}
			for id, p := range g.pendingRequests {
				if p.waiters < 0 || p.waiters > maxWaitersPerDevice {
					rt.Fatalf("pending[%s].waiters = %d out of bounds", id, p.waiters)
				}
			}
		}

		rt.Repeat(map[string]func(*rapid.T){
			"start check": func(rt *rapid.T) {
				drainCompletedWaiters()
				dev := rapid.SampledFrom(devices).Draw(rt, "device")
				failSend := rapid.Bool().Draw(rt, "failSend")

				g.mu.RLock()
				entry, hasCache := g.approvedCache[dev.UUID]
				cached := hasCache && clk.Now().Before(entry.expiresAt)
				prevPending := g.pendingRequests[dev.UUID]
				hadPending := prevPending != nil
				prevWaiters := 0
				if prevPending != nil {
					prevWaiters = prevPending.waiters
				}
				g.mu.RUnlock()

				if failSend && !cached && !hadPending {
					tr.mu.Lock()
					tr.failNextSend = true
					tr.mu.Unlock()
				}

				ctx, cancel := context.WithCancel(t.Context())
				w := &waiterHandle{
					device: dev,
					cancel: cancel,
					done: make(chan struct {
						decision Decision
						err      error
					}, 1),
				}
				go func() {
					d, checkErr := g.Check(ctx, dev)
					w.done <- struct {
						decision Decision
						err      error
					}{decision: d, err: checkErr}
				}()

				switch {
				case cached:
					res := <-w.done
					cancel()
					if res.decision != Approved || res.err != nil {
						rt.Fatalf("cached Check(%s) = (%v, %v), want (Approved, nil)", dev.UUID, res.decision, res.err)
					}
				case failSend && !hadPending:
					// Wait for either the send failure or rate-limit denial.
					res := <-w.done
					cancel()
					if res.decision != Denied {
						rt.Fatalf("failed-send Check(%s) = (%v, %v), want Denied", dev.UUID, res.decision, res.err)
					}
				default:
					waiters = append(waiters, w)
					// Wait until the goroutine is parked on pending.done or has already returned.
					deadline := time.Now().Add(200 * time.Millisecond)
					for time.Now().Before(deadline) {
						select {
						case <-w.done:
							cancel()
							waiters = waiters[:len(waiters)-1]
							checkInvariants(rt)
							return
						default:
						}
						g.mu.RLock()
						curPending := g.pendingRequests[dev.UUID]
						registered := curPending != nil && ((!hadPending && curPending.waiters >= 1) || (hadPending && curPending.waiters > prevWaiters))
						g.mu.RUnlock()
						if registered {
							break
						}
						time.Sleep(time.Millisecond)
					}
				}
				checkInvariants(rt)
			},

			"cancel waiter": func(rt *rapid.T) {
				drainCompletedWaiters()
				if len(waiters) == 0 {
					return
				}
				idx := rapid.IntRange(0, len(waiters)-1).Draw(rt, "waiterIdx")
				w := waiters[idx]
				waiters = append(waiters[:idx], waiters[idx+1:]...)

				g.mu.RLock()
				_, hadPrompt := g.lastPrompt[w.device.UUID]
				g.mu.RUnlock()

				w.cancel()
				res := <-w.done
				if res.decision != Denied || res.err == nil {
					rt.Fatalf("canceled waiter = (%v, %v), want (Denied, non-nil error)", res.decision, res.err)
				}
				// Finding #4 invariant: canceling a waiter after a prompt was sent must
				// not clear lastPrompt while promptInterval is positive.
				if hadPrompt && promptInterval > 0 {
					g.mu.RLock()
					_, stillTracked := g.lastPrompt[w.device.UUID]
					g.mu.RUnlock()
					if !stillTracked {
						rt.Fatalf("canceling waiter cleared lastPrompt for %s", w.device.UUID)
					}
				}
				checkInvariants(rt)
			},

			"deliver authorized callback": func(rt *rapid.T) {
				drainCompletedWaiters()
				tr.mu.Lock()
				promptCount := len(tr.prompts)
				var chosen sentPrompt
				if promptCount > 0 {
					chosen = tr.prompts[rapid.IntRange(0, promptCount-1).Draw(rt, "promptIdx")]
				}
				tr.mu.Unlock()
				if promptCount == 0 {
					return
				}

				approve := rapid.Bool().Draw(rt, "approve")
				encoded := chosen.denyCB
				if approve {
					encoded = chosen.approveCB
				}
				decoded, err := g.decodeCallbackData(encoded)
				if err != nil {
					rt.Fatalf("decoding gate-produced callback: %v", err)
				}

				// Snapshot cache expiry and whether this callback matches the active pending request.
				g.mu.RLock()
				prevEntry, hadPrevCache := g.approvedCache[decoded.DeviceUUID]
				prevUnexpired := hadPrevCache && clk.Now().Before(prevEntry.expiresAt)
				pending := g.pendingRequests[decoded.DeviceUUID]
				_, alreadyDecided := g.decisionHistory[decisionKey{uuid: decoded.DeviceUUID, timestamp: decoded.Timestamp}]
				expired := g.callbackExpired(decoded, clk.Now())
				willResolvePending := !expired && !alreadyDecided && pending != nil && pending.createdAt.UnixNano() == decoded.Timestamp
				g.mu.RUnlock()

				cb := &telegramCallbackQuery{ID: "cb-auth", Data: encoded}
				cb.From.ID = testUserID
				cb.Message.MessageID = chosen.messageID
				cb.Message.Text = chosen.text
				cb.Message.Chat.ID = 111
				g.handleCallbackQuery(cb)

				// When a callback resolves the active pending request, every waiter for
				// that device must complete immediately with the matching decision.
				if willResolvePending {
					wantDecision := Denied
					if approve {
						wantDecision = Approved
					}
					remaining := waiters[:0]
					for _, w := range waiters {
						if w.device.UUID != decoded.DeviceUUID {
							remaining = append(remaining, w)
							continue
						}
						res := <-w.done
						w.cancel()
						if res.decision != wantDecision || res.err != nil {
							rt.Fatalf("resolved waiter(%s) = (%v, %v), want (%v, nil)", w.device.UUID, res.decision, res.err, wantDecision)
						}
					}
					waiters = remaining
				}

				// Unexpired cache entries must never be extended by duplicate/late callbacks.
				if prevUnexpired {
					g.mu.RLock()
					afterEntry, stillHas := g.approvedCache[decoded.DeviceUUID]
					g.mu.RUnlock()
					if !stillHas || !afterEntry.expiresAt.Equal(prevEntry.expiresAt) {
						rt.Fatalf("unexpired cache entry mutated: before=%v after=%v (exists=%v)", prevEntry.expiresAt, afterEntry.expiresAt, stillHas)
					}
				}
				checkInvariants(rt)
			},

			"deliver hostile callback": func(rt *rapid.T) {
				drainCompletedWaiters()
				kind := rapid.SampledFrom([]string{"wrong_user", "wrong_chat", "missing_chat", "malformed", "tampered"}).Draw(rt, "hostileKind")

				g.mu.RLock()
				pendingBefore := len(g.pendingRequests)
				cacheBefore := len(g.approvedCache)
				historyBefore := len(g.decisionHistory)
				g.mu.RUnlock()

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
					d := callbackData{
						DeviceUUID: devices[0].UUID,
						Action:     "approve",
						Timestamp:  clk.Now().UnixNano(),
						Token:      strings.Repeat("A", 22),
					}
					cb.Data = g.encodeCallbackData(d)
				}

				g.handleCallbackQuery(cb)

				g.mu.RLock()
				pendingAfter := len(g.pendingRequests)
				cacheAfter := len(g.approvedCache)
				historyAfter := len(g.decisionHistory)
				g.mu.RUnlock()

				if pendingAfter != pendingBefore || cacheAfter != cacheBefore || historyAfter != historyBefore {
					rt.Fatalf("hostile callback %s mutated gate state: pending %d->%d cache %d->%d history %d->%d",
						kind, pendingBefore, pendingAfter, cacheBefore, cacheAfter, historyBefore, historyAfter)
				}
				if kind == "wrong_user" || kind == "wrong_chat" || kind == "missing_chat" {
					if tr.sawUnauthorizedFeedback("cb-unauth", 999999) {
						rt.Fatalf("unauthorized callback %s sent outbound feedback", kind)
					}
				}
				checkInvariants(rt)
			},

			"advance clock": func(rt *rapid.T) {
				step := rapid.SampledFrom([]time.Duration{
					10 * time.Second,
					time.Minute,
					5 * time.Minute,
					15 * time.Minute,
				}).Draw(rt, "step")
				clk.Advance(step)
				checkInvariants(rt)
			},
		})
	})
}

func TestCallbackCodecAndBoundaryLimits(t *testing.T) {
	t.Parallel()

	t.Run("formatCallbackAnswer exact 200 rune boundary", func(t *testing.T) {
		t.Parallel()
		label := "Approved ✓"
		// len(" · ") is 3 runes.
		exactNameLen := maxCallbackAnswerRunes - utf8.RuneCountInString(label) - 3
		exact := formatCallbackAnswer(label, strings.Repeat("a", exactNameLen))
		if utf8.RuneCountInString(exact) != maxCallbackAnswerRunes {
			t.Fatalf("exact boundary runes = %d, want %d", utf8.RuneCountInString(exact), maxCallbackAnswerRunes)
		}
		over := formatCallbackAnswer(label, strings.Repeat("a", exactNameLen+1))
		if over != label {
			t.Fatalf("over-boundary answer = %q, want fallback %q", over, label)
		}
	})

	t.Run("buildEditedPromptText exact 4096 rune boundaries", func(t *testing.T) {
		t.Parallel()
		outcome := "Approved at 12:00 UTC · nas"
		fallback := "Approved at 12:00 UTC"

		exactBaseLen := maxEditMessageRunes - len(editOutcomeSeparator) - utf8.RuneCountInString(outcome)
		got := buildEditedPromptText(callbackFeedback{
			messageText:     strings.Repeat("x", exactBaseLen),
			outcome:         outcome,
			outcomeFallback: fallback,
		})
		if utf8.RuneCountInString(got) != maxEditMessageRunes || !strings.HasSuffix(got, outcome) {
			t.Fatalf("exact primary boundary runes = %d, suffix ok = %v", utf8.RuneCountInString(got), strings.HasSuffix(got, outcome))
		}

		exactFallbackBaseLen := maxEditMessageRunes - len(editOutcomeSeparator) - utf8.RuneCountInString(fallback)
		gotFallback := buildEditedPromptText(callbackFeedback{
			messageText:     strings.Repeat("x", exactFallbackBaseLen),
			outcome:         outcome,
			outcomeFallback: fallback,
		})
		if utf8.RuneCountInString(gotFallback) != maxEditMessageRunes || !strings.HasSuffix(gotFallback, fallback) {
			t.Fatalf("exact fallback boundary runes = %d, suffix ok = %v", utf8.RuneCountInString(gotFallback), strings.HasSuffix(gotFallback, fallback))
		}

		tooLong := buildEditedPromptText(callbackFeedback{
			messageText:     strings.Repeat("x", exactFallbackBaseLen+1),
			outcome:         outcome,
			outcomeFallback: fallback,
		})
		if tooLong != "" {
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
