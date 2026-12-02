package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// Limit is one product's usage allowance and its counting window.
type Limit struct {
	Key        string             `json:"key"`
	ProductID  ProductID          `json:"product_id"`
	ProductKey string             `json:"product"`
	Meter      *string            `json:"meter"`
	Unit       string             `json:"unit"`
	Capacity   int64              `json:"capacity,string"`
	Reset      catalog.LimitReset `json:"reset"`
	Overrun    catalog.Overrun    `json:"overrun"`
	Revision   int64              `json:"revision"`
	CreatedAt  time.Time          `json:"created_at"`
	UpdatedAt  time.Time          `json:"updated_at"`
}

// SetLimitParams declares a product allowance. Overrun defaults to
// require_estimate. A currency unit takes no meter.
type SetLimitParams struct {
	Product          string             `json:"product"`
	Meter            string             `json:"meter,omitempty"`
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
// window. Capacity is the product allowance or override plus adjustments.
// On the server Used is settled usage. For balance Held counts pending usage
// and running accrual. A gate's local view adds captured usage to Used and
// open work to Held. Remaining is Capacity - Used - Held and may be negative.
// A window not yet
// opened (a session or first-use window before its first use), a rate limit
// and a lifetime limit have no WindowStartsAt; ResetsAt is null when nothing
// will refill.
type CustomerLimit struct {
	CustomerID     CustomerID `json:"customer_id"`
	Limit          string     `json:"limit"`
	Unit           string     `json:"unit"`
	Capacity       int64      `json:"capacity,string"`
	Used           int64      `json:"used,string"`
	Held           int64      `json:"held,string"`
	Remaining      int64      `json:"remaining,string"`
	WindowStartsAt *time.Time `json:"window_starts_at"`
	ResetsAt       *time.Time `json:"resets_at"`
}

// LimitOverride is a customer's own capacity for a limit, in place of what
// its products give. Inherit clears the override; capacity zero without
// Inherit gives the customer none.
type LimitOverride struct {
	Inherit  bool   `json:"inherit,omitempty"`
	Limit    string `json:"limit"`
	Capacity int64  `json:"capacity,string"`
}

// AdjustCustomerLimitParams adds Amount (negative takes away) to the capacity of
// the customer's current window of Limit only; the next window starts from
// the product's allowance again. It opens a session or first-use window not
// yet open. A rate limit takes no adjustment. SourceID identifies the
// adjustment per customer for 61 days: a retry with the same terms answers
// the customer's line without adding again, one with another limit or
// amount is ErrIdempotencyKeyReused.
type AdjustCustomerLimitParams struct {
	Limit    string `json:"limit"`
	Amount   int64  `json:"amount,string"`
	SourceID string `json:"source_id"`
}

// ResetCustomerLimitParams starts a new counting boundary in the customer's
// current calendar window. SourceID makes an identical retry idempotent.
type ResetCustomerLimitParams struct {
	Limit    string `json:"limit"`
	SourceID string `json:"source_id"`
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
	// DenyBudgetExceeded: a spend-cap window is full.
	DenyBudgetExceeded DenyCode = "budget_exceeded"
	// DenyDelegatedSpendNotAllowed: only the customer's own credential spends
	// its balance, not a delegated invoker.
	DenyDelegatedSpendNotAllowed DenyCode = "delegated_spend_not_allowed"
	// DenyFailureRateLimited: a delegated invoker's wasted spend passed its
	// cutoff.
	DenyFailureRateLimited DenyCode = "failure_rate_limited"
)

// Refusal is why a request was not admitted: the deny code, the limit it
// names and when that limit resets, and when to retry.
type Refusal struct {
	DenyCode          DenyCode   `json:"deny_code"`
	Limit             *string    `json:"limit"`
	ResetsAt          *time.Time `json:"resets_at"`
	RetryAfterSeconds *int64     `json:"retry_after_seconds"`
}
