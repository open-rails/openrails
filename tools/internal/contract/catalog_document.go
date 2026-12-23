package contract

import (
	"reflect"
	"time"

	"github.com/open-rails/openrails/catalog"
)

// A catalog document's declarations as their codecs read and write them:
// every amount a string in major units with its currency ("9.99 USD"), every
// quantity a decimal string in its meter's unit ("1.5"), and readable
// durations beside their hours. The catalog types hold major-unit decimals
// without currency suffixes; documentMirrors pins each mirror's members to its type's.

// ApplyProduct is catalog.ApplyProduct in a document.
type ApplyProduct struct {
	DisplayName          catalog.Field[string]               `json:"display_name,omitzero"`
	Description          catalog.Field[string]               `json:"description,omitzero"`
	TierGroup            catalog.Field[string]               `json:"tier_group,omitzero"`
	TierRank             catalog.Field[int]                  `json:"tier_rank,omitzero"`
	Archived             catalog.Field[bool]                 `json:"archived,omitzero"`
	Ownership            catalog.Field[catalog.Ownership]    `json:"ownership,omitzero"`
	ShippingProfile      catalog.Field[string]               `json:"shipping_profile,omitzero"`
	ShippingSpec         catalog.Field[catalog.ShippingSpec] `json:"shipping_spec,omitzero"`
	Entitlements         catalog.Field[[]string]             `json:"entitlements,omitzero"`
	RequiredEntitlements catalog.Field[[]string]             `json:"required_entitlements,omitzero"`
	CreditGrant          catalog.Field[CreditGrantDocument]  `json:"credit_grant,omitzero"`
	Prices               map[string]ApplyPrice               `json:"prices,omitempty"`
	ProviderPrices       map[string]ApplyProviderPrice       `json:"provider_prices,omitempty"`
}

// CreditGrantDocument is catalog.CreditGrantSpec in a document: its amount
// written in the merchant's unit, which gives its currency, or its currency,
// from_payment and the unit's price in a currency.
type CreditGrantDocument struct {
	Currency         catalog.Currency `json:"currency,omitempty"`
	Amount           string           `json:"amount,omitempty" contract:"written"`
	FromPayment      bool             `json:"from_payment,omitempty"`
	UnitPrice        string           `json:"unit_price,omitempty" contract:"written"`
	ExpiresAfterDays *int             `json:"expires_after_days,omitempty"`
}

// ApplyPrice is catalog.ApplyPrice in a document.
type ApplyPrice struct {
	ID       string                          `json:"id,omitempty"`
	Kind     catalog.PriceKind               `json:"kind"`
	Currency catalog.Field[catalog.Currency] `json:"currency,omitzero"`
	Archived catalog.Field[bool]             `json:"archived,omitzero"`
	Fixed    *ApplyFixedPrice                `json:"fixed,omitempty"`
	Metered  *MeteredPriceDocument           `json:"metered,omitempty"`
	Schedule []MeteredPriceIntervalDocument  `json:"schedule,omitempty"`
}

// MeteredPriceIntervalDocument is one half-open window with written amounts.
type MeteredPriceIntervalDocument struct {
	EffectiveFrom  catalog.Field[time.Time]        `json:"effective_from" binding:"required"`
	EffectiveUntil catalog.Field[time.Time]        `json:"effective_until" binding:"required"`
	Currency       catalog.Field[catalog.Currency] `json:"currency,omitzero"`
	Metered        MeteredPriceDocument            `json:"metered" binding:"required"`
}

// ApplyFixedPrice is catalog.ApplyFixedPrice in a document: its amount, never
// its unit_amount.
type ApplyFixedPrice struct {
	Amount                string                                `json:"amount,omitempty" contract:"written"`
	AccessDuration        catalog.Field[string]                 `json:"access_duration,omitzero"`
	AccessDurationHours   catalog.Field[int]                    `json:"access_duration_hours,omitzero"`
	BillingInterval       catalog.Field[string]                 `json:"billing_interval,omitzero"`
	BillingIntervalHours  catalog.Field[int]                    `json:"billing_interval_hours,omitzero"`
	BillingIntervalMonths catalog.Field[int]                    `json:"billing_interval_months,omitzero"`
	CustomerAmount        catalog.Field[CustomerAmountDocument] `json:"customer_amount,omitzero"`
	Quantity              catalog.Field[catalog.Quantity]       `json:"quantity,omitzero"`
	SellVia               catalog.Field[[]catalog.SellVia]      `json:"sell_via,omitzero"`
}

// CustomerAmountDocument is catalog.CustomerAmount in a document.
type CustomerAmountDocument struct {
	MinAmount string `json:"min_amount" contract:"written"`
	MaxAmount string `json:"max_amount" contract:"written"`
}

// ApplyProviderPrice is catalog.ApplyProviderPrice in a document: declared
// terms' amount, never their unit_amount.
type ApplyProviderPrice struct {
	PSP                      string                `json:"psp"`
	PlanID                   string                `json:"plan_id,omitempty"`
	PriceID                  string                `json:"price_id,omitempty"`
	FlexID                   string                `json:"flex_id,omitempty"`
	RecurringBillingOptionID string                `json:"recurring_billing_option_id,omitempty"`
	Currency                 catalog.Currency      `json:"currency,omitempty"`
	Amount                   string                `json:"amount,omitempty" contract:"written"`
	BillingInterval          string                `json:"billing_interval,omitempty"`
	BillingIntervalHours     *int                  `json:"billing_interval_hours,omitempty"`
	AccessDuration           catalog.Field[string] `json:"access_duration,omitzero"`
	AccessDurationHours      catalog.Field[int]    `json:"access_duration_hours,omitzero"`
	OneOff                   bool                  `json:"one_off,omitempty"`
	Archived                 catalog.Field[bool]   `json:"archived,omitzero"`
}

// MeteredPriceDocument is catalog.MeteredPrice in a document: its rate
// card's amounts written, and its quantities in the meter's unit.
type MeteredPriceDocument struct {
	Meter   string              `json:"meter"`
	Filter  map[string][]string `json:"filter,omitempty"`
	Pricing RatePriceDocument   `json:"pricing"`
}

// RatePriceDocument is catalog.RatePrice in a document.
type RatePriceDocument struct {
	Model   catalog.Model         `json:"model"`
	PerUnit *PerUnitPriceDocument `json:"per_unit,omitempty"`
	Tiered  *TieredPriceDocument  `json:"tiered,omitempty"`
	Package *PackagePriceDocument `json:"package,omitempty"`
}

// PerUnitPriceDocument is catalog.PerUnitPrice in a document.
type PerUnitPriceDocument struct {
	UnitAmount    string          `json:"unit_amount,omitempty" contract:"written"`
	DivideBy      int64           `json:"divide_by,omitempty"`
	Round         catalog.Round   `json:"round,omitempty"`
	MaximumAmount string          `json:"maximum_amount,omitempty" contract:"written"`
	Matrix        *MatrixDocument `json:"matrix,omitempty"`
}

// TieredPriceDocument is catalog.TieredPrice in a document.
type TieredPriceDocument struct {
	Mode  catalog.TierMode   `json:"mode,omitempty"`
	Tiers []RateTierDocument `json:"tiers,omitempty"`
}

// RateTierDocument is catalog.RateTier in a document.
type RateTierDocument struct {
	UpTo       *string `json:"up_to" contract:"quantity"`
	UnitAmount string  `json:"unit_amount,omitempty" contract:"written"`
	FlatAmount string  `json:"flat_amount,omitempty" contract:"written"`
}

// MatrixDocument is catalog.Matrix in a document.
type MatrixDocument struct {
	Dimensions []string                      `json:"dimensions"`
	Cells      map[string]MatrixCellDocument `json:"cells"`
}

// MatrixCellDocument is catalog.MatrixCell in a document.
type MatrixCellDocument struct {
	UnitAmount    string `json:"unit_amount" contract:"written"`
	MaximumAmount string `json:"maximum_amount,omitempty" contract:"written"`
}

// PackagePriceDocument is catalog.PackagePrice in a document.
type PackagePriceDocument struct {
	Amount      string `json:"amount,omitempty" contract:"written"`
	PackageSize string `json:"package_size,omitempty" contract:"quantity"`
	FreeUnits   string `json:"free_units,omitempty" contract:"quantity"`
}

// documentMirrors pairs each mirror with its catalog type and the members a
// document writes in place of the type's.
var documentMirrors = []struct {
	mirror, native reflect.Type
	drop, add      []string
}{
	{reflect.TypeFor[ApplyProduct](), reflect.TypeFor[catalog.ApplyProduct](), nil, nil},
	{reflect.TypeFor[CreditGrantDocument](), reflect.TypeFor[catalog.CreditGrantSpec](), nil, nil},
	{reflect.TypeFor[ApplyPrice](), reflect.TypeFor[catalog.ApplyPrice](), nil, nil},
	{reflect.TypeFor[MeteredPriceIntervalDocument](), reflect.TypeFor[catalog.MeteredPriceInterval](), nil, nil},
	{reflect.TypeFor[ApplyFixedPrice](), reflect.TypeFor[catalog.ApplyFixedPrice](), []string{"unit_amount"}, []string{"amount", "access_duration", "billing_interval"}},
	{reflect.TypeFor[CustomerAmountDocument](), reflect.TypeFor[catalog.CustomerAmount](), nil, nil},
	{reflect.TypeFor[ApplyProviderPrice](), reflect.TypeFor[catalog.ApplyProviderPrice](), []string{"unit_amount"}, []string{"amount", "access_duration", "billing_interval"}},
	{reflect.TypeFor[MeteredPriceDocument](), reflect.TypeFor[catalog.MeteredPrice](), nil, nil},
	{reflect.TypeFor[RatePriceDocument](), reflect.TypeFor[catalog.RatePrice](), nil, nil},
	{reflect.TypeFor[PerUnitPriceDocument](), reflect.TypeFor[catalog.PerUnitPrice](), nil, nil},
	{reflect.TypeFor[TieredPriceDocument](), reflect.TypeFor[catalog.TieredPrice](), nil, nil},
	{reflect.TypeFor[RateTierDocument](), reflect.TypeFor[catalog.RateTier](), nil, nil},
	{reflect.TypeFor[MatrixDocument](), reflect.TypeFor[catalog.Matrix](), nil, nil},
	{reflect.TypeFor[MatrixCellDocument](), reflect.TypeFor[catalog.MatrixCell](), nil, nil},
	{reflect.TypeFor[PackagePriceDocument](), reflect.TypeFor[catalog.PackagePrice](), nil, nil},
}
