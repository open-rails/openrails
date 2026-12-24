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

// UsageBackfillDiffID names one closed-period expected-vs-billed backfill diff.
type UsageBackfillDiffID uuid.UUID

const usageBackfillDiffIDPrefix = "bfd_"

// ParseUsageBackfillDiffID parses a prefixed usage backfill diff id (bfd_<uuid>);
// "" is the zero id.
func ParseUsageBackfillDiffID(s string) (UsageBackfillDiffID, error) {
	u, err := parsePrefixedID("usage backfill diff", usageBackfillDiffIDPrefix, s)
	return UsageBackfillDiffID(u), err
}

func (id UsageBackfillDiffID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id UsageBackfillDiffID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id UsageBackfillDiffID) String() string {
	return formatPrefixedID(usageBackfillDiffIDPrefix, uuid.UUID(id))
}
func (id UsageBackfillDiffID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *UsageBackfillDiffID) UnmarshalText(text []byte) error {
	parsed, err := ParseUsageBackfillDiffID(string(text))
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
	UsageBackfillQueued              UsageBackfillStatus = "queued"
	UsageBackfillRunning             UsageBackfillStatus = "running"
	UsageBackfillPendingConfirmation UsageBackfillStatus = "pending_confirmation"
	UsageBackfillCompleted           UsageBackfillStatus = "completed"
	UsageBackfillDiscarded           UsageBackfillStatus = "discarded"
	UsageBackfillFailed              UsageBackfillStatus = "failed"
)

// UsageBackfillClosedPeriodMode selects immediate open-period intake or a
// preview of both open and closed billing periods.
type UsageBackfillClosedPeriodMode string

const (
	UsageBackfillClosedPeriodRefuse  UsageBackfillClosedPeriodMode = "refuse"
	UsageBackfillClosedPeriodPreview UsageBackfillClosedPeriodMode = "preview"
)

// UsageBackfillDiffResolution is the outcome of a closed-period preview.
type UsageBackfillDiffResolution string

const (
	UsageBackfillDiffNone              UsageBackfillDiffResolution = "none"
	UsageBackfillDiffCreditNote        UsageBackfillDiffResolution = "credit_note"
	UsageBackfillDiffAdjustmentInvoice UsageBackfillDiffResolution = "adjustment_invoice"

	// UsageBackfillDiffInsufficientDetail leaves the statement unpriced.
	UsageBackfillDiffInsufficientDetail UsageBackfillDiffResolution = "insufficient_detail"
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

// CreateUsageBackfillParams submits historical usage events or a closed-period
// re-rating window. Preview stages open events for automatic re-rating and
// computes closed-period diffs. Usage and invoices change only on confirmation.
type CreateUsageBackfillParams struct {
	Reason           string                        `json:"reason"`
	Events           []UsageEvent                  `json:"events,omitempty"`
	ClosedPeriodMode UsageBackfillClosedPeriodMode `json:"closed_period_mode,omitempty"`
	WindowFrom       *time.Time                    `json:"window_from,omitempty"`
	WindowTo         *time.Time                    `json:"window_to,omitempty"`
	CustomerIDs      []CustomerID                  `json:"customer_ids,omitempty"`
}

// ApplyUsageBackfillParams confirms and applies a pending_confirmation
// backfill preview after verifying its canonical diff digest.
type ApplyUsageBackfillParams struct {
	ExpectedDiffDigest string `json:"expected_diff_digest"`
}

// DiscardUsageBackfillParams explicitly discards a pending_confirmation
// backfill preview without storing usage, queueing posting, or changing invoices.
type DiscardUsageBackfillParams struct {
	Reason string `json:"reason,omitempty"`
}

// UsageBackfillDiffLine is one meter/cell/price breakdown entry of a
// closed-period expected-vs-billed backfill diff.
type UsageBackfillDiffLine struct {
	MeterKey                string                   `json:"meter_key"`
	Cell                    string                   `json:"cell,omitempty"`
	PriceID                 *PriceID                 `json:"price_id,omitempty"`
	CustomerPriceOverrideID *CustomerPriceOverrideID `json:"customer_price_override_id,omitempty"`
	BilledQuantity          catalog.Decimal          `json:"billed_quantity"`
	ExpectedQuantity        catalog.Decimal          `json:"expected_quantity"`
	BilledAmount            catalog.Decimal          `json:"billed_amount"`
	ExpectedAmount          catalog.Decimal          `json:"expected_amount"`
	DiffAmount              catalog.Decimal          `json:"diff_amount"`
}

// UsageBackfillDiff is one deterministic closed-period expected-vs-billed diff
// computed for an immutable issued usage invoice. If the period has
// insufficient detail, ExpectedAmount equals BilledAmount and Lines is empty.
type UsageBackfillDiff struct {
	ID                  UsageBackfillDiffID         `json:"id"`
	CustomerID          CustomerID                  `json:"customer_id"`
	Currency            catalog.Currency            `json:"currency"`
	PeriodStartsAt      time.Time                   `json:"period_starts_at"`
	PeriodEndsAt        time.Time                   `json:"period_ends_at"`
	TargetInvoiceID     InvoiceID                   `json:"target_invoice_id"`
	BilledAmount        catalog.Decimal             `json:"billed_amount"`
	ExpectedAmount      catalog.Decimal             `json:"expected_amount"`
	DiffAmount          catalog.Decimal             `json:"diff_amount"`
	Lines               []UsageBackfillDiffLine     `json:"lines"`
	Resolution          UsageBackfillDiffResolution `json:"resolution"`
	CreditNoteID        *CreditNoteID               `json:"credit_note_id,omitempty"`
	AdjustmentInvoiceID *InvoiceID                  `json:"adjustment_invoice_id,omitempty"`
	AppliedAt           *time.Time                  `json:"applied_at,omitempty"`
}

// UsageBackfill is the status and result of a synchronous or asynchronous
// usage event backfill job.
type UsageBackfill struct {
	ID               UsageBackfillID               `json:"id"`
	Reason           string                        `json:"reason"`
	Status           UsageBackfillStatus           `json:"status"`
	ClosedPeriodMode UsageBackfillClosedPeriodMode `json:"closed_period_mode"`
	TotalEvents      int                           `json:"total_events"`
	AcceptedCount    int                           `json:"accepted_count"`
	RefusedCount     int                           `json:"refused_count"`
	Refused          []UsageEventRefusal           `json:"refused"`
	DiffDigest       *string                       `json:"diff_digest,omitempty"`
	Diffs            []UsageBackfillDiff           `json:"diffs,omitempty"`
	CreatedAt        time.Time                     `json:"created_at"`
	StartedAt        *time.Time                    `json:"started_at,omitempty"`
	CompletedAt      *time.Time                    `json:"completed_at,omitempty"`
	ConfirmedAt      *time.Time                    `json:"confirmed_at,omitempty"`
	DiscardedAt      *time.Time                    `json:"discarded_at,omitempty"`
	LastError        *string                       `json:"last_error,omitempty"`

	// OpenEventCount is the number of open-period events staged by the preview for automatic re-rating on confirmation.
	OpenEventCount int `json:"open_event_count"`
}
