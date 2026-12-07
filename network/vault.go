package network

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
)

// VaultProvider abstracts cross-merchant payment-method custody and
// merchant-scoped checkout authorization without coupling to any concrete
// vault or payment processor.
type VaultProvider interface {
	// Namespace identifies the logical vault namespace storing network tokens.
	Namespace() string
	// AuthorizeCheckout issues a merchant-scoped payment token for one checkout
	// using a saved network payment method.
	AuthorizeCheckout(ctx context.Context, req AuthorizeCheckoutRequest) (AuthorizeCheckoutResult, error)
	// RemoveMethod permanently deletes the stored vault token for a network
	// payment method. Implementations should treat an already-missing token as
	// succeeded so card removal and GDPR purge are idempotent.
	RemoveMethod(ctx context.Context, req RemoveMethodRequest) error
}

// AuthorizeCheckoutRequest asks a VaultProvider to authorize a saved network
// payment method for one merchant checkout.
type AuthorizeCheckoutRequest struct {
	ProfileID       ProfileID
	PaymentMethodID PaymentMethodID
	VaultNamespace  string
	VaultTokenRef   string
	MerchantID      billing.MerchantID
	CustomerID      billing.CustomerID
	Reusable        bool
	IdempotencyKey  string
}

func (AuthorizeCheckoutRequest) String() string   { return "[private network vault checkout request]" }
func (AuthorizeCheckoutRequest) GoString() string { return "[private network vault checkout request]" }

// AuthorizeCheckoutResult is the merchant-scoped payment authority produced by
// a VaultProvider for one checkout.
type AuthorizeCheckoutResult struct {
	Token          string
	VaultNamespace string
	ExpiresAt      *time.Time
}

func (AuthorizeCheckoutResult) String() string   { return "[private network vault checkout result]" }
func (AuthorizeCheckoutResult) GoString() string { return "[private network vault checkout result]" }

// RemoveMethodRequest asks a VaultProvider to delete a stored network card token.
type RemoveMethodRequest struct {
	ProfileID       ProfileID
	PaymentMethodID PaymentMethodID
	VaultNamespace  string
	VaultTokenRef   string
}

func (RemoveMethodRequest) String() string   { return "[private network vault remove request]" }
func (RemoveMethodRequest) GoString() string { return "[private network vault remove request]" }

// Actor identifies an authenticated network identity for terms verification.
type Actor struct {
	Issuer    string
	TenantID  uuid.UUID
	Subject   uuid.UUID
	ProfileID ProfileID
}

// TermsGate checks whether an actor has accepted a required terms version.
type TermsGate interface {
	Accepted(ctx context.Context, actor Actor, version string) (bool, error)
}
