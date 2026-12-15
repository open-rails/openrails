package gate

import (
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/metering"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

type boundKey struct{ meter, cell string }

type parsedPriceBound struct {
	UnitAmount  int64
	DivideBy    int64
	PackageSize int64
}

// gateUnitScale is unit's scale: a currency's, a merchant's unit's as the
// sync named it, or a meter's catalog.UnitScale (a lower-case unit). An
// upper-case code the gate holds no scale for is unknown, never another
// scale.
func gateUnitScale(unitScales map[string]int, unit string) (int, bool) {
	if u, ok := currency.Lookup(unit); ok {
		return u.Decimals, true
	}
	if s, ok := unitScales[normalizeCurrency(unit)]; ok {
		return s, true
	}
	if unit != "" && unit != strings.ToUpper(unit) {
		return catalog.UnitScale, true
	}
	return 0, false
}

type moneyCard struct {
	meter  metering.Meter
	card   catalog.MeteredPrice
	bounds map[string]parsedPriceBound
}

// pricing is how a gate costs requests of one event type in one currency:
// named-unit allowances by their counts, the same code the server runs, and
// money by the cards in force at their price bounds, which never price below
// the server.
type pricing struct {
	currency string
	unpriced bool
	units    map[string]metering.Definition
	meters   map[string]metering.Meter
	money    []moneyCard
	bounds   map[boundKey]parsedPriceBound
	// lastRefresh is when the sync that answered this pricing was sent.
	lastRefresh time.Time
	// err is why the answer's bounds could not be read: it prices nothing.
	err error
}

func newPricing(v billing.ViewPricing, unitScales map[string]int) *pricing {
	p := &pricing{currency: normalizeCurrency(string(v.Currency)), unpriced: v.Unpriced, units: map[string]metering.Definition{}, meters: map[string]metering.Meter{},
		bounds: map[boundKey]parsedPriceBound{}}
	meter := func(key, eventType, valueProperty string, aggregation catalog.Aggregation, dimensions map[string]string) metering.Meter {
		m := metering.Meter{Key: key, EventType: eventType, ValueProperty: valueProperty, Aggregation: aggregation, Dimensions: dimensions}
		if m.EventType == "" {
			m.EventType = key
		}
		if m.Aggregation == "" {
			m.Aggregation = catalog.AggregationSum
		}
		p.meters[key] = m
		return m
	}
	for _, c := range v.Counts {
		meter(c.Meter, c.EventType, c.ValueProperty, c.Aggregation, nil)
		p.units[c.Allowance] = metering.Definition{Key: c.Allowance, Meter: c.Meter}
	}
	meterCounts := map[string]int{}
	for _, rc := range v.MeteredPrices {
		m := meter(rc.Meter, rc.EventType, rc.ValueProperty, rc.Aggregation, rc.Dimensions)
		if c := normalizeCurrency(string(rc.Currency)); c == "" || c == p.currency {
			p.money = append(p.money, moneyCard{meter: m, card: catalog.MeteredPrice{Meter: rc.Meter, MeteredTerms: catalog.MeteredTerms{Filter: rc.Filter, Pricing: rc.Price}}})
			meterCounts[rc.Meter]++
		}
	}
	for i := range p.money {
		if meterCounts[p.money[i].card.Meter] <= 1 {
			continue
		}
		if cb, ok := cardBoundsFromRatePrice(p.money[i].card.Pricing, p.currency, unitScales); ok {
			p.money[i].bounds = cb
		}
	}
	for _, b := range v.PriceBounds {
		cell := ""
		if b.Cell != nil {
			cell = *b.Cell
		}
		unitAmt, err := parseAmount(b.UnitAmount, p.currency, unitScales)
		var divBy, pkgSize int64
		if err == nil {
			divBy, err = b.DivideBy.ParseQuantity()
		}
		if err == nil {
			pkgSize, err = b.PackageSize.ParseQuantity()
		}
		if err != nil {
			p.err = fmt.Errorf("openrails: gate: price bound of meter %q: %w", b.Meter, err)
			return p
		}
		p.bounds[boundKey{b.Meter, cell}] = parsedPriceBound{UnitAmount: unitAmt, DivideBy: divBy, PackageSize: pkgSize}
	}
	return p
}

// request is what a decision prices: an estimate's usage, or a host-stated
// amount with none.
type request struct {
	usage  *metering.Usage
	stated *int64
	amount int64
}

func admitRequest(p billing.AdmitParams, scale int) (request, error) {
	if p.Usage == nil {
		if p.EstimatedAmount == "" {
			return request{}, nil
		}
		amt, err := p.EstimatedAmount.ParseInt64(scale)
		if err != nil {
			return request{}, invalidParam("estimated_amount", err.Error())
		}
		return request{amount: amt}, nil
	}
	var stated *int64
	if p.Usage.Amount != nil {
		amt, err := p.Usage.Amount.ParseInt64(scale)
		if err != nil {
			return request{}, invalidParam("usage.amount", err.Error())
		}
		stated = &amt
	}
	return request{usage: &metering.Usage{EventType: strings.TrimSpace(p.Usage.EventType), Properties: p.Usage.Properties, Estimate: true}, stated: stated}, nil
}

func usageRequest(u billing.UsageEvent, scale int) (request, error) {
	var stated *int64
	if u.Amount != nil {
		amt, err := u.Amount.ParseInt64(scale)
		if err != nil {
			return request{}, invalidParam("amount", err.Error())
		}
		stated = &amt
	}
	return request{usage: &metering.Usage{EventType: u.EventType, Properties: u.Properties}, stated: stated}, nil
}

// free reports a request of an event type no metered price prices: it costs
// nothing and spends no money allowance.
func (p *pricing) free(r request) bool { return r.usage != nil && p != nil && p.unpriced }

// unmetered is a set and its lines less the money allowances: the balance and
// rated spend.
func unmetered(set *parsedAllowanceSet, lines []*lineState) (*parsedAllowanceSet, []*lineState) {
	out := *set
	out.Allowances = []string{}
	kept := []*lineState{}
	for i, l := range lines {
		if l.key != catalog.BalanceAllowance && l.meter != catalog.RatedSpendMeter {
			out.Allowances, kept = append(out.Allowances, set.Allowances[i]), append(kept, l)
		}
	}
	return &out, kept
}

// errUnpriced: a metered price prices the request's event type, but none in
// its currency, or none bounds the price of its cell.
var errUnpriced = &billing.StatusError{Status: http.StatusUnprocessableEntity, ErrorDetails: billing.ErrorDetails{Type: billing.ErrorTypeInvalidRequest,
	Code: billing.CodeUsageNotPriced, Message: "no rate card prices the request's usage"}}

// free is what of a meter's usage the view's allowances with overage charge
// still include: the least room any of them has, none without one.
type free func(meter string) int64

// costs is what r takes from each allowance of a view, by key: a money
// allowance the request's rated cost in the allowance's currency, of the
// usage past what allowances still include (free), and a named-unit
// allowance the units its meter counts from usage.
func (p *pricing) costs(lines []*lineState, r request, currency string, spendRates map[string]float64, included free) ([]int64, error) {
	if p != nil && p.err != nil {
		return nil, p.err
	}
	out := make([]int64, len(lines))
	var money int64
	priced := false
	for i, l := range lines {
		if l.key != catalog.BalanceAllowance && l.meter != catalog.RatedSpendMeter {
			if r.usage == nil || p == nil {
				continue
			}
			def, ok := p.units[l.key]
			if !ok {
				continue
			}
			units, err := metering.Units(def, p.meters, *r.usage)
			if err != nil {
				return nil, statusOf(metering.UnderUsage(err))
			}
			out[i] = units
			continue
		}
		if !priced {
			var err error
			if money, err = p.moneyCost(r, included); err != nil {
				return nil, err
			}
			priced = true
		}
		out[i] = money
		if l.meter == catalog.RatedSpendMeter && l.unit != currency && money != 0 {
			converted, err := moneyutil.ConvertAtRate(currency, l.unit, money, spendRates[l.unit])
			if err != nil {
				return nil, unavailable(fmt.Errorf("rated spend %s to %s: %w", currency, l.unit, err))
			}
			out[i] = converted
		}
	}
	return out, nil
}

// moneyCost prices r's usage past what its meters' allowances still
// include, at each cell's price bound.
func (p *pricing) moneyCost(r request, included free) (int64, error) {
	if r.usage == nil {
		return r.amount, nil
	}
	if p != nil && p.unpriced {
		return 0, nil
	}
	if p == nil || len(p.money) == 0 {
		return 0, errUnpriced
	}
	var total int64
	var ratedMeters map[string]bool
	if len(p.money) > 1 {
		ratedMeters = make(map[string]bool, len(p.money))
	}
	for _, mc := range p.money {
		if ratedMeters != nil && ratedMeters[mc.card.Meter] {
			continue
		}
		q, cell, counted, err := metering.Measure(mc.meter, mc.card, *r.usage)
		if err != nil {
			return 0, statusOf(metering.UnderUsage(err))
		}
		if !counted {
			continue
		}
		if ratedMeters != nil {
			ratedMeters[mc.card.Meter] = true
		}
		billable := q
		if included != nil {
			billable = max(q-max(included(mc.card.Meter), 0), 0)
		}
		var c int64
		if mc.card.Pricing.Model == catalog.ModelDynamic {
			if r.stated != nil && billable > 0 {
				if c, err = ceilMulDiv(*r.stated, billable, q); err != nil {
					return 0, err
				}
			}
		} else {
			var (
				b  parsedPriceBound
				ok bool
			)
			if mc.bounds != nil {
				b, ok = mc.bounds[cell]
			}
			if !ok {
				b, ok = p.bounds[boundKey{mc.card.Meter, cell}]
			}
			if !ok || b.DivideBy <= 0 || b.PackageSize <= 0 {
				return 0, errUnpriced
			}
			if c, err = boundCost(billable, b); err != nil {
				return 0, err
			}
		}
		if total > maxGateAmount-c {
			return 0, fmt.Errorf("openrails: gate: money cost overflows int64")
		}
		total += c
	}
	return total, nil
}

// cardBoundsFromRatePrice derives per-card marginal price bounds directly from
// a card's wire RatePrice when multiple prioritized cards share one meter (e.g.
// a dimension-filtered customer override plus a fallback catalog card).
func cardBoundsFromRatePrice(rp catalog.RatePrice, cur string, unitScales map[string]int) (map[string]parsedPriceBound, bool) {
	switch {
	case rp.PerUnit != nil:
		divide := max(rp.PerUnit.DivideBy, 1) * catalog.Unit
		if rp.PerUnit.Matrix == nil {
			if rp.PerUnit.UnitAmount == "" {
				return nil, false
			}
			amt, err := parseAmount(rp.PerUnit.UnitAmount, cur, unitScales)
			if err != nil {
				return nil, false
			}
			return map[string]parsedPriceBound{"": {UnitAmount: amt, DivideBy: divide, PackageSize: 1}}, true
		}
		out := make(map[string]parsedPriceBound, len(rp.PerUnit.Matrix.Cells))
		for cell, cp := range rp.PerUnit.Matrix.Cells {
			amt, err := parseAmount(cp.UnitAmount, cur, unitScales)
			if err != nil {
				return nil, false
			}
			out[cell] = parsedPriceBound{UnitAmount: amt, DivideBy: divide, PackageSize: 1}
		}
		return out, true
	case rp.Tiered != nil && len(rp.Tiered.Tiers) > 0:
		var top int64
		for _, t := range rp.Tiered.Tiers {
			amt, err := parseAmount(t.UnitAmount, cur, unitScales)
			if err != nil {
				return nil, false
			}
			top = max(top, amt)
		}
		return map[string]parsedPriceBound{"": {UnitAmount: top, DivideBy: catalog.Unit, PackageSize: 1}}, true
	case rp.Package != nil && rp.Package.Amount != "":
		amt, err := parseAmount(rp.Package.Amount, cur, unitScales)
		if err != nil {
			return nil, false
		}
		size, err := rp.Package.PackageSize.ParseQuantity()
		if err != nil || size <= 0 {
			size = 1
		}
		return map[string]parsedPriceBound{"": {UnitAmount: amt, DivideBy: size, PackageSize: size}}, true
	default:
		return nil, false
	}
}

const maxGateAmount = int64(^uint64(0) >> 1)

func satAdd(a, b int64) int64 {
	switch {
	case b > 0 && a > maxGateAmount-b:
		return maxGateAmount
	case b < 0 && a < -maxGateAmount-1-b:
		return -maxGateAmount - 1
	}
	return a + b
}

// boundCost is the most q micro-units cost at bound b: q rounded up to
// whole packages, priced at the bound and rounded up.
func boundCost(q int64, b parsedPriceBound) (int64, error) {
	packages := new(big.Int).Add(big.NewInt(q), big.NewInt(b.PackageSize-1))
	packages.Quo(packages, big.NewInt(b.PackageSize))
	return ceilMulDivBig(packages.Mul(packages, big.NewInt(b.PackageSize)), b.UnitAmount, b.DivideBy)
}

func ceilMulDiv(q, unit, divide int64) (int64, error) {
	return ceilMulDivBig(big.NewInt(q), unit, divide)
}

func ceilMulDivBig(q *big.Int, unit, divide int64) (int64, error) {
	n := new(big.Int).Mul(q, big.NewInt(unit))
	d := big.NewInt(divide)
	quo, rem := new(big.Int).QuoRem(n, d, new(big.Int))
	if rem.Sign() > 0 {
		quo.Add(quo, big.NewInt(1))
	}
	if !quo.IsInt64() {
		return 0, fmt.Errorf("openrails: gate: money cost overflows int64")
	}
	return quo.Int64(), nil
}

// statusOf is an engine refusal as the Client reports it.
func statusOf(err error) error {
	var refusal *apperr.Error
	if !errors.As(err, &refusal) {
		return err
	}
	kind := billing.ErrorTypeInvalidRequest
	if refusal.Status >= 500 {
		kind = billing.ErrorTypeAPI
	}
	out := &billing.StatusError{Status: refusal.Status, ErrorDetails: billing.ErrorDetails{Type: kind, Code: refusal.Code, Message: refusal.Message, Metadata: refusal.Metadata}}
	if refusal.Param != "" {
		out.Param = &refusal.Param
	}
	return out
}

func invalidParam(param, msg string) error {
	return &billing.StatusError{Status: http.StatusBadRequest, ErrorDetails: billing.ErrorDetails{Type: billing.ErrorTypeInvalidRequest, Code: billing.CodeInvalidParam, Message: msg, Param: &param}}
}
