package billing

import (
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/catalog"
)

// Product is something a customer buys: its opaque access keys (Entitlements),
// optional prepaid balance (CreditGrant), and its current prices. A product in a tier
// group is one tier of a plan family, ranked by TierRank. Archived products
// keep their purchases and subscribers but are not sold.
type Product struct {
	// Revision advances on every change to the product, its keys or its rate
	// cards, never on a change to its prices. An edit may send it back as
	// expected_revision.
	Revision int64     `json:"revision"`
	ID       ProductID `json:"id"`
	// Key is the product's merchant-unique name.
	Key         string `json:"key"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
	// Entitlements are opaque access keys granted by the purchased price.
	// The price defines their access duration; keys have no separate duration.
	Entitlements []string `json:"entitlements"`
	// RequiredEntitlements are the keys a customer must already hold to buy
	// the product; empty sells it to anyone.
	RequiredEntitlements []string                 `json:"required_entitlements"`
	CreditGrant          *catalog.CreditGrantSpec `json:"credit_grant,omitempty"`
	TierGroup            *string                  `json:"tier_group"`
	TierRank             int                      `json:"tier_rank"`
	// Ownership is the declared rule; null derives it: consumable for a one-time
	// credit product, unique for recurring credit, extend when every live price
	// is one-time with an access duration, unique otherwise.
	Ownership *catalog.Ownership `json:"ownership"`
	// TaxCode is an optional vendor-neutral tax category code passed to external
	// tax calculators.
	TaxCode *string `json:"tax_code"`
	// ShippingProfile marks a physical/shippable product and selects manual
	// shipping rates; null marks a digital product incurring zero shipping overhead.
	ShippingProfile *string `json:"shipping_profile"`
	// ShippingSpec carries optional physical package dimensions and mass passed
	// to external shipping calculators.
	ShippingSpec *catalog.ShippingSpec `json:"shipping_spec,omitempty"`
	Archived     bool                  `json:"archived"`
	// Prices are the product's current prices; archived ones are listed with
	// ListPrices.
	Prices    []Price   `json:"prices"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CreateProductParams creates a product. Archived creates it retired, for a
// historical plan that still has subscribers.
type CreateProductParams struct {
	Key          string   `json:"key"`
	DisplayName  string   `json:"display_name"`
	Description  string   `json:"description,omitempty"`
	Entitlements []string `json:"entitlements,omitempty"`
	// RequiredEntitlements are the keys a customer must already hold to buy
	// the product.
	RequiredEntitlements []string                 `json:"required_entitlements,omitempty"`
	CreditGrant          *catalog.CreditGrantSpec `json:"credit_grant,omitempty"`
	TierGroup            *string                  `json:"tier_group,omitempty"`
	TierRank             int                      `json:"tier_rank,omitempty"`
	// Ownership declares the rule; empty derives it.
	Ownership catalog.Ownership `json:"ownership,omitempty"`
	// TaxCode sets an optional vendor-neutral tax category code on the product.
	TaxCode *string `json:"tax_code,omitempty"`
	// ShippingProfile marks a physical/shippable product; nil keeps it digital.
	ShippingProfile *string `json:"shipping_profile,omitempty"`
	// ShippingSpec carries optional physical package dimensions and mass.
	ShippingSpec *catalog.ShippingSpec `json:"shipping_spec,omitempty"`
	Archived     bool                  `json:"archived,omitempty"`
}

// UpdateProductParams changes a product's fields: an omitted field is left
// as it is. An empty entitlements or required_entitlements list clears it;
// null is invalid. Null clears description and tier_group.
// Archiving takes the product off sale; its purchases and subscribers keep
// their access.
type UpdateProductParams struct {
	DisplayName  catalog.Field[string]   `json:"display_name,omitzero"`
	Description  catalog.Field[string]   `json:"description,omitzero"`
	Entitlements catalog.Field[[]string] `json:"entitlements,omitzero"`
	// RequiredEntitlements are the keys a customer must already hold to
	// buy the product.
	RequiredEntitlements catalog.Field[[]string]                `json:"required_entitlements,omitzero"`
	CreditGrant          catalog.Field[catalog.CreditGrantSpec] `json:"credit_grant,omitzero"`
	TierGroup            catalog.Field[string]                  `json:"tier_group,omitzero"`
	TierRank             catalog.Field[int]                     `json:"tier_rank,omitzero"`
	// Ownership declares the rule; null derives it again.
	Ownership catalog.Field[catalog.Ownership] `json:"ownership,omitzero"`
	// TaxCode sets or clears (null) the product's tax category code.
	TaxCode catalog.Field[string] `json:"tax_code,omitzero"`
	// ShippingProfile sets or clears (null) the product's shipping profile.
	ShippingProfile catalog.Field[string] `json:"shipping_profile,omitzero"`
	// ShippingSpec sets or clears (null) the product's physical shipping dimensions.
	ShippingSpec catalog.Field[catalog.ShippingSpec] `json:"shipping_spec,omitzero"`
	Archived     catalog.Field[bool]                 `json:"archived,omitzero"`
	// ExpectedRevision refuses the edit with revision_mismatch unless the
	// product is still at this revision.
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
}

// DeleteProductParams: ExpectedRevision refuses the delete with
// revision_mismatch unless the product is still at this revision.
type DeleteProductParams struct {
	ExpectedRevision *int64 `form:"expected_revision"`
}

// ProductListParams filters ListProducts. A nil Archived lists both live and
// archived products. Keys lists the products with those keys, Entitlements
// those granting any of those keys now (each at most MaxBatchItems). ForSale
// true lists products some live price sells; false lists products that are
// only granted. IDs instead reads 1 to MaxBatchItems named products in one
// page, whatever their state; unknown ones are absent.
type ProductListParams struct {
	PageRequest
	IDs          []ProductID `form:"ids,comma"`
	Keys         []string    `form:"keys,comma"`
	Archived     *bool       `form:"archived"`
	TierGroup    string      `form:"tier_group"`
	Entitlements []string    `form:"entitlement,comma"`
	ForSale      *bool       `form:"for_sale"`
}

// Price is one way to buy a product: UnitAmount (micros of Currency) for
// AccessDurationHours of access (null: no scheduled expiry). BillingIntervalHours
// or BillingIntervalMonths separately sets its cadence (both null: one-time).
// On an own calendar price, absent access duration follows each billing period.
// A credit-only product delivers a wallet grant instead of product ownership. A
// price's terms never change; Key names its current version, and selling on
// other terms means a new price under the same key.
//
// A price is ours unless Provider is set: OpenRails vaults the card and runs
// the billing, without synchronizing provider catalog objects. A provider
// price is owned and run by its provider (a legacy NMI plan, a Stripe price,
// a CCBill FlexForm); its terms are read from the provider, or declared for
// CCBill and for an NMI plan NMI has not answered for, and OpenRails never
// writes it.
type Price struct {
	ID        PriceID           `json:"id"`
	Key       string            `json:"key"`
	ProductID ProductID         `json:"product_id"`
	Kind      catalog.PriceKind `json:"kind"`
	// Revision is the price key's, and Version names the immutable terms.
	Revision int64 `json:"revision"`
	Version  int64 `json:"version"`
	Archived bool  `json:"archived"`
	// Currency is empty on a metered price using each cash event's currency.
	Currency         catalog.Currency `json:"currency,omitempty"`
	*FixedPriceTerms `json:"fixed,omitempty"`
	Metered          *catalog.MeteredPrice `json:"metered,omitempty"`
	// EffectiveFrom and EffectiveUntil bound when a metered price version rates
	// usage: [EffectiveFrom, EffectiveUntil). Omitted on fixed prices and
	// unbounded metered versions.
	EffectiveFrom  *time.Time `json:"effective_from,omitempty"`
	EffectiveUntil *time.Time `json:"effective_until,omitempty"`
	// Provider applies only to fixed prices.
	Provider *PriceProvider `json:"provider"`
	// Subscribers summarizes active and past-due subscriptions on this price
	// and their monthly-normalized MRR; omitted on buyer views.
	Subscribers *PriceSubscribers `json:"subscribers,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
}

// PriceSubscribers summarizes active and past-due subscriptions on a price and
// their monthly-normalized recurring revenue in the price's currency.
type PriceSubscribers struct {
	Active  int64            `json:"active"`
	PastDue int64            `json:"past_due"`
	MRR     *catalog.Decimal `json:"mrr,omitempty"`
}

// FixedPriceTerms are the terms used for checkout and fixed renewals.
type FixedPriceTerms struct {
	UnitAmount            catalog.Decimal         `json:"unit_amount"`
	CustomerAmount        *catalog.CustomerAmount `json:"customer_amount,omitempty"`
	Quantity              *catalog.Quantity       `json:"quantity"`
	AccessDurationHours   *int                    `json:"access_duration_hours"`
	BillingIntervalHours  *int                    `json:"billing_interval_hours"`
	BillingIntervalMonths *int                    `json:"billing_interval_months"`
	// SellVia restricts a merchant-owned fixed price to these sale methods.
	SellVia []catalog.SellVia `json:"sell_via"`
}

// PriceProvider is the PSP that owns and runs a provider price and its
// identifiers there: plan_id (NMI), price_id (Stripe), or flex_id and
// recurring_billing_option_id (CCBill). A buyer's view (BuyerPrices) keeps
// the PSP and rail only. After a verifying read, SyncStatus says whether the
// provider's terms still match the price's and Drift how they differ.
// Retired: the provider's catalog, as last observed, no longer sells the
// object (inactive or deleted); the price is not for sale but keeps billing
// its subscriptions.
type PriceProvider struct {
	AccessDurationDefault bool              `json:"access_duration_default"`
	PSP                   string            `json:"psp"`
	PSPID                 PSPID             `json:"psp_id"`
	Rail                  Rail              `json:"rail"`
	IDs                   map[string]string `json:"ids"`
	Retired               bool              `json:"retired"`
	SyncStatus            SyncStatus        `json:"sync_status"`
	Drift                 []DriftField      `json:"drift"`
}

// BuyerPrices are prices as a buyer sees them, for a host to put in its own
// pages: ours, and the provider prices that still sell new (CCBill) when they
// do not stand in for one of our live card prices on the same terms, naming
// their PSP without the provider's identifiers.
func BuyerPrices(prices []Price) []Price {
	liveCard := make([]Price, 0, len(prices))
	for _, p := range prices {
		if p.Kind != catalog.PriceFixed || p.FixedPriceTerms == nil || p.Archived || p.Provider != nil || p.CustomerAmount != nil {
			continue
		}
		if len(p.SellVia) == 0 || slices.Contains(p.SellVia, catalog.SellViaCard) {
			liveCard = append(liveCard, p)
		}
	}
	out := make([]Price, 0, len(prices))
	for _, p := range prices {
		if p.Kind != catalog.PriceFixed || p.FixedPriceTerms == nil {
			continue
		}
		if p.Provider != nil {
			if p.Provider.Rail != "ccbill" || p.BillingIntervalHours == nil {
				continue
			}
			if !p.Archived && slices.ContainsFunc(liveCard, func(o Price) bool { return sameBuyerTerms(o, p) }) {
				continue
			}
			p.Provider = &PriceProvider{PSP: p.Provider.PSP, PSPID: p.Provider.PSPID, Rail: p.Provider.Rail, AccessDurationDefault: p.Provider.AccessDurationDefault, IDs: map[string]string{}, SyncStatus: SyncStatusUnknown, Drift: []DriftField{}}
		}
		p.Subscribers = nil
		out = append(out, p)
	}
	return out
}

func sameBuyerTerms(a, b Price) bool {
	if a.ProductID != b.ProductID {
		return false
	}
	if a.FixedPriceTerms == nil || b.FixedPriceTerms == nil {
		return false
	}
	if a.UnitAmount != b.UnitAmount || !strings.EqualFold(string(a.Currency), string(b.Currency)) {
		return false
	}
	if a.Quantity != nil || b.Quantity != nil || a.CustomerAmount != nil || b.CustomerAmount != nil {
		return false
	}
	eq := func(x, y *int) bool { return x == nil && y == nil || x != nil && y != nil && *x == *y }
	bAccess := b.AccessDurationHours
	if b.Provider != nil && b.Provider.AccessDurationDefault {
		bAccess = b.BillingIntervalHours
	}
	return eq(a.BillingIntervalHours, b.BillingIntervalHours) &&
		eq(a.BillingIntervalMonths, b.BillingIntervalMonths) &&
		eq(a.AccessDurationHours, bAccess)
}

// SyncStatus is whether a provider's copy of a provider price matches
// OpenRails. Only a verifying read (VerifyPrice) knows; otherwise it
// is unknown.
type SyncStatus string

const (
	SyncStatusUnknown      SyncStatus = "unknown"
	SyncStatusInSync       SyncStatus = "in_sync"
	SyncStatusDrifted      SyncStatus = "drifted"
	SyncStatusMissing      SyncStatus = "missing"
	SyncStatusSyncDisabled SyncStatus = "sync_disabled"
)

// DriftField is one field on which a provider's copy differs from OpenRails.
type DriftField struct {
	Field          string `json:"field"`
	OpenRailsValue string `json:"openrails_value"`
	RemoteValue    string `json:"remote_value"`
}

// ErrPriceKeyCadenceConflict refuses a price created without a key whose
// default key is already held by a price on another cadence.
var ErrPriceKeyCadenceConflict error = newCodedError(CodePriceKeyCadenceConflict, ErrConflict)

// CreatePriceParams creates a price on the product named by exactly one of
// ProductID, ProductKey and ProductData.
//
// Key defaults to "<product key>-<cadence>": <n>h, <n>d on whole days, or
// weekly, monthly, quarterly or yearly for exactly 168, 720, 2160 or 8760
// hours; "onetime" when the price does not renew. A default key held by a
// price on another cadence is refused with ErrPriceKeyCadenceConflict.
// A fixed price with new terms archives the prior version under the key.
// An undated metered replacement starts at a safe cutover and retains the
// prior version for earlier usage. The price is ours: OpenRails sells it by
// card through the merchant's charge PSPs, and on Solana; it does not
// synchronize provider catalogs.
type CreatePriceParams struct {
	ProductID        ProductID           `json:"product_id,omitzero"`
	ProductKey       string              `json:"product_key,omitempty"`
	ProductData      *CreatePriceProduct `json:"product_data,omitempty"`
	Key              string              `json:"key,omitempty"`
	Kind             catalog.PriceKind   `json:"kind"`
	Currency         catalog.Currency    `json:"currency,omitempty"`
	*FixedPriceTerms `json:"fixed,omitempty"`
	Metered          *catalog.MeteredPrice `json:"metered,omitempty"`
	// EffectiveFrom and EffectiveUntil bound when a metered price version rates
	// usage: [EffectiveFrom, EffectiveUntil). Only valid on metered prices.
	EffectiveFrom  *time.Time `json:"effective_from,omitempty"`
	EffectiveUntil *time.Time `json:"effective_until,omitempty"`
	Archived       bool       `json:"archived,omitempty"`
	// ExpectedRevision refuses the write unless the price key is at this revision.
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
}

// CreatePriceProduct creates the price's product when no product holds Key;
// an existing product under Key is reused unchanged.
type CreatePriceProduct struct {
	Key         string `json:"key"`
	DisplayName string `json:"display_name"`
	Description string `json:"description,omitempty"`
}

// CreateProviderPriceParams links a price a provider owns and runs to the
// product named by ProductID or ProductKey, under Key. PSP is the merchant's
// PSP key and names the provider's object: PlanID (an NMI recurring plan),
// PriceID (a Stripe price), or FlexID and RecurringBillingOptionID (a CCBill
// FlexForm). NMI and Stripe terms are read from the provider; CCBill, which
// has no read API, declares UnitAmount, Currency and BillingIntervalHours. An
// NMI plan may declare them too, standing in, unconfirmed, while NMI does not
// answer; NMI's own terms win once it does.
// AccessDurationHours defaults to the verified provider service-period end;
// explicit hours override it, and explicit null grants indefinite access. OneOff is a price
// that does not renew. Nothing is created or edited at the provider.
type CreateProviderPriceParams struct {
	ProductID                ProductID `json:"product_id,omitzero"`
	ProductKey               string    `json:"product_key,omitempty"`
	Key                      string    `json:"key"`
	PSP                      string    `json:"psp"`
	PlanID                   string    `json:"plan_id,omitempty"`
	PriceID                  string    `json:"price_id,omitempty"`
	FlexID                   string    `json:"flex_id,omitempty"`
	RecurringBillingOptionID string    `json:"recurring_billing_option_id,omitempty"`
	// Currency prices an NMI plan; USD when omitted.
	Currency             catalog.Currency   `json:"currency,omitempty"`
	UnitAmount           *catalog.Decimal   `json:"unit_amount,omitempty"`
	BillingIntervalHours *int               `json:"billing_interval_hours,omitempty"`
	AccessDurationHours  catalog.Field[int] `json:"access_duration_hours,omitzero"`
	OneOff               bool               `json:"one_off,omitempty"`
	Archived             bool               `json:"archived,omitempty"`
}

// UpdatePriceParams changes what about a price can change; omitted fields are
// left as they are. Keys and financial terms are immutable.
type UpdatePriceParams struct {
	// Archiving a metered offer ends its coverage prospectively. Retained
	// versions report their effective end and remain non-archived.
	Archived catalog.Field[bool] `json:"archived,omitzero"`
	// SellVia restricts the methods one of ours sells through; null sells
	// through every method the merchant has. It is not a term: the price
	// keeps its version.
	SellVia catalog.Field[[]catalog.SellVia] `json:"sell_via,omitzero"`
	// EffectiveUntil sets or clears (null) the exclusive end of a metered price
	// version's effective window. Refused on fixed prices.
	EffectiveUntil catalog.Field[time.Time] `json:"effective_until,omitzero"`
	// ExpectedRevision refuses the edit with revision_mismatch unless the
	// price key is still at this revision.
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
}

// PriceListParams filters ListPrices. Nil Archived and Recurring list both.
// ProductKey and Key select by key: a key's current price is the one not
// archived, its earlier versions the archived ones. IDs instead reads 1 to
// MaxBatchItems named prices in one page, whatever their state; unknown ones
// are absent.
type PriceListParams struct {
	PageRequest
	Kind        catalog.PriceKind `form:"kind"`
	IDs         []PriceID         `form:"ids,comma"`
	ProductID   ProductID         `form:"product_id"`
	ProductKey  string            `form:"product_key"`
	Key         string            `form:"key"`
	Currency    catalog.Currency  `form:"currency"`
	Recurring   *bool             `form:"recurring"`
	Archived    *bool             `form:"archived"`
	EffectiveAt *time.Time        `form:"effective_at"`
}

// PriceKeyMovement is one point in a price key's history: from EffectiveAt
// the key named Price, or, when Archived, nothing.
type PriceKeyMovement struct {
	EffectiveAt time.Time `json:"effective_at"`
	Archived    bool      `json:"archived"`
	Price       Price     `json:"price"`
}
