package models

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Product represents a product (e.g., Premium Membership)
// This represents our product catalog concept
type Product struct {
	Revision    int64     `json:"revision"`
	ID          uuid.UUID `json:"id"`
	MerchantID  uuid.UUID `json:"merchant_id"`
	Key         string    `json:"key"`
	DisplayName string    `json:"display_name"`
	Description string    `json:"description"`

	// Entitlements are opaque feature names granted for the purchased access window.
	Entitlements []string `json:"entitlements"`
	// RequiredEntitlements are the keys a customer must hold to buy it.
	RequiredEntitlements []string     `json:"required_entitlements"`
	CreditGrant          *CreditGrant `json:"credit_grant,omitempty"`

	// Tier configuration for upgrade/downgrade relationships
	// Products in the same TierGroup are mutually exclusive - user must upgrade/downgrade between them
	// TierRank determines direction: higher rank = more premium (upgrade), lower rank = downgrade
	TierGroup *string `json:"tier_group,omitempty"`
	TierRank  int     `json:"tier_rank"`
	// Ownership is the declared rule, "" when derived.
	Ownership catalog.Ownership `json:"ownership,omitempty"`
	// TaxCode is an optional vendor-neutral tax category code.
	TaxCode *string `json:"tax_code,omitempty"`
	// ShippingProfile marks a physical/shippable product; nil marks digital.
	ShippingProfile *string `json:"shipping_profile,omitempty"`
	// ShippingSpec carries optional physical package dimensions and mass.
	ShippingSpec *catalog.ShippingSpec `json:"shipping_spec,omitempty"`

	// Archived: retired. Not purchasable, hidden from the public catalog, but
	// existing subscriptions are grandfathered and bill indefinitely.
	Archived  bool      `json:"archived"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// Relationships
	Prices []*Price `json:"prices,omitempty"`
}

// IsPurchasable reports whether the product can be bought by a new customer
// (shown in the public catalog).
func (p *Product) IsPurchasable() bool { return !p.Archived }

// Price represents a specific pricing option for a product
// This represents pricing options similar to Stripe's pricing model
type Price struct {
	Metered        *MeteredPrice   `json:"metered,omitempty"`
	EffectiveFrom  *time.Time      `json:"effective_from,omitempty"`
	EffectiveUntil *time.Time      `json:"effective_until,omitempty"`
	CustomerAmount *CustomerAmount `json:"customer_amount,omitempty"`
	// Quantity makes a recurring price per seat; nil: no quantity.
	Quantity *catalog.Quantity `json:"quantity,omitempty"`
	// Revision numbers the terms within the key, from zero (the price's version).
	Revision int64 `json:"revision"`
	// KeyRevision is the price key's revision: its versions plus their edits.
	KeyRevision int64           `json:"key_revision"`
	ID          uuid.UUID       `json:"id"`
	PublicID    billing.PriceID `json:"public_id"`
	MerchantID  uuid.UUID       `json:"merchant_id"`
	ProductID   uuid.UUID       `json:"product_id"`
	// Archived: retired. Not purchasable, but grandfathered subscriptions keep
	// billing it indefinitely.
	Archived bool `json:"archived"`
	// Amount is in currency micros (1e6 per major unit); rails convert to
	// their own minor units at charge time (moneyutil.NativeToRailMinorExact).
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`

	// Key identifies this product's price revision chain. It never changes on
	// a stored price; one non-archived revision may hold each product/key.
	Key string `json:"key"`

	// AccessDurationHours is the access window granted by each purchase, in hours.
	// With ProviderAccessDefault false, nil grants access without scheduled expiry.
	AccessDurationHours *int `json:"access_duration_hours"`

	// BillingIntervalHours is a fixed recurring cadence. Calendar
	// prices use BillingIntervalMonths instead; both nil means one-time.
	BillingIntervalHours *int `json:"billing_interval_hours"`

	// ProviderOwned: a provider owns and runs the price; its one PSPLinks
	// entry is the provider object whose terms the row caches. Ours otherwise.
	ProviderOwned         bool              `json:"provider_owned"`
	ProviderPSPID         *uuid.UUID        `json:"provider_psp_id,omitempty"`
	ProviderSnapshot      map[string]string `json:"provider_snapshot,omitempty"`
	BillingIntervalMonths *int              `json:"billing_interval_months,omitempty"`
	ProviderAccessDefault bool              `json:"provider_access_default"`
	// ProviderRetired: the last read of the provider saw the bound object no
	// longer sold (LoadPricePSPBindings). Not for sale; it still resolves and
	// bills.
	ProviderRetired bool `json:"-"`
	// SellVia are the methods one of ours sells through; nil is every method
	// the merchant has.
	SellVia []catalog.SellVia `json:"sell_via,omitempty"`

	// PSPLinks is the catalog projection of normalized price_psp_bindings: a
	// provider price's provider object, or the Solana plans published for one
	// of ours. Keys are current PSP labels; each value carries the immutable
	// psp_id.
	PSPLinks map[string]map[string]string `json:"psp_links,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// Relationships
	Product       *Product       `json:"-"`
	Subscriptions []Subscription `json:"-"`
}

// Kind identifies the terms held by the price.
func (p *Price) Kind() catalog.PriceKind {
	if p.Metered != nil {
		return catalog.PriceMetered
	}
	return catalog.PriceFixed
}

// IsPurchasable reports whether the price can be bought by a new customer
// (shown in the public catalog): ours, or a provider's that still sells new
// (CCBill). A legacy NMI or Stripe provider price only bills what it has.
// Not for sale is archived (ours) or retired (the provider's).
func (p *Price) IsPurchasable() bool {
	if p.Metered != nil || p.Archived || p.ProviderRetired {
		return false
	}
	if !p.ProviderOwned {
		return true
	}
	_, link, ok := p.ProviderLink()
	return ok && link[RailKeyRail] == string(RailCCBill) && p.IsRecurring()
}

// SellsVia reports whether the price sells through method: a provider price
// through its own provider only, one of ours through its sell_via.
func (p *Price) SellsVia(method catalog.SellVia) bool {
	if p == nil || p.Metered != nil || p.ProviderOwned {
		return false
	}
	return len(p.SellVia) == 0 || slices.Contains(p.SellVia, method)
}

// ProviderLink is a provider price's provider object: its PSP key and link.
func (p *Price) ProviderLink() (string, map[string]string, bool) {
	if p == nil || !p.ProviderOwned {
		return "", nil, false
	}
	if len(p.PSPLinks) == 1 {
		for key, link := range p.PSPLinks {
			return key, link, true
		}
	}
	if len(p.ProviderSnapshot) > 0 {
		return p.ProviderSnapshot["psp_key"], p.ProviderSnapshot, true
	}
	return "", nil, false
}

// ProviderBillingInterval is the cached cadence at the provider, independent
// of a declaration choosing one-off access. Old bindings use the price's cadence.
func (p *Price) ProviderBillingInterval() *int {
	_, link, ok := p.ProviderLink()
	if ok {
		if raw, named := link[RailKeyProviderBillingInterval]; named {
			if h, err := strconv.Atoi(raw); err == nil && h > 0 {
				return &h
			}
			return nil
		}
	}
	return p.BillingIntervalHours
}

// ProviderBillingMonths retains calendar recurrence independently of hourly access.
func (p *Price) ProviderBillingMonths() *int {
	_, link, ok := p.ProviderLink()
	if ok {
		if raw, named := link[RailKeyProviderBillingMonths]; named {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				return &n
			}
			return nil
		}
	}
	return p.BillingIntervalMonths
}

// IsRecurring reports whether the price has a recurring billing cadence.
func (p *Price) IsRecurring() bool {
	return p != nil && ((p.BillingIntervalHours != nil && *p.BillingIntervalHours > 0) || (p.BillingIntervalMonths != nil && *p.BillingIntervalMonths > 0))
}

// RecurringCycleHours returns a fixed recurring interval. Calendar
// prices retain BillingIntervalMonths and never acquire estimated hours.
func (p *Price) RecurringCycleHours() *int {
	if !p.IsRecurring() || p.BillingIntervalHours == nil {
		return nil
	}
	h := *p.BillingIntervalHours
	return &h
}

// RecurringCycleDays returns the billing period in whole days for
// provider boundaries that still require day cadences. Sub-day recurring
// windows floor to 0 days; provider adapters reject or skip those as needed.
func (p *Price) RecurringCycleDays() *int {
	hours := p.RecurringCycleHours()
	if hours == nil {
		return nil
	}
	days := *hours / 24
	return &days
}

// Link entry key constants (used in the PSPLinks JSONB map)
const (
	RailKeyProviderBillingInterval = "provider_billing_interval_hours"
	RailKeyProviderBillingMonths   = "provider_billing_interval_months"
	RailKeyPSPID                   = "psp_id"
	RailKeyPlanID                  = "plan_id"
	RailKeyProvider                = "provider"
	RailKeyCCBillFlexID            = "flex_id"
	// RailKeyCCBillClientSubacc optionally pins a price's FlexForm checkout
	// to a specific CCBill subaccount on its PSP instead of the default.
	RailKeyCCBillClientSubacc = "client_subacc"
	// RailKeyCCBillRecurringBillingOption is CCBill's price/product/plan identity —
	// the "Recurring Billing Option" id (a zero-padded numeric, e.g.
	// "0000042836"). It is DISTINCT from the FlexForm (flex_id, the hosted
	// purchase-flow page): legacy/archived tiers carry an RBO with no
	// FlexForm, and reconciliation keys on the RBO.
	RailKeyCCBillRecurringBillingOption = "recurring_billing_option_id"
	RailKeyStripePriceID                = "price_id"
	RailKeyStripeProductID              = "product_id"
	// RailKeyRail is the rail (gateway) an entry's provider objects live on.
	// The catalog PSPLinks projection keys on the merchant's PSP key (e.g. "nmi-primary") so
	// several accounts can share one rail; every entry records its rail here.
	RailKeyRail = "rail"
)

// PSPLinksOnRail returns every provider-link entry on the given rail, keyed
// by account key. Only the entry's RailKeyRail field decides membership.
func PSPLinksOnRail(rails map[string]map[string]string, rail Rail) map[string]map[string]string {
	if len(rails) == 0 {
		return nil
	}
	want := string(rail)
	var out map[string]map[string]string
	for key, cfg := range rails {
		if cfg == nil || strings.TrimSpace(cfg[RailKeyRail]) != want {
			continue
		}
		if out == nil {
			out = make(map[string]map[string]string, 1)
		}
		out[key] = cfg
	}
	return out
}

// PSPLinkForRail returns the rail's single provider-link entry, or nil when the
// rail is unlinked. Several accounts linked on one rail also yield nil (never
// guess between accounts) — enumerate PSPLinksForRail there.
func (p *Price) PSPLinkForRail(rail Rail) map[string]string {
	entries := PSPLinksOnRail(p.PSPLinks, rail)
	if len(entries) != 1 {
		return nil
	}
	for _, cfg := range entries {
		return cfg
	}
	return nil
}

// PSPLinksForRail returns every provider-link entry on the rail, keyed by
// account key.
func (p *Price) PSPLinksForRail(rail Rail) map[string]map[string]string {
	return PSPLinksOnRail(p.PSPLinks, rail)
}

// HasRail checks if a specific rail is configured for this price
func (p *Price) HasRail(rail Rail) bool {
	return len(PSPLinksOnRail(p.PSPLinks, rail)) > 0
}

// GetCCBillFlexID returns the CCBill FlexForm the price is sold through.
func (p *Price) GetCCBillFlexID() (flexID string, ok bool) {
	flexID = strings.TrimSpace(p.PSPLinkForRail(RailCCBill)[RailKeyCCBillFlexID])
	return flexID, flexID != ""
}

// GetCCBillClientSubacc returns the explicit CCBill subaccount bound on the
// price, when set (empty means use the PSP's default_subaccount).
func (p *Price) GetCCBillClientSubacc() (subacc string, ok bool) {
	subacc = strings.TrimSpace(p.PSPLinkForRail(RailCCBill)[RailKeyCCBillClientSubacc])
	return subacc, subacc != ""
}

// GetCCBillRecurringBillingOption returns the CCBill Recurring Billing Option id
// (the price/product/plan identity), independent of the FlexForm.
func (p *Price) GetCCBillRecurringBillingOption() (rboID string, ok bool) {
	config := p.PSPLinkForRail(RailCCBill)
	if config == nil {
		return "", false
	}
	rboID = strings.TrimSpace(config[RailKeyCCBillRecurringBillingOption])
	return rboID, rboID != ""
}

// GetSolanaConfig returns the Solana rail configuration
func (p *Price) GetSolanaConfig() (ok bool) {
	// Solana rail just needs to be present in the map to be enabled
	return p.HasRail(RailSolana)
}

// GetStripeConfig returns Stripe price ID
func (p *Price) GetStripeConfig() (priceID string, ok bool) {
	config := p.PSPLinkForRail(RailStripe)
	if config == nil {
		return "", false
	}
	priceID = strings.TrimSpace(config[RailKeyStripePriceID])
	return priceID, priceID != ""
}

// SetRailConfig sets the rail's provider-link entry under the rail-named
// account key, stamping the rail into the entry (readers match on RailKeyRail
// only). Account-named entries are written by the catalog apply, which knows
// the account key.
func (p *Price) SetRailConfig(rail Rail, config map[string]string) {
	if p.PSPLinks == nil {
		p.PSPLinks = make(map[string]map[string]string)
	}
	if config == nil {
		config = map[string]string{}
	}
	config[RailKeyRail] = string(rail)
	p.PSPLinks[string(rail)] = config
}

// SetCCBillConfig sets the CCBill rail configuration
func (p *Price) SetCCBillConfig(flexID string) {
	p.SetRailConfig(RailCCBill, map[string]string{RailKeyCCBillFlexID: flexID})
}

// SetSolanaConfig enables the Solana rail
func (p *Price) SetSolanaConfig() {
	p.SetRailConfig(RailSolana, map[string]string{
		"enabled": "true",
	})
}

// SetStripeConfig sets the Stripe price ID
func (p *Price) SetStripeConfig(priceID string) {
	p.SetRailConfig(RailStripe, map[string]string{
		RailKeyStripePriceID: priceID,
	})
}

// ForPSP returns a price view containing only the selected account's bindings.
// The catalog row and its full binding map remain unchanged for other callers.
func (p *Price) ForPSP(pspID uuid.UUID) *Price {
	if p == nil {
		return nil
	}
	copy := *p
	copy.PSPLinks = nil
	if p.ProviderPSPID != nil && *p.ProviderPSPID != pspID {
		copy.ProviderSnapshot = nil
	}
	for key, cfg := range p.PSPLinks {
		if cfg[RailKeyPSPID] == pspID.String() {
			if copy.PSPLinks == nil {
				copy.PSPLinks = map[string]map[string]string{}
			}
			copy.PSPLinks[key] = cfg
		}
	}
	return &copy
}

// Summary is the product identity embedded in subscription and payment views.
func (p *Product) Summary() *billing.ProductSummary {
	if p == nil {
		return nil
	}
	return &billing.ProductSummary{ID: billing.ProductID(p.ID), Key: p.Key, DisplayName: p.DisplayName, Description: p.Description, TierGroup: p.TierGroup, TierRank: p.TierRank, Archived: p.Archived}
}

// View is the product as the API shows it, without its prices.
// View is the product as the API shows it, its credit grant at its
// currency's scale in reg.
func (p *Product) View(reg currency.Registry) (billing.Product, error) {
	names := p.Entitlements
	if names == nil {
		names = []string{}
	}
	required := p.RequiredEntitlements
	if required == nil {
		required = []string{}
	}
	v := billing.Product{Revision: p.Revision,
		ID: billing.ProductID(p.ID), Key: p.Key,
		DisplayName: p.DisplayName, Description: p.Description, Entitlements: names, RequiredEntitlements: required,
		TierGroup: p.TierGroup, TierRank: p.TierRank, TaxCode: p.TaxCode,
		ShippingProfile: p.ShippingProfile, ShippingSpec: p.ShippingSpec, Archived: p.Archived,
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
	if p.Ownership != "" {
		v.Ownership = &p.Ownership
	}
	grant, err := p.CreditGrant.Wire(reg)
	if err != nil {
		return v, fmt.Errorf("product %s credit_grant: %w", p.Key, err)
	}
	v.CreditGrant = grant
	return v, nil
}

// View is the price as the API shows it, its amounts at its currency's
// scale in reg. A provider price's sync status is unknown until a verifying
// read fills it.
func (p *Price) View(reg currency.Registry) (billing.Price, error) {
	code := catalog.Currency(p.Currency)
	out := billing.Price{Revision: p.KeyRevision, Version: p.Revision + 1,
		ID: p.PublicID, Key: p.Key, ProductID: billing.ProductID(p.ProductID), Archived: p.Archived,
		Currency: code, Kind: p.Kind(), CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
	if p.Metered != nil {
		metered, err := p.Metered.Wire(reg, code)
		if err != nil {
			return out, fmt.Errorf("price %s: %w", p.PublicID, err)
		}
		out.Metered = metered
		out.EffectiveFrom = p.EffectiveFrom
		out.EffectiveUntil = p.EffectiveUntil
		return out, nil
	}
	unitAmount, err := moneyutil.FormatWire(reg, p.Amount, p.Currency)
	if err != nil {
		return out, fmt.Errorf("price %s: %w", p.PublicID, err)
	}
	customer, err := p.CustomerAmount.Wire(reg, code)
	if err != nil {
		return out, fmt.Errorf("price %s: %w", p.PublicID, err)
	}
	out.FixedPriceTerms = &billing.FixedPriceTerms{UnitAmount: unitAmount, AccessDurationHours: p.AccessDurationHours, BillingIntervalHours: p.BillingIntervalHours,
		BillingIntervalMonths: p.BillingIntervalMonths, CustomerAmount: customer, Quantity: p.Quantity, SellVia: slices.Clone(p.SellVia)}
	// Earlier versions keep their original provider object when the binding moves.
	if p.ProviderOwned {
		provider := &billing.PriceProvider{AccessDurationDefault: p.ProviderAccessDefault, IDs: map[string]string{}, Retired: p.ProviderRetired, SyncStatus: billing.SyncStatusUnknown, Drift: []billing.DriftField{}}
		if key, link, ok := p.ProviderLink(); ok {
			provider.PSP, provider.Rail = key, billing.Rail(link[RailKeyRail])
			if id, err := uuid.Parse(link[RailKeyPSPID]); err == nil {
				provider.PSPID = billing.PSPID(id)
			}
			for _, field := range []string{RailKeyPlanID, RailKeyStripePriceID, RailKeyStripeProductID, RailKeyCCBillFlexID, RailKeyCCBillRecurringBillingOption} {
				if v := strings.TrimSpace(link[field]); v != "" {
					provider.IDs[field] = v
				}
			}
		}
		out.Provider = provider
	}
	return out, nil
}
