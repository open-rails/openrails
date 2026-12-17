package billing

import (
	"context"
	"time"

	"github.com/open-rails/openrails/catalog"
)

// ShippingMode selects how a merchant computes shipping costs and delivery
// estimates on checkouts, invoices, and renewals.
type ShippingMode string

const (
	// ShippingModeNone disables shipping calculation (the default): zero DB
	// queries to shipping_rates, zero external calls, zero shipping overhead
	// for digital-only merchants.
	ShippingModeNone ShippingMode = "none"
	// ShippingModeManual evaluates the merchant's active billing.shipping_rates
	// table by profile and destination specificity (postal prefix > state >
	// country > "*").
	ShippingModeManual ShippingMode = "manual"
	// ShippingModeExternal delegates shipping quoting to the merchant's
	// configured external shipping provider in Vault (shipping_providers/<key>),
	// falling back to the host-provided ShippingCalculator wired on
	// embedded.Deps.ShippingCalculator or, when nil, to the merchant's
	// configured ShippingSettings.Webhook endpoint.
	ShippingModeExternal ShippingMode = "external"
)

// Valid reports whether m is a recognized shipping mode.
func (m ShippingMode) Valid() bool {
	return m == ShippingModeNone || m == ShippingModeManual || m == ShippingModeExternal
}

// ShippingFallback controls how external shipping calculation behaves when the
// external ShippingCalculator or webhook fails or times out.
type ShippingFallback string

const (
	// ShippingFallbackFailClosed refuses shipping calculation with 503
	// shipping_calculation_failed on external failure (the default).
	ShippingFallbackFailClosed ShippingFallback = "fail_closed"
	// ShippingFallbackManual falls back to the merchant's manual
	// billing.shipping_rates table on external failure.
	ShippingFallbackManual ShippingFallback = "manual"
)

// Valid reports whether f is a recognized shipping fallback policy.
func (f ShippingFallback) Valid() bool {
	return f == ShippingFallbackFailClosed || f == ShippingFallbackManual
}

// FreeShippingBasis selects which subtotal amount is compared against a manual
// rate's free_threshold_amount.
type FreeShippingBasis string

const (
	// FreeShippingBasisPostDiscount evaluates free_threshold_amount against
	// subtotal - discount_amount (the default).
	FreeShippingBasisPostDiscount FreeShippingBasis = "post_discount"
	// FreeShippingBasisPreDiscount evaluates free_threshold_amount against
	// the pre-discount subtotal.
	FreeShippingBasisPreDiscount FreeShippingBasis = "pre_discount"
)

// Valid reports whether b is a recognized free-shipping basis.
func (b FreeShippingBasis) Valid() bool {
	return b == FreeShippingBasisPostDiscount || b == FreeShippingBasisPreDiscount
}

// ShippingDefaultSelection selects which quoted shipping option is chosen
// automatically when the buyer has not picked an option yet.
type ShippingDefaultSelection string

const (
	// ShippingDefaultCheapest selects the lowest-cost available option (the default).
	ShippingDefaultCheapest ShippingDefaultSelection = "cheapest"
	// ShippingDefaultFirst selects the first returned available option.
	ShippingDefaultFirst ShippingDefaultSelection = "first"
	// ShippingDefaultNone leaves no option selected until the buyer explicitly picks one.
	ShippingDefaultNone ShippingDefaultSelection = "none"
)

// Valid reports whether s is a recognized shipping default selection strategy.
func (s ShippingDefaultSelection) Valid() bool {
	return s == ShippingDefaultCheapest || s == ShippingDefaultFirst || s == ShippingDefaultNone
}

// ShippingProvider records which engine produced the shipping quote on a
// checkout session or invoice.
type ShippingProvider string

const (
	ShippingProviderNone     ShippingProvider = "none"
	ShippingProviderManual   ShippingProvider = "manual"
	ShippingProviderExternal ShippingProvider = "external"
)

// Valid reports whether p is a recognized shipping provider.
func (p ShippingProvider) Valid() bool {
	return p == ShippingProviderNone || p == ShippingProviderManual || p == ShippingProviderExternal
}

// ShippingProviderKind identifies a registered external shipping provider driver.
type ShippingProviderKind string

const (
	// ShippingProviderEasyPost delegates shipping rate and delivery-time quoting
	// to EasyPost REST v2.
	ShippingProviderEasyPost ShippingProviderKind = "easypost"
)

// ShippingProviderConfig is one merchant-declared external shipping provider
// account stored in Vault under shipping_providers/<key>. Credentials report
// presence only; secret values are write-only and never returned.
type ShippingProviderConfig struct {
	// ApplicationStatus appears on edits, where Revision names the saved revision.
	ApplicationStatus ConfigurationApplicationStatus `json:"application_status,omitempty"`
	Key               string                         `json:"key"`
	Kind              ShippingProviderKind           `json:"kind"`
	Environment       Environment                    `json:"environment"`
	Settings          map[string]any                 `json:"settings"`
	Credentials       map[string]PSPCredential       `json:"credentials"`
	Active            bool                           `json:"active"`
	Archived          bool                           `json:"archived"`
	Revision          int64                          `json:"revision"`
}

// SetShippingProviderParams creates or updates one merchant-owned external
// shipping provider document in Vault at its explicit revision.
// ExpectedRevision is 0 for a new key; edits name the revision read. Kind and
// environment are immutable once created. Omitted settings and credentials
// retain their stored values; supplied credential values are written and never
// returned. Archiving disables new quotes on this key while retaining the
// historical configuration record in Vault.
type SetShippingProviderParams struct {
	ExpectedRevision int64                `json:"expected_revision"`
	Kind             ShippingProviderKind `json:"kind"`
	Environment      Environment          `json:"environment"`
	Settings         map[string]any       `json:"settings,omitempty"`
	Credentials      map[string]string    `json:"credentials,omitempty"`
	Active           *bool                `json:"active,omitempty"`
	Archived         *bool                `json:"archived,omitempty"`
}

// ShippingAddress is a physical origin or destination address used for
// shipping calculation and fulfillment snapshots.
type ShippingAddress struct {
	// RecipientName is the optional recipient or warehouse contact name.
	RecipientName string `json:"recipient_name,omitempty" yaml:"recipient_name,omitempty"`
	// Line1 is the primary street address line.
	Line1 string `json:"line1" yaml:"line1"`
	// Line2 is the optional secondary address line (suite, unit, or building).
	Line2 string `json:"line2,omitempty" yaml:"line2,omitempty"`
	// City is the locality or city name.
	City string `json:"city" yaml:"city"`
	// State is the optional state, province, or administrative region.
	State string `json:"state,omitempty" yaml:"state,omitempty"`
	// PostalCode is the optional postal or ZIP code.
	PostalCode string `json:"postal_code,omitempty" yaml:"postal_code,omitempty"`
	// Country is an ISO 3166-1 alpha-2 country code (e.g. "US", "DE").
	Country string `json:"country" yaml:"country"`
	// Phone is the optional contact phone number for delivery carriers.
	Phone string `json:"phone,omitempty" yaml:"phone,omitempty"`
}

// ShippingWebhookConfig configures a standalone Standard-Webhooks-signed HTTP
// endpoint implementing shipping quote calculation when shipping.mode = "external"
// and no in-process embedded.Deps.ShippingCalculator is wired.
type ShippingWebhookConfig struct {
	// URL receives POST requests with ShippingQuoteRequest JSON and answers
	// ShippingQuoteResult JSON (https everywhere; http only on loopback hosts).
	URL string `json:"url" yaml:"url"`
	// SigningSecret is the Standard Webhooks secret ("whsec_<base64>") used to
	// sign outbound quote requests; omitted from configuration read responses.
	SigningSecret string `json:"signing_secret,omitempty" yaml:"signing_secret,omitempty"`
	// TimeoutSeconds overrides the default 5-second request timeout (1..15).
	TimeoutSeconds int `json:"timeout_seconds,omitempty" yaml:"timeout_seconds,omitempty"`
}

// ShippingSettings configures per-merchant shipping calculation in MerchantSettings.
type ShippingSettings struct {
	// Mode selects none (default), manual, or external.
	Mode ShippingMode `json:"mode,omitempty" yaml:"mode,omitempty"`
	// FallbackOnError selects fail_closed (default) or manual for external mode.
	FallbackOnError ShippingFallback `json:"fallback_on_error,omitempty" yaml:"fallback_on_error,omitempty"`
	// FreeShippingBasis selects post_discount (default) or pre_discount for
	// manual free_threshold_amount evaluation.
	FreeShippingBasis FreeShippingBasis `json:"free_shipping_basis,omitempty" yaml:"free_shipping_basis,omitempty"`
	// DefaultSelection selects cheapest (default), first, or none when no
	// option has been selected yet.
	DefaultSelection ShippingDefaultSelection `json:"default_selection,omitempty" yaml:"default_selection,omitempty"`
	// Taxable controls whether shipping charges are marked taxable for tax
	// calculation.
	Taxable bool `json:"taxable,omitempty" yaml:"taxable,omitempty"`
	// TaxCode is an optional vendor-neutral tax category code passed to
	// external tax calculators for the shipping charge.
	TaxCode string `json:"tax_code,omitempty" yaml:"tax_code,omitempty"`
	// QuoteTTLSeconds controls how long external shipping quotes remain fresh
	// before re-quoting (default 900s, clamped to 60..86400s).
	QuoteTTLSeconds int `json:"quote_ttl_seconds,omitempty" yaml:"quote_ttl_seconds,omitempty"`
	// DefaultHandlingDaysMin is the fallback minimum business-day handling time
	// when a shipping rate or external quote omits handling days.
	DefaultHandlingDaysMin *int `json:"default_handling_days_min,omitempty" yaml:"default_handling_days_min,omitempty"`
	// DefaultHandlingDaysMax is the fallback maximum business-day handling time
	// when a shipping rate or external quote omits handling days.
	DefaultHandlingDaysMax *int `json:"default_handling_days_max,omitempty" yaml:"default_handling_days_max,omitempty"`
	// OriginAddress is the merchant's ship-from address passed to external
	// shipping calculators.
	OriginAddress *ShippingAddress `json:"origin_address,omitempty" yaml:"origin_address,omitempty"`
	// Webhook configures a standalone signed HTTP shipping calculator when
	// shipping.mode = "external" and no Go ShippingCalculator is wired.
	Webhook *ShippingWebhookConfig `json:"webhook,omitempty" yaml:"webhook,omitempty"`
}

// DeliveryEstimate describes handling and carrier transit windows along with
// computed calendar delivery dates (ISO-8601 YYYY-MM-DD in the merchant's zone).
type DeliveryEstimate struct {
	HandlingDaysMin      *int    `json:"handling_days_min,omitempty"`
	HandlingDaysMax      *int    `json:"handling_days_max,omitempty"`
	TransitDaysMin       *int    `json:"transit_days_min,omitempty"`
	TransitDaysMax       *int    `json:"transit_days_max,omitempty"`
	EstimatedDeliveryMin *string `json:"estimated_delivery_min,omitempty"`
	EstimatedDeliveryMax *string `json:"estimated_delivery_max,omitempty"`
	Guaranteed           bool    `json:"guaranteed,omitempty"`
}

// ShippingCalculator is the pluggable vendor-neutral external shipping-cost
// and delivery-time engine wired by hosts via embedded.Deps.ShippingCalculator
// when a merchant configures shipping.mode = "external". Implementations must
// be safe for concurrent use and respect context deadlines.
type ShippingCalculator interface {
	Quote(ctx context.Context, req ShippingQuoteRequest) (ShippingQuoteResult, error)
}

// ShippingQuoteRequest is the input passed to ShippingCalculator.Quote.
type ShippingQuoteRequest struct {
	MerchantID        MerchantID          `json:"merchant_id"`
	CustomerID        *CustomerID         `json:"customer_id,omitempty"`
	Currency          catalog.Currency    `json:"currency"`
	Origin            *ShippingAddress    `json:"origin,omitempty"`
	Destination       ShippingAddress     `json:"destination"`
	Subtotal          catalog.Decimal     `json:"subtotal"`
	DiscountAmount    catalog.Decimal     `json:"discount_amount"`
	FreeShippingBasis FreeShippingBasis   `json:"free_shipping_basis"`
	Lines             []ShippingQuoteLine `json:"lines"`
}

// ShippingQuoteLine is one shippable line sent to ShippingCalculator.Quote.
type ShippingQuoteLine struct {
	Position        int                   `json:"position"`
	ProductID       ProductID             `json:"product_id"`
	PriceID         PriceID               `json:"price_id"`
	ShippingProfile string                `json:"shipping_profile"`
	ShippingSpec    *catalog.ShippingSpec `json:"shipping_spec,omitempty"`
	Description     string                `json:"description"`
	Quantity        int                   `json:"quantity"`
	Amount          catalog.Decimal       `json:"amount"`
	DiscountAmount  catalog.Decimal       `json:"discount_amount"`
}

// ShippingQuoteResult is returned by ShippingCalculator.Quote.
type ShippingQuoteResult struct {
	QuoteID   string                 `json:"quote_id,omitempty"`
	ExpiresAt *time.Time             `json:"expires_at,omitempty"`
	Options   []ShippingQuotedOption `json:"options"`
}

// ShippingQuotedOption is one shipping method option returned by a calculator
// or offered on a checkout quote.
type ShippingQuotedOption struct {
	OptionID         string            `json:"option_id"`
	Code             string            `json:"code"`
	DisplayName      string            `json:"display_name"`
	Description      string            `json:"description,omitempty"`
	Carrier          string            `json:"carrier,omitempty"`
	Service          string            `json:"service,omitempty"`
	Amount           catalog.Decimal   `json:"amount"`
	DeliveryEstimate *DeliveryEstimate `json:"delivery_estimate,omitempty"`
	ProviderRef      string            `json:"provider_ref,omitempty"`
}

// ShippingSnapshot is the immutable selected shipping option frozen onto a
// checkout session or invoice.
type ShippingSnapshot struct {
	Provider         ShippingProvider  `json:"provider"`
	QuoteID          *string           `json:"quote_id,omitempty"`
	ShippingRateID   *ShippingRateID   `json:"shipping_rate_id,omitempty"`
	OptionID         string            `json:"option_id"`
	Code             string            `json:"code"`
	DisplayName      string            `json:"display_name"`
	Description      *string           `json:"description,omitempty"`
	Carrier          *string           `json:"carrier,omitempty"`
	Service          *string           `json:"service,omitempty"`
	Amount           catalog.Decimal   `json:"amount"`
	OriginalAmount   *catalog.Decimal  `json:"original_amount,omitempty"`
	FreeShipping     bool              `json:"free_shipping,omitempty"`
	DeliveryEstimate *DeliveryEstimate `json:"delivery_estimate,omitempty"`
	ProviderRef      *string           `json:"provider_ref,omitempty"`
}

// ShippingRate is a merchant-configured immutable manual shipping zone rate.
// Its code, shipping_profile, currency, destination scope, pricing amounts,
// and delivery days are immutable once created; only display_name, description,
// and active may be updated.
type ShippingRate struct {
	ID                  ShippingRateID   `json:"id"`
	Code                string           `json:"code"`
	DisplayName         string           `json:"display_name"`
	Description         *string          `json:"description"`
	ShippingProfile     *string          `json:"shipping_profile"`
	Currency            catalog.Currency `json:"currency"`
	Country             string           `json:"country"`
	State               *string          `json:"state"`
	PostalCodePrefix    *string          `json:"postal_code_prefix"`
	BaseAmount          catalog.Decimal  `json:"base_amount"`
	PerExtraUnitAmount  catalog.Decimal  `json:"per_extra_unit_amount"`
	FreeThresholdAmount *catalog.Decimal `json:"free_threshold_amount"`
	HandlingDaysMin     *int             `json:"handling_days_min"`
	HandlingDaysMax     *int             `json:"handling_days_max"`
	TransitDaysMin      *int             `json:"transit_days_min"`
	TransitDaysMax      *int             `json:"transit_days_max"`
	Active              bool             `json:"active"`
	CreatedAt           time.Time        `json:"created_at"`
	UpdatedAt           time.Time        `json:"updated_at"`
}

// CreateShippingRateParams creates an immutable manual shipping zone rate.
type CreateShippingRateParams struct {
	Code                string           `json:"code"`
	DisplayName         string           `json:"display_name"`
	Description         *string          `json:"description,omitempty"`
	ShippingProfile     *string          `json:"shipping_profile,omitempty"`
	Currency            catalog.Currency `json:"currency"`
	Country             string           `json:"country"`
	State               *string          `json:"state,omitempty"`
	PostalCodePrefix    *string          `json:"postal_code_prefix,omitempty"`
	BaseAmount          catalog.Decimal  `json:"base_amount"`
	PerExtraUnitAmount  catalog.Decimal  `json:"per_extra_unit_amount,omitempty"`
	FreeThresholdAmount *catalog.Decimal `json:"free_threshold_amount,omitempty"`
	HandlingDaysMin     *int             `json:"handling_days_min,omitempty"`
	HandlingDaysMax     *int             `json:"handling_days_max,omitempty"`
	TransitDaysMin      *int             `json:"transit_days_min,omitempty"`
	TransitDaysMax      *int             `json:"transit_days_max,omitempty"`
	Active              *bool            `json:"active,omitempty"`
}

// UpdateShippingRateParams updates the mutable operational fields of a manual
// shipping rate (display_name, description, and active).
type UpdateShippingRateParams struct {
	DisplayName *string               `json:"display_name,omitempty"`
	Description catalog.Field[string] `json:"description,omitzero"`
	Active      *bool                 `json:"active,omitempty"`
}

// ShippingRateListParams lists a merchant's manual shipping rates, newest first.
type ShippingRateListParams struct {
	Country         string           `form:"country"`
	Currency        catalog.Currency `form:"currency"`
	Code            string           `form:"code"`
	ShippingProfile string           `form:"shipping_profile"`
	Active          *bool            `form:"active"`
	PageRequest
}
