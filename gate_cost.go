package openrails

import (
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/integrations/fx"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

type boundKey struct{ meter, cell string }

type moneyCard struct {
	meter allowances.Meter
	card  catalog.MeteredPrice
}

// pricing is how a gate costs requests of one event type in one currency:
// named-unit allowances by their counts, the same code the server runs, and
// money by the cards in force at their price bounds, which never price below
// the server.
type pricing struct {
	currency string
	unpriced bool
	units    map[string]allowances.Definition
	meters   map[string]allowances.Meter
	money    []moneyCard
	bounds   map[boundKey]billing.PriceBound
}

func newPricing(v billing.ViewPricing) *pricing {
	p := &pricing{currency: normalizeCurrency(string(v.Currency)), unpriced: v.Unpriced, units: map[string]allowances.Definition{}, meters: map[string]allowances.Meter{},
		bounds: map[boundKey]billing.PriceBound{}}
	meter := func(key, eventType, valueProperty string, aggregation catalog.Aggregation, dimensions map[string]string) allowances.Meter {
		m := allowances.Meter{Key: key, EventType: eventType, ValueProperty: valueProperty, Aggregation: aggregation, Dimensions: dimensions}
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
		p.units[c.Allowance] = allowances.Definition{Key: c.Allowance, Meter: c.Meter}
	}
	for _, rc := range v.MeteredPrices {
		m := meter(rc.Meter, rc.EventType, rc.ValueProperty, rc.Aggregation, rc.Dimensions)
		if c := normalizeCurrency(string(rc.Currency)); c == "" || c == p.currency {
			p.money = append(p.money, moneyCard{meter: m, card: catalog.MeteredPrice{Meter: rc.Meter, MeteredTerms: catalog.MeteredTerms{Filter: rc.Filter, Pricing: rc.Price}}})
		}
	}
	for _, b := range v.PriceBounds {
		cell := ""
		if b.Cell != nil {
			cell = *b.Cell
		}
		p.bounds[boundKey{b.Meter, cell}] = b
	}
	return p
}

// request is what a decision prices: an estimate's usage, or a host-stated
// amount with none.
type request struct {
	usage  *allowances.Usage
	stated *int64
	amount int64
}

func admitRequest(p billing.AdmitParams) request {
	if p.Usage == nil {
		return request{amount: p.EstimatedAmount}
	}
	return request{usage: &allowances.Usage{EventType: strings.TrimSpace(p.Usage.EventType), Properties: p.Usage.Properties, Estimate: true}, stated: p.Usage.Amount}
}

func usageRequest(u billing.UsageEvent) request {
	return request{usage: &allowances.Usage{EventType: u.EventType, Properties: u.Properties}, stated: u.Amount}
}

// free reports a request of an event type no metered price prices: it costs
// nothing and spends no money allowance.
func (p *pricing) free(r request) bool { return r.usage != nil && p != nil && p.unpriced }

// unmetered is a set and its lines less the money allowances: the balance and
// rated spend.
func unmetered(set *billing.AllowanceSet, lines []*lineState) (*billing.AllowanceSet, []*lineState) {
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
			units, err := allowances.Units(def, p.meters, *r.usage)
			if err != nil {
				return nil, statusOf(allowances.UnderUsage(err))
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
			converted, err := fx.ConvertAtRate(currency, l.unit, money, spendRates[l.unit])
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
	for _, mc := range p.money {
		q, cell, counted, err := allowances.Measure(mc.meter, mc.card, *r.usage)
		if err != nil {
			return 0, statusOf(allowances.UnderUsage(err))
		}
		if !counted {
			continue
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
			b, ok := p.bounds[boundKey{mc.card.Meter, cell}]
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
func boundCost(q int64, b billing.PriceBound) (int64, error) {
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
