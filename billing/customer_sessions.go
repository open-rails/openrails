package billing

import "time"

// CustomerSessionScope bounds which /v1/me/* operations a short-lived browser
// customer session may invoke.
type CustomerSessionScope string

const (
	// CustomerSessionScopePortal grants self-service account, subscription,
	// invoice, payment method, mandate, wallet, usage, allowance, and
	// entitlement operations under /v1/me/*.
	CustomerSessionScopePortal CustomerSessionScope = "portal"
	// CustomerSessionScopeCheckout grants checkout, payment method, and
	// invoice payment operations under /v1/me/*.
	CustomerSessionScopeCheckout CustomerSessionScope = "checkout"
	// CustomerSessionScopeReadOnly grants GET/HEAD reads under /v1/me/* only
	// and cannot be combined with other scopes.
	CustomerSessionScopeReadOnly CustomerSessionScope = "read_only"
)

// Customer session lifetime bounds in seconds (fixed, non-sliding).
const (
	DefaultCustomerSessionTTLSeconds = 1800
	MinCustomerSessionTTLSeconds     = 60
	MaxCustomerSessionTTLSeconds     = 3600
)

// CreateCustomerSessionParams creates a short-lived opaque browser session
// (csess_) for one existing customer. Scopes default to ["portal", "checkout"]
// and ExpiresInSeconds defaults to 1800 (min 60, max 3600).
type CreateCustomerSessionParams struct {
	CustomerID       CustomerID             `json:"customer_id"`
	Scopes           []CustomerSessionScope `json:"scopes,omitempty"`
	ExpiresInSeconds *int                   `json:"expires_in_seconds,omitempty"`
}

// CustomerSession is a newly minted short-lived browser session. ClientSecret
// is returned only on create and is never retrievable again.
type CustomerSession struct {
	ID           CustomerSessionID      `json:"id"`
	CustomerID   CustomerID             `json:"customer_id"`
	ClientSecret string                 `json:"client_secret"`
	Scopes       []CustomerSessionScope `json:"scopes"`
	ExpiresAt    time.Time              `json:"expires_at"`
	CreatedAt    time.Time              `json:"created_at"`
}
