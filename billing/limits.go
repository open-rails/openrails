package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// Limit is a metered usage allowance and window granted by a product or a customer tier.
type Limit struct {
	Key        string             `json:"key"`
	ProductID  *ProductID         `json:"product_id,omitempty"`
	ProductKey string             `json:"product,omitempty"`
	Tier       string             `json:"tier,omitempty"`
	Meter      string             `json:"meter"`
	Unit       string             `json:"unit"`
	Capacity   int64              `json:"capacity,string"`
	Reset      catalog.LimitReset `json:"reset"`
	Overrun    catalog.Overrun    `json:"overrun"`
	Revision   int64              `json:"revision"`
	CreatedAt  time.Time          `json:"created_at"`
	UpdatedAt  time.Time          `json:"updated_at"`
}

// SetLimitParams declares an allowance for a product or a tier. Meter names
// a catalog meter or rated-spend. Overrun defaults to require_estimate.
type SetLimitParams struct {
	Product          string             `json:"product,omitempty"`
	Tier             string             `json:"tier,omitempty"`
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
// window. Capacity is the catalog allowance, Used is settled usage and
// Held is what live gates' usage holds claim.
// Remaining is Capacity - Used - Held and may be negative. A window not yet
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
)

// Refusal is why a request was not admitted: the deny code, the limit it
// names and when that limit resets, and when to retry.
type Refusal struct {
	DenyCode          DenyCode   `json:"deny_code"`
	Limit             *string    `json:"limit"`
	ResetsAt          *time.Time `json:"resets_at"`
	RetryAfterSeconds *int64     `json:"retry_after_seconds"`
}
