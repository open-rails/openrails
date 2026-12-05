package merchantconfig

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/currency"
)

// Limit is a merchant's limit as readers use it (billing.Limit validated):
// a meter's amount in micro-units of its unit, rated spend's in native units
// of Currency.
type Limit struct {
	Key         string
	Meter       string
	Currency    string
	Amount      int64
	UsagePeriod catalog.UsagePeriod
}

// MaxLimits bounds a merchant's limits.
const MaxLimits = 32

// maxCounterSeconds is the longest fixed window a limit on a meter counts:
// a day, as the admission store counts it.
const maxCounterSeconds = 24 * 60 * 60

// NormalizeLimits validates a merchant's limits, by key. A limit on a meter
// counts it per window of at most a day, rolling or at a rate; one on
// rated-spend caps spend in a real currency over any window but a first
// use's.
func NormalizeLimits(in map[string]billing.Limit) ([]Limit, error) {
	if len(in) > MaxLimits {
		return nil, fmt.Errorf("limits: at most %d", MaxLimits)
	}
	out := make([]Limit, 0, len(in))
	for _, key := range slices.Sorted(maps.Keys(in)) {
		l, at := in[key], "limits."+key
		if err := syntax.ValidateAllowanceKey(key); err != nil {
			return nil, fmt.Errorf("limits: %w", err)
		}
		meter := strings.TrimSpace(l.Meter)
		if meter == "" {
			return nil, fmt.Errorf("%s.meter is required: a declared meter, or %s", at, catalog.RatedSpendMeter)
		}
		_, code, err := l.Amount.Split()
		if err != nil {
			return nil, fmt.Errorf("%s.amount: %w", at, err)
		}
		spends, err := catalog.AllowanceSpends(meter, code)
		if err != nil || spends == catalog.SpendsCredit {
			return nil, fmt.Errorf("%s.amount %q: a limit counts its meter's units (\"100\"), or on %s caps spend (\"50 USD\")", at, string(l.Amount), catalog.RatedSpendMeter)
		}
		scale := catalog.UnitScale
		if spends == catalog.SpendsRatedSpend {
			u, _ := currency.Lookup(code)
			code, scale = u.Code, u.Decimals
		}
		amount, err := l.Amount.Native(scale)
		if err == nil && amount > billing.MaxUsageValue {
			err = fmt.Errorf("past %d native units", billing.MaxUsageValue)
		}
		if err != nil {
			return nil, fmt.Errorf("%s.amount: %w", at, err)
		}
		period, err := l.UsagePeriod.Normalized()
		if err != nil {
			return nil, fmt.Errorf("%s.%w", at, err)
		}
		counter := period.Rolling() || period.Rate() ||
			period.Kind == catalog.PeriodFixed && period.Anchor == catalog.AnchorCalendar && period.Seconds() > 0 && period.Seconds() <= maxCounterSeconds
		switch {
		case spends == catalog.SpendsMeter && !counter:
			return nil, fmt.Errorf("%s.usage_period: a limit on a meter counts per window of at most a day, on the clock, rolling or at a rate", at)
		case period.FirstUse():
			return nil, fmt.Errorf("%s.usage_period: a limit resets by the clock or subscription, not at first use", at)
		}
		lim := Limit{Key: key, Meter: meter, Amount: amount, UsagePeriod: period}
		if spends == catalog.SpendsRatedSpend {
			lim.Currency = code
		}
		out = append(out, lim)
	}
	return out, nil
}

// LimitAmount is a customer's own amount on limit, written as the limit's
// amount is, in native units.
func (l Limit) LimitAmount(a catalog.AllowanceAmount) (int64, error) {
	_, code, err := a.Split()
	if err != nil {
		return 0, err
	}
	if !strings.EqualFold(code, l.Currency) {
		if l.Currency == "" {
			return 0, fmt.Errorf("limit %q counts its meter's units: write the amount as a plain number", l.Key)
		}
		return 0, fmt.Errorf("limit %q caps spend in %s: write the amount in it, as in \"50 %s\"", l.Key, l.Currency, l.Currency)
	}
	scale := catalog.UnitScale
	if l.Currency != "" {
		u, _ := currency.Lookup(l.Currency)
		scale = u.Decimals
	}
	v, err := a.Native(scale)
	if err == nil && v > billing.MaxUsageValue {
		err = fmt.Errorf("past %d native units", billing.MaxUsageValue)
	}
	return v, err
}

// Written is a native amount of the limit as a document writes it.
func (l Limit) Written(native int64) catalog.AllowanceAmount {
	scale := catalog.UnitScale
	if l.Currency != "" {
		u, _ := currency.Lookup(l.Currency)
		scale = u.Decimals
	}
	return catalog.FormatAllowanceAmount(native, l.Currency, scale)
}

// LimitOf is the merchant's limit key.
func (s Settings) LimitOf(key string) (Limit, bool) {
	i := slices.IndexFunc(s.Limits, func(l Limit) bool { return l.Key == key })
	if i < 0 {
		return Limit{}, false
	}
	return s.Limits[i], true
}
