package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// Customer is one merchant-scoped billing record. Its ID is the host's stable
// subject UUID; the same UUID under another merchant is a different customer.
// Contact comes from the merchant's directory, null when it holds none. Each
// growing list (subscriptions, payments, cards, entitlements, product access)
// is its own paginated route.
type Customer struct {
	ID CustomerID `json:"id"`
	// Key is the merchant's own identifier for the customer, which usage and
	// usage reads may name it by; null without one (UpdateCustomerParams.Key).
	Key       *string          `json:"key"`
	Contact   *CustomerContact `json:"contact"`
	CreatedAt time.Time        `json:"created_at"`
	Settings  CustomerSettings `json:"settings"`
	// CreditBalances are the currencies the customer holds credit, settings or debt
	// in, each with what it owes there.
	CreditBalances []CreditBalance `json:"credit_balances"`
	// DefaultPaymentMethodID is the customer's default card: it pays their
	// usage invoices in every fiat currency and every card subscription
	// without its own card. Null without one.
	DefaultPaymentMethodID *PaymentMethodID `json:"default_payment_method_id"`
	// DefaultAddressID is the customer's default saved address. Null without one.
	DefaultAddressID *AddressID `json:"default_address_id"`
	// PaymentSummaries are read-only lifetime payment totals in each currency
	// the customer has settled payments or reversals in, ordered by currency.
	PaymentSummaries []CustomerPaymentSummary `json:"payment_summaries"`
	// TaxAddress is the customer's stored jurisdiction for tax calculation.
	TaxAddress *TaxAddress `json:"tax_address"`
	// TaxID is the customer's stored tax identifier (e.g. EU VAT ID).
	TaxID *TaxID `json:"tax_id"`
	// TaxExempt is the customer's tax exemption posture: none, exempt, or reverse.
	TaxExempt TaxExempt `json:"tax_exempt"`
}

// CustomerPaymentSummary is read-only lifetime payment history in one
// currency, computed from settled receipts net of succeeded refunds and
// chargebacks.
type CustomerPaymentSummary struct {
	Currency      catalog.Currency `json:"currency"`
	NetPaidAmount catalog.Decimal  `json:"net_paid_amount"`
	FirstPaidAt   *time.Time       `json:"first_paid_at"`
}

// CustomerContact is how to reach a customer, as the merchant's directory
// holds it: read live from the host's directory (Deps.UserInfo) and, for a
// customer it does not name, from the copy OpenRails keeps: what the merchant
// declared in its import, and without a live directory what verified access
// tokens claimed. SyncedAt describes that copy and is null for a live read.
type CustomerContact struct {
	Email    *string `json:"email"`
	Name     *string `json:"name"`
	Username *string `json:"username"`
	// SyncedAt is when the copy last changed.
	SyncedAt *time.Time `json:"synced_at"`
}

// CustomerAccount is the signed-in customer's own summary (GET /v1/me): its
// default card, and per currency its credit balance and the low-balance line it is
// told at.
type CustomerAccount struct {
	ID                     CustomerID                `json:"id"`
	CreditBalances         []CreditBalance           `json:"credit_balances"`
	DefaultPaymentMethodID *PaymentMethodID          `json:"default_payment_method_id"`
	DefaultAddressID       *AddressID                `json:"default_address_id"`
	LowBalanceLines        []EffectiveLowBalanceLine `json:"low_balance_lines"`
}

// CustomerListParams lists customers, newest first. Search instead lists the
// customers whose email, username or name contains it, or whose id it is or
// begins with (four or more hex digits): at most limit, in one page, the one
// whose id it is or the newest whose id begins with it, then those whose
// username or email it is, then newest first. A search that exhausts its work
// budget before finding enough eligible customers is refused (invalid_param
// search). IDs instead reads 1 to
// MaxBatchItems named customers in one page; unknown ones are absent. Members
// keeps the customers holding access now: a live window of a product (a
// subscription period or its renewal grace, a grant or a purchase).
type CustomerListParams struct {
	Search  string       `form:"search"`
	IDs     []CustomerID `form:"ids,comma"`
	Members bool         `form:"members"`
	PageRequest
}

// DeleteCustomerParams supplies evidence for a customer's account erasure.
type DeleteCustomerParams struct {
	// Emails are addresses the caller has verified belong to this customer.
	Emails []string `json:"emails,omitempty"`
}

// CustomerErasureState describes whether the customer's core erasure can be acted on.
type CustomerErasureState string

const (
	CustomerErasureHeld      CustomerErasureState = "held"
	CustomerErasureCommitted CustomerErasureState = "committed"
)

// CustomerErasureResult is the receipt for a customer erasure. Committed means
// the core scrub is complete or there was no customer or evidence to erase.
type CustomerErasureResult struct {
	CustomerID CustomerID           `json:"customer_id"`
	ErasureID  string               `json:"erasure_id,omitempty"`
	State      CustomerErasureState `json:"state"`
}
