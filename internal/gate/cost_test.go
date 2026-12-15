package gate

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/metering"
)

func TestGateMoneyCostNoDoubleCountWithFilteredOverrideAndFallback(t *testing.T) {
	overrideID := billing.CustomerPriceOverrideID(uuid.New())
	view := billing.ViewPricing{
		CustomerID: billing.CustomerID(uuid.New()),
		Currency:   "USD",
		EventType:  "llm",
		MeteredPrices: []billing.ViewMeteredPrice{
			{
				Currency:                "USD",
				CustomerPriceOverrideID: overrideID,
				Meter:                   "tokens",
				EventType:               "llm",
				ValueProperty:           "tokens",
				Aggregation:             catalog.AggregationSum,
				Dimensions:              map[string]string{"model": "model"},
				Filter:                  map[string][]string{"model": {"gpt-4"}},
				Price: catalog.RatePrice{
					Model:   catalog.ModelPerUnit,
					PerUnit: &catalog.PerUnitPrice{UnitAmount: "0.01", DivideBy: 1},
				},
			},
			{
				Currency:      "USD",
				PriceID:       "payg:tokens:v1",
				Meter:         "tokens",
				EventType:     "llm",
				ValueProperty: "tokens",
				Aggregation:   catalog.AggregationSum,
				Dimensions:    map[string]string{"model": "model"},
				Price: catalog.RatePrice{
					Model:   catalog.ModelPerUnit,
					PerUnit: &catalog.PerUnitPrice{UnitAmount: "0.05", DivideBy: 1},
				},
			},
			// Second independent meter on the same event_type MUST still be summed once.
			{
				Currency:    "USD",
				PriceID:     "payg:requests:v1",
				Meter:       "requests",
				EventType:   "llm",
				Aggregation: catalog.AggregationCount,
				Price: catalog.RatePrice{
					Model:   catalog.ModelPerUnit,
					PerUnit: &catalog.PerUnitPrice{UnitAmount: "0.002", DivideBy: 1},
				},
			},
		},
		PriceBounds: []billing.PriceBound{
			{Meter: "tokens", UnitAmount: "0.01", DivideBy: "1", PackageSize: "0.000001"},
			{Meter: "tokens", UnitAmount: "0.05", DivideBy: "1", PackageSize: "0.000001"},
			{Meter: "requests", UnitAmount: "0.002", DivideBy: "1", PackageSize: "0.000001"},
		},
	}

	p := newPricing(view, nil)
	require.NoError(t, p.err)

	// Event matching gpt-4 override: 10 tokens * $0.01 = $0.10 (100_000 micros)
	// + 1 request * $0.002 = $0.002 (2_000 micros) = 102_000 micros.
	// Must NOT double-count the $0.05 fallback card (which would be 602_000 or 502_000).
	costGPT4, err := p.moneyCost(request{
		usage: &metering.Usage{
			EventType:  "llm",
			Properties: map[string]any{"tokens": 10, "model": "gpt-4"},
		},
	}, nil)
	require.NoError(t, err)
	require.Equal(t, int64(102_000), costGPT4)

	// Event NOT matching gpt-4 override falls through to catalog fallback:
	// 10 tokens * $0.05 = $0.50 (500_000 micros) + 2_000 micros = 502_000 micros.
	costOther, err := p.moneyCost(request{
		usage: &metering.Usage{
			EventType:  "llm",
			Properties: map[string]any{"tokens": 10, "model": "gpt-3.5"},
		},
	}, nil)
	require.NoError(t, err)
	require.Equal(t, int64(502_000), costOther)
}
