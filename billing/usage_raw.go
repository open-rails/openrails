package billing

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/open-rails/openrails/catalog"
)

// RawUsageEvent is one pure decoupled usage telemetry event submitted to
// POST /v1/usage/raw. It is written directly to ClickHouse raw_usage_events
// with zero PostgreSQL transactions or locks at intake, requires no currency or
// active metered price ("ingest before pricing"), and is immediately queryable
// via POST /v1/meters/{key}/query. When a metered price or allowance applies to
// EventType, the asynchronous rating worker stamps it into usage_events for
// billing while counting each event_id exactly once.
type RawUsageEvent struct {
	ID          string           `json:"id,omitempty"`
	Source      string           `json:"source,omitempty"`
	CustomerID  CustomerID       `json:"customer_id,omitzero"`
	CustomerKey string           `json:"customer_key,omitempty"`
	EventType   string           `json:"event_type"`
	Timestamp   time.Time        `json:"timestamp,omitzero"`
	Properties  UsageProperties  `json:"properties,omitempty"`
	Invoker     string           `json:"invoker,omitempty"`
	Currency    catalog.Currency `json:"currency,omitempty"`
	Amount      *catalog.Decimal `json:"amount,omitempty"`

	decodeErr error
}

// UnmarshalJSON decodes a raw usage event strictly, refusing unknown fields.
// An event that fails to decode keeps its id, source, and decode error so
// intake refuses it alone without failing the rest of the batch.
func (e *RawUsageEvent) UnmarshalJSON(raw []byte) error {
	type plain RawUsageEvent
	var p plain
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	err := d.Decode(&p)
	if err == nil {
		*e = RawUsageEvent(p)
		return nil
	}
	var named struct {
		ID     string `json:"id"`
		Source string `json:"source"`
	}
	_ = json.Unmarshal(raw, &named)
	*e = RawUsageEvent{ID: named.ID, Source: named.Source, decodeErr: err}
	return nil
}

// DecodeError returns the JSON decode error if the event failed strict decoding.
func (e RawUsageEvent) DecodeError() error { return e.decodeErr }

// IngestRawUsageParams is one batch of 1 to MaxUsageEvents raw usage events,
// in a body of at most MaxUsageEventBytes.
type IngestRawUsageParams struct {
	Events []RawUsageEvent `json:"events"`
}

// IngestRawUsageResult reports how many events in a raw usage batch were
// written to ClickHouse raw_usage_events and how many were refused in memory.
type IngestRawUsageResult struct {
	Accepted int                 `json:"accepted"`
	Refused  int                 `json:"refused"`
	Refusals []UsageEventRefusal `json:"refusals"`
}

// UsageRatingFailure is one dead-letter audit record for a billable raw usage
// event that could not be rated asynchronously (for example unknown
// customer_key, missing meter value_property, ambiguous currency, or closed
// billing period).
type UsageRatingFailure struct {
	EventID       string      `json:"event_id"`
	EventType     string      `json:"event_type"`
	CustomerKey   string      `json:"customer_key,omitempty"`
	CustomerID    *CustomerID `json:"customer_id,omitempty"`
	OccurredAt    time.Time   `json:"occurred_at"`
	Code          ErrorCode   `json:"code"`
	Reason        string      `json:"reason"`
	Attempts      int         `json:"attempts"`
	FirstFailedAt time.Time   `json:"first_failed_at"`
	LastFailedAt  time.Time   `json:"last_failed_at"`
	ResolvedAt    *time.Time  `json:"resolved_at,omitempty"`
}

// UsageRatingFailureListParams filters GET /v1/usage/rating-failures.
type UsageRatingFailureListParams struct {
	PageRequest
	EventType       string `form:"event_type"`
	IncludeResolved bool   `form:"include_resolved"`
}
