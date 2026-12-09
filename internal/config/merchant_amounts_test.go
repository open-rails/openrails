package config

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

const writtenMerchant = `slug: shop
display_name: Shop
pricing_units: [{code: CREDITS, name: Credits, scale: 2}]
usage_billing:
  billing_day: 1
  currencies: [{credit_limit: 100 USD, minimum_invoice_amount: 5 USD, collection_threshold: 20 USD, delinquency_grace_days: 7, delinquency_floor: 1 USD}]
balance_notices:
  low_amounts: [{amount: 2 USD}, {amount: 1.5 CREDITS}]
`

// A merchant document's amounts are written with their currency, which each
// entry takes from them, naming none of its own; its settings hold native
// units, a unit's in the scale the document declares, and write back the
// same.
func TestMerchantAmountsAreWritten(t *testing.T) {
	m, _, err := ParseMerchantDocument([]byte(writtenMerchant))
	require.NoError(t, err)
	usage := m.UsageBilling.Currencies[0]
	require.Equal(t, [4]catalog.Decimal{"100", "5", "20", "1"}, [4]catalog.Decimal{usage.CreditLimit, usage.MinimumInvoiceAmount, *usage.CollectionThreshold, *usage.DelinquencyFloor})
	require.NotNil(t, usage.DelinquencyGraceDays)
	require.Equal(t, 7, *usage.DelinquencyGraceDays)
	require.EqualValues(t, "USD", usage.Currency)
	low := m.BalanceNotices.LowAmounts
	require.Equal(t, []billing.BalanceNoticeAmount{{Currency: "USD", Amount: "2"}, {Currency: "CREDITS", Amount: "1.5"}}, low)

	raw, err := json.Marshal(m.MerchantSettings)
	require.NoError(t, err)
	var tree map[string]any
	require.NoError(t, json.Unmarshal(raw, &tree))
	require.NoError(t, WriteMerchantAmounts(tree))
	written, err := json.Marshal(tree)
	require.NoError(t, err)
	for _, text := range []string{`"100 USD"`, `"1.5 CREDITS"`, `"20 USD"`, `"1 USD"`} {
		require.Contains(t, string(written), text)
	}
	require.NotContains(t, string(written), `"currency"`)
	require.NoError(t, ReadMerchantAmounts(tree))
	var back billing.MerchantSettings
	again, err := json.Marshal(tree)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(again, &back))
	require.Equal(t, m.MerchantSettings.UsageBilling, back.UsageBilling)
	require.Equal(t, m.MerchantSettings.BalanceNotices, back.BalanceNotices)
}

// History records a merchant's settings in native units and reads them
// back as the same decimals; an amount left unset is zero, an optional one
// absent.
func TestMerchantAmountsAreStoredNative(t *testing.T) {
	settings := billing.MerchantSettings{
		UsageBilling:   &billing.UsageBillingSettings{BillingDay: 1, Currencies: []billing.UsageBillingCurrency{{Currency: "USD", CreditLimit: "30"}}},
		BalanceNotices: &billing.BalanceNoticeSettings{LowAmounts: []billing.BalanceNoticeAmount{{Currency: "USD", Amount: "2.5"}}},
	}
	raw, err := json.Marshal(settings)
	require.NoError(t, err)
	var tree map[string]any
	require.NoError(t, json.Unmarshal(raw, &tree))
	require.NoError(t, StoredMerchantAmounts(tree))
	usage := tree["usage_billing"].(map[string]any)["currencies"].([]any)[0].(map[string]any)
	require.Equal(t, "30000000", usage["credit_limit"])
	require.Equal(t, "0", usage["minimum_invoice_amount"], "an unset amount is zero")
	require.Nil(t, usage["collection_threshold"], "an unset optional amount stays absent")
	require.Equal(t, "2500000", tree["balance_notices"].(map[string]any)["low_amounts"].([]any)[0].(map[string]any)["amount"])

	require.NoError(t, WireMerchantAmounts(tree))
	again, err := json.Marshal(tree)
	require.NoError(t, err)
	var back billing.MerchantSettings
	require.NoError(t, json.Unmarshal(again, &back))
	require.Equal(t, catalog.Decimal("30"), back.UsageBilling.Currencies[0].CreditLimit)
	require.Equal(t, catalog.Decimal("0"), back.UsageBilling.Currencies[0].MinimumInvoiceAmount)
	require.Nil(t, back.UsageBilling.Currencies[0].CollectionThreshold)
	require.Equal(t, catalog.Decimal("2.5"), back.BalanceNotices.LowAmounts[0].Amount)
}

// The integer form is refused naming the written amount it means, and so is
// a separate currency; amounts of one entry in two currencies, or past their
// unit's scale, are refused.
func TestMerchantAmountRefusals(t *testing.T) {
	for document, refusal := range map[string]string{
		"slug: shop\ndisplay_name: Shop\nbilling_policies: [{name: p}]\n":                                                                             `billing_policies: removed`,
		"slug: shop\ndisplay_name: Shop\ncard_vault: platform\n":                                                                                      `card_vault: removed: each card PSP names where its new cards go`,
		"slug: shop\ndisplay_name: Shop\ncharge_psps: [stripe]\n":                                                                                     `charge_psps: removed: a PSP takes new payments unless its takes_new_payments is false`,
		"slug: shop\ndisplay_name: Shop\nrail_merchant_accounts: {}\n":                                                                                `rail_merchant_accounts: removed: renamed psps`,
		"slug: shop\ndisplay_name: Shop\nprovider_accounts: {}\n":                                                                                     `provider_accounts: removed: renamed psps`,
		"slug: shop\ndisplay_name: Shop\nissuer: https://auth.example\n":                                                                              `issuer: removed: belongs in the host's code (MerchantDeclaration.Issuer)`,
		"slug: shop\ndisplay_name: Shop\nbilling_policy_bindings: [{policy: p}]\n":                                                                    `billing_policy_bindings: removed`,
		"slug: shop\ndisplay_name: Shop\nbilling_policy: {delinquency_grace_days: 7}\n":                                                               `billing_policy: removed`,
		"slug: shop\ndisplay_name: Shop\ndelegated_invoker_wasted_spend_limits: [{key: burst, window_seconds: 900, limit: 5 USD}]\n":                  `delegated_invoker_wasted_spend_limits: removed: OpenRails no longer bills failed usage`,
		"slug: shop\ndisplay_name: Shop\ntrust_tiers: [{name: b, requirements: [{net_paid_amount: 5 USD}]}]\n":                                        `trust_tiers: removed: OpenRails has no trust tiers`,
		"slug: shop\ndisplay_name: Shop\narrears_grace_days: 7\n":                                                                                     `arrears_grace_days: removed`,
		"slug: shop\ndisplay_name: Shop\nbalance_notices: {low_amounts: [{currency: USD, amount: 2 USD}]}\n":                                          `balance_notices.low_amounts[0] takes its currency from its amounts: write amount: "2 USD", with no separate currency`,
		"slug: shop\ndisplay_name: Shop\ncurrencies: [{code: GOLD, name: Gold, scale: 0}]\n":                                                          `currencies: removed: renamed pricing_units`,
		"slug: shop\ndisplay_name: Shop\ncustodians: {bt: {kind: basis_theory, account_id: t1}}\n":                                                    `custodians: removed: renamed card_vaults`,
		"slug: shop\ndisplay_name: Shop\npsps: {mobius: {rail: nmi, gateway_id: \"123\", custodian: bt}}\n":                                           `psps.mobius.custodian: removed: renamed card_vault`,
		"slug: shop\ndisplay_name: Shop\npricing_units: [{code: GOLD, name: Gold, scale: 0}]\nbalance_notices: {low_amounts: [{amount: 1.5 GOLD}]}\n": `"1.5 GOLD": GOLD counts 0 decimal places`,
		"slug: shop\ndisplay_name: Shop\npricing_units: [{code: GOLD, name: Gold, scale: 7}]\nbalance_notices: {low_amounts: [{amount: 1 GOLD}]}\n":   `pricing_units[0].scale must be a whole number from 0 to 6`,
		"slug: shop\ndisplay_name: Shop\nusage_billing: {billing_day: 1, currencies: [{currency: USD}]}\n":                                            `usage_billing.currencies[0] names its currency through its amounts: write one, as in credit_limit: "0 USD"`,
		"slug: shop\ndisplay_name: Shop\nusage_billing: {billing_day: 1, currencies: [{credit_limit: 0.0000001 USD}]}\n":                              `at most 6 decimal places`,
		"slug: shop\ndisplay_name: Shop\nusage_billing: {billing_day: 1, currencies: [{credit_limit: 20 USD, collection_threshold: 5 EUR}]}\n":        `collection_threshold "5 EUR" is in EUR, but its credit_limit is in USD`,
	} {
		_, _, err := ParseMerchantDocument([]byte(document))
		require.ErrorContains(t, err, refusal, document)
	}
}

// Every money field of a merchant document, a catalog.Decimal, is where
// merchantAmounts reads and writes amounts.
func TestMerchantAmountsCoverEveryAmount(t *testing.T) {
	decimalType := reflect.TypeFor[catalog.Decimal]()
	var found []string
	var walk func(reflect.Type, string)
	seen := map[reflect.Type]bool{}
	walk = func(shape reflect.Type, path string) {
		for shape.Kind() == reflect.Pointer || shape.Kind() == reflect.Slice {
			if shape.Kind() == reflect.Slice {
				path += "[]"
			}
			shape = shape.Elem()
		}
		if shape.Kind() != reflect.Struct || seen[shape] {
			return
		}
		seen[shape] = true
		defer delete(seen, shape)
		for i := 0; i < shape.NumField(); i++ {
			f := shape.Field(i)
			tag := strings.Split(f.Tag.Get("json"), ",")
			name := tag[0]
			at := path
			if !(name == "" && f.Anonymous) {
				if name == "" || name == "-" {
					continue
				}
				at = strings.TrimPrefix(path+"."+name, ".")
			}
			if base := f.Type; base == decimalType || (base.Kind() == reflect.Pointer && base.Elem() == decimalType) {
				found = append(found, at)
			}
			walk(f.Type, at)
		}
	}
	walk(reflect.TypeFor[billing.MerchantSettings](), "")
	var declared []string
	for _, spec := range merchantAmounts {
		for _, key := range spec.amounts {
			declared = append(declared, spec.path+"."+key)
		}
	}
	slices.Sort(found)
	slices.Sort(declared)
	require.Equal(t, declared, found)
}
