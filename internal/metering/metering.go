// Package metering holds pure metering, allowance definition, and rate-level
// math with no database, event store, cache, or clock dependencies.
package metering

import (
	"errors"
	"fmt"
	"math/bits"
	"net/http"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Usage stream timing. None is a setting: the bound holds for any value, and
// only speed depends on them.
const (
	// SyncInterval is how often an active gate syncs its stream.
	SyncInterval = time.Second
	// StreamLifetime is how long a stream stays live without a sync, and
	// its holds with it.
	StreamLifetime = 10 * time.Second
	// MaxCounterSeconds is the longest fixed window counted in the admission
	// store: a day.
	MaxCounterSeconds = 24 * 60 * 60
)

// limitPrefix leads a merchant limit's allowance key: limit:<key>.
const limitPrefix = "limit:"

const maxInt64 = int64(^uint64(0) >> 1)

// Meter is a declared meter as an allowance's counts read it.
type Meter = catalogrules.Meter

// Level raises an allowance's amount for a customer holding Entitlement:
// amounts in native units, rollover amounts nil to keep the base's.
type Level struct {
	Entitlement       string `json:"entitlement,omitempty"`
	Amount            int64  `json:"amount"`
	MaxRolloverAmount *int64 `json:"max_rollover_amount,omitempty"`
	MinRolloverAmount *int64 `json:"min_rollover_amount,omitempty"`
}

// Definition is a declared allowance as stored, or as resolved for one
// customer: Amount and the rollover amounts its winning level's.
type Definition struct {
	Key string
	// Meter is a declared meter, catalog.RatedSpendMeter, or "" for credit.
	Meter string
	// Currency is rated spend's currency or credit's unit; "" on a meter.
	Currency string
	// Unit names a line's unit: Currency, else the meter's name.
	Unit   string
	Amount int64
	Levels []Level
	// UsagePeriod is the zero period for an allowance that never resets.
	UsagePeriod            catalog.UsagePeriod
	Overage                catalog.Overage
	Overrun                catalog.Overrun
	MaxRolloverAmount      int64
	MinRolloverAmount      int64
	PreserveOverageAtReset bool
	Revision               int64
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// Restriction reports a rated-spend allowance.
func (d Definition) Restriction() bool { return d.Meter == catalog.RatedSpendMeter }

// Credit reports a credit allowance: an amount in a declared unit, no meter.
func (d Definition) Credit() bool { return d.Meter == "" }

// Charge reports an allowance with overage charge.
func (d Definition) Charge() bool { return d.Overage == catalog.OverageCharge }

// Throttle reports a counter allowance on a named meter, counted in the
// admission store: a refuse allowance of a day or less. A charge allowance
// is never one: its excess is money, which a counter cannot price.
func (d Definition) Throttle() bool {
	return !d.Restriction() && !d.Credit() && !d.Charge() && IsThrottle(d.UsagePeriod)
}

// Balanced reports an allowance kept as a balance: on a named meter, it
// refills, neither a counter nor rated spend. A charge allowance always is.
func (d Definition) Balanced() bool {
	return !d.Restriction() && !d.Credit() && (d.Charge() || !IsThrottle(d.UsagePeriod))
}

// MerchantLimit is the merchant's limit key d is, if it is one.
func (d Definition) MerchantLimit() (string, bool) {
	return strings.CutPrefix(d.Key, limitPrefix)
}

// Terms are what a grant issues each window and keeps of an ending balance
// at its reset: min(max rollover, max(min rollover, ending)) plus the amount,
// an overspend carried only with PreserveOverage.
type Terms struct {
	Amount, MaxRollover, MinRollover int64
	PreserveOverage                  bool
}

// Terms are d's, at the amount its levels give the customer.
func (d Definition) Terms() Terms {
	return Terms{Amount: d.Amount, MaxRollover: d.MaxRolloverAmount, MinRollover: d.MinRolloverAmount, PreserveOverage: d.PreserveOverageAtReset}
}

// Most is the most a reset leaves the grant holding.
func (t Terms) Most() int64 { return addSat(t.MaxRollover, t.Amount) }

// Refresh is a balance after n resets.
func (t Terms) Refresh(balance, n int64) int64 {
	a := t.Amount
	if n <= 0 {
		return balance
	}
	if t.PreserveOverage && balance < 0 {
		if a <= 0 {
			return balance
		}
		m := (-balance + a - 1) / a
		if n <= m {
			return addSat(balance, mulSat(n, a))
		}
		balance, n = addSat(balance, mulSat(m, a)), n-m
	}
	balance, n = addSat(min(t.MaxRollover, max(t.MinRollover, balance)), a), n-1
	switch {
	case n == 0:
		return balance
	case balance > t.MaxRollover:
		return t.Most()
	}
	return min(addSat(balance, mulSat(n, a)), t.Most())
}

// Most is the most a reset leaves the allowance holding.
func (d Definition) Most() int64 { return d.Terms().Most() }

// Refilled is balance after n resets.
func (d Definition) Refilled(balance, n int64) int64 { return d.Terms().Refresh(balance, n) }

// IsThrottle reports a usage period a named-meter allowance counts in the
// admission store: rolling, rate, or a fixed window of a day or less.
func IsThrottle(r catalog.UsagePeriod) bool {
	return r.Rolling() || r.Rate() || r.Kind == catalog.PeriodFixed && r.Seconds() > 0 && r.Seconds() <= MaxCounterSeconds
}

// Never reports a usage period that never resets.
func Never(p catalog.UsagePeriod) bool { return p.Interval == "" }

// MeterUnit is the unit a meter allowance's lines and holds name: its
// meter's key in lower case, anything but letters, digits and _ as _,
// starting with a letter, at most 64 bytes.
func MeterUnit(meter string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(meter) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	unit := b.String()
	if unit == "" || unit[0] < 'a' || unit[0] > 'z' {
		unit = "m" + unit
	}
	return unit[:min(len(unit), 64)]
}

// Usage is what an allowance's counts read of one request or event. An
// Estimate is an admission's: a value it leaves out counts as none.
type Usage struct {
	EventType  string
	Properties map[string]any
	Estimate   bool
}

// MeterUnits is what usage counts on meter m, in micro-units: catalog.Unit
// for a count meter, its value property for a sum meter.
func MeterUnits(m Meter, u Usage) (int64, error) { return quantity(m, u) }

// Counts reports whether the allowance's meter reads this event type.
func Counts(def Definition, meters map[string]Meter, eventType string) bool {
	m, ok := meters[def.Meter]
	return ok && m.EventType == eventType
}

// Units measures usage against the allowance's single meter.
func Units(def Definition, meters map[string]Meter, u Usage) (int64, error) {
	if !Counts(def, meters, u.EventType) {
		return 0, nil
	}
	return quantity(meters[def.Meter], u)
}

// quantity is what u adds to a count or sum meter.
func quantity(m Meter, u Usage) (int64, error) {
	switch m.Aggregation {
	case catalog.AggregationCount, catalog.AggregationSum:
	default:
		return 0, fmt.Errorf("meter %q: aggregation %q cannot count toward an allowance", m.Key, m.Aggregation)
	}
	return m.Quantity(u.event())
}

func (u Usage) event() catalogrules.Event {
	return catalogrules.Event{Properties: u.Properties, Estimate: u.Estimate}
}

// Measure is what one money rate card reads of u: whether the card counts u
// at all (its meter reads u's event type and its filter admits u), the
// meter's quantity, and the matrix cell u falls in ("" without a matrix). A
// matrix with no cell for u's value refuses u.
func Measure(m Meter, card catalog.MeteredPrice, u Usage) (int64, string, bool, error) {
	if m.EventType != u.EventType || !m.Admits(card.Filter, u.event()) {
		return 0, "", false, nil
	}
	q, err := quantity(m, u)
	if err != nil || q == 0 {
		return 0, "", false, err
	}
	cell := ""
	if card.Pricing.PerUnit != nil && card.Pricing.PerUnit.Matrix != nil {
		matrix := card.Pricing.PerUnit.Matrix
		ev := u.event()
		values := make([]string, len(matrix.Dimensions))
		field, missingField := "", ""
		for i, dim := range matrix.Dimensions {
			v, f := ev.Text(m.Property(dim))
			values[i] = v
			if i == 0 {
				field = f
			}
			if v == "" && missingField == "" {
				missingField = f
			}
		}
		if missingField != "" {
			field = missingField
		}
		matched, _, ok := catalog.MatchMatrixCell(matrix.Cells, values)
		if !ok {
			return 0, "", false, &apperr.Error{Status: http.StatusUnprocessableEntity, Code: billing.CodeUsageNotPriced, Param: field,
				Message: fmt.Sprintf("meter %q has no price for %s %q", card.Meter, strings.Join(matrix.Dimensions, "|"), catalog.EncodeMatrixCellKey(values...))}
		}
		cell = matched
	}
	return q, cell, true, nil
}

// UnderUsage names a refused value's field as a gate request holds it, under
// its usage; an event's own fields name it as the event holds it.
func UnderUsage(err error) error {
	var coded *apperr.Error
	if errors.As(err, &coded) && coded.Param != "" {
		return coded.WithParam("usage." + coded.Param)
	}
	return err
}

// RateLevel is a rate allowance's level at now: the level it held at an
// instant, drained at capacity per window since.
func RateLevel(level, capacity int64, windowSeconds int, at, now time.Time) int64 {
	if level <= 0 || capacity <= 0 || !now.After(at) {
		return level
	}
	elapsed := now.Sub(at)
	window := time.Duration(windowSeconds) * time.Second
	if elapsed >= window {
		return max(level-capacity, 0)
	}
	drained := mulDiv(unsigned(capacity), unsigned(int64(elapsed)), unsigned(int64(window)))
	if drained >= unsigned(level) {
		return 0
	}
	return level - signed(drained)
}

func unsigned(v int64) uint64 {
	if v <= 0 {
		return 0
	}
	return uint64(v)
}

func signed(v uint64) int64 {
	if v >= uint64(maxInt64) {
		return maxInt64
	}
	return int64(v)
}

func mulDiv(a, b, c uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	if hi >= c {
		return ^uint64(0)
	}
	q, _ := bits.Div64(hi, lo, c)
	return q
}

func addSat(a, b int64) int64 {
	switch {
	case b > 0 && a > maxInt64-b:
		return maxInt64
	case b < 0 && a < -maxInt64-1-b:
		return -maxInt64 - 1
	}
	return a + b
}

func mulSat(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > 0 && b > 0 && a > maxInt64/b {
		return maxInt64
	}
	return a * b
}
