package billing

import (
	"time"
)

// Customer is one merchant-scoped billing record. Its ID is the host's stable
// subject UUID; the same UUID under another merchant is a different customer.
// Contact comes from the merchant's directory, null when it holds none. Each
// growing list (subscriptions, payments, cards, entitlements, product access)
// is its own paginated route.
type Customer struct {
	ID         CustomerID       `json:"id"`
	Contact    *CustomerContact `json:"contact"`
	CreatedAt  time.Time        `json:"created_at"`
	LastSeenAt time.Time        `json:"last_seen_at"`
	Settings   CustomerSettings `json:"settings"`
	// Balances are the currencies the customer holds money, settings or debt in.
	Balances []Balance `json:"balances"`
	// DefaultPaymentMethods are the customer's default card per currency:
	// it pays the currency's invoices and every subscription in it without
	// its own card. A currency without one is absent.
	DefaultPaymentMethods []DefaultPaymentMethod `json:"default_payment_methods"`
	// TrustLevels are its effective trust tier in each currency it holds an
	// explicit level in, has paid in, or the merchant's trust_tiers name;
	// in any other it is the default tier, free.
	TrustLevels []EffectiveTrustLevel `json:"trust_levels"`
}

// CustomerContact is how to reach a customer, as the merchant's directory
// holds it: read live from the host's directory (Deps.UserInfo) and, for a
// customer it does not name, from the copy OpenRails keeps: what the merchant
// declared in its import, and without a live directory what its SCIM
// provisioning and verified access tokens keep. Active and SyncedAt describe
// that copy and are null for a live read.
type CustomerContact struct {
	Email    *string `json:"email"`
	Name     *string `json:"name"`
	Username *string `json:"username"`
	// Active is the directory's SCIM active flag, shown and never enforced:
	// the host's auth decides who signs in.
	Active *bool `json:"active"`
	// SyncedAt is when the copy last changed.
	SyncedAt *time.Time `json:"synced_at"`
}

// CustomerAccount is the signed-in customer's own summary (GET /v1/me): per
// currency its balance, its default card and the low-balance line it is told
// at.
type CustomerAccount struct {
	ID                    CustomerID                `json:"id"`
	Balances              []Balance                 `json:"balances"`
	DefaultPaymentMethods []DefaultPaymentMethod    `json:"default_payment_methods"`
	LowBalanceLines       []EffectiveLowBalanceLine `json:"low_balance_lines"`
}

// CustomerListParams lists customers, newest first. Search instead lists the
// customers whose email, username or name contains it, or whose id it is or
// begins with (four or more hex digits): at most limit, in one page, the one
// whose id it is or the newest whose id begins with it, then those whose
// username or email it is, then newest first; a search 1,000 or more people of
// a directory match, of a merchant with more than 5,000 customers, is refused
// (invalid_param search) unless it finds limit of them. IDs instead reads 1 to
// MaxBatchItems named customers in one page; unknown ones are absent. Members
// keeps the customers holding access now: a live window of a product (a
// subscription period or its renewal grace, a grant or a purchase).
type CustomerListParams struct {
	Search  string       `form:"search"`
	IDs     []CustomerID `form:"ids,comma"`
	Members bool         `form:"members"`
	PageRequest
}
