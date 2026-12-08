package merchantconfig

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

func TestNormalizeLimitsCapsMeterRollingAndRateAtSevenDays(t *testing.T) {
	// 7 days rolling/rate on a named meter and 30 days rolling/rate on rated-spend are accepted.
	got, err := NormalizeLimits(map[string]billing.Limit{
		"roll-7d":        {Meter: "api-calls", Amount: "100", UsagePeriod: billing.LimitPeriod{Interval: "7 days", Kind: catalog.PeriodRolling}},
		"rate-1w":        {Meter: "api-calls", Amount: "100", UsagePeriod: billing.LimitPeriod{Interval: "1 week", Kind: catalog.PeriodRate}},
		"fixed-1d":       {Meter: "api-calls", Amount: "50", UsagePeriod: billing.LimitPeriod{Interval: "1 day", Kind: catalog.PeriodFixed}},
		"spend-roll-30d": {Meter: catalog.RatedSpendMeter, Amount: "500 USD", UsagePeriod: billing.LimitPeriod{Interval: "30 days", Kind: catalog.PeriodRolling}},
		"spend-rate-30d": {Meter: catalog.RatedSpendMeter, Amount: "500 USD", UsagePeriod: billing.LimitPeriod{Interval: "30 days", Kind: catalog.PeriodRate}},
	})
	require.NoError(t, err)
	require.Len(t, got, 5)

	// 8 days rolling or rate on a named meter is refused.
	for _, kind := range []catalog.UsagePeriodKind{catalog.PeriodRolling, catalog.PeriodRate} {
		_, err := NormalizeLimits(map[string]billing.Limit{
			"too-long": {Meter: "api-calls", Amount: "100", UsagePeriod: billing.LimitPeriod{Interval: "8 days", Kind: kind}},
		})
		require.Error(t, err, "kind=%s", kind)
		require.ErrorContains(t, err, "at most 7 days")
	}
}
