package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/catalogrules/syntax"
)

func TestBalanceAllowanceIsReserved(t *testing.T) {
	require.Error(t, syntax.ValidateAllowanceKey(BalanceAllowance))
	require.NoError(t, syntax.ValidateAllowanceKey("seats"))
}

func TestGrantedAllowance(t *testing.T) {
	app, err := ParseApplicationYAML([]byte(`schema_version: 1
meters:
  tokens: {event_type: chat, value_property: tokens, aggregation: sum}
default_entitlements: [weekly-free]
tier_entitlements: {gold: [spend]}
products:
  pro: {display_name: Pro, entitlements: [weekly]}
entitlements:
  weekly: {meter: tokens, issue_after_reset: {amount: "1000"}, usage_period: {kind: week}}
  weekly-free: {meter: tokens, issue_after_reset: {amount: "10"}, usage_period: {kind: week}}
  spend: {meter: rated-spend, unit: USD, issue_after_reset: {amount: 100}, usage_period: {kind: rolling, window_seconds: 86400}}
`))
	require.NoError(t, err)
	allowance := app.Entitlements["weekly"]
	require.Equal(t, Value("tokens"), allowance.Meter)
	require.Equal(t, Value(IssueAfterReset{Amount: 1000}), allowance.IssueAfterReset)
	require.Equal(t, Value(UsagePeriod{Kind: PeriodWeek}), allowance.UsagePeriod)
	require.Equal(t, Value([]string{"weekly-free"}), app.DefaultEntitlements)
	require.Equal(t, map[string][]string{"gold": {"spend"}}, app.TierEntitlements)
	require.Equal(t, Value(RatedSpendMeter), app.Entitlements["spend"].Meter)

	for document, refusal := range map[string]string{
		"schema_version: 1\nentitlements:\n  weekly: {counts: [{meter: tokens}]}\n":                                                              `unknown field "counts"`,
		"schema_version: 1\nentitlements:\n  weekly: {product: pro, meter: tokens}\n":                                                            `unknown field "product"`,
		"schema_version: 1\nentitlements:\n  daily: {tier: free, meter: rated-spend}\n":                                                          `unknown field "tier"`,
		"schema_version: 1\nentitlements:\n  spend: {meter: tokens, unit: USD, issue_after_reset: {amount: 100}, usage_period: {kind: month}}\n": "a currency allowance requires the rated-spend meter",
		"schema_version: 1\ndefault_entitlements: null\n":                                                                                        "default_entitlements must be a string list",
		"schema_version: 1\ntier_entitlements: {gold: [a, a]}\n":                                                                                 "duplicate entitlement",
		"schema_version: 1\ntier_entitlements: {\" gold\": [a]}\n":                                                                               "unpadded",
	} {
		_, err := ParseApplicationYAML([]byte(document))
		require.ErrorContains(t, err, refusal, document)
	}
}
