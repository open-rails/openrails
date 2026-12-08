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

// includedDocument is a metered price still declaring included, refused
// with the allowance that replaces it (in divide_by units).
const (
	includedDocument = "products:\n  p: {display_name: P, prices: {u: {kind: metered, metered: {meter: votes, included: 5, pricing: {model: per_unit, per_unit: {unit_amount: 1 USD, divide_by: 1000}}}}}}\n"
	includedRefusal  = `included is gone: declare an allowance on the meter with overage: charge and usage_period: {interval: billing_period}, amount: "5000"`
)

func TestDeclaredAllowance(t *testing.T) {
	app, err := ParseApplicationYAML([]byte(`schema_version: 1
meters:
  api-calls: {event_type: call, aggregation: count}
  votes: {event_type: vote, aggregation: count}
default_entitlements: [free]
products:
  premium: {display_name: Premium, entitlements: [premium]}
allowances:
  api-calls-per-minute: {meter: api-calls, usage_period: {interval: "1 minute"}, amount: "10", levels: [{entitlement: trusted, amount: "100"}]}
  votes: {meter: votes, usage_period: {interval: "1 week"}, amount: 1, levels: [{entitlement: premium, amount: "10", max_rollover_amount: "20"}]}
  api-credits: {usage_period: {interval: "1 month"}, amount: "0 CREDITS", levels: [{entitlement: pro, amount: "10 CREDITS"}]}
  usd-credit: {usage_period: {interval: "1 month"}, amount: "5 USD"}
  spend: {meter: rated-spend, amount: "100 USD", usage_period: {interval: "1 day", kind: rolling}}
  lifetime: {meter: votes, amount: "3", max_rollover_amount: "0"}
`))
	require.NoError(t, err)
	minute := app.Allowances["api-calls-per-minute"]
	require.Equal(t, Value("api-calls"), minute.Meter)
	require.Equal(t, Value(AllowanceAmount("10")), minute.Amount)
	require.Equal(t, "trusted", minute.Levels.Value[0].Entitlement)
	require.Equal(t, Value(AllowanceAmount("1")), app.Allowances["votes"].Amount, "a number reads as written")
	period, err := minute.UsagePeriod.Value.Normalized()
	require.NoError(t, err)
	require.Equal(t, UsagePeriod{Interval: "1 minute", Kind: PeriodFixed}, period)
	require.Equal(t, 60, period.Seconds())
	require.False(t, app.Allowances["lifetime"].UsagePeriod.Set, "no usage_period never resets")
	for code, want := range map[string]Spends{"USD": SpendsCredit, "CREDITS": SpendsCredit} {
		spends, err := AllowanceSpends("", code)
		require.NoError(t, err)
		require.Equal(t, want, spends, "credit in %s", code)
	}

	for document, refusal := range map[string]string{
		"allowances:\n  a: {meter: votes, unit: votes, amount: \"1\"}\n":                                             "unit is gone",
		"allowances:\n  a: {meter: votes, issue_after_reset: {amount: 1}}\n":                                         "issue_after_reset is gone: write amount",
		"allowances:\n  a: {meter: votes, amount: \"1\", max_balance: 3}\n":                                          "max_balance is gone",
		"allowances:\n  a: {meter: votes, amount: \"1\", usage_period: {kind: week}}\n":                              "kind week is gone",
		"allowances:\n  a: {meter: votes, amount: \"1\", usage_period: {kind: fixed, window_seconds: 60}}\n":         "window_seconds is gone",
		"allowances:\n  a: {meter: votes, amount: \"1\", usage_period: {interval: \"1 week\", anchor: first_use}}\n": "usage_period.anchor is gone",
		"allowances:\n  a: {meter: votes, amount: \"1\", usage_period: {interval: \"1m\"}}\n":                        "ambiguous",
		"allowances:\n  a: {meter: votes, amount: \"10 CREDITS\"}\n":                                                 "counts its units",
		"allowances:\n  a: {amount: \"10\"}\n":                                                                       "names a meter, or an amount in a currency or a declared unit",
		"allowances:\n  a: {meter: rated-spend, amount: \"10\"}\n":                                                   "names a real currency",
		"allowances:\n  a: {meter: votes, amount: \"1\", overage: discard}\n":                                        "overage must be refuse or charge",
		includedDocument: includedRefusal,
		"allowances:\n  a: {meter: votes, amount: \"1\", levels: [{amount: \"2\"}]}\n":                                                      "entitlement is required",
		"allowances:\n  a: {meter: votes, amount: \"1\", levels: [{entitlement: pro, amount: \"2\"}, {entitlement: pro, amount: \"3\"}]}\n": "repeats",
		"allowances:\n  a: {amount: \"1 CREDITS\", levels: [{entitlement: pro, amount: \"2\"}]}\n":                                          "must take the form",
		"allowances:\n  a: {meter: votes, amount: \"1\", usage_period: {interval: \"1 month\", kind: rolling}}\n":                           "minutes, hours, days or weeks",
		"default_entitlements: [votes]\nallowances:\n  votes: {meter: votes, amount: \"1\"}\n":                                              "no list or product grants",
		"products:\n  p: {display_name: P, entitlements: [votes]}\nallowances:\n  votes: {meter: votes, amount: \"1\"}\n":                   "no list or product grants",
		"default_entitlements: null\n": "default_entitlements must be a string list",
		"allowances:\n  a: {meter: votes, amount: \"1\", levels: [{tier: trusted, amount: \"2\"}]}\n": "trust tiers are gone",
		"tier_entitlements: {trusted: [perks]}\n":                                                     "trust tiers are gone",
	} {
		_, err := ParseApplicationYAML([]byte("schema_version: 1\n" + document))
		require.Error(t, err, document)
		require.ErrorContains(t, err, refusal, document)
	}
}

func TestAllowanceAmountNative(t *testing.T) {
	v, err := AllowanceAmount("100.25 USD").Native(6)
	require.NoError(t, err)
	require.EqualValues(t, 100_250_000, v)
	_, err = AllowanceAmount("1.5").Native(0)
	require.ErrorContains(t, err, "whole number")
	require.Equal(t, AllowanceAmount("100.25 USD"), FormatAllowanceAmount(100_250_000, "USD", 6))
	require.Equal(t, AllowanceAmount("10"), FormatAllowanceAmount(10, "", 0))
	require.Equal(t, AllowanceAmount("0.5 CREDITS"), FormatAllowanceAmount(5, "CREDITS", 1))
}

func TestIntervalWords(t *testing.T) {
	for in, want := range map[string]string{"1 minute": "1 minute", "60 minutes": "1 hour", "5 hours": "5 hours", "24h": "", "1 d": "1 day", "2 w": "2 weeks", "1 month": "1 month", "1 year": "12 months", "30 days": "30 days"} {
		i, err := syntax.ParseInterval(in)
		if want == "" {
			require.Error(t, err, in)
			continue
		}
		require.NoError(t, err, in)
		require.Equal(t, want, i.String(), in)
	}
	for _, bad := range []string{"1m", "1 m", "1 mo", "0 hours", "1.5 hours", "13 parsecs"} {
		_, err := syntax.ParseInterval(bad)
		require.Error(t, err, bad)
	}
	hours, err := syntax.ParseDurationHours("90 minutes")
	require.ErrorContains(t, err, "whole hours")
	require.Zero(t, hours)
	hours, err = syntax.ParseDurationHours("120 minutes")
	require.NoError(t, err)
	require.Equal(t, 2, hours)
}

func TestAllowanceISO8601UsagePeriods(t *testing.T) {
	app, err := ParseApplicationYAML([]byte(`schema_version: 1
meters:
  api-calls: {event_type: call, aggregation: count}
allowances:
  per-minute: {meter: api-calls, amount: "5", usage_period: {interval: "PT60S", kind: rolling}}
  per-15m: {meter: api-calls, amount: "100", usage_period: {interval: "PT15M", kind: rate}}
  per-hour: {meter: api-calls, amount: "500", usage_period: {interval: "PT1H"}}
  per-week: {meter: api-calls, amount: "5000", usage_period: {interval: "P1W"}}
  per-7d: {meter: api-calls, amount: "5000", usage_period: {interval: "P7D"}}
  per-30d: {meter: api-calls, amount: "20000", usage_period: {interval: "P30D"}}
  per-month: {meter: api-calls, amount: "25000", usage_period: {interval: "P1M"}}
  per-quarter: {meter: api-calls, amount: "75000", usage_period: {interval: "P3M"}}
  per-year: {meter: api-calls, amount: "300000", usage_period: {interval: "P1Y"}}
`))
	require.NoError(t, err)

	expected := map[string]struct {
		interval string
		seconds  int
		months   int
	}{
		"per-minute":  {"1 minute", 60, 0},
		"per-15m":     {"15 minutes", 900, 0},
		"per-hour":    {"1 hour", 3600, 0},
		"per-week":    {"1 week", 7 * 24 * 3600, 0},
		"per-7d":      {"1 week", 7 * 24 * 3600, 0},
		"per-30d":     {"30 days", 30 * 24 * 3600, 0},
		"per-month":   {"1 month", 0, 1},
		"per-quarter": {"3 months", 0, 3},
		"per-year":    {"12 months", 0, 12},
	}
	for key, want := range expected {
		period, err := app.Allowances[key].UsagePeriod.Value.Normalized()
		require.NoError(t, err, key)
		require.Equal(t, want.interval, period.Interval, key)
		require.Equal(t, want.seconds, period.Seconds(), key)
		require.Equal(t, want.months, period.Months(), key)
		// Normalized form round-trips through ParseInterval cleanly.
		again, err := period.Normalized()
		require.NoError(t, err, key)
		require.Equal(t, period, again, key)
	}

	// ISO 8601 and legacy usage_period.interval spellings produce identical CanonicalDigest values.
	for _, pair := range [][2]string{
		{"P1M", "1 month"},
		{"P1Y", "12 months"},
		{"P7D", "1 week"},
		{"PT1H", "1 hour"},
		{"PT15M", "15 minutes"},
		{"PT60S", "1 minute"},
	} {
		doc := func(interval string) *Application {
			a, err := ParseApplicationYAML([]byte("schema_version: 1\nmeters:\n  api-calls: {event_type: call, aggregation: count}\nallowances:\n  quota: {meter: api-calls, amount: \"100\", usage_period: {interval: \"" + interval + "\"}}\n"))
			require.NoError(t, err, interval)
			return a
		}
		isoDoc, legacyDoc := doc(pair[0]), doc(pair[1])
		dISO, err := isoDoc.CanonicalDigest()
		require.NoError(t, err, pair[0])
		dLegacy, err := legacyDoc.CanonicalDigest()
		require.NoError(t, err, pair[1])
		require.Equal(t, dLegacy, dISO, "%s vs %s", pair[0], pair[1])
		require.Equal(t, pair[0], isoDoc.Allowances["quota"].UsagePeriod.Value.Interval, "CanonicalDigest must not mutate caller map")
	}

	for _, bad := range []string{
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"P\"}}\n",
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"PT\"}}\n",
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"P0D\"}}\n",
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"PT0S\"}}\n",
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"PT30S\"}}\n",
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"PT90S\"}}\n",
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"PT1M30S\"}}\n",
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"30 seconds\"}}\n",
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"-P1M\"}}\n",
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"P1.5M\"}}\n",
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"P1M2D\"}}\n",
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"P1M\", kind: rolling}}\n",
		"allowances:\n  a: {meter: api-calls, amount: \"1\", usage_period: {interval: \"P2Y\"}}\n",
	} {
		_, err := ParseApplicationYAML([]byte("schema_version: 1\nmeters:\n  api-calls: {event_type: call, aggregation: count}\n" + bad))
		require.Error(t, err, bad)
	}
}

func TestNamedMeterRollingAndRateCappedAtSevenDays(t *testing.T) {
	// 7 days (1 week) rolling and rate on a named meter are accepted; fixed up
	// to 366 days and rated-spend rolling/rate > 7 days remain accepted.
	_, err := ParseApplicationYAML([]byte(`schema_version: 1
meters:
  api-calls: {event_type: call, aggregation: count}
allowances:
  roll-7d: {meter: api-calls, amount: "100", usage_period: {interval: "7 days", kind: rolling}}
  rate-1w: {meter: api-calls, amount: "100", usage_period: {interval: "1 week", kind: rate}}
  roll-iso-7d: {meter: api-calls, amount: "100", usage_period: {interval: "P7D", kind: rolling}}
  fixed-366d: {meter: api-calls, amount: "1000", usage_period: {interval: "366 days", kind: fixed}}
  spend-roll-30d: {meter: rated-spend, amount: "500 USD", usage_period: {interval: "30 days", kind: rolling}}
  spend-rate-30d: {meter: rated-spend, amount: "500 USD", usage_period: {interval: "30 days", kind: rate}}
`))
	require.NoError(t, err)

	// Named-meter rolling and rate intervals past 7 days are refused.
	for _, bad := range []string{
		`allowances: {a: {meter: api-calls, amount: "100", usage_period: {interval: "8 days", kind: rolling}}}`,
		`allowances: {a: {meter: api-calls, amount: "100", usage_period: {interval: "8 days", kind: rate}}}`,
		`allowances: {a: {meter: api-calls, amount: "100", usage_period: {interval: "2 weeks", kind: rolling}}}`,
		`allowances: {a: {meter: api-calls, amount: "100", usage_period: {interval: "P8D", kind: rate}}}`,
		`allowances: {a: {meter: api-calls, amount: "100", usage_period: {interval: "169 hours", kind: rolling}}}`,
	} {
		_, err := ParseApplicationYAML([]byte("schema_version: 1\nmeters:\n  api-calls: {event_type: call, aggregation: count}\n" + bad + "\n"))
		require.Error(t, err, bad)
		require.ErrorContains(t, err, "at most 7 days", bad)
	}
}
