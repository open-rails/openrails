package billing

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

const CodeEventCursorExpired ErrorCode = "event_cursor_expired"

// EventListParams reads committed facts after a caller-owned cursor. Types is fixed
// for that cursor; an empty cursor starts at the oldest retained fact.
type EventListParams struct {
	Cursor string   `form:"cursor"`
	Limit  int      `form:"limit"`
	Types  []string `form:"type,comma"`
}

type EventSubject struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// Event contains committed host facts, not delivery instructions. An ID
// (evt_ for new host events; retained hev_ IDs may appear within retention)
// names one fact, so readers deduplicate by it.
type Event struct {
	ID          string              `json:"id"`
	MerchantID  MerchantID          `json:"merchant_id"`
	Environment MerchantEnvironment `json:"environment"`
	Source      string              `json:"source"`
	Type        string              `json:"type"`
	Version     int                 `json:"version"`
	RecordedAt  time.Time           `json:"recorded_at"`
	OccurredAt  time.Time           `json:"occurred_at"`
	Subject     EventSubject        `json:"subject"`
	Data        json.RawMessage     `json:"data"`
}

// EventPage changes no source state. Save NextCursor only after the returned
// events have been processed. Even an empty page has a continuation cursor.
type EventPage struct {
	Data             []Event `json:"data"`
	NextCursor       string  `json:"next_cursor"`
	HasMore          bool    `json:"has_more"`
	RetentionSeconds int64   `json:"retention_seconds"`
}

// EventNoticeType is what an EventNotice tells.
type EventNoticeType string

// EventLogUpdated: the merchant's event log has new facts.
const EventLogUpdated EventNoticeType = "event_log.updated"

// EventNotice is the body OpenRails posts to a merchant's event_notices URL
// when its event log has new facts, signed per Standard Webhooks
// (openrails.VerifyEventNotice). It carries no event data: read on from your
// cursor (ListEvents). Notices are coalesced and retried, and may arrive more
// than once or out of order.
type EventNotice struct {
	Type EventNoticeType `json:"type"`
	Data EventNoticeData `json:"data"`
}

// EventNoticeData names the merchant and its latest host position when sent.
type EventNoticeData struct {
	MerchantID  MerchantID          `json:"merchant_id"`
	Environment MerchantEnvironment `json:"environment"`
	// Position is the latest host fact's position in the merchant's shared
	// log. Positions increase within a stream epoch and restart on restore.
	Position int64 `json:"position"`
}

const standardWebhookSecretPrefix = "whsec_"

// SignStandardWebhook produces a Standard Webhooks webhook-signature header
// value ("v1,<base64(HMAC-SHA256)>") over "<msgID>.<unix_ts>.<payload>".
// When multiple valid secrets are supplied (e.g., active + non-expired previous
// secret during rotation), their signatures are joined with a single space.
func SignStandardWebhook(msgID string, ts time.Time, payload []byte, secrets ...string) string {
	prefix := msgID + "." + strconv.FormatInt(ts.Unix(), 10) + "."
	signed := make([]byte, 0, len(prefix)+len(payload))
	signed = append(signed, prefix...)
	signed = append(signed, payload...)

	sigs := make([]string, 0, len(secrets))
	for _, raw := range secrets {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		s = strings.TrimPrefix(s, standardWebhookSecretPrefix)
		key, err := base64.StdEncoding.DecodeString(s)
		if err != nil || len(key) == 0 {
			continue
		}
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write(signed)
		sigs = append(sigs, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	}
	return strings.Join(sigs, " ")
}
