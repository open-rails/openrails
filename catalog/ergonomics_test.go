package catalog

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnitAmountJSONDecodeRefusals(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "fixed unquoted integer unit_amount",
			yaml: `schema_version: 1
products:
  api:
    display_name: API
    prices:
      p: {kind: fixed, currency: USD, fixed: {unit_amount: 9990000}}
`,
			wantErr: `fixed: a document writes a fixed price's amount, not its unit_amount: unit_amount "9990000" needs a currency: write "9.99 USD"`,
		},
		{
			name: "fixed quoted integer unit_amount",
			yaml: `schema_version: 1
products:
  api:
    display_name: API
    prices:
      p: {kind: fixed, currency: USD, fixed: {unit_amount: "9990000"}}
`,
			wantErr: `fixed: a document writes a fixed price's amount, not its unit_amount: unit_amount "9990000" needs a currency: write "9.99 USD"`,
		},
		{
			name: "fixed written unit_amount with currency",
			yaml: `schema_version: 1
products:
  api:
    display_name: API
    prices:
      p: {kind: fixed, fixed: {unit_amount: "9.99 USD"}}
`,
			wantErr: `fixed: a document writes a fixed price's amount, not its unit_amount: write amount: "9.99 USD"`,
		},
		{
			name: "fixed null unit_amount",
			yaml: `schema_version: 1
products:
  api:
    display_name: API
    prices:
      p: {kind: fixed, fixed: {unit_amount: null}}
`,
			wantErr: `fixed: a document writes a fixed price's amount, not its unit_amount`,
		},
		{
			name: "fixed float unit_amount without currency",
			yaml: `schema_version: 1
products:
  api:
    display_name: API
    prices:
      p: {kind: fixed, fixed: {unit_amount: 9.99}}
`,
			wantErr: `fixed: a document writes a fixed price's amount, not its unit_amount: unit_amount: amount "9.99" needs a decimal value and a currency`,
		},
		{
			name: "provider unquoted integer unit_amount",
			yaml: `schema_version: 1
products:
  api:
    display_name: API
    provider_prices:
      cc: {psp: ccbill, flex_id: f1, currency: USD, unit_amount: 9990000, billing_interval: 30 days}
`,
			wantErr: `a document writes a provider price's amount, not its unit_amount: unit_amount "9990000" needs a currency: write "9.99 USD"`,
		},
		{
			name: "provider written unit_amount with currency",
			yaml: `schema_version: 1
products:
  api:
    display_name: API
    provider_prices:
      cc: {psp: ccbill, flex_id: f1, unit_amount: "9.99 USD", billing_interval: 30 days}
`,
			wantErr: `a document writes a provider price's amount, not its unit_amount: write amount: "9.99 USD"`,
		},
		{
			name: "provider null unit_amount",
			yaml: `schema_version: 1
products:
  api:
    display_name: API
    provider_prices:
      cc: {psp: ccbill, flex_id: f1, unit_amount: null}
`,
			wantErr: `a document writes a provider price's amount, not its unit_amount`,
		},
		{
			name: "provider unquoted integer amount",
			yaml: `schema_version: 1
products:
  api:
    display_name: API
    provider_prices:
      cc: {psp: ccbill, flex_id: f1, currency: USD, amount: 9990000, billing_interval: 30 days}
`,
			wantErr: `amount "9990000" needs a currency: write "9.99 USD"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseApplicationYAML([]byte(tc.yaml))
			require.Error(t, err)
			require.NotContains(t, err.Error(), "%!w(<nil>)")
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestFlattenedMeteredPrices(t *testing.T) {
	canonicalYAML := `schema_version: 1
meters:
  calls: {event_type: call, aggregation: count}
  tokens: {event_type: chat, value_property: tokens, aggregation: sum, dimensions: {model: model}}
products:
  api:
    display_name: API
    prices:
      calls:
        kind: metered
        currency: USD
        metered:
          meter: calls
          filter: {env: [prod]}
          pricing:
            model: per_unit
            per_unit: {unit_amount: 0.001 USD, maximum_amount: 50 USD}
      tokens:
        kind: metered
        metered:
          meter: tokens
          pricing:
            model: per_unit
            per_unit: {divide_by: 1000, matrix: {dimensions: [model], cells: {small: {unit_amount: 0.002 USD}, large: {unit_amount: 0.03 USD, maximum_amount: 100 USD}}}}
      bulk:
        kind: metered
        metered:
          meter: calls
          pricing:
            model: tiered
            tiered: {mode: graduated, tiers: [{up_to: 1000, unit_amount: 0 USD, flat_amount: 1 USD}, {up_to: null, unit_amount: 0.0005 USD}]}
      packs:
        kind: metered
        metered:
          meter: calls
          pricing:
            model: package
            package: {amount: 2.50 USD, package_size: 1000}
      dyn:
        kind: metered
        metered:
          meter: calls
          pricing:
            model: dynamic
`
	flattenedYAML := `schema_version: 1
meters:
  calls: {event_type: call, aggregation: count}
  tokens: {event_type: chat, value_property: tokens, aggregation: sum, dimensions: {model: model}}
products:
  api:
    display_name: API
    prices:
      calls:
        kind: metered
        meter: calls
        filter: {env: [prod]}
        per_unit: {unit_amount: 0.001 USD, maximum_amount: 50 USD}
      tokens:
        kind: metered
        metered:
          meter: tokens
          per_unit: {divide_by: 1000, matrix: {dimensions: [model], cells: {small: {unit_amount: 0.002 USD}, large: {unit_amount: 0.03 USD, maximum_amount: 100 USD}}}}
      bulk:
        kind: metered
        meter: calls
        pricing:
          tiered: {mode: graduated, tiers: [{up_to: 1000, unit_amount: 0 USD, flat_amount: 1 USD}, {up_to: null, unit_amount: 0.0005 USD}]}
      packs:
        kind: metered
        meter: calls
        package: {amount: 2.50 USD, package_size: 1000}
      dyn:
        kind: metered
        meter: calls
        model: dynamic
`
	canon, err := ParseApplicationYAML([]byte(canonicalYAML))
	require.NoError(t, err)
	flat, err := ParseApplicationYAML([]byte(flattenedYAML))
	require.NoError(t, err)
	require.Equal(t, canon, flat) //openrails:testequal the catalog document decodes every bound in UTC

	d1, err := canon.CanonicalDigest()
	require.NoError(t, err)
	d2, err := flat.CanonicalDigest()
	require.NoError(t, err)
	require.Equal(t, d1, d2)

	// Round-trip through JSON produces canonical representation and identical struct.
	raw, err := json.Marshal(flat)
	require.NoError(t, err)
	back, err := ParseApplicationJSON(raw)
	require.NoError(t, err)
	require.Equal(t, canon, back) //openrails:testequal the catalog document decodes every bound in UTC

	// Strict conflict, retired-field, cross-kind, and unknown-field refusals.
	price := func(body string) string {
		return "schema_version: 1\nmeters:\n  calls: {event_type: call, aggregation: count}\nproducts:\n  api:\n    display_name: API\n    prices:\n      p: " + body + "\n"
	}
	for _, tc := range []struct {
		doc     string
		refusal string
	}{
		{price(`{kind: metered, metered: {meter: calls, pricing: {model: dynamic}}, meter: calls}`), "metered cannot be combined with top-level metered fields"},
		{price(`{kind: metered, meter: calls, pricing: {model: dynamic}, per_unit: {unit_amount: 1 USD}}`), "pricing cannot be combined with top-level pricing fields"},
		{price(`{kind: metered, metered: {meter: calls, pricing: {model: dynamic}, per_unit: {unit_amount: 1 USD}}}`), "pricing cannot be combined with top-level pricing fields"},
		{price(`{kind: metered, meter: calls, per_unit: {unit_amount: 1 USD}, package: {amount: 2 USD, package_size: 10}}`), "at most one charge model block"},
		{price(`{kind: metered, meter: calls, model: tiered, per_unit: {unit_amount: 1 USD}}`), `model "tiered" conflicts with per_unit block`},
		{price(`{kind: metered, meter: calls, model: dynamic, per_unit: {unit_amount: 1 USD}}`), `model "dynamic" conflicts with per_unit block`},
		{price(`{kind: fixed, meter: calls, per_unit: {unit_amount: 1 USD}}`), "fixed price cannot have metered terms"},
		{price(`{kind: metered, meter: calls, included: 5, per_unit: {unit_amount: 1 USD, divide_by: 1000}}`), `included is gone: declare an allowance on the meter with overage: charge and usage_period: {interval: billing_period}, amount: "5000"`},
		{price(`{kind: metered, meter: calls, perunit: {unit_amount: 1 USD}}`), `did you mean "per_unit"`},
		{price(`{kind: metered, meter: calls, per_unit: {unit_amout: 1 USD}}`), `did you mean "unit_amount"`},
		{price(`{kind: metered, meter: calls, bogus_key: true}`), `unknown field "bogus_key"`},
	} {
		_, err := ParseApplicationYAML([]byte(tc.doc))
		require.ErrorContains(t, err, tc.refusal, tc.doc)
	}
}

func TestNestedPerRailProviderPriceBlocks(t *testing.T) {
	flatYAML := `schema_version: 1
products:
  pro:
    display_name: Pro
    provider_prices:
      nmi-monthly:
        psp: mobius
        plan_id: plan_monthly
      stripe-monthly:
        psp: stripe
        price_id: price_123
      ccbill-monthly:
        psp: ccbill
        flex_id: "681cb38f-afb9-4665-931f-2b896072178a"
        recurring_billing_option_id: "0000000020"
        amount: 20 USD
        billing_interval: 30 days
        access_duration: 30 days
`
	nestedYAML := `schema_version: 1
products:
  pro:
    display_name: Pro
    provider_prices:
      nmi-monthly:
        psp: mobius
        nmi:
          plan_id: plan_monthly
      stripe-monthly:
        psp: stripe
        stripe:
          price_id: price_123
      ccbill-monthly:
        psp: ccbill
        ccbill:
          flex_id: "681cb38f-afb9-4665-931f-2b896072178a"
          recurring_billing_option_id: "0000000020"
        amount: 20 USD
        billing_interval: P30D
        access_duration: P30D
`
	flat, err := ParseApplicationYAML([]byte(flatYAML))
	require.NoError(t, err)
	nested, err := ParseApplicationYAML([]byte(nestedYAML))
	require.NoError(t, err)
	require.Equal(t, flat, nested) //openrails:testequal the catalog document decodes every bound in UTC

	d1, err := flat.CanonicalDigest()
	require.NoError(t, err)
	d2, err := nested.CanonicalDigest()
	require.NoError(t, err)
	require.Equal(t, d1, d2)

	// Strict refusals for invalid nested per-rail blocks.
	pp := func(body string) string {
		return "schema_version: 1\nproducts:\n  pro:\n    display_name: Pro\n    provider_prices:\n      p: " + body + "\n"
	}
	for _, tc := range []struct {
		doc     string
		refusal string
	}{
		{pp(`{psp: mobius, nmi: null}`), "nmi block cannot be null"},
		{pp(`{psp: stripe, stripe: null}`), "stripe block cannot be null"},
		{pp(`{psp: ccbill, ccbill: null}`), "ccbill block cannot be null"},
		{pp(`{psp: mobius, nmi: {}}`), "nmi block requires plan_id"},
		{pp(`{psp: stripe, stripe: {}}`), "stripe block requires price_id"},
		{pp(`{psp: ccbill, ccbill: {}}`), "ccbill block requires flex_id or recurring_billing_option_id"},
		{pp(`{psp: mobius, nmi: {plan_id: p1}, stripe: {price_id: p2}}`), "at most one rail block"},
		{pp(`{psp: mobius, plan_id: p1, nmi: {plan_id: p1}}`), "rail block cannot be combined with top-level provider reference fields"},
		{pp(`{psp: mobius, price_id: p2, nmi: {plan_id: p1}}`), "rail block cannot be combined with top-level provider reference fields"},
		{pp(`{psp: mobius, nmi: {price_id: p1}}`), `unknown field "price_id"`},
		{pp(`{psp: mobius, nmi: {planid: p1}}`), `did you mean "plan_id"`},
		{pp(`{psp: stripe, stripe: {plan_id: p1}}`), `unknown field "plan_id"`},
		{pp(`{psp: ccbill, ccbill: {plan_id: p1}}`), `unknown field "plan_id"`},
		{pp(`{psp: ccbill, ccbill: {flex_id: f1}, amount: 20 USD, billing_interval: P1M}`), "calendar months"},
	} {
		_, err := ParseApplicationYAML([]byte(tc.doc))
		require.ErrorContains(t, err, tc.refusal, tc.doc)
	}
}

func TestApplicationCaps(t *testing.T) {
	const tooLarge = "one file may hold: the catalog it describes is too large to apply back as one file"
	products := map[string]ApplyProduct{}
	for i := range MaxApplicationItems {
		products[fmt.Sprintf("post-%04d", i)] = ApplyProduct{DisplayName: Value("Post")}
	}
	app := Application{SchemaVersion: ApplicationSchemaVersion, Products: products}
	require.NoError(t, app.Validate(), "exactly at the item cap")
	products["one-more"] = ApplyProduct{DisplayName: Value("Post")}
	require.EqualError(t, app.Validate(), "catalog application exceeds the cap of 2000 items "+tooLarge)

	big := []byte(`{"schema_version":1,"products":{"p":{"display_name":"` + strings.Repeat("x", MaxApplicationBytes) + `"}}}`)
	for _, parse := range []func([]byte) (*Application, error){ParseApplicationJSON, ParseApplicationYAML} {
		_, err := parse(big)
		require.EqualError(t, err, "catalog application exceeds the cap of 1048576 bytes "+tooLarge)
	}
}
