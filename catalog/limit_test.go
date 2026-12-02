package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/catalogrules/syntax"
)

func TestBalanceLimitIsReserved(t *testing.T) {
	require.Error(t, syntax.ValidateLimitKey(BalanceLimit))
	require.NoError(t, syntax.ValidateLimitKey("seats"))
}

func TestGrantedLimit(t *testing.T) {
	app, err := ParseApplicationYAML([]byte(`schema_version: 1
meters:
  tokens: {event_type: chat, value_property: tokens, aggregation: sum}
default_entitlements: [weekly-free]
tier_entitlements: {gold: [spend]}
products:
  pro: {display_name: Pro, entitlements: [weekly]}
limits:
  weekly: {meter: tokens, capacity: "1000", reset: {kind: week}}
  weekly-free: {meter: tokens, capacity: "10", reset: {kind: week}}
  spend: {meter: rated-spend, unit: USD, capacity: 100, reset: {kind: rolling, window_seconds: 86400}}
`))
	require.NoError(t, err)
	limit := app.Limits["weekly"]
	require.Equal(t, Value("tokens"), limit.Meter)
	require.Equal(t, Value(Capacity(1000)), limit.Capacity)
	require.Equal(t, Value(LimitReset{Kind: ResetWeek}), limit.Reset)
	require.Equal(t, Value([]string{"weekly-free"}), app.DefaultEntitlements)
	require.Equal(t, map[string][]string{"gold": {"spend"}}, app.TierEntitlements)
	require.Equal(t, Value(RatedSpendMeter), app.Limits["spend"].Meter)

	for document, ignored := range map[string]string{
		"schema_version: 1\nlimits:\n  weekly: {counts: [{meter: tokens}], meter: tokens, capacity: \"1000\", reset: {kind: week}}\n": `limits: weekly: unknown field "counts"`,
		"schema_version: 1\nlimits:\n  weekly: {product: pro, meter: tokens, capacity: \"1000\", reset: {kind: week}}\n":              `limits: weekly: unknown field "product"`,
		"schema_version: 1\nlimits:\n  daily: {tier: free, meter: tokens, capacity: \"10\", reset: {kind: week}}\n":                   `limits: daily: unknown field "tier"`,
	} {
		app, err := ParseApplicationYAML([]byte(document))
		require.NoError(t, err, document)
		require.Len(t, app.Ignored(), 1, document)
		require.Contains(t, app.Ignored()[0], ignored, document)
	}
	for document, refusal := range map[string]string{
		"schema_version: 1\nlimits:\n  spend: {meter: tokens, unit: USD, capacity: 100, reset: {kind: month}}\n": "a currency limit requires the rated-spend meter",
		"schema_version: 1\ndefault_entitlements: null\n":                                                        "default_entitlements must be a string list",
		"schema_version: 1\ntier_entitlements: {gold: [a, a]}\n":                                                 "duplicate entitlement",
		"schema_version: 1\ntier_entitlements: {\" gold\": [a]}\n":                                               "unpadded",
	} {
		_, err := ParseApplicationYAML([]byte(document))
		require.ErrorContains(t, err, refusal, document)
	}
}
