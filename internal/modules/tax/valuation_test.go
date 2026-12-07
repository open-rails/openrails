package tax

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

type staticValuator struct {
	quote ValuationQuote
	err   error
}

func (s staticValuator) QuoteUSD(_ context.Context, _ string) (ValuationQuote, error) {
	return s.quote, s.err
}

func TestSOLToUSDValuationAndRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	pub := now.Add(-5 * time.Second)
	val, err := ResolveValuation(context.Background(), "SOL", staticValuator{
		quote: ValuationQuote{
			Symbol:        "SOL",
			USD:           180.50,
			Source:        "pyth",
			FeedID:        "ef0d8b6fda2ceba41da15d4095d1da392a0d2f8ed0c6c7bc0f4cfac8c280b56d",
			ConfidenceBPS: 12.5,
			PublishedAt:   &pub,
		},
	}, now)
	require.NoError(t, err)
	require.NotNil(t, val)
	require.Equal(t, catalog.Currency("SOL"), val.SourceCurrency)
	require.Equal(t, catalog.Currency("USD"), val.TargetCurrency)
	require.Equal(t, catalog.Decimal("180.5"), val.Rate)
	require.Equal(t, "pyth", val.Source)

	// 1.0 SOL (1_000_000_000 lamports) * $180.50 = $180.50 (180_500_000 micro-USD).
	usdNative, err := ConvertNativeToUSD(1_000_000_000, "SOL", val)
	require.NoError(t, err)
	require.Equal(t, int64(180_500_000), usdNative)

	// 10% tax on $180.50 = $18.05 (18_050_000 micro-USD) -> exactly 0.1 SOL (100_000_000 lamports).
	lamports, err := ConvertUSDToNative(18_050_000, "SOL", val)
	require.NoError(t, err)
	require.Equal(t, int64(100_000_000), lamports)

	// USDC uses 1:1 stablecoin peg without needing external oracle.
	usdcVal, err := ResolveValuation(context.Background(), "USDC", nil, now)
	require.NoError(t, err)
	require.NotNil(t, usdcVal)
	require.Equal(t, catalog.Decimal("1"), usdcVal.Rate)
	require.Equal(t, "stablecoin_peg", usdcVal.Source)

	usdFromUSDC, err := ConvertNativeToUSD(25_000_000, "USDC", usdcVal)
	require.NoError(t, err)
	require.Equal(t, int64(25_000_000), usdFromUSDC)
	backUSDC, err := ConvertUSDToNative(2_500_000, "USDC", usdcVal)
	require.NoError(t, err)
	require.Equal(t, int64(2_500_000), backUSDC)

	// Fiat returns nil valuation.
	fiatVal, err := ResolveValuation(context.Background(), "USD", nil, now)
	require.NoError(t, err)
	require.Nil(t, fiatVal)

	// Missing valuator for SOL fails loudly.
	_, err = ResolveValuation(context.Background(), "SOL", nil, now)
	require.Error(t, err)

	// Pyth devnet fallback degrades to $1 parity on devnet, errors on mainnet.
	pvMainnet := PythValuator{
		FallbackUSD: func(context.Context, string) (float64, error) { return 0, errors.New("hermes down") },
		Network:     func(context.Context) string { return "mainnet" },
	}
	_, err = pvMainnet.QuoteUSD(context.Background(), "SOL")
	require.Error(t, err)

	pvDevnet := PythValuator{
		FallbackUSD: func(context.Context, string) (float64, error) { return 0, errors.New("hermes down") },
		Network:     func(context.Context) string { return "devnet" },
	}
	q, err := pvDevnet.QuoteUSD(context.Background(), "SOL")
	require.NoError(t, err)
	require.Equal(t, 1.0, q.USD)
	require.Equal(t, "devnet_parity", q.Source)

	// Stored valuation JSON round-trip.
	raw, err := MarshalOptionalJSON(val)
	require.NoError(t, err)
	parsed := ParseStoredValuation(raw)
	require.Equal(t, val.Rate, parsed.Rate)
	require.Equal(t, billing.TaxValuation(*val).SourceCurrency, parsed.SourceCurrency)

	// M9: Future-dated publish_time and invalid ConfidenceBPS (negative/NaN/Inf) are rejected.
	futurePub := now.Add(10 * time.Minute)
	_, err = ResolveValuation(context.Background(), "SOL", staticValuator{
		quote: ValuationQuote{Symbol: "SOL", USD: 150, ConfidenceBPS: 5, PublishedAt: &futurePub},
	}, now)
	require.Error(t, err)
	require.Contains(t, err.Error(), "future-dated")

	for _, badConf := range []float64{-1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		_, err = ResolveValuation(context.Background(), "SOL", staticValuator{
			quote: ValuationQuote{Symbol: "SOL", USD: 150, ConfidenceBPS: badConf, PublishedAt: &pub},
		}, now)
		require.Error(t, err)
		require.Contains(t, err.Error(), "confidence_bps")
	}

	// M9: Tiny positive rate (< 1e-8) never rounds to "0".
	tinyVal, err := ResolveValuation(context.Background(), "SOL", staticValuator{
		quote: ValuationQuote{Symbol: "SOL", USD: 5e-10, ConfidenceBPS: 1, PublishedAt: &pub},
	}, now)
	require.NoError(t, err)
	require.NotEqual(t, catalog.Decimal("0"), tinyVal.Rate)
	rat, err := ParseValuationRate(tinyVal)
	require.NoError(t, err)
	require.Positive(t, rat.Sign())
}
