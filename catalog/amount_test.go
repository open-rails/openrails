package catalog

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/currency"
)

// A written amount is exact in its currency's scale: a merchant's unit to
// six places. More places, a float spelling or no currency is refused.
func TestParseAmount(t *testing.T) {
	for text, want := range map[string]Amount{
		"0.001 USD":       {1_000, "USD"},
		"9.99 usd":        {9_990_000, "USD"},
		"10 USD":          {10_000_000, "USD"},
		"0 USD":           {0, "USD"},
		"1500 JPY":        {15_000_000, "JPY"},
		"0.000000001 SOL": {1, "SOL"},
		"1.5 CREDITS":     {1_500_000, "CREDITS"},
		"007.10 EUR":      {7_100_000, "EUR"},
	} {
		got, err := ParseAmount(text)
		require.NoError(t, err, text)
		require.Equal(t, want, got, text)
	}
	for text, refusal := range map[string]string{
		"0.0000001 USD":      "at most 6 decimal places",
		"1.2345678 CREDITS":  "at most 6 decimal places",
		"1e3 USD":            "non-negative plain decimal",
		"-1 USD":             "non-negative plain decimal",
		"1. USD":             "non-negative plain decimal",
		"1000":               "needs a decimal value and a currency",
		"1 XYZ":              "unknown currency",
		"99999999999999 USD": "exceeds",
	} {
		_, err := ParseAmount(text)
		require.ErrorContains(t, err, refusal, text)
	}
	for _, a := range []Amount{{1_000, "USD"}, {9_990_000, "USD"}, {0, "USD"}, {1, "SOL"}, {15_000_000, "JPY"}, {1_500_000, "CREDITS"}} {
		back, err := ParseAmount(a.String())
		require.NoError(t, err)
		require.Equal(t, a, back, a.String())
	}
	require.Equal(t, "0.001 USD", Amount{1_000, "USD"}.String())
	require.Equal(t, currency.MaxUnitScale, UnitScale, "a unit is written to the most places it counts")
	require.Equal(t, "10 USD", Amount{10_000_000, "USD"}.String())
}

// Every money field of a rate card is an int64 written as a string and named
// ...amount, the rule a document reads and writes its amounts by.
func TestRateCardAmountsAreNamedAmount(t *testing.T) {
	seen := map[reflect.Type]bool{}
	var walk func(reflect.Type)
	walk = func(shape reflect.Type) {
		for shape.Kind() == reflect.Pointer || shape.Kind() == reflect.Slice || shape.Kind() == reflect.Map {
			shape = shape.Elem()
		}
		if shape.Kind() != reflect.Struct || seen[shape] {
			return
		}
		seen[shape] = true
		for i := 0; i < shape.NumField(); i++ {
			field := shape.Field(i)
			tag := strings.Split(field.Tag.Get("json"), ",")
			stringed := strings.Contains(field.Tag.Get("json"), ",string")
			require.Equal(t, stringed, strings.HasSuffix(tag[0], "amount"), "%s.%s", shape.Name(), field.Name)
			if stringed {
				require.Equal(t, reflect.Int64, field.Type.Kind(), "%s.%s", shape.Name(), field.Name)
			}
			walk(field.Type)
		}
	}
	walk(reflect.TypeFor[RatePrice]())
}

const writtenCatalog = `schema_version: 1
meters:
  calls: {event_type: call, aggregation: count}
  tokens: {event_type: chat, value_property: tokens, aggregation: sum, dimensions: {model: model}}
limits:
  spend: {meter: rated-spend, capacity: "5 USD", reset: {kind: month}}
products:
  api:
    display_name: API
    credit_grant: {amount: 25 USD, expires_after_days: 365}
    prices:
      monthly: {kind: fixed, fixed: {amount: 9.99 USD, billing_interval: 1 month}}
      deposit: {kind: fixed, fixed: {amount: 0 USD, customer_amount: {min_amount: 5 USD, max_amount: 500 USD}}}
      calls: {kind: metered, currency: USD, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: 0.001 USD, maximum_amount: 50 USD}}}}
      tokens:
        kind: metered
        metered:
          meter: tokens
          pricing:
            model: per_unit
            per_unit: {divide_by: 1000, matrix: {dimension: model, cells: {small: {unit_amount: 0.002 USD}, large: {unit_amount: 0.03 USD, maximum_amount: 100 USD}}}}
      bulk: {kind: metered, currency: USD, metered: {meter: calls, pricing: {model: tiered, tiered: {mode: graduated, tiers: [{up_to: 1000, unit_amount: 0 USD, flat_amount: 1 USD}, {up_to: null, unit_amount: 0.0005 USD}]}}}}
      packs: {kind: metered, currency: USD, metered: {meter: calls, pricing: {model: package, package: {amount: 2.50 USD, package_size: 1000}}}}
`

// A document's amounts are written; its declaration holds native units, and
// writing it again reads back the same.
func TestDocumentAmountsAreWritten(t *testing.T) {
	app, err := ParseApplicationYAML([]byte(writtenCatalog))
	require.NoError(t, err)
	api := app.Products["api"]
	require.EqualValues(t, 25_000_000, *api.CreditGrant.Value.Amount)
	require.Equal(t, Currency("USD"), api.CreditGrant.Value.Currency)
	require.Equal(t, Value(int64(9_990_000)), api.Prices["monthly"].UnitAmount)
	require.Equal(t, Value(Currency("USD")), api.Prices["monthly"].Currency)
	require.Equal(t, Value(CustomerAmount{MinAmount: 5_000_000, MaxAmount: 500_000_000}), api.Prices["deposit"].CustomerAmount)
	calls := api.Prices["calls"].Metered.Pricing.PerUnit
	require.EqualValues(t, 1_000, calls.UnitAmount)
	require.EqualValues(t, 50_000_000, calls.MaximumAmount)
	tokens := api.Prices["tokens"]
	require.Equal(t, Value(Currency("USD")), tokens.Currency, "a metered price takes its amounts' currency")
	require.EqualValues(t, 2_000, tokens.Metered.Pricing.PerUnit.Matrix.Cells["small"].UnitAmount)
	require.EqualValues(t, 100_000_000, tokens.Metered.Pricing.PerUnit.Matrix.Cells["large"].MaximumAmount)
	tiers := api.Prices["bulk"].Metered.Pricing.Tiered.Tiers
	require.EqualValues(t, 1_000_000, tiers[0].FlatAmount)
	require.EqualValues(t, 500, tiers[1].UnitAmount)
	require.EqualValues(t, 2_500_000, api.Prices["packs"].Metered.Pricing.Package.Amount)
	require.Equal(t, Value(Capacity(5_000_000)), app.Limits["spend"].Capacity)

	raw, err := json.Marshal(app)
	require.NoError(t, err)
	for _, text := range []string{`"0.001 USD"`, `"9.99 USD"`, `"25 USD"`, `"5 USD"`, `"2.5 USD"`, `"0.0005 USD"`} {
		require.Contains(t, string(raw), text)
	}
	again, err := ParseApplicationJSON(raw)
	require.NoError(t, err)
	require.Equal(t, app, again)
	first, err := app.CanonicalDigest()
	require.NoError(t, err)
	second, err := again.CanonicalDigest()
	require.NoError(t, err)
	require.Equal(t, first, second)
}

// The integer native form of any amount is refused with the written amount
// it means; an amount in another currency than its price's, or its limit's,
// is refused.
func TestDocumentAmountRefusals(t *testing.T) {
	price := func(body string) string {
		return "schema_version: 1\nmeters:\n  calls: {event_type: call, aggregation: count}\nproducts:\n  api:\n    display_name: API\n    prices:\n      p: " + body + "\n"
	}
	for document, refusal := range map[string]string{
		price(`{kind: metered, currency: USD, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: "1000"}}}}`):                                                       `unit_amount "1000" needs a currency: write "0.001 USD"`,
		price(`{kind: metered, currency: USD, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: 1000}}}}`):                                                         `unit_amount "1000" needs a currency: write "0.001 USD"`,
		price(`{kind: metered, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: "1000"}}}}`):                                                                      `unit_amount "1000" needs a currency: write it in major units`,
		price(`{kind: metered, currency: USD, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: 0.001 EUR}}}}`):                                                    `"0.001 EUR" is in EUR, but its price is in USD`,
		price(`{kind: metered, metered: {meter: calls, pricing: {model: tiered, tiered: {mode: graduated, tiers: [{up_to: 10, unit_amount: 1 USD}, {up_to: null, unit_amount: 1 EUR}]}}}}`): "is in EUR, but its price is in USD",
		price(`{kind: metered, currency: USD, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: 0.0000001 USD}}}}`):                                                "at most 6 decimal places",
		price(`{kind: fixed, currency: USD, fixed: {unit_amount: "9990000"}}`):                                                                                                              `unit_amount "9990000" needs a currency: write "9.99 USD"`,
		price(`{kind: fixed, currency: EUR, fixed: {amount: 9.99 USD}}`):                                                                                                                    `"9.99 USD" is in USD, but its price is in EUR`,
		price(`{kind: fixed, fixed: {amount: 0 USD, customer_amount: {min_amount: "1000000", max_amount: 5 USD}}}`):                                                                         `customer_amount.min_amount "1000000" needs a currency: write "1 USD"`,
		"schema_version: 1\nproducts:\n  pack: {display_name: Pack, credit_grant: {currency: USD, amount: \"10000000\"}}\n":                                                                 `credit_grant.amount "10000000" needs a currency: write "10 USD", with no separate currency`,
		"schema_version: 1\nproducts:\n  pack: {display_name: Pack, credit_grant: {currency: USD, amount: 10 USD}}\n":                                                                       `credit_grant takes its currency from its amount: write amount: "10 USD", with no separate currency`,
		"schema_version: 1\nproducts:\n  pack: {display_name: Pack, credit_grant: {currency: EUR, amount: 10 USD}}\n":                                                                       `"10 USD" is in USD, but its credit grant is in EUR`,
		"schema_version: 1\nlimits:\n  spend: {meter: rated-spend, unit: USD, capacity: \"5000000\", reset: {kind: month}}\n":                                                               `capacity "5000000" needs a currency: write "5 USD"`,
		"schema_version: 1\nlimits:\n  spend: {meter: rated-spend, unit: USD, capacity: 5 EUR, reset: {kind: month}}\n":                                                                     `"5 EUR" is in EUR, but its limit is in USD`,
	} {
		_, err := ParseApplicationYAML([]byte(document))
		require.ErrorContains(t, err, refusal, document)
	}
}

// EachAmount reaches every money field of a rate card: each set through it
// is the one value its JSON carries in every ...amount field.
func TestEachAmountReachesEveryAmount(t *testing.T) {
	ten := int64(10)
	r := RatePrice{
		PerUnit: &PerUnitPrice{UnitAmount: 1, MaximumAmount: 1, Matrix: &Matrix{Dimension: "m", Cells: map[string]MatrixCell{"a": {1, 1}, "b": {1, 1}}}},
		Tiered:  &TieredPrice{Tiers: []RateTier{{UpTo: &ten, UnitAmount: 1, FlatAmount: 1}, {UnitAmount: 1, FlatAmount: 1}}},
		Package: &PackagePrice{Amount: 1},
	}
	require.NoError(t, r.EachAmount(func(v *int64) error { *v = 7; return nil }))
	raw, err := json.Marshal(r)
	require.NoError(t, err)
	tree, err := decodeTree(raw)
	require.NoError(t, err)
	count := 0
	require.NoError(t, walkRateCard(tree, "pricing", func(path string, value any) (any, error) {
		require.Equal(t, "7", value, path)
		count++
		return value, nil
	}))
	require.Equal(t, 11, count)
}
