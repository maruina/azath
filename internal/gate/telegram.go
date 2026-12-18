package gate

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"uuid"

	"github.com/maruina/azath/internal/crypto"
)

// telegramGateConfig holds the configuration for TelegramGate.
type telegramGateConfig struct {
	serverName       string
	botToken         []byte // zeroed on Close
	chatID           string
	chatIDInt        int64 // parsed chatID; validated at construction
	authorizedUserID int64
	approvalTTL      time.Duration
	approvalCacheTTL time.Duration
}

// telegramAPIBase is the Telegram Bot API base URL.
const telegramAPIBase = "https://api.telegram.org"

// announceSendTimeout bounds one startup announcement send. Announcements are
// best-effort and must not hold a send slot for the long-poll HTTP timeout.
const announceSendTimeout = 10 * time.Second

// callbackFeedbackTimeout bounds one callback answer or prompt-edit send.
const callbackFeedbackTimeout = 10 * time.Second

const (
	maxCallbackAnswerRunes = 200
	maxEditMessageRunes    = 4096
	editOutcomeSeparator   = "\n\n"
)

// Option configures a TelegramGate.
type Option func(*TelegramGate)

// WithAPIBase overrides the Telegram Bot API base URL. Tests use it to point
// the gate at a local stub; production callers never set it.
func WithAPIBase(base string) Option {
	return func(g *TelegramGate) { g.apiBase = base }
}

// WithDeviceNames sets a canonical device UUID to registered device-name
// lookup. The gate copies the map at construction; nil keeps UUID-prefix
// fallback names.
func WithDeviceNames(names map[string]string) Option {
	return func(g *TelegramGate) { g.deviceNames = maps.Clone(names) }
}

// callbackData is the payload embedded in Telegram inline keyboard buttons.
type callbackData struct {
	DeviceUUID string `json:"uuid"`
	Action     string `json:"action"` // "approve" or "deny"
	Timestamp  int64  `json:"ts"`     // Unix nanoseconds; identifies one pending request
	Token      string `json:"token"`  // HMAC signature to prevent tampering
}

// telegramCallbackQuery is the callback_query subset processed by the gate.
type telegramCallbackQuery struct {
	ID   string `json:"id"`
	From struct {
		ID int64 `json:"id"`
	} `json:"from"`
	Message struct {
		MessageID int64  `json:"message_id"`
		Text      string `json:"text"`
		Chat      struct {
			ID int64 `json:"id"`
		} `json:"chat"`
	} `json:"message"`
	Data string `json:"data"`
}

// callbackQueryContext carries the Telegram fields needed for callback feedback.
type callbackQueryContext struct {
	id          string
	messageID   int64
	messageText string
}

// callbackFeedback carries one best-effort answer and prompt edit.
type callbackFeedback struct {
	queryID         string
	messageID       int64
	messageText     string
	answer          string
	outcome         string
	outcomeFallback string
}

type decisionKey struct {
	uuid      string
	timestamp int64
}

type decisionRecord struct {
	outcome         string
	outcomeFallback string
	name            string
	expiresAt       time.Time
}

// pendingRequest tracks an unseal request awaiting approval.
type pendingRequest struct {
	device    Device
	createdAt time.Time
	done      chan struct{}
	decision  Decision
	waiters   int
	cancel    context.CancelFunc
}

// deliberate: fixed homelab limits; make these configurable if larger fleets need them.
const (
	maxPendingRequests  = 64
	maxWaitersPerDevice = 32
	maxConcurrentSends  = 8
	maxTrackedDevices   = 1024
)

// WithPromptRateLimit sets the minimum interval between prompts for one device.
// Zero disables the interval; concurrency and retained-state limits still apply.
func WithPromptRateLimit(interval time.Duration) Option {
	return func(g *TelegramGate) { g.promptInterval = interval }
}

// WithPollCallbacks sets observers for Telegram long-poll outcomes without
// coupling the gate to a metrics library. onSuccess receives the completion
// time of a successful getUpdates call; onFailure is called once per failed
// poll attempt that the gate shutdown did not cancel. Either callback may be
// nil.
func WithPollCallbacks(onSuccess func(time.Time), onFailure func()) Option {
	return func(g *TelegramGate) {
		g.onPollSuccess = onSuccess
		g.onPollFailure = onFailure
	}
}

// approvedCacheEntry tracks an approved device with its expiry time.
type approvedCacheEntry struct {
	expiresAt time.Time
}

// TelegramGate implements Gate using Telegram bot for approval.
// It uses long polling (getUpdates) rather than webhooks.
type TelegramGate struct {
	cfg telegramGateConfig

	mu              sync.RWMutex
	pendingRequests map[string]*pendingRequest // keyed by canonical UUID
	lastPrompt      map[string]time.Time
	promptInterval  time.Duration
	sends           chan struct{}
	approvedCache   map[string]approvedCacheEntry
	decisionHistory map[decisionKey]decisionRecord
	deviceNames     map[string]string // immutable after construction

	hmacKey []byte // for signing callback data; zeroed on Close

	httpClient *http.Client

	// shutdown signals the polling goroutine to stop.
	shutdown  context.CancelFunc
	sendCtx   context.Context
	closed    bool
	announced bool
	closeOnce sync.Once
	wg        sync.WaitGroup

	// pollMu guards constructedAt and lastPollAt, which the poll goroutine
	// updates while /readyz readers call LastPollAge.
	pollMu        sync.RWMutex
	constructedAt time.Time
	lastPollAt    time.Time // zero until the first successful poll

	onPollSuccess func(time.Time)
	onPollFailure func()

	// lastUpdateID tracks the highest update_id processed to avoid re-processing.
	lastUpdateID int64

	logger *slog.Logger

	// apiBase is the Telegram Bot API base URL. Overridden in tests to point
	// at an httptest server.
	apiBase string
}

// NewTelegramGate creates a new TelegramGate.
// The bot token is copied; caller may zero their copy immediately.
func NewTelegramGate(
	serverName string,
	botToken []byte,
	chatID string,
	authorizedUserID int64,
	approvalTTL time.Duration,
	approvalCacheTTL time.Duration,
	logger *slog.Logger,
	opts ...Option,
) (*TelegramGate, error) {
	if serverName == "" {
		return nil, errors.New("server name is required")
	}
	if len(botToken) == 0 {
		return nil, errors.New("bot token is required")
	}
	if chatID == "" {
		return nil, errors.New("chat ID is required")
	}
	// Parse the chat ID once here so callback validation can fail closed
	// instead of skipping the chat check on a parse error.
	chatIDInt, err := strconv.ParseInt(chatID, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("chat ID must be a numeric Telegram chat ID: %w", err)
	}
	if authorizedUserID <= 0 {
		return nil, errors.New("authorized user ID must be positive")
	}
	if approvalTTL <= 0 {
		return nil, errors.New("approval TTL must be positive")
	}
	// approvalCacheTTL of 0 disables caching (valid per spec).
	if approvalCacheTTL < 0 {
		return nil, errors.New("approval cache TTL must not be negative")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	// Generate HMAC key for signing callback data.
	hmacKey := make([]byte, 32)
	if _, err := rand.Read(hmacKey); err != nil {
		return nil, fmt.Errorf("generating HMAC key: %w", err)
	}

	tokenCopy := make([]byte, len(botToken))
	copy(tokenCopy, botToken)

	ctx, cancel := context.WithCancel(context.Background())

	g := &TelegramGate{
		cfg: telegramGateConfig{
			serverName:       serverName,
			botToken:         tokenCopy,
			chatID:           chatID,
			chatIDInt:        chatIDInt,
			authorizedUserID: authorizedUserID,
			approvalTTL:      approvalTTL,
			approvalCacheTTL: approvalCacheTTL,
		},
		pendingRequests: make(map[string]*pendingRequest),
		lastPrompt:      make(map[string]time.Time),
		promptInterval:  5 * time.Minute,
		sends:           make(chan struct{}, maxConcurrentSends),
		approvedCache:   make(map[string]approvedCacheEntry),
		decisionHistory: make(map[decisionKey]decisionRecord),
		hmacKey:         hmacKey,
		httpClient: &http.Client{
			Timeout: 40 * time.Second,
		},
		shutdown:      cancel,
		sendCtx:       ctx,
		logger:        logger,
		apiBase:       telegramAPIBase,
		constructedAt: time.Now(),
	}

	// Apply options before the polling goroutine starts so the first
	// getUpdates call already uses the configured API base.
	for _, opt := range opts {
		opt(g)
	}

	// Start the long-polling goroutine.
	g.wg.Add(1)
	go g.pollLoop(ctx)

	return g, nil
}

// LastPollAge returns the time since the last successful getUpdates poll, or
// the time since gate construction when no poll has succeeded yet. It is safe
// to call concurrently with the poll goroutine. The zero gate returns 0.
func (g *TelegramGate) LastPollAge() time.Duration {
	g.pollMu.RLock()
	base := g.lastPollAt
	if base.IsZero() {
		base = g.constructedAt
	}
	g.pollMu.RUnlock()
	if base.IsZero() {
		return 0
	}
	return time.Since(base)
}

// Check waits for device approval, cancellation, or the approval deadline.
// Concurrent requests for one device share a prompt, but cancel independently.
func (g *TelegramGate) Check(ctx context.Context, device Device) (Decision, error) {
	id, err := uuid.Parse(device.UUID)
	if err != nil {
		return Denied, nil
	}
	if err := ctx.Err(); err != nil {
		return Denied, fmt.Errorf("waiting for approval: %w", err)
	}
	device.UUID = id.String()
	return g.waitForApproval(ctx, device)
}

func (g *TelegramGate) waitForApproval(ctx context.Context, device Device) (Decision, error) {
	uuid := device.UUID

	g.mu.Lock()
	if g.closed || g.sendCtx == nil {
		g.mu.Unlock()
		return Denied, nil
	}
	now := time.Now()
	for id, entry := range g.approvedCache {
		if !now.Before(entry.expiresAt) {
			delete(g.approvedCache, id)
		}
	}
	for id, sent := range g.lastPrompt {
		if now.Sub(sent) >= g.promptInterval {
			delete(g.lastPrompt, id)
		}
	}
	if _, ok := g.approvedCache[uuid]; ok && ctx.Err() == nil {
		g.mu.Unlock()
		return Approved, nil
	}
	pending := g.pendingRequests[uuid]
	if pending == nil {
		if _, limited := g.lastPrompt[uuid]; limited || len(g.pendingRequests) >= maxPendingRequests || len(g.lastPrompt) >= maxTrackedDevices || len(g.approvedCache) >= maxTrackedDevices {
			g.mu.Unlock()
			return Denied, nil
		}
		select {
		case g.sends <- struct{}{}:
		default:
			g.mu.Unlock()
			return Denied, nil
		}
		sendCtx, cancel := context.WithTimeout(g.sendCtx, g.cfg.approvalTTL)
		pending = &pendingRequest{device: device, createdAt: now, done: make(chan struct{}), cancel: cancel}
		g.pendingRequests[uuid] = pending
		g.lastPrompt[uuid] = now
		g.wg.Add(1)
		go g.runPending(sendCtx, pending)
	}
	if pending.waiters >= maxWaitersPerDevice {
		g.mu.Unlock()
		return Denied, nil
	}
	pending.waiters++
	g.wg.Add(1)
	g.mu.Unlock()
	defer g.wg.Done()
	select {
	case <-ctx.Done():
	case <-pending.done:
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	pending.waiters--
	if pending.waiters == 0 {
		g.finishPendingLocked(pending, Denied)
		if ctx.Err() != nil {
			delete(g.lastPrompt, uuid)
		}
	}
	if err := ctx.Err(); err != nil {
		return Denied, fmt.Errorf("waiting for approval: %w", err)
	}
	if g.closed {
		return Denied, nil
	}
	return pending.decision, nil
}

// Close shuts down the Telegram gate and zeros sensitive material.
func (g *TelegramGate) Close() error {
	g.closeOnce.Do(func() {
		g.mu.Lock()
		g.closed = true
		if g.shutdown != nil {
			g.shutdown()
		}
		for _, pending := range g.pendingRequests {
			g.finishPendingLocked(pending, Denied)
		}
		g.mu.Unlock()
		g.wg.Wait()
		crypto.Zero(g.cfg.botToken)
		crypto.Zero(g.hmacKey)
		g.mu.Lock()
		clear(g.pendingRequests)
		clear(g.approvedCache)
		clear(g.lastPrompt)
		clear(g.decisionHistory)
		g.mu.Unlock()
	})

	return nil
}

func (g *TelegramGate) finishPendingLocked(pending *pendingRequest, decision Decision) {
	if g.pendingRequests[pending.device.UUID] != pending {
		return
	}
	delete(g.pendingRequests, pending.device.UUID)
	pending.decision = decision
	pending.cancel()
	close(pending.done)
}

func (g *TelegramGate) runPending(ctx context.Context, pending *pendingRequest) {
	defer g.wg.Done()
	err := g.sendApprovalMessage(ctx, pending.device, pending.createdAt)
	<-g.sends
	if err != nil {
		g.logger.ErrorContext(ctx, "gate: sending approval message failed", "device_uuid", pending.device.UUID, "error", err)
	} else {
		<-ctx.Done()
	}
	g.mu.Lock()
	g.finishPendingLocked(pending, Denied)
	g.mu.Unlock()
}

// sendApprovalMessage sends a Telegram message with inline keyboard buttons.
func (g *TelegramGate) sendApprovalMessage(ctx context.Context, device Device, createdAt time.Time) error {
	now := createdAt.UnixNano()

	// Build callback data for approve button.
	approveData := callbackData{
		DeviceUUID: device.UUID,
		Action:     "approve",
		Timestamp:  now,
	}
	approveData.Token = g.signCallbackData(approveData)

	// Build callback data for deny button.
	denyData := callbackData{
		DeviceUUID: device.UUID,
		Action:     "deny",
		Timestamp:  now,
	}
	denyData.Token = g.signCallbackData(denyData)

	// Build message text.
	text := fmt.Sprintf(
		"🔐 Azath Unseal Request\n\n"+
			"Server: %s\n"+
			"Device: %s\n"+
			"UUID: %s...",
		g.cfg.serverName,
		device.Name,
		device.UUID[:8],
	)

	// Build inline keyboard JSON.
	keyboard := map[string]any{
		"inline_keyboard": [][]map[string]string{
			{
				{
					"text":          "✅ Approve",
					"callback_data": g.encodeCallbackData(approveData),
				},
				{
					"text":          "❌ Deny",
					"callback_data": g.encodeCallbackData(denyData),
				},
			},
		},
	}

	params := map[string]any{
		"chat_id":      g.cfg.chatID,
		"text":         text,
		"reply_markup": keyboard,
	}

	return g.sendMessage(ctx, params)
}

// callTelegramAPI sends one Telegram Bot API request and checks the ok flag.
// It bounds the response read to 64 KiB and redacts transport errors so the
// bot token cannot leak into logs. Request bodies are never logged.
func (g *TelegramGate) callTelegramAPI(ctx context.Context, method, operation string, params map[string]any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("marshaling %s params: %w", method, err)
	}

	url := fmt.Sprintf("%s/bot%s/%s", g.apiBase, string(g.cfg.botToken), method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("creating %s request failed", method)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return telegramTransportError(operation, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram API error %d", resp.StatusCode)
	}
	var result struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		return fmt.Errorf("decoding %s response: %w", method, err)
	}
	if !result.OK {
		return errors.New("telegram API returned ok=false")
	}
	return nil
}

// sendMessage sends one Telegram sendMessage request.
func (g *TelegramGate) sendMessage(ctx context.Context, params map[string]any) error {
	return g.callTelegramAPI(ctx, "sendMessage", "sending message", params)
}

// answerCallbackQuery answers one callback query.
func (g *TelegramGate) answerCallbackQuery(ctx context.Context, callbackQueryID, text string) error {
	params := map[string]any{
		"callback_query_id": callbackQueryID,
		"text":              text,
	}
	return g.callTelegramAPI(ctx, "answerCallbackQuery", "answering callback query", params)
}

// editMessageText edits one prompt message and removes its inline keyboard.
func (g *TelegramGate) editMessageText(ctx context.Context, messageID int64, text string) error {
	params := map[string]any{
		"chat_id":    g.cfg.chatID,
		"message_id": messageID,
		"text":       text,
		"reply_markup": map[string]any{
			"inline_keyboard": [][]map[string]string{},
		},
	}
	return g.callTelegramAPI(ctx, "editMessageText", "editing message", params)
}

// AnnounceStartup sends one best-effort startup message to the configured
// chat. It returns immediately after launching at most one asynchronous send;
// send failures are logged as warnings and never alter approval state. The
// message carries the gate server name and the supplied startup values, with
// no inline keyboard.
func (g *TelegramGate) AnnounceStartup(version, keySource string, mlockAddrLocked bool) {
	text := fmt.Sprintf(
		"🔐 Azath started\n\n"+
			"Server: %s\n"+
			"Version: %s\n"+
			"Key source: %s\n"+
			"mlock_addr_locked: %t",
		g.cfg.serverName,
		version,
		keySource,
		mlockAddrLocked,
	)

	g.mu.Lock()
	if g.closed || g.sendCtx == nil || g.announced {
		g.mu.Unlock()
		return
	}
	select {
	case g.sends <- struct{}{}:
	default:
		g.mu.Unlock()
		g.logger.Warn("gate: startup announcement skipped: send concurrency limit reached")
		return
	}
	g.announced = true
	sendCtx, cancel := context.WithTimeout(g.sendCtx, announceSendTimeout)
	g.wg.Add(1)
	g.mu.Unlock()

	params := map[string]any{
		"chat_id": g.cfg.chatID,
		"text":    text,
	}
	go func() {
		defer g.wg.Done()
		defer cancel()
		defer func() { <-g.sends }()
		if err := g.sendMessage(sendCtx, params); err != nil {
			g.logger.Warn("gate: startup announcement failed", "error", err)
		}
	}()
}

// pollLoop runs the Telegram getUpdates long-polling loop.
func (g *TelegramGate) pollLoop(ctx context.Context) {
	defer g.wg.Done()

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		if err := g.getUpdates(ctx); err != nil {
			// Shutdown cancels the in-flight long poll; that is not a poll failure.
			if ctx.Err() == nil {
				g.recordPollFailure()
			}
			// On error, wait before retrying to avoid tight loops. Log so that
			// an unreachable Telegram API is observable; Check still fails closed.
			g.logger.ErrorContext(ctx, "gate: getUpdates failed", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		g.recordPollSuccess(time.Now())

		// Small delay between polls to avoid hammering the API.
		select {
		case <-ctx.Done():
			return
		case <-time.After(1 * time.Second):
		}
	}
}

// recordPollSuccess stores the last successful poll time and notifies the
// success observer.
func (g *TelegramGate) recordPollSuccess(at time.Time) {
	g.pollMu.Lock()
	g.lastPollAt = at
	g.pollMu.Unlock()
	if g.onPollSuccess != nil {
		g.onPollSuccess(at)
	}
}

// recordPollFailure notifies the failure observer once for a failed poll.
func (g *TelegramGate) recordPollFailure() {
	if g.onPollFailure != nil {
		g.onPollFailure()
	}
}

// getUpdates fetches updates from Telegram and processes callbacks.
func (g *TelegramGate) getUpdates(ctx context.Context) error {
	// Build getUpdates URL with offset and timeout.
	url := fmt.Sprintf("%s/bot%s/getUpdates?offset=%d&timeout=30", g.apiBase, string(g.cfg.botToken), g.lastUpdateID+1)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return errors.New("creating getUpdates request failed")
	}

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return telegramTransportError("fetching updates", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram API error %d", resp.StatusCode)
	}
	var result struct {
		OK     bool `json:"ok"`
		Result []struct {
			UpdateID      int64                  `json:"update_id"`
			CallbackQuery *telegramCallbackQuery `json:"callback_query"`
		} `json:"result"`
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return fmt.Errorf("decoding response: %w", err)
	}

	if !result.OK {
		return errors.New("telegram API returned ok=false")
	}

	for _, update := range result.Result {
		if update.CallbackQuery == nil {
			continue
		}

		cb := update.CallbackQuery

		// Update lastUpdateID to avoid re-processing.
		if update.UpdateID > g.lastUpdateID {
			g.lastUpdateID = update.UpdateID
		}

		g.handleCallbackQuery(cb)
	}

	return nil
}

// validateCallback checks that the callback is from the authorized user and chat.
func (g *TelegramGate) validateCallback(cb *telegramCallbackQuery) bool {
	// Check user ID.
	if cb.From.ID != g.cfg.authorizedUserID {
		return false
	}

	// Check chat ID. Callbacks carry the chat of the message the button was
	// attached to; a missing chat fails closed (ID 0 never matches a valid
	// configured chat).
	if cb.Message.Chat.ID != g.cfg.chatIDInt {
		return false
	}

	return true
}

// handleCallbackQuery verifies and classifies one authorized callback.
func (g *TelegramGate) handleCallbackQuery(cb *telegramCallbackQuery) {
	if !g.validateCallback(cb) {
		return
	}
	qctx := callbackQueryContext{
		id:          cb.ID,
		messageID:   cb.Message.MessageID,
		messageText: cb.Message.Text,
	}
	data, err := g.decodeCallbackData(cb.Data)
	if err != nil {
		// Authorized callbacks with unverifiable data receive only a generic
		// answer and never edit the prompt or change state.
		g.sendCallbackNotice(callbackFeedback{
			queryID: qctx.id,
			answer:  formatCallbackAnswer("Request no longer pending", ""),
		})
		return
	}
	now := time.Now()
	if g.callbackExpired(data, now) {
		g.mu.RLock()
		pending := g.pendingRequests[data.DeviceUUID]
		name := g.resolveDeviceNameLocked(data.DeviceUUID, pending)
		g.mu.RUnlock()
		outcome, fallback := callbackOutcomeTexts("Request expired", name)
		g.sendCallbackNotice(callbackFeedback{
			queryID:         qctx.id,
			messageID:       qctx.messageID,
			messageText:     qctx.messageText,
			answer:          formatCallbackAnswer("Request expired", name),
			outcome:         outcome,
			outcomeFallback: fallback,
		})
		return
	}
	g.applyCallback(data, qctx, now)
}

// processCallback handles an approved or denied callback without callback
// feedback fields, so direct callers still update gate state.
func (g *TelegramGate) processCallback(data callbackData) {
	g.applyCallback(data, callbackQueryContext{}, time.Now())
}

// applyCallback updates gate state under the mutex and launches best-effort
// callback feedback outside the mutex.
func (g *TelegramGate) applyCallback(data callbackData, qctx callbackQueryContext, now time.Time) {
	uuidStr := data.DeviceUUID

	g.mu.Lock()
	g.pruneDecisionHistoryLocked(now)
	if g.closed {
		g.mu.Unlock()
		return
	}
	if data.Action != "approve" && data.Action != "deny" {
		g.mu.Unlock()
		return
	}
	created := time.Unix(0, data.Timestamp)
	if created.After(now) || now.Sub(created) > g.cfg.approvalTTL {
		g.mu.Unlock()
		return
	}

	pending := g.pendingRequests[uuidStr]
	resolvedName := g.resolveDeviceNameLocked(uuidStr, pending)
	key := decisionKey{uuid: uuidStr, timestamp: data.Timestamp}
	feedback := callbackFeedback{
		queryID:     qctx.id,
		messageID:   qctx.messageID,
		messageText: qctx.messageText,
	}

	if record, ok := g.decisionHistory[key]; ok {
		name := record.name
		if name == "" {
			name = resolvedName
		}
		feedback.answer = formatCallbackAnswer("Already decided", name)
		feedback.outcome = record.outcome
		feedback.outcomeFallback = record.outcomeFallback
	} else if pending != nil && pending.createdAt.UnixNano() != data.Timestamp {
		outcome, fallback := callbackOutcomeTexts("Request no longer pending", resolvedName)
		feedback.answer = formatCallbackAnswer("Request no longer pending", resolvedName)
		feedback.outcome = outcome
		feedback.outcomeFallback = fallback
	} else {
		matched := pending != nil && pending.createdAt.UnixNano() == data.Timestamp
		if matched {
			decision := Denied
			if data.Action == "approve" {
				decision = Approved
			}
			g.finishPendingLocked(pending, decision)
		}
		expiresAt := created.Add(g.cfg.approvalTTL)
		switch {
		case data.Action == "approve":
			prefix := fmt.Sprintf("Approved at %s UTC", now.UTC().Format("15:04"))
			outcome, fallback := callbackOutcomeTexts(prefix, resolvedName)
			g.recordDecisionLocked(key, decisionRecord{
				outcome:         outcome,
				outcomeFallback: fallback,
				name:            resolvedName,
				expiresAt:       expiresAt,
			})
			g.setApprovalCacheLocked(uuidStr, now)
			g.logger.InfoContext(context.Background(), "gate: unseal approved",
				"device_uuid", uuidStr, "device_name", resolvedName)
			feedback.answer = formatCallbackAnswer("Approved ✓", resolvedName)
			feedback.outcome = outcome
			feedback.outcomeFallback = fallback
		case matched:
			prefix := fmt.Sprintf("Denied at %s UTC", now.UTC().Format("15:04"))
			outcome, fallback := callbackOutcomeTexts(prefix, resolvedName)
			g.recordDecisionLocked(key, decisionRecord{
				outcome:         outcome,
				outcomeFallback: fallback,
				name:            resolvedName,
				expiresAt:       expiresAt,
			})
			g.logger.InfoContext(context.Background(), "gate: unseal denied",
				"device_uuid", uuidStr, "device_name", resolvedName)
			feedback.answer = formatCallbackAnswer("Denied ✗", resolvedName)
			feedback.outcome = outcome
			feedback.outcomeFallback = fallback
		default:
			outcome, fallback := callbackOutcomeTexts("Request no longer pending", resolvedName)
			g.recordDecisionLocked(key, decisionRecord{
				outcome:         outcome,
				outcomeFallback: fallback,
				name:            resolvedName,
				expiresAt:       expiresAt,
			})
			g.logger.InfoContext(context.Background(), "gate: unseal denied",
				"device_uuid", uuidStr, "device_name", resolvedName)
			feedback.answer = formatCallbackAnswer("Request no longer pending", resolvedName)
			feedback.outcome = outcome
			feedback.outcomeFallback = fallback
		}
	}

	launch, ok := g.prepareCallbackFeedbackLocked(feedback)
	g.mu.Unlock()
	if ok {
		launch()
	}
}

func (g *TelegramGate) resolveDeviceNameLocked(uuidStr string, pending *pendingRequest) string {
	if name := g.deviceNames[uuidStr]; name != "" {
		return name
	}
	if pending != nil && pending.device.Name != "" {
		return pending.device.Name
	}
	if len(uuidStr) > 8 {
		return uuidStr[:8]
	}
	return uuidStr
}

func (g *TelegramGate) pruneDecisionHistoryLocked(now time.Time) {
	for key, record := range g.decisionHistory {
		if now.After(record.expiresAt) {
			delete(g.decisionHistory, key)
		}
	}
}

func (g *TelegramGate) recordDecisionLocked(key decisionKey, record decisionRecord) {
	if _, exists := g.decisionHistory[key]; !exists && len(g.decisionHistory) >= maxTrackedDevices {
		var evictKey decisionKey
		var evictRecord decisionRecord
		haveEvict := false
		for k, v := range g.decisionHistory {
			if !haveEvict || v.expiresAt.Before(evictRecord.expiresAt) {
				evictKey, evictRecord, haveEvict = k, v, true
			}
		}
		if haveEvict {
			delete(g.decisionHistory, evictKey)
		}
	}
	g.decisionHistory[key] = record
}

func (g *TelegramGate) setApprovalCacheLocked(uuidStr string, now time.Time) {
	if g.cfg.approvalCacheTTL <= 0 {
		return
	}
	if entry, ok := g.approvedCache[uuidStr]; ok {
		if now.Before(entry.expiresAt) {
			return
		}
	} else if len(g.approvedCache) >= maxTrackedDevices {
		return
	}
	g.approvedCache[uuidStr] = approvedCacheEntry{
		expiresAt: now.Add(g.cfg.approvalCacheTTL),
	}
}

// sendCallbackNotice launches a best-effort callback answer or edit that does
// not mutate approval state.
func (g *TelegramGate) sendCallbackNotice(feedback callbackFeedback) {
	g.mu.Lock()
	launch, ok := g.prepareCallbackFeedbackLocked(feedback)
	g.mu.Unlock()
	if ok {
		launch()
	}
}

// prepareCallbackFeedbackLocked acquires one shared send slot and accounts the
// notification in the gate wait group before the mutex unlocks. The returned
// launcher starts the goroutine outside the mutex.
func (g *TelegramGate) prepareCallbackFeedbackLocked(feedback callbackFeedback) (func(), bool) {
	if g.closed || g.sendCtx == nil {
		return nil, false
	}
	hasAnswer := feedback.queryID != "" && feedback.answer != ""
	hasEdit := feedback.messageID != 0 && feedback.messageText != "" && feedback.outcome != ""
	if !hasAnswer && !hasEdit {
		return nil, false
	}
	select {
	case g.sends <- struct{}{}:
	default:
		g.logger.Warn("gate: callback feedback skipped: send concurrency limit reached")
		return nil, false
	}
	sendCtx := g.sendCtx
	g.wg.Add(1)
	return func() {
		go func() {
			defer g.wg.Done()
			defer func() { <-g.sends }()
			if hasAnswer {
				ctx, cancel := context.WithTimeout(sendCtx, callbackFeedbackTimeout)
				err := g.answerCallbackQuery(ctx, feedback.queryID, feedback.answer)
				cancel()
				if err != nil {
					g.logger.Warn("gate: callback answer failed", "error", err)
				}
			}
			if hasEdit {
				if text := buildEditedPromptText(feedback); text != "" {
					ctx, cancel := context.WithTimeout(sendCtx, callbackFeedbackTimeout)
					err := g.editMessageText(ctx, feedback.messageID, text)
					cancel()
					if err != nil {
						g.logger.Warn("gate: callback edit failed", "error", err)
					}
				} else {
					g.logger.Warn("gate: callback edit skipped: Telegram text limit exceeded")
				}
			}
		}()
	}, true
}

func formatCallbackAnswer(label, name string) string {
	if name != "" {
		candidate := label + " · " + name
		if utf8.RuneCountInString(candidate) <= maxCallbackAnswerRunes {
			return candidate
		}
	}
	return label
}

func callbackOutcomeTexts(prefix, name string) (string, string) {
	if name == "" {
		return prefix, prefix
	}
	return prefix + " · " + name, prefix
}

var callbackOutcomePrefixes = []string{
	"Approved at ",
	"Denied at ",
	"Request no longer pending",
	"Request expired",
}

func stripCallbackOutcomeSuffix(text string) string {
	idx := strings.LastIndex(text, editOutcomeSeparator)
	if idx < 0 {
		return text
	}
	suffix := text[idx+len(editOutcomeSeparator):]
	for _, prefix := range callbackOutcomePrefixes {
		if strings.HasPrefix(suffix, prefix) {
			return text[:idx]
		}
	}
	return text
}

func buildEditedPromptText(feedback callbackFeedback) string {
	if feedback.messageText == "" || feedback.outcome == "" {
		return ""
	}
	base := stripCallbackOutcomeSuffix(feedback.messageText)
	candidate := base + editOutcomeSeparator + feedback.outcome
	if utf8.RuneCountInString(candidate) <= maxEditMessageRunes {
		return candidate
	}
	if feedback.outcomeFallback != "" && feedback.outcomeFallback != feedback.outcome {
		candidate = base + editOutcomeSeparator + feedback.outcomeFallback
		if utf8.RuneCountInString(candidate) <= maxEditMessageRunes {
			return candidate
		}
	}
	return ""
}

func (g *TelegramGate) callbackExpired(data callbackData, now time.Time) bool {
	created := time.Unix(0, data.Timestamp)
	return created.After(now) || now.Sub(created) > g.cfg.approvalTTL
}

// signCallbackData creates an HMAC signature for callback data.
func (g *TelegramGate) signCallbackData(data callbackData) string {
	payload := fmt.Sprintf("%s:%s:%d", data.DeviceUUID, data.Action, data.Timestamp)
	mac := hmac.New(sha256.New, g.hmacKey)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

// encodeCallbackData uses 41 bytes (55 base64 characters), below Telegram's 64-byte limit.
func (g *TelegramGate) encodeCallbackData(data callbackData) string {
	id, err := uuid.Parse(data.DeviceUUID)
	if err != nil {
		return ""
	}
	raw := make([]byte, 41)
	copy(raw, id[:])
	_, _ = binary.Encode(raw[16:24], binary.BigEndian, data.Timestamp)
	switch data.Action {
	case "approve":
		raw[24] = 1
	case "deny":
		raw[24] = 2
	default:
		return ""
	}
	signature, err := base64.RawURLEncoding.DecodeString(data.Token)
	if err != nil || len(signature) != 16 {
		return ""
	}
	copy(raw[25:], signature)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func (g *TelegramGate) decodeCallbackData(encoded string) (callbackData, error) {
	var data callbackData
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(raw) != 41 {
		return data, errors.New("invalid callback")
	}
	var id uuid.UUID
	copy(id[:], raw[:16])
	data.DeviceUUID = id.String()
	_, _ = binary.Decode(raw[16:24], binary.BigEndian, &data.Timestamp)
	switch raw[24] {
	case 1:
		data.Action = "approve"
	case 2:
		data.Action = "deny"
	default:
		return data, errors.New("invalid action")
	}
	data.Token = base64.RawURLEncoding.EncodeToString(raw[25:])
	if !hmac.Equal([]byte(data.Token), []byte(g.signCallbackData(data))) {
		return data, errors.New("invalid signature")
	}
	return data, nil
}

func telegramTransportError(operation string, err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		err = urlErr.Err
	}
	// deliberate: omit arbitrary transport text because it can contain credential-bearing URLs.
	// Add allowlisted error categories if finer diagnostics are needed.
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w", operation, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", operation, context.DeadlineExceeded)
	}
	return fmt.Errorf("%s: transport failure", operation)
}
