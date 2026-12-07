// Package network defines the opt-in deployment-global customer profile domain
// ("Shop Pay" model) and its vendor-neutral ports.
//
// Normal OpenRails deployments strictly firewall every customer inside its
// merchant (billing.customers(merchant_id, id)). When deployment-global
// profiles are explicitly enabled, shared profile records, address books,
// vaulted payment methods, and per-merchant customer links live in a
// physically separate sibling schema (<schema>_network) and in this isolated
// package, with zero imports from internal/modules/* and zero cross-schema
// foreign keys into billing.*.
package network

import "strings"

const (
	// DefaultSchema is the default PostgreSQL schema for network tables when
	// the core billing schema is "billing" (matching billing_river).
	DefaultSchema string = "billing_network"

	// MaxAddressesPerProfile bounds the number of saved addresses a claimed
	// network profile may hold.
	MaxAddressesPerProfile = 50
)

// SchemaName returns the sibling network schema name for a core billing schema
// (e.g. "billing" -> "billing_network"). An empty base schema defaults to
// DefaultSchema.
func SchemaName(baseSchema string) string {
	base := strings.TrimSpace(baseSchema)
	if base == "" {
		return DefaultSchema
	}
	return base + "_network"
}

// ProfileStatus describes the lifecycle state of a network profile.
type ProfileStatus string

const (
	ProfileStatusActive   ProfileStatus = "active"
	ProfileStatusDeleting ProfileStatus = "deleting"
	ProfileStatusDeleted  ProfileStatus = "deleted"
)

// Valid reports whether s is a defined ProfileStatus.
func (s ProfileStatus) Valid() bool {
	switch s {
	case ProfileStatusActive, ProfileStatusDeleting, ProfileStatusDeleted:
		return true
	default:
		return false
	}
}

// PaymentMethodStatus describes the lifecycle state of a saved network payment method.
type PaymentMethodStatus string

const (
	PaymentMethodStatusActive   PaymentMethodStatus = "active"
	PaymentMethodStatusRemoving PaymentMethodStatus = "removing"
	PaymentMethodStatusRemoved  PaymentMethodStatus = "removed"
)

// Valid reports whether s is a defined PaymentMethodStatus.
func (s PaymentMethodStatus) Valid() bool {
	switch s {
	case PaymentMethodStatusActive, PaymentMethodStatusRemoving, PaymentMethodStatusRemoved:
		return true
	default:
		return false
	}
}

// LinkMethod records how a network profile consented to link with a merchant.
type LinkMethod string

const (
	LinkMethodCheckout LinkMethod = "checkout"
	LinkMethodConnect  LinkMethod = "connect"
	LinkMethodSignIn   LinkMethod = "sign_in"
)

// Valid reports whether m is a defined LinkMethod.
func (m LinkMethod) Valid() bool {
	switch m {
	case LinkMethodCheckout, LinkMethodConnect, LinkMethodSignIn:
		return true
	default:
		return false
	}
}

// LinkStatus describes whether a profile-to-merchant customer link is active.
type LinkStatus string

const (
	LinkStatusActive  LinkStatus = "active"
	LinkStatusRevoked LinkStatus = "revoked"
)

// Valid reports whether s is a defined LinkStatus.
func (s LinkStatus) Valid() bool {
	switch s {
	case LinkStatusActive, LinkStatusRevoked:
		return true
	default:
		return false
	}
}

// LinkRevokedBy records why a profile-to-merchant customer link was revoked.
type LinkRevokedBy string

const (
	LinkRevokedByCustomer       LinkRevokedBy = "customer"
	LinkRevokedByAccountDeleted LinkRevokedBy = "account_deleted"
	LinkRevokedByMerchantLeft   LinkRevokedBy = "merchant_left"
	LinkRevokedByMerchantErased LinkRevokedBy = "merchant_erased"
)

// Valid reports whether r is a defined LinkRevokedBy reason.
func (r LinkRevokedBy) Valid() bool {
	switch r {
	case LinkRevokedByCustomer, LinkRevokedByAccountDeleted, LinkRevokedByMerchantLeft, LinkRevokedByMerchantErased:
		return true
	default:
		return false
	}
}
