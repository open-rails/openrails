package billing

import (
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
)

// Allowance is a metered entitlement: what spends it, and how much each
// customer gets per usage period. With Meter, a plain Amount counts the
// meter's units (on rated-spend, a real-currency amount caps spend); without
// one, an Amount in a declared unit ("10 CREDITS") is credit. Every customer
// gets Amount; Levels raise it, the last one the customer qualifies for
// winning, never a sum. At a reset what is left carries over within
// MinRolloverAmount and MaxRolloverAmount; an overspend carries over only
// with PreserveOverageAtReset. A null UsagePeriod never resets. Amounts are
// written in major units, as the catalog document writes them.
type Allowance struct {
	Key                    string                   `json:"key"`
	Meter                  *string                  `json:"meter"`
	Amount                 catalog.AllowanceAmount  `json:"amount"`
	Levels                 []catalog.AllowanceLevel `json:"levels"`
	UsagePeriod            *catalog.UsagePeriod     `json:"usage_period"`
	Overage                catalog.Overage          `json:"overage"`
	Overrun                catalog.Overrun          `json:"overrun"`
	MaxRolloverAmount      catalog.AllowanceAmount  `json:"max_rollover_amount"`
	MinRolloverAmount      catalog.AllowanceAmount  `json:"min_rollover_amount"`
	PreserveOverageAtReset bool                     `json:"preserve_overage_at_reset"`
	Revision               int64                    `json:"revision"`
	CreatedAt              time.Time                `json:"created_at"`
	UpdatedAt              time.Time                `json:"updated_at"`
}

// SetAllowanceParams declares an allowance whole, as the catalog document
// does. Meter names a catalog meter or rated-spend; none, with an amount in a
// declared unit, is credit. Overage defaults to refuse, Overrun to
// require_estimate and the rollover amounts to 0.
type SetAllowanceParams struct {
	Meter                  string                   `json:"meter,omitempty"`
	Amount                 catalog.AllowanceAmount  `json:"amount"`
	Levels                 []catalog.AllowanceLevel `json:"levels,omitempty"`
	UsagePeriod            *catalog.UsagePeriod     `json:"usage_period,omitempty"`
	Overage                catalog.Overage          `json:"overage,omitempty"`
	Overrun                catalog.Overrun          `json:"overrun,omitempty"`
	MaxRolloverAmount      catalog.AllowanceAmount  `json:"max_rollover_amount,omitempty"`
	MinRolloverAmount      catalog.AllowanceAmount  `json:"min_rollover_amount,omitempty"`
	PreserveOverageAtReset bool                     `json:"preserve_overage_at_reset,omitempty"`
	ExpectedRevision       *int64                   `json:"expected_revision,omitempty"`
}

// CustomerAllowanceListParams names the customer whose allowances are listed.
type CustomerAllowanceListParams struct {
	CustomerID CustomerID `form:"customer_id"`
}

// CustomerAllowance is where one customer stands on one allowance in its
// current window, at the amount its levels give it (one at 0 is listed: it
// refuses what it counts), and its balance in each currency. For
// a balance that refills, Capacity is the most a refill leaves it and
// Remaining its balance less Held; for a counter or rated-spend allowance,
// Capacity is the amount (for balance, the balance plus any credit line)
// and Used what usage took (for balance, what is owed, pending and
// accrued: in a real currency, which no wallet holds, a posting moves usage
// from pending to owed and Used stays). A balance line is listed for each
// wallet, each real currency the customer has an account in, and each unit
// it uses or can buy on account. Unit is a currency allowance's currency, else its meter's
// name. Held is what live gates' usage holds claim. Remaining is Capacity -
// Used - Held and may be negative. A first-use window before its first use,
// a rate allowance and one that never resets have no WindowStartsAt;
// ResetsAt is null when nothing will refill.
type CustomerAllowance struct {
	CustomerID     CustomerID `json:"customer_id"`
	Allowance      string     `json:"allowance"`
	Meter          string     `json:"meter"`
	Unit           string     `json:"unit"`
	Capacity       int64      `json:"capacity,string"`
	Used           int64      `json:"used,string"`
	Held           int64      `json:"held,string"`
	Remaining      int64      `json:"remaining,string"`
	WindowStartsAt *time.Time `json:"window_starts_at"`
	ResetsAt       *time.Time `json:"resets_at"`
}

// RefillCustomerAllowanceParams refills the customer's allowance now: to
// its amount, or with rollover by one refill; a first-use window, or one
// that never resets, restarts now. SourceID makes a retry
// replay the refill; Reason (1 to 500 characters) is why, kept in the staff
// action audit with who asked.
type RefillCustomerAllowanceParams struct {
	Allowance string `json:"allowance"`
	SourceID  string `json:"source_id"`
	Reason    string `json:"reason"`
}

// DenyCode is why a request was not admitted.
type DenyCode string

const (
	// DenyAllowanceExhausted: the request does not fit an allowance. The
	// refusal names the allowance and when it resets.
	DenyAllowanceExhausted DenyCode = "allowance_exhausted"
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
	// DenyAllowanceNotGranted: an allowance counts the meter and gives the
	// customer none (its amount is 0 for it).
	DenyAllowanceNotGranted DenyCode = "allowance_not_granted"
)

// Refusal is why a request was not admitted: the deny code, the allowance
// it names and when that allowance resets, and when to retry.
type Refusal struct {
	DenyCode          DenyCode   `json:"deny_code"`
	Allowance         *string    `json:"allowance"`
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
// Refusal is allowance_exhausted (a line it does not fit, with its reset) or
// allowance_not_granted (no line on a meter it reads), and then ID is empty
// and nothing was taken. Units are what it takes of each meter reading its
// event type, from each meter's metered entitlement balance and rate allowances.
// Allowances are the customer's lines on those meters after it, or as they
// refused it; a reversal that could not read them answers them empty (the
// reversal stands). A reversal gives units back to a balance only while the
// window they were taken in lasts.
type Consumption struct {
	ID         ConsumptionID       `json:"id"`
	CustomerID CustomerID          `json:"customer_id"`
	Units      map[string]int64    `json:"units"`
	Allowances []CustomerAllowance `json:"allowances"`
	Refusal    *Refusal            `json:"refusal"`
	ConsumedAt *time.Time          `json:"consumed_at"`
	ReversedAt *time.Time          `json:"reversed_at"`
}
