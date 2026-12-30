package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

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

// telegramTransport is the narrow internal boundary between TelegramGate's
// approval state machine and the Telegram Bot HTTP API.
type telegramTransport interface {
	SendMessage(ctx context.Context, text string, keyboard map[string]any) error
	AnswerCallbackQuery(ctx context.Context, callbackQueryID, text string) error
	EditMessageText(ctx context.Context, messageID int64, text string) error
	GetUpdates(ctx context.Context) ([]*telegramCallbackQuery, error)
}

// telegramClient implements telegramTransport over the Telegram Bot HTTP API
// and owns the long-polling update offset cursor.
type telegramClient struct {
	apiBase      string
	botToken     []byte
	chatID       string
	httpClient   *http.Client
	lastUpdateID int64
}

func newTelegramClient(apiBase string, botToken []byte, chatID string, httpClient *http.Client) *telegramClient {
	return &telegramClient{
		apiBase:    apiBase,
		botToken:   botToken,
		chatID:     chatID,
		httpClient: httpClient,
	}
}

func (c *telegramClient) SendMessage(ctx context.Context, text string, keyboard map[string]any) error {
	params := map[string]any{
		"chat_id": c.chatID,
		"text":    text,
	}
	if keyboard != nil {
		params["reply_markup"] = keyboard
	}
	return c.callAPI(ctx, "sendMessage", "sending message", params)
}

func (c *telegramClient) AnswerCallbackQuery(ctx context.Context, callbackQueryID, text string) error {
	params := map[string]any{
		"callback_query_id": callbackQueryID,
		"text":              text,
	}
	return c.callAPI(ctx, "answerCallbackQuery", "answering callback query", params)
}

func (c *telegramClient) EditMessageText(ctx context.Context, messageID int64, text string) error {
	params := map[string]any{
		"chat_id":    c.chatID,
		"message_id": messageID,
		"text":       text,
		"reply_markup": map[string]any{
			"inline_keyboard": [][]map[string]string{},
		},
	}
	return c.callAPI(ctx, "editMessageText", "editing message", params)
}

const (
	maxSendResponseBytes   = 64 << 10
	maxUpdateResponseBytes = 1 << 20
)

type apiRequest struct {
	httpMethod string
	endpoint   string
	apiMethod  string
	operation  string
	body       []byte
	limit      int64
}

// GetUpdates performs one 30-second long poll, advances lastUpdateID past every
// returned update (including non-callback updates), and returns callback queries.
func (c *telegramClient) GetUpdates(ctx context.Context) ([]*telegramCallbackQuery, error) {
	// deliberate: HTTP request URL requires a string at the net/http boundary.
	endpoint := fmt.Sprintf("%s/bot%s/getUpdates?offset=%d&timeout=30", c.apiBase, string(c.botToken), c.lastUpdateID+1)
	var result struct {
		OK     bool `json:"ok"`
		Result []struct {
			UpdateID      int64                  `json:"update_id"`
			CallbackQuery *telegramCallbackQuery `json:"callback_query"`
		} `json:"result"`
	}
	err := c.doJSON(ctx, apiRequest{
		httpMethod: http.MethodGet,
		endpoint:   endpoint,
		apiMethod:  "getUpdates",
		operation:  "fetching updates",
		limit:      maxUpdateResponseBytes,
	}, &result)
	if err != nil {
		return nil, err
	}
	if !result.OK {
		return nil, errors.New("telegram API returned ok=false")
	}
	var callbacks []*telegramCallbackQuery
	for _, update := range result.Result {
		// Advance lastUpdateID for every update so non-callback updates are
		// acknowledged and do not trigger tight polling loops or starve callbacks.
		if update.UpdateID > c.lastUpdateID {
			c.lastUpdateID = update.UpdateID
		}
		if update.CallbackQuery != nil {
			callbacks = append(callbacks, update.CallbackQuery)
		}
	}
	return callbacks, nil
}

// callAPI sends one Telegram Bot API request and checks the ok flag.
// It bounds the response read to 64 KiB and redacts transport errors so the
// bot token cannot leak into logs. Request bodies are never logged.
func (c *telegramClient) callAPI(ctx context.Context, method, operation string, params map[string]any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("marshaling %s params: %w", method, err)
	}
	// deliberate: HTTP request URL requires a string at the net/http boundary.
	endpoint := fmt.Sprintf("%s/bot%s/%s", c.apiBase, string(c.botToken), method)
	var result struct {
		OK bool `json:"ok"`
	}
	err = c.doJSON(ctx, apiRequest{
		httpMethod: http.MethodPost,
		endpoint:   endpoint,
		apiMethod:  method,
		operation:  operation,
		body:       body,
		limit:      maxSendResponseBytes,
	}, &result)
	if err != nil {
		return err
	}
	if !result.OK {
		return errors.New("telegram API returned ok=false")
	}
	return nil
}

func (c *telegramClient) doJSON(ctx context.Context, spec apiRequest, dst any) error {
	req, err := c.buildRequest(ctx, spec)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return telegramTransportError(spec.operation, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram API error %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, spec.limit)).Decode(dst); err != nil {
		return fmt.Errorf("decoding %s response: %w", spec.apiMethod, err)
	}
	return nil
}

func (c *telegramClient) buildRequest(ctx context.Context, spec apiRequest) (*http.Request, error) {
	var bodyReader io.Reader
	if spec.body != nil {
		bodyReader = bytes.NewReader(spec.body)
	}
	req, err := http.NewRequestWithContext(ctx, spec.httpMethod, spec.endpoint, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("creating %s request failed", spec.apiMethod)
	}
	if spec.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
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
