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

// Every money field of a rate card is a Decimal named ...amount, and every
// quantity one rateCardQuantity names: the rules a document reads and writes
// them by.
func TestRateCardAmountsAreNamedAmount(t *testing.T) {
	decimalType := reflect.TypeFor[Decimal]()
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
			kind := field.Type
			if kind.Kind() == reflect.Pointer {
				kind = kind.Elem()
			}
			isDecimal := kind == decimalType
			require.Equal(t, isDecimal, rateCardAmount(tag[0]) || rateCardQuantity(tag[0]), "%s.%s", shape.Name(), field.Name)
			walk(field.Type)
		}
	}
	walk(reflect.TypeFor[RatePrice]())
}

const writtenCatalog = `schema_version: 1
meters:
  calls: {event_type: call, aggregation: count}
  tokens: {event_type: chat, value_property: tokens, aggregation: sum, dimensions: {model: model}}
allowances:
  spend: {meter: rated-spend, amount: "5 USD", usage_period: {interval: "1 month"}}
products:
  api:
    display_name: API
    credit_grant: {amount: 500 CREDITS, expires_after_days: 365}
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
            per_unit: {divide_by: 1000, matrix: {dimensions: [model], cells: {small: {unit_amount: 0.002 USD}, large: {unit_amount: 0.03 USD, maximum_amount: 100 USD}}}}
      bulk: {kind: metered, currency: USD, metered: {meter: calls, pricing: {model: tiered, tiered: {mode: graduated, tiers: [{up_to: 1000, unit_amount: 0 USD, flat_amount: 1 USD}, {up_to: null, unit_amount: 0.0005 USD}]}}}}
      packs: {kind: metered, currency: USD, metered: {meter: calls, pricing: {model: package, package: {amount: 2.50 USD, package_size: 1000}}}}
`

// A document's amounts are written; its declaration holds major-unit Decimals,
// and writing it again reads back the same.
func TestDocumentAmountsAreWritten(t *testing.T) {
	app, err := ParseApplicationYAML([]byte(writtenCatalog))
	require.NoError(t, err)
	api := app.Products["api"]
	require.Equal(t, Decimal("500"), *api.CreditGrant.Value.Amount)
	require.Equal(t, Currency("CREDITS"), api.CreditGrant.Value.Currency)
	require.Equal(t, Value(Decimal("9.99")), api.Prices["monthly"].UnitAmount)
	require.Equal(t, Value(Currency("USD")), api.Prices["monthly"].Currency)
	require.Equal(t, Value(CustomerAmount{MinAmount: "5", MaxAmount: "500"}), api.Prices["deposit"].CustomerAmount)
	calls := api.Prices["calls"].Metered.Pricing.PerUnit
	require.Equal(t, Decimal("0.001"), calls.UnitAmount)
	require.Equal(t, Decimal("50"), calls.MaximumAmount)
	tokens := api.Prices["tokens"]
	require.Equal(t, Value(Currency("USD")), tokens.Currency, "a metered price takes its amounts' currency")
	require.Equal(t, Decimal("0.002"), tokens.Metered.Pricing.PerUnit.Matrix.Cells["small"].UnitAmount)
	require.Equal(t, Decimal("100"), tokens.Metered.Pricing.PerUnit.Matrix.Cells["large"].MaximumAmount)
	tiers := api.Prices["bulk"].Metered.Pricing.Tiered.Tiers
	require.Equal(t, Decimal("1"), tiers[0].FlatAmount)
	require.Equal(t, Decimal("0.0005"), tiers[1].UnitAmount)
	require.Equal(t, Decimal("2.5"), api.Prices["packs"].Metered.Pricing.Package.Amount)
	require.Equal(t, Value(AllowanceAmount("5 USD")), app.Allowances["spend"].Amount, "an allowance's amount is kept as written")

	raw, err := json.Marshal(app)
	require.NoError(t, err)
	for _, text := range []string{`"0.001 USD"`, `"9.99 USD"`, `"500 CREDITS"`, `"5 USD"`, `"2.5 USD"`, `"0.0005 USD"`} {
		require.Contains(t, string(raw), text)
	}
	again, err := ParseApplicationJSON(raw)
	require.NoError(t, err)
	require.Equal(t, app, again) //openrails:testequal the catalog document decodes every bound in UTC
	first, err := app.CanonicalDigest()
	require.NoError(t, err)
	second, err := again.CanonicalDigest()
	require.NoError(t, err)
	require.Equal(t, first, second)
}

// The integer native form of any amount is refused with the written amount
// it means; an amount in another currency than its price's is refused.
func TestDocumentAmountRefusals(t *testing.T) {
	price := func(body string) string {
		return "schema_version: 1\nmeters:\n  calls: {event_type: call, aggregation: count}\nproducts:\n  api:\n    display_name: API\n    prices:\n      p: " + body + "\n"
	}
	for _, tc := range []struct {
		document string
		refusal  string
	}{
		{price(`{kind: metered, currency: USD, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: "1000"}}}}`), `unit_amount "1000" needs a currency: write "0.001 USD"`},
		{price(`{kind: metered, currency: USD, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: 1000}}}}`), `unit_amount "1000" needs a currency: write "0.001 USD"`},
		{price(`{kind: metered, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: "1000"}}}}`), `product "api": price "p": a metered price with amounts names its currency: declare the price's currency`},
		{price(`{kind: metered, currency: USD, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: 0.001 EUR}}}}`), `"0.001 EUR" is in EUR, but its price is in USD`},
		{price(`{kind: metered, metered: {meter: calls, pricing: {model: tiered, tiered: {mode: graduated, tiers: [{up_to: 10, unit_amount: 1 USD}, {up_to: null, unit_amount: 1 EUR}]}}}}`), "is in EUR, but its price is in USD"},
		{price(`{kind: metered, currency: USD, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: 0.0000001 USD}}}}`), "at most 6 decimal places"},
		{price(`{kind: fixed, currency: USD, fixed: {unit_amount: "9990000"}}`), `unit_amount "9990000" needs a currency: write "9.99 USD"`},
		{price(`{kind: fixed, currency: EUR, fixed: {amount: 9.99 USD}}`), `"9.99 USD" is in USD, but its price is in EUR`},
		{price(`{kind: fixed, fixed: {amount: 0 USD, customer_amount: {min_amount: "1000000", max_amount: 5 USD}}}`), `customer_amount.min_amount "1000000" needs a currency: write "1 USD"`},
		{"schema_version: 1\nproducts:\n  pack: {display_name: Pack, credit_grant: {currency: USD, amount: \"10000000\"}}\n", `credit_grant.amount "10000000" needs a currency: write "10 USD", with no separate currency`},
		{"schema_version: 1\nproducts:\n  pack: {display_name: Pack, credit_grant: {currency: CREDITS, amount: 10 CREDITS}}\n", `credit_grant takes its currency from its amount: write amount: "10 CREDITS", with no separate currency`},
		{"schema_version: 1\nproducts:\n  pack: {display_name: Pack, credit_grant: {currency: GOLD, amount: 10 CREDITS}}\n", `"10 CREDITS" is in CREDITS, but its credit grant is in GOLD`},
		{"schema_version: 1\nproducts:\n  pack: {display_name: Pack, credit_grant: {amount: 5 CREDITS, unit_price: 1 USD}}\n", `only a from_payment grant takes one`},
		{"schema_version: 1\nproducts:\n  pack: {display_name: Pack, credit_grant: {currency: CREDITS, from_payment: true, unit_price: 1 GOLD}}\n", `is in a currency, never a merchant's unit`},
		{"schema_version: 1\nproducts:\n  pack: {display_name: Pack, credit_grant: {currency: CREDITS, from_payment: true, unit_price: 0 USD}}\n", `unit_price must be positive`},
		{"schema_version: 1\nproducts:\n  pack: {display_name: Pack, credit_grant: {currency: USD, from_payment: true, unit_price: 1 USD}}\n", `top-up grants what was paid and takes no unit_price`},
		{"schema_version: 1\nproducts:\n  pack: {display_name: Pack, credit_grant: {currency: CREDITS, from_payment: true}}\n", `a from_payment grant in a unit names what one unit costs`},
		{"schema_version: 1\nproducts:\n  pack: {display_name: Pack, credit_grant: {currency: CREDITS, from_payment: true, unit_price: 1 USDC}}\n", `is a stablecoin`},
	} {
		_, err := ParseApplicationYAML([]byte(tc.document))
		require.ErrorContains(t, err, tc.refusal, tc.document)
	}
}

// EachAmount reaches every money field of a rate card: each set through it
// is the one value its JSON carries in every ...amount field.
func TestEachAmountReachesEveryAmount(t *testing.T) {
	ten := Decimal("10")
	r := RatePrice{
		PerUnit: &PerUnitPrice{UnitAmount: "1", MaximumAmount: "1", Matrix: &Matrix{Dimensions: []string{"m"}, Cells: map[string]MatrixCell{"a": {"1", "1"}, "b": {"1", "1"}}}},
		Tiered:  &TieredPrice{Tiers: []RateTier{{UpTo: &ten, UnitAmount: "1", FlatAmount: "1"}, {UnitAmount: "1", FlatAmount: "1"}}},
		Package: &PackagePrice{Amount: "1"},
	}
	require.NoError(t, r.EachAmount(func(v *Decimal) error { *v = "7"; return nil }))
	raw, err := json.Marshal(r)
	require.NoError(t, err)
	tree, err := decodeTree(raw)
	require.NoError(t, err)
	count := 0
	require.NoError(t, walkRateCard(tree, "pricing", rateCardAmount, func(path string, value any) (any, error) {
		require.Equal(t, "7", value, path)
		count++
		return value, nil
	}))
	require.Equal(t, 11, count)
}

// A merchant's unit counts its own scale, so the integer form's hint names
// the unit and computes nothing; a currency-less metered price exports its
// bare decimals, which applying refuses naming the fix.
func TestIntegerFormHintsAndCurrencylessExport(t *testing.T) {
	_, err := ParseApplicationYAML([]byte("schema_version: 1\nmeters:\n  calls: {event_type: call, aggregation: count}\nproducts:\n  api:\n    display_name: API\n    prices:\n      p: {kind: metered, currency: CREDITS, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: \"1000\"}}}}\n"))
	require.ErrorContains(t, err, `unit_amount "1000" needs a currency: write the amount in CREDITS, as in "100 CREDITS"`)

	stored := ApplyPrice{Kind: PriceMetered, Metered: &MeteredPrice{Meter: "calls", MeteredTerms: MeteredTerms{Pricing: RatePrice{Model: ModelPerUnit, PerUnit: &PerUnitPrice{UnitAmount: "1000"}}}}}
	raw, err := json.Marshal(stored)
	require.NoError(t, err, "exporting it does not fail")
	require.Contains(t, string(raw), `"unit_amount":"1000"`)
	var back ApplyPrice
	require.NoError(t, json.Unmarshal(raw, &back), "it decodes, as the Go client reads a catalog")
	require.Equal(t, stored, back) //openrails:testequal the catalog document decodes every bound in UTC
	app := Application{SchemaVersion: ApplicationSchemaVersion, Meters: map[string]ApplyMeter{"calls": {EventType: Value("call"), Aggregation: Value(AggregationCount)}},
		Products: map[string]ApplyProduct{"api": {DisplayName: Value("API"), Prices: map[string]ApplyPrice{"p": back}}}}
	require.ErrorContains(t, app.Validate(), `product "api": price "p": a metered price with amounts names its currency: declare the price's currency`)
}

// A credit pack and a top-up in a currency write, decode and validate.
func TestCurrencyCreditPackDecodesAndValidates(t *testing.T) {
	for _, grant := range []CreditGrantSpec{{Currency: "USD", Amount: ptr(Decimal("25"))}, {Currency: "USD", FromPayment: true}} {
		product := ApplyProduct{DisplayName: Value("Pack"), CreditGrant: Value(grant)}
		raw, err := json.Marshal(product)
		require.NoError(t, err)
		var back ApplyProduct
		require.NoError(t, json.Unmarshal(raw, &back), string(raw))
		require.Equal(t, grant, back.CreditGrant.Value)
		app := Application{SchemaVersion: ApplicationSchemaVersion, Products: map[string]ApplyProduct{"pack": back}}
		require.NoError(t, app.Validate(), string(raw))
	}
}

// Every money field of a fixed price, a credit grant and a provider price
// (each Decimal of them, found by reflection) is written with its currency.
func TestDocumentWritesEveryAmount(t *testing.T) {
	const sentinel = Decimal("7")
	decimalType := reflect.TypeFor[Decimal]()
	var fill func(reflect.Value)
	fill = func(v reflect.Value) {
		switch {
		case v.Type() == decimalType:
			v.SetString(string(sentinel))
		case v.Kind() == reflect.Pointer:
			if v.Type().Elem() == decimalType || v.Type().Elem().Kind() == reflect.Struct {
				v.Set(reflect.New(v.Type().Elem()))
				fill(v.Elem())
			}
		case v.Kind() == reflect.Struct:
			if strings.HasPrefix(v.Type().Name(), "Field[") {
				v.FieldByName("Set").SetBool(true)
				fill(v.FieldByName("Value"))
				return
			}
			for i := 0; i < v.NumField(); i++ {
				if v.Type().Field(i).IsExported() {
					fill(v.Field(i))
				}
			}
		}
	}
	var fixed ApplyFixedPrice
	fill(reflect.ValueOf(&fixed).Elem())
	fixed.BillingIntervalHours, fixed.BillingIntervalMonths, fixed.AccessDurationHours, fixed.Quantity, fixed.SellVia = Field[int]{}, Field[int]{}, Field[int]{}, Field[Quantity]{}, Field[[]SellVia]{}
	var grant CreditGrantSpec
	fill(reflect.ValueOf(&grant).Elem())
	grant.Currency, grant.UnitPrice.Currency, grant.ExpiresAfterDays = "CREDITS", "USD", nil
	var provider ApplyProviderPrice
	fill(reflect.ValueOf(&provider).Elem())
	provider.PSP, provider.PlanID, provider.Currency, provider.AccessDurationHours = "nmi", "plan", "USD", Field[int]{}
	for name, doc := range map[string]any{
		"provider price": provider,
		"fixed price":    ApplyPrice{Kind: PriceFixed, Currency: Value(Currency("USD")), ApplyFixedPrice: &fixed},
		"credit grant":   ApplyProduct{DisplayName: Value("Pack"), CreditGrant: Value(grant)},
	} {
		raw, err := json.Marshal(doc)
		require.NoError(t, err, name)
		require.NotContains(t, string(raw), `"7"`, "%s: %s", name, raw)
		require.Contains(t, string(raw), "7 ", "%s: %s", name, raw)
	}
}

func ptr[T any](v T) *T { return &v }

func TestMeteredScheduleDocumentBounds(t *testing.T) {
	const input = `schema_version: 1
products:
  api:
    display_name: API
    prices:
      requests:
        kind: metered
        schedule:
          - effective_from: null
            effective_until: "2027-02-01T01:00:00.000001+01:00"
            currency: usd
            metered: {meter: requests, pricing: {model: per_unit, per_unit: {unit_amount: "1 USD"}}}
          - effective_from: "2027-02-01T00:00:00.000001Z"
            effective_until: null
            currency: USD
            metered: {meter: requests, pricing: {model: per_unit, per_unit: {unit_amount: "2 USD"}}}
`
	document, err := ParseApplicationYAML([]byte(input))
	require.NoError(t, err)
	wire, err := json.Marshal(document)
	require.NoError(t, err)
	require.Contains(t, string(wire), `"effective_until":"2027-02-01T00:00:00.000001Z"`)
	require.Contains(t, string(wire), `"effective_from":null`)
	_, err = ParseApplicationJSON(wire)
	require.NoError(t, err)

	for _, changed := range []string{
		strings.Replace(input, "            effective_until: null\n", "", 1),
		strings.Replace(input, "00:00:00.000001Z", "00:00:00.0000001Z", 1),
		strings.Replace(input, "00:00:00.000001Z", "00:00:00Z", 1),
		strings.Replace(input, "            effective_until: null", `            effective_until: "2027-01-01T00:00:00Z"`, 1),
		strings.Replace(input, "        schedule:", "        currency: USD\n        schedule:", 1),
	} {
		_, err := ParseApplicationYAML([]byte(changed))
		require.Error(t, err)
	}
}
