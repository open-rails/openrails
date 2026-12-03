package billing

import (
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
)

// Limit is a metered limit: what it counts, its capacity and window. A
// customer holds it while granted its key, as every customer, a trust tier
// or a product's entitlements grant keys.
type Limit struct {
	Key       string             `json:"key"`
	Meter     string             `json:"meter"`
	Unit      string             `json:"unit"`
	Capacity  int64              `json:"capacity,string"`
	Reset     catalog.LimitReset `json:"reset"`
	Overrun   catalog.Overrun    `json:"overrun"`
	Revision  int64              `json:"revision"`
	CreatedAt time.Time          `json:"created_at"`
	UpdatedAt time.Time          `json:"updated_at"`
}

// SetLimitParams declares a limit. Meter names a catalog meter or
// rated-spend. Overrun defaults to require_estimate.
type SetLimitParams struct {
	Meter            string             `json:"meter"`
	Unit             string             `json:"unit,omitempty"`
	Capacity         int64              `json:"capacity,string"`
	Reset            catalog.LimitReset `json:"reset"`
	Overrun          catalog.Overrun    `json:"overrun,omitempty"`
	ExpectedRevision *int64             `json:"expected_revision,omitempty"`
}

// CustomerLimitListParams names the customer whose limits are listed.
type CustomerLimitListParams struct {
	CustomerID CustomerID `form:"customer_id"`
}

// CustomerLimit is where one customer stands on one limit in its current
// window: on each named meter and reset, the limit with the largest capacity
// it holds, each rated-spend limit it holds, and its balance in each
// currency. Capacity is the limit's (the balance plus any credit line), Used
// is settled usage and consumptions (for balance, what is owed, pending and
// accrued) and Held is what live gates' usage holds claim.
// Remaining is Capacity - Used - Held and may be negative. A window not yet
// opened (a session or first-use window before its first use), a rate limit
// and a lifetime limit have no WindowStartsAt; ResetsAt is null when nothing
// will refill.
type CustomerLimit struct {
	CustomerID     CustomerID `json:"customer_id"`
	Limit          string     `json:"limit"`
	Meter          string     `json:"meter"`
	Unit           string     `json:"unit"`
	Capacity       int64      `json:"capacity,string"`
	Used           int64      `json:"used,string"`
	Held           int64      `json:"held,string"`
	Remaining      int64      `json:"remaining,string"`
	WindowStartsAt *time.Time `json:"window_starts_at"`
	ResetsAt       *time.Time `json:"resets_at"`
}

// ResetCustomerLimitParams restarts the customer's current calendar window
// of a limit now. SourceID makes a retry replay the reset; Reason (1 to 500
// characters) is why, kept in the staff action audit with who asked.
type ResetCustomerLimitParams struct {
	Limit    string `json:"limit"`
	SourceID string `json:"source_id"`
	Reason   string `json:"reason"`
}

// DenyCode is why a request was not admitted.
type DenyCode string

const (
	// DenyLimitReached: the request does not fit a limit. The refusal names
	// the limit and when it resets.
	DenyLimitReached DenyCode = "limit_reached"
	// DenyInsufficientBalance: the prepaid balance does not cover the request.
	DenyInsufficientBalance DenyCode = "insufficient_balance"
	// DenyInsufficientCredit: the request does not fit the credit line.
	DenyInsufficientCredit DenyCode = "insufficient_credit"
	// DenyOutstandingCapReached: unpaid arrears have reached the customer's
	// credit line.
	DenyOutstandingCapReached DenyCode = "outstanding_cap_reached"
	// DenyDelinquentUnpaidInvoice: a debt has outlived the merchant's grace
	// window.
	DenyDelinquentUnpaidInvoice DenyCode = "delinquent_unpaid_invoice"
	// DenyDelegatedSpendNotAllowed: only the customer's own credential spends
	// its balance, not a delegated invoker.
	DenyDelegatedSpendNotAllowed DenyCode = "delegated_spend_not_allowed"
	// DenyFailureRateLimited: a delegated invoker's wasted spend passed its
	// cutoff.
	DenyFailureRateLimited DenyCode = "failure_rate_limited"
	// DenyAllowanceNotGranted: the customer holds no limit on a meter a
	// limit counts.
	DenyAllowanceNotGranted DenyCode = "allowance_not_granted"
)

// Refusal is why a request was not admitted: the deny code, the limit it
// names and when that limit resets, and when to retry.
type Refusal struct {
	DenyCode          DenyCode   `json:"deny_code"`
	Limit             *string    `json:"limit"`
	ResetsAt          *time.Time `json:"resets_at"`
	RetryAfterSeconds *int64     `json:"retry_after_seconds"`
}

// ConsumptionID names one exact consumption: csm_ on the wire.
type ConsumptionID uuid.UUID

const consumptionIDPrefix = "csm_"

func ParseConsumptionID(s string) (ConsumptionID, error) {
	u, err := parsePrefixedID("consumption", consumptionIDPrefix, s)
	return ConsumptionID(u), err
}
func (id ConsumptionID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id ConsumptionID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id ConsumptionID) String() string  { return formatPrefixedID(consumptionIDPrefix, uuid.UUID(id)) }
func (id ConsumptionID) MarshalText() ([]byte, error) {
	return []byte(id.String()), nil
}
func (id *ConsumptionID) UnmarshalText(text []byte) error {
	parsed, err := ParseConsumptionID(string(text))
	*id = parsed
	return err
}

// ConsumeParams takes Quantity units (1 when zero) of a named meter from the
// customer's limits on it, exactly: for an action rare enough to decide one
// at a time, such as a vote. A meter a metered price prices is refused
// (CodeMeterPriced): its usage goes through a Gate.
type ConsumeParams struct {
	CustomerID CustomerID `json:"customer_id"`
	Meter      string     `json:"meter"`
	Quantity   int64      `json:"quantity,string"`
}

// Consumption is one exact consumption, or its refusal: Refusal is
// limit_reached (a line it does not fit, with its reset) or
// allowance_not_granted (no line on the meter), and then ID is empty and
// nothing was taken. Limits are the customer's lines on the meter after it,
// or as they refused it; a reversal that could not read them answers them
// empty (the reversal stands).
type Consumption struct {
	ID         ConsumptionID   `json:"id"`
	CustomerID CustomerID      `json:"customer_id"`
	Meter      string          `json:"meter"`
	Quantity   int64           `json:"quantity,string"`
	Limits     []CustomerLimit `json:"limits"`
	Refusal    *Refusal        `json:"refusal"`
	ConsumedAt *time.Time      `json:"consumed_at"`
	ReversedAt *time.Time      `json:"reversed_at"`
}
