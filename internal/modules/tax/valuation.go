package tax

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/integrations/pyth"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// ValuationTimeout bounds synchronous calls to an AssetValuator price feed.
const ValuationTimeout = 5 * time.Second

// maxValuationClockSkew bounds how far ahead of local wall-clock time a price
// feed publish_time may be before being rejected as invalid.
const maxValuationClockSkew = 2 * time.Minute

// ValuationQuote is a validated sale-time USD price quote for a non-fiat asset.
type ValuationQuote struct {
	Symbol        string
	USD           float64
	Source        string
	FeedID        string
	ConfidenceBPS float64
	PublishedAt   *time.Time
}

// AssetValuator converts a non-fiat settlement currency (such as SOL) into a
// validated USD quote at sale time.
type AssetValuator interface {
	QuoteUSD(ctx context.Context, symbol string) (ValuationQuote, error)
}

// ValuatorFrom extracts an AssetValuator from an untyped runtime binding.
func ValuatorFrom(v any) AssetValuator {
	if v == nil {
		return nil
	}
	a, _ := v.(AssetValuator)
	return a
}

// PythValuator bridges Pyth Hermes (with optional devnet parity fallback) onto
// AssetValuator for SOL→USD tax valuation.
type PythValuator struct {
	Client  *pyth.Client
	Network func(context.Context) string
	// FallbackUSD is an optional simpler TokenPriceProvider-style lookup used
	// when Client is nil (e.g. deterministic unit/integration test providers).
	FallbackUSD func(ctx context.Context, symbol string) (float64, error)
	Source      string
}

// QuoteUSD fetches and validates the live USD price for symbol with a bounded
// timeout. On non-mainnet Solana networks (devnet/testnet) when Hermes is
// unreachable, it degrades to $1.00 parity matching Solana checkout pricing.
func (v PythValuator) QuoteUSD(ctx context.Context, symbol string) (ValuationQuote, error) {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	if sym == "" {
		return ValuationQuote{}, errors.New("tax valuation: symbol is required")
	}
	src := strings.TrimSpace(v.Source)
	if src == "" {
		src = "pyth"
	}
	callCtx, cancel := context.WithTimeout(ctx, ValuationTimeout)
	defer cancel()

	if v.Client != nil {
		p, err := v.Client.LatestPrice(callCtx, sym)
		if err == nil {
			if valErr := validatePriceQuote(sym, p.USD, p.ConfidenceBPS, p.PublishedAt, time.Now().UTC()); valErr == nil { //openrails:clock wall clock skew bound for live Pyth quote
				pub := p.PublishedAt.UTC()
				return ValuationQuote{
					Symbol:        sym,
					USD:           p.USD,
					Source:        src,
					FeedID:        p.FeedID,
					ConfidenceBPS: p.ConfidenceBPS,
					PublishedAt:   &pub,
				}, nil
			} else {
				err = valErr
			}
		}
		if v.isNonMainnet(ctx) {
			return ValuationQuote{Symbol: sym, USD: 1.0, Source: "devnet_parity"}, nil
		}
		return ValuationQuote{}, fmt.Errorf("tax valuation: pyth quote for %s: %w", sym, err)
	}
	if v.FallbackUSD != nil {
		usd, err := v.FallbackUSD(callCtx, sym)
		if err == nil && validPositiveRate(usd) {
			return ValuationQuote{Symbol: sym, USD: usd, Source: src}, nil
		}
		if v.isNonMainnet(ctx) {
			return ValuationQuote{Symbol: sym, USD: 1.0, Source: "devnet_parity"}, nil
		}
		if err != nil {
			return ValuationQuote{}, fmt.Errorf("tax valuation: quote for %s: %w", sym, err)
		}
		return ValuationQuote{}, fmt.Errorf("tax valuation: quote for %s is not positive", sym)
	}
	return ValuationQuote{}, fmt.Errorf("tax valuation: no price valuator configured for %s", sym)
}

func (v PythValuator) isNonMainnet(ctx context.Context) bool {
	if v.Network == nil {
		return false
	}
	net := strings.ToLower(strings.TrimSpace(v.Network(ctx)))
	return net != "" && net != "mainnet"
}

func validPositiveRate(v float64) bool {
	return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0)
}

func validConfidenceBPS(bps float64) bool {
	return bps >= 0 && !math.IsNaN(bps) && !math.IsInf(bps, 0)
}

func validatePriceQuote(sym string, usd, confBPS float64, publishedAt, now time.Time) error {
	if !validPositiveRate(usd) {
		return fmt.Errorf("rate for %s is not positive", sym)
	}
	if !validConfidenceBPS(confBPS) {
		return fmt.Errorf("confidence_bps for %s is invalid", sym)
	}
	if !publishedAt.IsZero() && publishedAt.After(now.Add(maxValuationClockSkew)) {
		return fmt.Errorf("publish_time for %s is in the future", sym)
	}
	return nil
}

// NeedsValuation reports whether cur is a non-fiat settlement currency that
// must be valued into USD for external tax providers.
func NeedsValuation(cur string) bool {
	u, ok := currency.Lookup(cur)
	return ok && u.Kind == "crypto"
}

// ResolveValuation constructs a frozen sale-time TaxValuation snapshot for a
// non-fiat settlement currency (SOL via Pyth AssetValuator; USD-pegged
// stablecoins like USDC at exact 1:1 peg). Returns (nil, nil) for fiat currencies.
func ResolveValuation(ctx context.Context, cur string, valuator AssetValuator, now time.Time) (*billing.TaxValuation, error) {
	code := moneyutil.NormalizeCurrency(cur)
	u, ok := currency.Lookup(code)
	if !ok || u.Kind != "crypto" {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC() //openrails:clock default when caller omits CalculatedAt
	}
	if u.Stablecoin {
		return &billing.TaxValuation{
			SourceCurrency: catalog.Currency(code),
			TargetCurrency: catalog.Currency("USD"),
			Rate:           catalog.Decimal("1"),
			Source:         "stablecoin_peg",
			ValuedAt:       now.UTC(),
		}, nil
	}
	if valuator == nil {
		return nil, fmt.Errorf("tax valuation: asset valuator is required for %s", code)
	}
	quote, err := valuator.QuoteUSD(ctx, code)
	if err != nil {
		return nil, err
	}
	if !validPositiveRate(quote.USD) {
		return nil, fmt.Errorf("tax valuation: invalid USD rate for %s", code)
	}
	if !validConfidenceBPS(quote.ConfidenceBPS) {
		return nil, fmt.Errorf("tax valuation: invalid confidence_bps for %s", code)
	}
	if quote.PublishedAt != nil && !quote.PublishedAt.IsZero() && quote.PublishedAt.After(now.Add(maxValuationClockSkew)) {
		return nil, fmt.Errorf("tax valuation: future-dated publish_time for %s", code)
	}
	rateDec := formatValuationRate(quote.USD)
	if rateDec == "" || rateDec == "0" {
		return nil, fmt.Errorf("tax valuation: formatted USD rate for %s is not positive", code)
	}
	source := strings.TrimSpace(quote.Source)
	if source == "" {
		source = "pyth"
	}
	return &billing.TaxValuation{
		SourceCurrency: catalog.Currency(code),
		TargetCurrency: catalog.Currency("USD"),
		Rate:           rateDec,
		Source:         source,
		FeedID:         strings.TrimSpace(quote.FeedID),
		ConfidenceBPS:  quote.ConfidenceBPS,
		PublishedAt:    quote.PublishedAt,
		ValuedAt:       now.UTC(),
	}, nil
}

func formatValuationRate(usd float64) catalog.Decimal {
	if !validPositiveRate(usd) {
		return "0"
	}
	s := strconv.FormatFloat(usd, 'f', 8, 64)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
	}
	if s == "" || s == "0" {
		// Preserve tiny positive rates (< 1e-8) without rounding down to "0".
		s = strconv.FormatFloat(usd, 'f', -1, 64)
		if strings.Contains(s, ".") {
			s = strings.TrimRight(s, "0")
			s = strings.TrimRight(s, ".")
		}
	}
	return catalog.Decimal(s)
}

// ParseValuationRate parses v.Rate as an exact positive *big.Rat.
func ParseValuationRate(v *billing.TaxValuation) (*big.Rat, error) {
	if v == nil {
		return nil, errors.New("tax valuation is nil")
	}
	raw := strings.TrimSpace(string(v.Rate))
	if raw == "" {
		return nil, errors.New("tax valuation rate is empty")
	}
	r, ok := new(big.Rat).SetString(raw)
	if !ok || r.Sign() <= 0 {
		return nil, fmt.Errorf("invalid tax valuation rate %q", raw)
	}
	return r, nil
}

// ParseStoredValuation unmarshals a nullable JSONB tax_valuation column.
func ParseStoredValuation(raw []byte) *billing.TaxValuation {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var v billing.TaxValuation
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	if strings.TrimSpace(string(v.SourceCurrency)) == "" || strings.TrimSpace(string(v.TargetCurrency)) == "" || strings.TrimSpace(string(v.Rate)) == "" {
		return nil
	}
	return &v
}

// ConvertNativeToUSD converts a native-unit amount in sourceCurrency (e.g. SOL
// lamports or USDC micro-units) into exact whole-cent USD native units
// (micro-USD, 10^6 per dollar, aligned to 10_000 = $0.01) using the frozen
// valuation rate.
func ConvertNativeToUSD(amount int64, sourceCurrency string, val *billing.TaxValuation) (int64, error) {
	if amount == 0 {
		return 0, nil
	}
	u, ok := currency.Lookup(sourceCurrency)
	if !ok {
		return 0, fmt.Errorf("unknown currency %q", sourceCurrency)
	}
	rateRat, err := ParseValuationRate(val)
	if err != nil {
		return 0, err
	}
	srcScale := pow10BigInt(u.Decimals)
	// USD cents = amount * rateRat * 100 / 10^srcDecimals
	num := new(big.Rat).SetInt64(amount)
	num.Mul(num, rateRat)
	num.Mul(num, big.NewRat(100, 1))
	num.Quo(num, new(big.Rat).SetInt(srcScale))
	cents, err := roundRatHalfEvenInt64(num)
	if err != nil {
		return 0, err
	}
	// Convert cents to USD native micro-units (10_000 native units per cent).
	const microPerCent = 10_000
	if cents > math.MaxInt64/microPerCent || cents < math.MinInt64/microPerCent {
		return 0, errors.New("tax valuation USD conversion overflows int64")
	}
	return cents * microPerCent, nil
}

// ConvertUSDToNative converts USD native micro-units (10^6 per dollar) back
// into sourceCurrency native units (e.g. SOL lamports or USDC micro-units)
// using the exact same frozen valuation rate.
func ConvertUSDToNative(usdNative int64, sourceCurrency string, val *billing.TaxValuation) (int64, error) {
	if usdNative == 0 {
		return 0, nil
	}
	u, ok := currency.Lookup(sourceCurrency)
	if !ok {
		return 0, fmt.Errorf("unknown currency %q", sourceCurrency)
	}
	rateRat, err := ParseValuationRate(val)
	if err != nil {
		return 0, err
	}
	srcScale := pow10BigInt(u.Decimals)
	// sourceNative = usdNative * 10^srcDecimals / (10^6 * rateRat)
	num := new(big.Rat).SetInt64(usdNative)
	num.Mul(num, new(big.Rat).SetInt(srcScale))
	den := new(big.Rat).Mul(big.NewRat(1_000_000, 1), rateRat)
	num.Quo(num, den)
	return roundRatHalfEvenInt64(num)
}

func pow10BigInt(exp int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exp)), nil)
}

// roundRatHalfEvenInt64 rounds r to the nearest integer using round-half-to-even.
func roundRatHalfEvenInt64(r *big.Rat) (int64, error) {
	if r == nil || r.Sign() == 0 {
		return 0, nil
	}
	neg := r.Sign() < 0
	abs := new(big.Rat).Abs(r)
	q, rem := new(big.Int).QuoRem(abs.Num(), abs.Denom(), new(big.Int))
	twiceRem := new(big.Int).Lsh(rem, 1)
	cmp := twiceRem.Cmp(abs.Denom())
	if cmp > 0 || (cmp == 0 && q.Bit(0) == 1) {
		q.Add(q, big.NewInt(1))
	}
	if neg {
		q.Neg(q)
	}
	if !q.IsInt64() {
		return 0, errors.New("tax valuation rounded amount overflows int64")
	}
	return q.Int64(), nil
}
