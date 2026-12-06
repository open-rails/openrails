package billing

import "github.com/open-rails/openrails/catalog"

// PublicPriceType describes whether a public buyer-facing price bills once or
// recurs on a billing interval.
type PublicPriceType string

const (
	PublicPriceOneTime   PublicPriceType = "one_time"
	PublicPriceRecurring PublicPriceType = "recurring"
)

// PublicPricingTable is the public, unauthenticated buyer-facing catalog for
// one active merchant (GET /v1/merchants/{slug}/pricing). It carries only
// active, non-archived products and buyer-safe fixed prices, never internal
// provider identifiers, merchant configuration, or secrets.
type PublicPricingTable struct {
	MerchantSlug string                 `json:"merchant_slug"`
	MerchantName string                 `json:"merchant_name"`
	Products     []PublicPricingProduct `json:"products"`
}

// PublicPricingProduct is one active non-archived product in a merchant's
// public pricing table.
type PublicPricingProduct struct {
	ID           ProductID                `json:"id"`
	Key          string                   `json:"key"`
	DisplayName  string                   `json:"display_name"`
	Description  string                   `json:"description,omitempty"`
	TierGroup    *string                  `json:"tier_group,omitempty"`
	TierRank     int                      `json:"tier_rank"`
	Entitlements []string                 `json:"entitlements"`
	CreditGrant  *catalog.CreditGrantSpec `json:"credit_grant,omitempty"`
	Prices       []PublicPricingPrice     `json:"prices"`
}

// PublicPricingPrice is one active, buyer-facing fixed price in a merchant's
// public pricing table.
type PublicPricingPrice struct {
	ID                    PriceID                 `json:"id"`
	Key                   string                  `json:"key"`
	BillingType           PublicPriceType         `json:"billing_type"`
	Amount                catalog.Decimal         `json:"amount"`
	Currency              catalog.Currency        `json:"currency"`
	CustomerAmount        *catalog.CustomerAmount `json:"customer_amount,omitempty"`
	Quantity              *catalog.Quantity       `json:"quantity,omitempty"`
	AccessDurationHours   *int                    `json:"access_duration_hours,omitempty"`
	BillingIntervalHours  *int                    `json:"billing_interval_hours,omitempty"`
	BillingIntervalMonths *int                    `json:"billing_interval_months,omitempty"`
}
