package billing

import (
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
)

// Limit is a metered limit: what it counts, its capacity and window. A
// customer holds it while granted its key, as every customer, a trust tier
// or a product's entitlements grant keys. On a named meter it is a metered
// entitlement refilled with Capacity each window (with Rollover, added up to
// MaxBalance), or a rate limit (a rolling or rate reset); on rated-spend a
// cap on what usage cost. Capacity and MaxBalance count micro-units of a
// named meter's unit (catalog.Unit to a unit), native units of a currency.
type Limit struct {
	Key        string             `json:"key"`
	Meter      string             `json:"meter"`
	Unit       string             `json:"unit"`
	Capacity   int64              `json:"capacity,string"`
	Reset      catalog.LimitReset `json:"reset"`
	Overrun    catalog.Overrun    `json:"overrun"`
	Rollover   bool               `json:"rollover"`
	MaxBalance *int64             `json:"max_balance,string"`
	Revision   int64              `json:"revision"`
	CreatedAt  time.Time          `json:"created_at"`
	UpdatedAt  time.Time          `json:"updated_at"`
}

// SetLimitParams declares a limit. Meter names a catalog meter or
// rated-spend. Overrun defaults to require_estimate. Rollover and
// MaxBalance are declared together, on a metered entitlement. Capacity and
// MaxBalance count as Limit's do: a named meter's at most MaxUsageValue.
type SetLimitParams struct {
	Meter            string             `json:"meter"`
	Unit             string             `json:"unit,omitempty"`
	Capacity         int64              `json:"capacity,string"`
	Reset            catalog.LimitReset `json:"reset"`
	Overrun          catalog.Overrun    `json:"overrun,omitempty"`
	Rollover         bool               `json:"rollover,omitempty"`
	MaxBalance       *int64             `json:"max_balance,omitempty,string"`
	ExpectedRevision *int64             `json:"expected_revision,omitempty"`
}

// CustomerLimitListParams names the customer whose limits are listed.
type CustomerLimitListParams struct {
	CustomerID CustomerID `form:"customer_id"`
}

// CustomerLimit is where one customer stands on one limit in its current
// window: on each named meter the metered entitlement that applies (the
// largest it holds) and each rate limit's largest, each rated-spend limit it
// holds, and its balance in each currency. For a metered entitlement,
// Capacity is the most a refill leaves it and Remaining its balance less
// Held; for a rate or rated-spend limit, Capacity is the limit's (for
// balance, the balance plus any credit line) and Used what usage took (for
// balance, what is owed, pending and accrued). Held is what live gates'
// usage holds claim. Remaining is Capacity - Used - Held and may be
// negative. Each counts in Unit: micro-units of a named meter's unit, native
// units of a currency. A window not yet opened (a session or first-use
// window before its first use), a rate limit and a lifetime limit have no
// WindowStartsAt; ResetsAt is null when nothing will refill.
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

// ResetCustomerLimitParams refills the customer's metered entitlement on
// Limit's meter now: to its capacity, or with rollover by one refill; a
// first-use, session or lifetime window restarts now. SourceID makes a retry
// replay the refill; Reason (1 to 500 characters) is why, kept in the staff
// action audit with who asked.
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

// Consumption is one strict admission (AdmitParams.Strict), or its refusal:
// Refusal is limit_reached (a line it does not fit, with its reset) or
// allowance_not_granted (no line on a meter it reads), and then ID is empty
// and nothing was taken. Units are what it takes of each meter reading its
// event type, in micro-units, from each meter's metered entitlement balance
// and rate limits.
// Limits are the customer's lines on those meters after it, or as they
// refused it; a reversal that could not read them answers them empty (the
// reversal stands). A reversal gives units back to a balance only while the
// window they were taken in lasts.
type Consumption struct {
	ID         ConsumptionID    `json:"id"`
	CustomerID CustomerID       `json:"customer_id"`
	Units      map[string]int64 `json:"units"`
	Limits     []CustomerLimit  `json:"limits"`
	Refusal    *Refusal         `json:"refusal"`
	ConsumedAt *time.Time       `json:"consumed_at"`
	ReversedAt *time.Time       `json:"reversed_at"`
}
