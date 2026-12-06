package billing

import (
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
)

// UsageBackfillSyncLimit is the maximum number of events a usage backfill runs
// synchronously before queuing an asynchronous background job.
const UsageBackfillSyncLimit = 1000

// UsageCorrectionID names one immutable usage event amendment or void record.
type UsageCorrectionID uuid.UUID

const usageCorrectionIDPrefix = "ucor_"

// ParseUsageCorrectionID parses a prefixed usage correction id (ucor_<uuid>);
// "" is the zero id.
func ParseUsageCorrectionID(s string) (UsageCorrectionID, error) {
	u, err := parsePrefixedID("usage correction", usageCorrectionIDPrefix, s)
	return UsageCorrectionID(u), err
}

func (id UsageCorrectionID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id UsageCorrectionID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id UsageCorrectionID) String() string {
	return formatPrefixedID(usageCorrectionIDPrefix, uuid.UUID(id))
}
func (id UsageCorrectionID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *UsageCorrectionID) UnmarshalText(text []byte) error {
	parsed, err := ParseUsageCorrectionID(string(text))
	*id = parsed
	return err
}

// UsageBackfillID names one usage backfill batch job.
type UsageBackfillID uuid.UUID

const usageBackfillIDPrefix = "ubf_"

// ParseUsageBackfillID parses a prefixed usage backfill id (ubf_<uuid>);
// "" is the zero id.
func ParseUsageBackfillID(s string) (UsageBackfillID, error) {
	u, err := parsePrefixedID("usage backfill", usageBackfillIDPrefix, s)
	return UsageBackfillID(u), err
}

func (id UsageBackfillID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id UsageBackfillID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id UsageBackfillID) String() string {
	return formatPrefixedID(usageBackfillIDPrefix, uuid.UUID(id))
}
func (id UsageBackfillID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *UsageBackfillID) UnmarshalText(text []byte) error {
	parsed, err := ParseUsageBackfillID(string(text))
	*id = parsed
	return err
}

// UsageCorrectionAction is the operation recorded in a UsageEventCorrection.
type UsageCorrectionAction string

const (
	UsageCorrectionAmend UsageCorrectionAction = "amend"
	UsageCorrectionVoid  UsageCorrectionAction = "void"
)

// UsageBackfillStatus is the lifecycle state of a usage backfill job.
type UsageBackfillStatus string

const (
	UsageBackfillQueued    UsageBackfillStatus = "queued"
	UsageBackfillRunning   UsageBackfillStatus = "running"
	UsageBackfillCompleted UsageBackfillStatus = "completed"
	UsageBackfillFailed    UsageBackfillStatus = "failed"
)

// UsageEventSnapshot captures the active state of a usage event immediately
// before or after a correction.
type UsageEventSnapshot struct {
	ID             string           `json:"id"`
	Source         string           `json:"source,omitempty"`
	CustomerID     CustomerID       `json:"customer_id"`
	Currency       catalog.Currency `json:"currency"`
	EventType      string           `json:"event_type"`
	Invoker        string           `json:"invoker,omitempty"`
	Timestamp      time.Time        `json:"timestamp"`
	AdmittedAt     time.Time        `json:"admitted_at"`
	PeriodStartsAt time.Time        `json:"period_starts_at"`
	Properties     UsageProperties  `json:"properties,omitempty"`
	Amount         *catalog.Decimal `json:"amount,omitempty"`
}

// UsageEventCorrection is the immutable audit receipt returned by
// PUT /v1/usage/events/{id} and POST /v1/usage/events/{id}/void.
type UsageEventCorrection struct {
	ID         UsageCorrectionID     `json:"id"`
	EventID    string                `json:"event_id"`
	Source     string                `json:"source,omitempty"`
	CustomerID CustomerID            `json:"customer_id"`
	Revision   int                   `json:"revision"`
	Action     UsageCorrectionAction `json:"action"`
	Reason     string                `json:"reason"`
	Before     UsageEventSnapshot    `json:"before"`
	After      *UsageEventSnapshot   `json:"after,omitempty"`
	CreatedAt  time.Time             `json:"created_at"`
}

// AmendUsageEventParams replaces mutable fields of an active usage event in an
// open period. CustomerID and Currency are immutable and, when supplied, must
// match the original event.
type AmendUsageEventParams struct {
	Source     string           `json:"source,omitempty"`
	CustomerID CustomerID       `json:"customer_id,omitzero"`
	Currency   catalog.Currency `json:"currency,omitempty"`
	EventType  string           `json:"event_type,omitempty"`
	Timestamp  *time.Time       `json:"timestamp,omitempty"`
	Properties UsageProperties  `json:"properties,omitempty"`
	Invoker    *string          `json:"invoker,omitempty"`
	Amount     *catalog.Decimal `json:"amount,omitempty"`
	AdmittedAt *time.Time       `json:"admitted_at,omitempty"`
	Reason     string           `json:"reason"`
}

// VoidUsageEventParams voids an active usage event in an open period.
type VoidUsageEventParams struct {
	Source string `json:"source,omitempty"`
	Reason string `json:"reason"`
}

// CreateUsageBackfillParams submits 1 to MaxUsageEvents historical usage events
// dated within the 35-day ingest window into open billing periods.
type CreateUsageBackfillParams struct {
	Reason string       `json:"reason"`
	Events []UsageEvent `json:"events"`
}

// UsageBackfill is the status and result of a synchronous or asynchronous
// usage event backfill job.
type UsageBackfill struct {
	ID            UsageBackfillID     `json:"id"`
	Reason        string              `json:"reason"`
	Status        UsageBackfillStatus `json:"status"`
	TotalEvents   int                 `json:"total_events"`
	AcceptedCount int                 `json:"accepted_count"`
	RefusedCount  int                 `json:"refused_count"`
	Refused       []UsageEventRefusal `json:"refused"`
	CreatedAt     time.Time           `json:"created_at"`
	StartedAt     *time.Time          `json:"started_at,omitempty"`
	CompletedAt   *time.Time          `json:"completed_at,omitempty"`
	LastError     *string             `json:"last_error,omitempty"`
}
