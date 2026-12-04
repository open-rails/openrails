package allowances

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// A metered entitlement (an allowance) refills a customer's balance on its
// meter: Amount each window of its usage period, reset to Amount, or with
// Rollover added to the balance up to MaxBalance. The balance is stored only
// once spent, as of the window it was last refilled for; every refill since
// is computed when it is read or spent, so a customer who never spends
// writes nothing.

// Balanced reports an allowance kept as a balance: on a named meter, it
// refills, neither a throttle nor rated spend.
func (d Definition) Balanced() bool { return !d.Restriction() && !IsThrottle(d.UsagePeriod) }

// Most is the most a refill leaves the allowance holding.
func (d Definition) Most() int64 {
	if d.Rollover {
		return d.MaxBalance
	}
	return d.Amount
}

// larger reports whether allowance d applies over o on one meter: the
// larger amount, then the larger most, then the lower key.
func (d Definition) larger(o Definition) bool {
	switch {
	case d.Amount != o.Amount:
		return d.Amount > o.Amount
	case d.Most() != o.Most():
		return d.Most() > o.Most()
	}
	return d.Key < o.Key
}

// refilled is balance after n refills.
func (d Definition) refilled(balance, n int64) int64 {
	switch {
	case n <= 0:
		return balance
	case !d.Rollover:
		return d.Amount
	case balance >= d.MaxBalance:
		return balance
	}
	return min(addSat(balance, mulSat(n, d.Amount)), d.MaxBalance)
}

// Stored is an allowance balance as stored: Balance as of RefilledAt, the
// start of the window Key last refilled it for, counted against Amount.
type Stored struct {
	Key        string
	Balance    int64
	Amount     int64
	RefilledAt time.Time
}

// Settled is an allowance at an instant: what it holds and its window. A
// window not Open (a session ended, or a first-use, session or lifetime
// allowance never used) opens at the next use, holding Balance.
type Settled struct {
	Key     string
	Balance int64
	Window  Window
}

// Settle is where allowance d stands at now. from is when d began to apply
// to the customer (nil: unknown); prior is the customer's stored balance on
// its meter (nil: none), and was the definition that refilled it when
// another (nil: no longer declared). A balance never stored counts d's
// refills from the window from falls in. A stored one settles under was up
// to from, then under d: without rollover it moves by the difference
// between d's capacity and the one it was counted against (so what was used
// this window stays used), at most to d's capacity. A clock behind prior's
// never moves it back.
func Settle(d Definition, prior *Stored, was *Definition, anchors Anchors, now time.Time, from *time.Time) (Settled, error) {
	now = now.UTC()
	out := Settled{Key: d.Key, Balance: d.Amount}
	if prior == nil {
		w, err := clockWindow(d, anchors, now)
		if err != nil || w == nil {
			return out, err
		}
		out.Window = *w
		if from == nil || !from.Before(w.StartsAt) {
			return out, nil
		}
		first, err := clockWindow(d, anchors, from.UTC())
		if err != nil {
			return out, err
		}
		s, _, err := advance(d, d.Amount, first.StartsAt, anchors, now)
		s.Key = d.Key
		return s, err
	}
	at := prior.RefilledAt.UTC()
	if now.Before(at) {
		now = at
	}
	if prior.Key == d.Key {
		s, n, err := advance(d, prior.Balance, at, anchors, now)
		if err != nil {
			return out, err
		}
		if !d.Rollover && n == 0 && prior.Amount != d.Amount {
			s.Balance = addSat(s.Balance, subSat(d.Amount, prior.Amount))
		}
		s.Key = d.Key
		return s, nil
	}
	// Another allowance applies since change: settle under the old one until
	// then (one no longer declared: d's usage period at its stored amount).
	old := d
	old.Key, old.Amount, old.Rollover, old.MaxBalance = prior.Key, prior.Amount, false, 0
	if was != nil && was.Balanced() {
		old = *was
	}
	change := at
	if from != nil && from.After(at) {
		change = from.UTC()
	}
	if change.After(now) {
		change = now
	}
	s, n, err := advance(old, prior.Balance, at, anchors, change)
	if err != nil {
		return out, err
	}
	balance, base := s.Balance, prior.Amount
	if n > 0 {
		base = old.Amount
	}
	if !d.Rollover {
		balance = min(addSat(balance, subSat(d.Amount, base)), d.Amount)
	}
	start := change.Truncate(time.Second)
	if w, err := clockWindow(d, anchors, change); err != nil {
		return out, err
	} else if w != nil {
		start = w.StartsAt
	}
	s, _, err = advance(d, balance, start, anchors, now)
	s.Key = d.Key
	return s, err
}

// advance applies d's refills from a balance refilled at at to now, and
// counts them.
func advance(d Definition, balance int64, at time.Time, anchors Anchors, now time.Time) (Settled, int64, error) {
	width := time.Duration(d.UsagePeriod.WindowSeconds) * time.Second
	out := Settled{Key: d.Key, Balance: balance, Window: Window{StartsAt: at, Open: true}}
	switch {
	case d.UsagePeriod.Kind == catalog.PeriodLifetime:
		return out, 0, nil
	case d.UsagePeriod.Kind == catalog.PeriodSession:
		if now.Before(at.Add(width)) {
			out.Window.EndsAt = ptr(at.Add(width))
			return out, 0, nil
		}
		out.Balance, out.Window = d.refilled(balance, 1), Window{}
		return out, 1, nil
	case FirstUse(d.UsagePeriod):
		n := int64(0)
		if elapsed := now.Sub(at); elapsed >= width {
			n = int64(elapsed / width)
			at = at.Add(time.Duration(n) * width)
		}
		out.Balance, out.Window = d.refilled(balance, n), span(at, width)
		return out, n, nil
	}
	w, err := clockWindow(d, anchors, now)
	if err != nil || w == nil {
		return out, 0, err
	}
	n, err := windowsBetween(d, anchors, at, *w, balance)
	if err != nil {
		return out, 0, err
	}
	out.Balance, out.Window = d.refilled(balance, n), *w
	return out, n, nil
}

// clockWindow is the window the clock and the customer's anchors place at
// now: nil for an allowance its first use opens (session, first use,
// lifetime).
func clockWindow(d Definition, anchors Anchors, now time.Time) (*Window, error) {
	if FirstUse(d.UsagePeriod) || d.UsagePeriod.Kind == catalog.PeriodSession || d.UsagePeriod.Kind == catalog.PeriodLifetime {
		return nil, nil
	}
	w, err := Locate(d.UsagePeriod, anchors, now)
	return &w, err
}

// maxPeriods bounds the billing periods counted between two refills.
const maxPeriods = 1000

// windowsBetween counts the windows of d that start after at, up to and
// including current: the refills owed. Billing periods, each read from the
// customer's account, are counted only until a refill would fill balance.
func windowsBetween(d Definition, anchors Anchors, at time.Time, current Window, balance int64) (int64, error) {
	if !current.StartsAt.After(at) {
		return 0, nil
	}
	switch d.UsagePeriod.Kind {
	case catalog.PeriodWeek, catalog.PeriodFixed:
		width := 7 * 24 * time.Hour
		if d.UsagePeriod.Kind == catalog.PeriodFixed {
			width = time.Duration(d.UsagePeriod.WindowSeconds) * time.Second
		}
		return int64((current.StartsAt.Sub(at) + width - 1) / width), nil
	case catalog.PeriodMonth:
		months := int64(current.StartsAt.Year()-at.Year())*12 + int64(current.StartsAt.Month()-at.Month())
		if months == 0 {
			months = 1
		}
		return months, nil
	}
	enough := int64(1)
	if d.Rollover && d.Amount > 0 && balance < d.MaxBalance {
		enough = min(subSat(d.MaxBalance, balance)/d.Amount+1, maxPeriods)
	}
	n := int64(0)
	for cursor := at; n < enough; n++ {
		w, err := Locate(d.UsagePeriod, anchors, cursor)
		if err != nil {
			return n, err
		}
		if w.EndsAt == nil || w.EndsAt.After(current.StartsAt) || !w.EndsAt.After(cursor) {
			return max(n, 1), nil
		}
		cursor = *w.EndsAt
	}
	return n, nil
}

// Spent is a settled allowance after a use of units at now: its window
// opens at now's second when none was open.
func (s Settled) Spent(d Definition, units int64, now time.Time) Settled {
	if !s.Window.Open {
		start := now.UTC().Truncate(time.Second)
		s.Window = Window{StartsAt: start, Open: true}
		if d.UsagePeriod.Kind != catalog.PeriodLifetime {
			s.Window = span(start, time.Duration(d.UsagePeriod.WindowSeconds)*time.Second)
		}
	}
	s.Balance = subSat(s.Balance, units)
	return s
}

// Next is the allowance's next refill: its start (nil: at the first use
// after the window ends) and what it leaves; nil when it never refills.
func (s Settled) Next(d Definition) (start *time.Time, balance int64, ok bool) {
	if d.UsagePeriod.Kind == catalog.PeriodLifetime || !s.Window.Open {
		return nil, 0, false
	}
	if d.UsagePeriod.Kind == catalog.PeriodSession {
		return nil, d.refilled(s.Balance, 1), true
	}
	return s.Window.EndsAt, d.refilled(s.Balance, 1), s.Window.EndsAt != nil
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
