package config

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

const writtenMerchant = `slug: shop
display_name: Shop
currencies: [{code: CREDITS, name: Credits, scale: 2}]
usage_billing:
  billing_day: 1
  currencies: [{credit_limit: 100 USD, minimum_invoice_amount: 5 USD, collection_threshold: 20 USD, delinquency_floor: 1 USD}]
balance_notices:
  low_amounts: [{amount: 2 USD}, {amount: 1.5 CREDITS}]
  due_amounts: [{amount: 10 USD}]
billing_policy:
  outstanding_cap_amount: 20 USD
  delinquency_amount_floor: 0.5 USD
  bad_spend_windows: [{key: hourly, window_seconds: 3600, limit: 1 EUR}]
  levels:
    - {tier: builder, outstanding_cap_amount: 50 USD, bad_spend_windows: []}
    - {entitlement: enterprise, collection_threshold_amount: 100 USD, bad_spend_windows: [{key: day, window_seconds: 86400, limit: 3 USD}]}
trust_tiers:
  - name: builder
    requirements: [{net_paid_amount: 5 USD, days_since_first_payment: 7}, {net_paid_amount: 0 EUR, days_since_first_payment: 30}]
delegated_invoker_wasted_spend_limits: [{key: day, window_seconds: 86400, limit: 0.25 USD}]
`

// A merchant document's amounts are written with their currency, which each
// entry takes from them, naming none of its own; its settings hold native
// units, a unit's in the scale the document declares, and write back the
// same, a requirement of days alone with its zero amount.
func TestMerchantAmountsAreWritten(t *testing.T) {
	m, _, err := ParseMerchantDocument([]byte(writtenMerchant))
	require.NoError(t, err)
	usage := m.UsageBilling.Currencies[0]
	require.Equal(t, [4]int64{100_000_000, 5_000_000, 20_000_000, 1_000_000}, [4]int64{usage.CreditLimit, usage.MinimumInvoiceAmount, *usage.CollectionThreshold, *usage.DelinquencyFloor})
	require.EqualValues(t, "USD", usage.Currency)
	low := m.BalanceNotices.LowAmounts
	require.Equal(t, []billing.BalanceNoticeAmount{{Currency: "USD", Amount: 2_000_000}, {Currency: "CREDITS", Amount: 150}}, low)
	require.Equal(t, []billing.BalanceNoticeAmount{{Currency: "USD", Amount: 10_000_000}}, m.BalanceNotices.DueAmounts)
	policy := m.BillingPolicy
	require.EqualValues(t, "USD", policy.PolicyCurrency, "a policy names its currency through its amounts, its levels' included")
	require.EqualValues(t, 20_000_000, *policy.OutstandingCapAmount)
	require.EqualValues(t, 500_000, *policy.DelinquencyAmountFloor)
	require.Equal(t, []billing.BudgetWindow{{Key: "hourly", WindowSeconds: 3600, Limit: 1_000_000, Currency: "EUR"}}, *policy.BadSpendWindows)
	require.EqualValues(t, 50_000_000, *policy.Levels[0].OutstandingCapAmount)
	require.NotNil(t, policy.Levels[0].BadSpendWindows, "an empty list is named")
	require.Empty(t, *policy.Levels[0].BadSpendWindows)
	require.EqualValues(t, 100_000_000, *policy.Levels[1].CollectionThresholdAmount)
	require.Equal(t, []billing.BudgetWindow{{Key: "day", WindowSeconds: 86400, Limit: 3_000_000, Currency: "USD"}}, *policy.Levels[1].BadSpendWindows)
	require.Equal(t, []billing.TrustTierRequirement{{Currency: "USD", NetPaidAmount: 5_000_000, DaysSinceFirstPayment: 7}, {Currency: "EUR", DaysSinceFirstPayment: 30}}, m.TrustTiers[0].Requirements)
	require.Equal(t, []billing.BudgetWindow{{Key: "day", WindowSeconds: 86400, Limit: 250_000, Currency: "USD"}}, m.DelegatedInvokerWastedSpendLimits)

	raw, err := json.Marshal(m.MerchantSettings)
	require.NoError(t, err)
	var tree map[string]any
	require.NoError(t, json.Unmarshal(raw, &tree))
	require.NoError(t, WriteMerchantAmounts(tree))
	written, err := json.Marshal(tree)
	require.NoError(t, err)
	for _, text := range []string{`"100 USD"`, `"1.5 CREDITS"`, `"10 USD"`, `"0.5 USD"`, `"1 EUR"`, `"5 USD"`, `"0 EUR"`, `"0.25 USD"`, `"50 USD"`, `"3 USD"`} {
		require.Contains(t, string(written), text)
	}
	require.NotContains(t, string(written), `"currency"`)
	require.NotContains(t, string(written), `"policy_currency"`)
	require.Contains(t, string(written), `"bad_spend_windows":[]`)
	require.NoError(t, ReadMerchantAmounts(tree))
	var back billing.MerchantSettings
	again, err := json.Marshal(tree)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(again, &back))
	require.Equal(t, m.MerchantSettings.UsageBilling, back.UsageBilling)
	require.Equal(t, m.MerchantSettings.BalanceNotices, back.BalanceNotices)
	require.Equal(t, m.MerchantSettings.BillingPolicy, back.BillingPolicy)
	require.Equal(t, m.MerchantSettings.TrustTiers, back.TrustTiers)
	require.Equal(t, m.MerchantSettings.DelegatedInvokerWastedSpendLimits, back.DelegatedInvokerWastedSpendLimits)
}

// The integer form is refused naming the written amount it means, and so is
// a separate currency; amounts of one entry in two currencies, or past their
// unit's scale, are refused.
func TestMerchantAmountRefusals(t *testing.T) {
	for document, refusal := range map[string]string{
		"slug: shop\ndisplay_name: Shop\ntrust_tiers: [{name: b, requirements: [{currency: USD, net_paid_amount: \"5000000\"}]}]\n":                `trust_tiers[0].requirements[0].net_paid_amount "5000000" needs a currency: write "5 USD", with no separate currency`,
		"slug: shop\ndisplay_name: Shop\ntrust_tiers: [{name: b, requirements: [{currency: USD, days_since_first_payment: 7}]}]\n":                 `trust_tiers[0].requirements[0] takes its currency from its amounts: write net_paid_amount: "0 USD", with no separate currency`,
		"slug: shop\ndisplay_name: Shop\nbilling_policy: {policy_currency: USD, outstanding_cap_amount: 20000000}\n":                               `billing_policy.outstanding_cap_amount "20000000" needs a currency: write "20 USD", with no separate policy_currency`,
		"slug: shop\ndisplay_name: Shop\nbilling_policy: {policy_currency: EUR, outstanding_cap_amount: 20 USD}\n":                                 `billing_policy takes its currency from its amounts: write outstanding_cap_amount: "20 USD", with no separate policy_currency`,
		"slug: shop\ndisplay_name: Shop\nbilling_policy: {outstanding_cap_amount: 20 USD, collection_threshold_amount: 5 EUR}\n":                   `collection_threshold_amount "5 EUR" is in EUR, but its outstanding_cap_amount is in USD`,
		"slug: shop\ndisplay_name: Shop\nbilling_policy: {outstanding_cap_amount: 20 USD, levels: [{tier: t, outstanding_cap_amount: 5 EUR}]}\n":   `billing_policy.levels[0]'s amounts are in EUR, but its policy's are in USD`,
		"slug: shop\ndisplay_name: Shop\nbilling_policy: {bad_spend_windows: [{key: h, window_seconds: 60, limit: 100}]}\n":                        `bad_spend_windows[0].limit "100" needs a currency: write it in major units`,
		"slug: shop\ndisplay_name: Shop\nbilling_policies: [{name: p}]\n":                                                                          `billing_policies: removed: one billing_policy replaces them`,
		"slug: shop\ndisplay_name: Shop\nbilling_policy_bindings: [{policy: p}]\n":                                                                 `billing_policy_bindings: removed: a billing_policy level names the tier`,
		"slug: shop\ndisplay_name: Shop\nbalance_notices: {low_amounts: [{currency: USD, amount: 2 USD}]}\n":                                       `balance_notices.low_amounts[0] takes its currency from its amounts: write amount: "2 USD", with no separate currency`,
		"slug: shop\ndisplay_name: Shop\ncurrencies: [{code: GOLD, name: Gold, scale: 0}]\nbalance_notices: {low_amounts: [{amount: 1.5 GOLD}]}\n": `"1.5 GOLD": GOLD counts 0 decimal places`,
		"slug: shop\ndisplay_name: Shop\ncurrencies: [{code: GOLD, name: Gold, scale: 7}]\nbalance_notices: {low_amounts: [{amount: 1 GOLD}]}\n":   `currencies[0].scale must be a whole number from 0 to 6`,
		"slug: shop\ndisplay_name: Shop\nusage_billing: {billing_day: 1, currencies: [{currency: USD}]}\n":                                         `usage_billing.currencies[0] names its currency through its amounts: write one, as in credit_limit: "0 USD"`,
		"slug: shop\ndisplay_name: Shop\nusage_billing: {billing_day: 1, currencies: [{credit_limit: 0.0000001 USD}]}\n":                           `at most 6 decimal places`,
	} {
		_, _, err := ParseMerchantDocument([]byte(document))
		require.ErrorContains(t, err, refusal, document)
	}
}

// Every money field of a merchant document, an int64 written as a string, is
// where merchantAmounts reads and writes amounts.
func TestMerchantAmountsCoverEveryAmount(t *testing.T) {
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
			if base := f.Type; (base.Kind() == reflect.Int64 || base.Kind() == reflect.Pointer && base.Elem().Kind() == reflect.Int64) && slices.Contains(tag[1:], "string") {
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
