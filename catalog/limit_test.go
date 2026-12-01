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

func TestProductLimit(t *testing.T) {
	app, err := ParseApplicationYAML([]byte(`schema_version: 1
meters:
  tokens: {event_type: chat, value_property: tokens, aggregation: sum}
products:
  pro: {display_name: Pro}
limits:
  weekly: {product: pro, meter: tokens, capacity: "1000", reset: {kind: week}}
`))
	require.NoError(t, err)
	limit := app.Limits["weekly"]
	require.Equal(t, Value("pro"), limit.Product)
	require.Equal(t, Value("tokens"), limit.Meter)
	require.Equal(t, Value(Capacity(1000)), limit.Capacity)
	require.Equal(t, Value(LimitReset{Kind: ResetWeek}), limit.Reset)

	_, err = ParseApplicationYAML([]byte("schema_version: 1\nlimits:\n  weekly: {counts: [{meter: tokens}]}\n"))
	require.ErrorContains(t, err, `unknown field "counts"`)
	_, err = ParseApplicationYAML([]byte("schema_version: 1\nlimits:\n  spend: {product: pro, meter: tokens, unit: USD, capacity: 100, reset: {kind: month}}\n"))
	require.ErrorContains(t, err, "a currency limit counts the rated amount and takes no meter")
}
