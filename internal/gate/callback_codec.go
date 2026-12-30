package gate

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"uuid"
)

const (
	maxCallbackAnswerRunes = 200
	maxEditMessageRunes    = 4096
	editOutcomeSeparator   = "\n\n"
)

// callbackData is the payload embedded in Telegram inline keyboard buttons.
type callbackData struct {
	DeviceUUID string `json:"uuid"`
	Action     string `json:"action"` // "approve" or "deny"
	Timestamp  int64  `json:"ts"`     // Unix nanoseconds; identifies one pending request
	Token      string `json:"token"`  // HMAC signature to prevent tampering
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

var callbackOutcomePrefixes = []string{
	"Approved at ",
	"Denied at ",
	"Request no longer pending",
	"Request expired",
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
