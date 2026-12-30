package gate

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"sync"
	"time"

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

// withClock injects a deterministic clock for tests.
func withClock(now func() time.Time) Option {
	return func(g *TelegramGate) {
		if now != nil {
			g.nowFn = now
		}
	}
}

// withTransport injects a fake Telegram transport for deterministic tests.
func withTransport(t telegramTransport) Option {
	return func(g *TelegramGate) {
		g.transport = t
	}
}

// callbackQueryContext carries the Telegram fields needed for callback feedback.
type callbackQueryContext struct {
	id          string
	messageID   int64
	messageText string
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
	sendErr   error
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
	transport  telegramTransport
	nowFn      func() time.Time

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

	logger *slog.Logger

	// apiBase is the Telegram Bot API base URL. Overridden in tests to point
	// at an httptest server.
	apiBase string
}

const (
	telegramDecimalBase = 10
	telegramInt64Bits   = 64
)

func validateTelegramGateConfig(cfg *telegramGateConfig) error {
	if cfg.serverName == "" {
		return errors.New("server name is required")
	}
	if len(cfg.botToken) == 0 {
		return errors.New("bot token is required")
	}
	if cfg.chatID == "" {
		return errors.New("chat ID is required")
	}
	// Parse the chat ID once here so callback validation can fail closed
	// instead of skipping the chat check on a parse error.
	chatIDInt, err := strconv.ParseInt(cfg.chatID, telegramDecimalBase, telegramInt64Bits)
	if err != nil {
		return fmt.Errorf("chat ID must be a numeric Telegram chat ID: %w", err)
	}
	cfg.chatIDInt = chatIDInt
	if cfg.authorizedUserID <= 0 {
		return errors.New("authorized user ID must be positive")
	}
	if cfg.approvalTTL <= 0 {
		return errors.New("approval TTL must be positive")
	}
	// approvalCacheTTL of 0 disables caching (valid per spec).
	if cfg.approvalCacheTTL < 0 {
		return errors.New("approval cache TTL must not be negative")
	}
	return nil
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
	cfg := telegramGateConfig{
		serverName:       serverName,
		botToken:         botToken,
		chatID:           chatID,
		authorizedUserID: authorizedUserID,
		approvalTTL:      approvalTTL,
		approvalCacheTTL: approvalCacheTTL,
	}
	if err := validateTelegramGateConfig(&cfg); err != nil {
		return nil, err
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
	cfg.botToken = tokenCopy

	ctx, cancel := context.WithCancel(context.Background())

	g := &TelegramGate{
		cfg:             cfg,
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
		nowFn:    time.Now,
		shutdown: cancel,
		sendCtx:  ctx,
		logger:   logger,
		apiBase:  telegramAPIBase,
	}

	// Apply options before initializing transport and starting pollLoop so the
	// first getUpdates call uses the configured API base, transport, and clock.
	for _, opt := range opts {
		opt(g)
	}
	g.constructedAt = g.now()
	if g.transport == nil {
		g.transport = newTelegramClient(g.apiBase, g.cfg.botToken, g.cfg.chatID, g.httpClient)
	}

	// Start the long-polling goroutine.
	g.wg.Add(1)
	go g.pollLoop(ctx)

	return g, nil
}

func (g *TelegramGate) now() time.Time {
	if g.nowFn != nil {
		return g.nowFn()
	}
	return time.Now()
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
	return g.now().Sub(base)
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
	deviceUUID := device.UUID

	g.mu.Lock()
	if g.closed || g.sendCtx == nil {
		g.mu.Unlock()
		return Denied, nil
	}
	now := g.now()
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
	if _, ok := g.approvedCache[deviceUUID]; ok && ctx.Err() == nil {
		g.mu.Unlock()
		return Approved, nil
	}
	pending := g.pendingRequests[deviceUUID]
	if pending == nil {
		if _, limited := g.lastPrompt[deviceUUID]; limited || len(g.pendingRequests) >= maxPendingRequests || len(g.lastPrompt) >= maxTrackedDevices || len(g.approvedCache) >= maxTrackedDevices {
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
		g.pendingRequests[deviceUUID] = pending
		g.lastPrompt[deviceUUID] = now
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
	}
	if err := ctx.Err(); err != nil {
		return Denied, fmt.Errorf("waiting for approval: %w", err)
	}
	if g.closed {
		return Denied, nil
	}
	if pending.sendErr != nil {
		return Denied, pending.sendErr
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
	if err != nil && ctx.Err() == nil {
		pending.sendErr = err
	}
	g.finishPendingLocked(pending, Denied)
	g.mu.Unlock()
}

// sendApprovalMessage sends a Telegram message with inline keyboard buttons.
func (g *TelegramGate) sendApprovalMessage(ctx context.Context, device Device, createdAt time.Time) error {
	now := createdAt.UnixNano()

	approveData := callbackData{
		DeviceUUID: device.UUID,
		Action:     "approve",
		Timestamp:  now,
	}
	approveData.Token = g.signCallbackData(approveData)

	denyData := callbackData{
		DeviceUUID: device.UUID,
		Action:     "deny",
		Timestamp:  now,
	}
	denyData.Token = g.signCallbackData(denyData)

	text := fmt.Sprintf(
		"🔐 Azath Unseal Request\n\n"+
			"Server: %s\n"+
			"Device: %s\n"+
			"UUID: %s...",
		g.cfg.serverName,
		device.Name,
		device.UUID[:8],
	)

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

	return g.transport.SendMessage(ctx, text, keyboard)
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

	go func() {
		defer g.wg.Done()
		defer cancel()
		defer func() { <-g.sends }()
		if err := g.transport.SendMessage(sendCtx, text, nil); err != nil {
			g.logger.Warn("gate: startup announcement failed", "error", err)
		}
	}()
}

// pollLoop runs the Telegram getUpdates long-polling loop.
func (g *TelegramGate) pollLoop(ctx context.Context) {
	defer g.wg.Done()

	for {
		if ctx.Err() != nil {
			return
		}
		delay := 1 * time.Second
		if err := g.pollOnce(ctx); err != nil {
			// Shutdown cancels the in-flight long poll; that is not a poll failure.
			if ctx.Err() == nil {
				g.recordPollFailure()
			}
			// On error, wait before retrying to avoid tight loops. Log so that
			// an unreachable Telegram API is observable; Check still fails closed.
			g.logger.ErrorContext(ctx, "gate: getUpdates failed", "error", err)
			delay = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (g *TelegramGate) pollOnce(ctx context.Context) error {
	callbacks, err := g.transport.GetUpdates(ctx)
	if err != nil {
		return err
	}
	for _, cb := range callbacks {
		g.handleCallbackQuery(cb)
	}
	g.recordPollSuccess(g.now())
	return nil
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

// validateCallback checks that the callback is from the authorized user and chat.
func (g *TelegramGate) validateCallback(cb *telegramCallbackQuery) bool {
	if cb.From.ID != g.cfg.authorizedUserID {
		return false
	}
	// Callbacks carry the chat of the message the button was attached to;
	// a missing chat fails closed (ID 0 never matches a valid configured chat).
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
	now := g.now()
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
	g.applyCallback(data, callbackQueryContext{}, g.now())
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
		answerLabel, logMessage := "Request no longer pending", "gate: unseal denied"
		outcomePrefix := "Request no longer pending"
		switch {
		case data.Action == "approve":
			outcomePrefix = fmt.Sprintf("Approved at %s UTC", now.UTC().Format("15:04"))
			answerLabel, logMessage = "Approved ✓", "gate: unseal approved"
		case matched:
			outcomePrefix = fmt.Sprintf("Denied at %s UTC", now.UTC().Format("15:04"))
			answerLabel = "Denied ✗"
		}
		outcome, fallback := callbackOutcomeTexts(outcomePrefix, resolvedName)
		g.recordDecisionLocked(key, decisionRecord{
			outcome:         outcome,
			outcomeFallback: fallback,
			name:            resolvedName,
			expiresAt:       created.Add(g.cfg.approvalTTL),
		})
		if data.Action == "approve" {
			g.setApprovalCacheLocked(uuidStr, now)
		}
		g.logger.InfoContext(context.Background(), logMessage,
			"device_uuid", uuidStr, "device_name", resolvedName)
		feedback.answer = formatCallbackAnswer(answerLabel, resolvedName)
		feedback.outcome = outcome
		feedback.outcomeFallback = fallback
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
		go g.runCallbackFeedback(sendCtx, feedback)
	}, true
}

func (g *TelegramGate) runCallbackFeedback(sendCtx context.Context, feedback callbackFeedback) {
	defer g.wg.Done()
	defer func() { <-g.sends }()
	if feedback.queryID != "" && feedback.answer != "" {
		ctx, cancel := context.WithTimeout(sendCtx, callbackFeedbackTimeout)
		err := g.transport.AnswerCallbackQuery(ctx, feedback.queryID, feedback.answer)
		cancel()
		if err != nil {
			g.logger.Warn("gate: callback answer failed", "error", err)
		}
	}
	if feedback.messageID != 0 && feedback.messageText != "" && feedback.outcome != "" {
		g.sendCallbackEdit(sendCtx, feedback)
	}
}

func (g *TelegramGate) sendCallbackEdit(sendCtx context.Context, feedback callbackFeedback) {
	text := buildEditedPromptText(feedback)
	if text == "" {
		g.logger.Warn("gate: callback edit skipped: Telegram text limit exceeded")
		return
	}
	ctx, cancel := context.WithTimeout(sendCtx, callbackFeedbackTimeout)
	err := g.transport.EditMessageText(ctx, feedback.messageID, text)
	cancel()
	if err != nil {
		g.logger.Warn("gate: callback edit failed", "error", err)
	}
}

func (g *TelegramGate) callbackExpired(data callbackData, now time.Time) bool {
	created := time.Unix(0, data.Timestamp)
	return created.After(now) || now.Sub(created) > g.cfg.approvalTTL
}
