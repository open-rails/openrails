package network

import "github.com/open-rails/authkit/auth"

// Deps supplies the vendor-neutral ports required when
// billing.Config.Network.Enabled is true. All fields are ignored when Network
// is disabled.
type Deps struct {
	// Auth authenticates network profile callers on /v1/network/* routes.
	// Required when Config.Network.Enabled is true.
	Auth auth.Authenticator
	// Vault abstracts cross-merchant payment-method custody and merchant-scoped
	// checkout authorization. Required to save or charge network payment methods.
	Vault VaultProvider
	// Terms optionally verifies terms acceptance before linking a profile or
	// saving a network payment method.
	Terms TermsGate
}
