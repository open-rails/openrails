package contract

import (
	"reflect"

	"github.com/open-rails/openrails/catalog"
)

// A catalog document's declarations as their codecs read and write them:
// every amount a string in major units with its currency ("9.99 USD"), and
// readable durations beside their hours. The catalog types hold native
// units; documentMirrors pins each mirror's members to its type's.

// ApplyProduct is catalog.ApplyProduct in a document.
type ApplyProduct struct {
	DisplayName          catalog.Field[string]              `json:"display_name,omitzero"`
	Description          catalog.Field[string]              `json:"description,omitzero"`
	TierGroup            catalog.Field[string]              `json:"tier_group,omitzero"`
	TierRank             catalog.Field[int]                 `json:"tier_rank,omitzero"`
	Archived             catalog.Field[bool]                `json:"archived,omitzero"`
	Ownership            catalog.Field[catalog.Ownership]   `json:"ownership,omitzero"`
	Entitlements         catalog.Field[[]string]            `json:"entitlements,omitzero"`
	RequiredEntitlements catalog.Field[[]string]            `json:"required_entitlements,omitzero"`
	CreditGrant          catalog.Field[CreditGrantDocument] `json:"credit_grant,omitzero"`
	Prices               map[string]ApplyPrice              `json:"prices,omitempty"`
	ProviderPrices       map[string]ApplyProviderPrice      `json:"provider_prices,omitempty"`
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
	Metered  *catalog.MeteredPrice           `json:"metered,omitempty"`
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

// documentMirrors pairs each mirror with its catalog type and the members a
// document writes in place of the type's.
var documentMirrors = []struct {
	mirror, native reflect.Type
	drop, add      []string
}{
	{reflect.TypeFor[ApplyProduct](), reflect.TypeFor[catalog.ApplyProduct](), nil, nil},
	{reflect.TypeFor[CreditGrantDocument](), reflect.TypeFor[catalog.CreditGrantSpec](), nil, nil},
	{reflect.TypeFor[ApplyPrice](), reflect.TypeFor[catalog.ApplyPrice](), nil, nil},
	{reflect.TypeFor[ApplyFixedPrice](), reflect.TypeFor[catalog.ApplyFixedPrice](), []string{"unit_amount"}, []string{"amount", "access_duration", "billing_interval"}},
	{reflect.TypeFor[CustomerAmountDocument](), reflect.TypeFor[catalog.CustomerAmount](), nil, nil},
	{reflect.TypeFor[ApplyProviderPrice](), reflect.TypeFor[catalog.ApplyProviderPrice](), []string{"unit_amount"}, []string{"amount", "access_duration", "billing_interval"}},
}
