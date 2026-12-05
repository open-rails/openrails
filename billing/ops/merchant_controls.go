package ops

import (
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// ProviderWrites is how much OpenRails writes to a merchant's providers.
type ProviderWrites string

const (
	// ProviderWritesFull: every provider write, charges, refunds and
	// cancellations included.
	ProviderWritesFull ProviderWrites = "full"
	// ProviderWritesLimited: what a person asks for runs; what the system
	// initiates (renewals, retries, proactive deletes) waits.
	ProviderWritesLimited ProviderWrites = "limited"
	// ProviderWritesReadOnly: nothing reaches a provider.
	ProviderWritesReadOnly ProviderWrites = "readonly"
)

// MerchantControls are a merchant's operator controls. A new merchant is
// readonly, its rebills held, its destructive actions disarmed and its
// catalog from a file until an operator changes them.
type MerchantControls struct {
	Writes ProviderWrites `json:"writes"`
	// RebillsHeld: the charges OpenRails initiates (renewals, dunning
	// retries, scheduled usage collection, Solana renewal pulls) wait.
	RebillsHeld bool `json:"rebills_held"`
	// DestructiveArmed: cancellations, revocations, provider deletes and pull
	// overwrites run.
	DestructiveArmed bool `json:"destructive_armed"`
	// CatalogSource is the catalog's one writer: a file the operator applies,
	// or the dashboard. Switching keeps the catalog as it is.
	CatalogSource billing.CatalogSource `json:"catalog_source"`
	// BookArmed: this database is the billing book's live copy. In a copy
	// nothing reaches a provider, whatever Writes says.
	BookArmed bool `json:"book_armed"`
	// FirstPullCompletedAt is when a completed provider pull first surveyed
	// the merchant.
	FirstPullCompletedAt *time.Time `json:"first_pull_completed_at"`
	// ChangedBy, Reason and ChangedAt are the last change the merchant's
	// configuration history records; nil before one.
	ChangedBy *string    `json:"changed_by"`
	Reason    *string    `json:"reason"`
	ChangedAt *time.Time `json:"changed_at"`
}

// UpdateMerchantControlsParams changes a merchant's controls; an omitted
// field keeps its value. Reason is required and recorded with the change.
type UpdateMerchantControlsParams struct {
	Writes           catalog.Field[ProviderWrites]        `json:"writes,omitzero"`
	RebillsHeld      catalog.Field[bool]                  `json:"rebills_held,omitzero"`
	DestructiveArmed catalog.Field[bool]                  `json:"destructive_armed,omitzero"`
	CatalogSource    catalog.Field[billing.CatalogSource] `json:"catalog_source,omitzero"`
	Reason           string                               `json:"reason"`
}
