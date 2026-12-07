package billing

import (
	"encoding/json"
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
	ID         string          `json:"id"`
	MerchantID MerchantID      `json:"merchant_id"`
	Source     string          `json:"source"`
	Type       string          `json:"type"`
	Version    int             `json:"version"`
	RecordedAt time.Time       `json:"recorded_at"`
	OccurredAt time.Time       `json:"occurred_at"`
	Subject    EventSubject    `json:"subject"`
	Data       json.RawMessage `json:"data"`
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
// than once or out of order; one whose position you have read past says
// nothing new.
type EventNotice struct {
	Type EventNoticeType `json:"type"`
	Data EventNoticeData `json:"data"`
}

// EventNoticeData names the merchant and its log's head when sent.
type EventNoticeData struct {
	MerchantID MerchantID `json:"merchant_id"`
	// Position counts the facts ever appended to the merchant's log; it only
	// grows.
	Position int64 `json:"position"`
}
