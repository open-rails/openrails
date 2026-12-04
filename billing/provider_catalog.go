package billing

import (
	"github.com/open-rails/openrails/catalog"
)

// ProviderCatalogPrice is one price of a PSP's own catalog (a Stripe price,
// an NMI plan) as the provider states it when listed. Retired: the provider
// no longer sells it (inactive, or its product is); a provider price mapping
// it is not for sale but keeps billing. Price is the live provider price
// mapping it; null is unmapped. Incident is its open unmapped-price incident
// (orphan.unplaced), and Waiting the live provider subscriptions its items
// hold.
type ProviderCatalogPrice struct {
	Ref        string                `json:"ref"`
	ProductRef *string               `json:"product_ref"`
	Name       *string               `json:"name"`
	Retired    bool                  `json:"retired"`
	Terms      *ProviderCatalogTerms `json:"terms"`
	Price      *PriceID              `json:"price"`
	Incident   *IncidentID           `json:"incident"`
	Waiting    int                   `json:"waiting"`
}

// ProviderCatalogTerms are a provider price's terms as the provider states
// them. StatedAmount is a decimal in major units ("9.99"), null when the
// price has no fixed amount; Currency is null where the provider names none
// (NMI). At most one billing interval is set.
type ProviderCatalogTerms struct {
	StatedAmount          *string           `json:"stated_amount"`
	Currency              *catalog.Currency `json:"currency"`
	BillingIntervalHours  *int              `json:"billing_interval_hours"`
	BillingIntervalMonths *int              `json:"billing_interval_months"`
}

// ProviderCatalogListParams lists one PSP's prices, read from the provider
// on each call, in ref order. PSP names it by id or key; Mapped filters when
// set.
type ProviderCatalogListParams struct {
	PageRequest
	// PSP names the PSP by id (psp_…) or key.
	PSP    string `form:"psp"`
	Mapped *bool  `form:"mapped"`
}
