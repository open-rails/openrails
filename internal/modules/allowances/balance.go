package allowances

import (
	"slices"
	"time"

	"github.com/open-rails/openrails/internal/eventstore"
)

// A metered entitlement (an allowance kept as a balance) issues a customer a
// grant each window of its usage period. Its balance is derived, as
// OpenMeter's credit engine derives one: the stored grant (Stored, folded
// through the start of its window) less the event store's usage of each
// window since, every closed window refreshing it. A fold stores that: the
// fold job once a window closes, or the next exact Consume or staff refill
// under the customer lock. Reads write nothing. Each allowance keeps its own
// grant and usage lines, so several on one meter each bind at their own
// bound.

// Balanced reports an allowance kept as a balance: on a named meter, it
// refills, neither a counter nor rated spend. A charge allowance always is.
func (d Definition) Balanced() bool {
	return !d.Restriction() && !d.Credit() && (d.Charge() || !IsThrottle(d.UsagePeriod))
}

// Terms are what a grant issues each window and keeps of an ending balance
// at its reset: OpenMeter's min(max rollover, max(min rollover, ending))
// plus the amount, an overspend carried only with PreserveOverage. They are
// the one place a definition's amount and rollover bounds are read.
type Terms struct {
	Amount, MaxRollover, MinRollover int64
	PreserveOverage                  bool
}

// Terms are d's, at the amount its levels give the customer (Resolved).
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

// refilled is balance after n resets.
func (d Definition) refilled(balance, n int64) int64 { return d.Terms().Refresh(balance, n) }

// LimitKey is where the event store counts usage toward d: its own line.
func LimitKey(d Definition) string { return eventstore.AllowancePrefix + d.Key }

// Stamp is where usage admitted at at counts toward d in the event store:
// its usage period's window; for a window its first use opens, the bucket at
// falls in (useBucket), ending where a window opened there would; for a
// window that follows the customer's anchors, the bucket of its grid at falls
// in, ending where no window holding at ends after. A read places a bucket
// in the window the anchors in force then give it.
func Stamp(d Definition, anchors Anchors, at time.Time) (Window, error) {
	switch p := d.UsagePeriod; {
	case FirstUse(p):
		return span(useBucket(d, at), d.width()), nil
	case moves(p):
		return span(tile(Epoch, at.UTC(), grid(p)), longest(p)), nil
	}
	return Locate(d.UsagePeriod, anchors, at)
}

// width is a first-use or fixed window's length.
func (d Definition) width() time.Duration {
	return time.Duration(d.UsagePeriod.Seconds()) * time.Second
}

// useBucket is the start of the bucket at falls in for a window its first
// use opens: tiles from the epoch of the largest width that divides the
// window and is at most a sixtieth of it, so a window opened at one ends at
// one and a bucket never straddles a window's end.
func useBucket(d Definition, at time.Time) time.Time { return tile(Epoch, at.UTC(), useWidth(d)) }

// useWidth is the width of useBucket's buckets.
func useWidth(d Definition) time.Duration {
	seconds := max(d.UsagePeriod.Seconds(), 1)
	width := max(seconds/RollingBuckets, 1)
	for seconds%width != 0 {
		width--
	}
	return time.Duration(width) * time.Second
}

// Use is the event store's usage of one window of an allowance's line, or of
// one bucket of a window its first use opens.
type Use struct {
	Start time.Time
	Units int64
}

// Stored is an allowance grant as stored: Balance held at the start of
// Window less the exact consumptions since, settled under Terms. The event
// store's usage of Window and of later windows is not in it. A Window not
// Open is a first-use window that closed with none opened since: its start
// bounds where the next use may open one.
type Stored struct {
	Key     string
	Balance int64
	Terms   Terms
	Window  Window
}

// Settled is an allowance at an instant: Balance is what it holds now, Start
// what it held at Window's start less exact consumptions (what a fold
// stores) and Used the event store's usage of Window. A Window not Open (a
// first-use window ended or never opened) opens at the next use, holding
// Balance. Moved reports a grant whose stored form changed: a window closed
// or opened, or its amount changed since.
type Settled struct {
	Key     string
	Balance int64
	Start   int64
	Used    int64
	Window  Window
	Moved   bool
}

// Fold is s as stored.
func (s Settled) Fold(d Definition) Stored {
	return Stored{Key: d.Key, Balance: s.Start, Terms: d.Terms(), Window: s.Window}
}

// Settle is where allowance d stands at now, at the terms its levels give
// the customer, its grant settled from prior (nil: never stored) through
// each window's usage in uses. A stored grant's windows that closed before
// the current one reset under the terms it was stored with; only the
// current one takes d's, its amount moved by the difference (at most to
// what a reset leaves), so what it used stays used and a level never pays
// out for periods before the customer had it. An open first-use window runs
// the length d declares now from its start, so a resize moves its end, past
// now ending it. A grant never stored starts at its first use's window, a
// use being stamped only while the customer holds the allowance, else at the
// current one: nothing is banked from before.
// Usage the store places before the stored window counts toward none; a
// clock behind prior's never moves it back.
func Settle(d Definition, prior *Stored, anchors Anchors, now time.Time, uses []Use) (Settled, error) {
	now, anchors = now.UTC(), onGrid(d.UsagePeriod, anchors)
	w := walk{d: d, t: d.Terms(), anchors: anchors, bal: d.Amount}
	first, used := firstUse(uses)
	switch {
	case prior != nil:
		w.t, w.bal, w.win = prior.Terms, prior.Balance, prior.Window
		if now.Before(w.win.StartsAt) {
			now = w.win.StartsAt
		}
		if FirstUse(d.UsagePeriod) && w.win.Open {
			if end := w.win.StartsAt.Add(d.width()); w.win.EndsAt == nil || !end.Equal(*w.win.EndsAt) {
				w.win.EndsAt, w.moved = &end, true
			}
		}
	case Never(d.UsagePeriod):
		w.win = Window{StartsAt: Epoch, Open: true}
	case FirstUse(d.UsagePeriod):
		w.win = Window{StartsAt: now.Add(-d.width())}
		if used {
			w.win.StartsAt = first
		}
	default:
		at := now
		if used {
			at = minTime(first, now)
		}
		start, err := Locate(d.UsagePeriod, anchors, at)
		if err != nil {
			return Settled{}, err
		}
		w.win = start
	}
	if _, err := w.through(w.counted(uses, now), now); err != nil {
		return Settled{}, err
	}
	if terms := d.Terms(); w.t != terms {
		w.bal = min(addSat(w.bal, subSat(terms.Amount, w.t.Amount)), terms.Most())
		w.t, w.moved = terms, true
	}
	return Settled{Key: d.Key, Start: w.bal, Used: w.used, Window: w.win, Moved: w.moved, Balance: subSat(w.bal, w.used)}, nil
}

// firstUse is the earliest use's start.
func firstUse(uses []Use) (time.Time, bool) {
	var first time.Time
	for _, u := range uses {
		if u.Units != 0 && (first.IsZero() || u.Start.Before(first)) {
			first = u.Start.UTC()
		}
	}
	return first, !first.IsZero()
}

// walk settles a grant window by window.
type walk struct {
	d       Definition
	t       Terms
	anchors Anchors
	// bal is what win started with, less exact consumptions; used is the
	// store's usage of it.
	bal, used int64
	win       Window
	// closed reports a window closed; moved, any change to what is stored.
	closed, moved bool
}

// counted are the uses the walk counts, in order: those the store places at
// or after its window's start (every one, for an allowance that never
// resets), any dated past now counted at now.
func (w *walk) counted(uses []Use, now time.Time) []Use {
	out := make([]Use, 0, len(uses))
	for _, u := range uses {
		if u.Start.Before(w.win.StartsAt) && !Never(w.d.UsagePeriod) || u.Units == 0 {
			continue
		}
		out = append(out, Use{Start: minTime(u.Start.UTC(), now), Units: u.Units})
	}
	slices.SortStableFunc(out, func(a, b Use) int { return a.Start.Compare(b.Start) })
	return out
}

// through counts the uses at or before at, each in its window, and brings
// the walk to at; it answers the uses left.
func (w *walk) through(uses []Use, at time.Time) ([]Use, error) {
	for len(uses) > 0 && !uses[0].Start.After(at) {
		u := uses[0]
		uses = uses[1:]
		if err := w.to(u.Start); err != nil {
			return nil, err
		}
		if !w.win.Open {
			// The first use after a window closed opens the next.
			w.win, w.moved = span(u.Start, w.d.width()), true
		}
		w.used = addSat(w.used, u.Units)
	}
	return uses, w.to(at)
}

// to closes every window that ends by at, each burning its usage before it
// refreshes, and opens the one at falls in: none for a first-use window,
// which the next use opens. A window never reaches back over the one that
// closed: anchors that moved since (a first subscription, a renewal's) place
// the next one from its end, so usage stamped under either counts once.
func (w *walk) to(at time.Time) error {
	if !w.win.Open || w.win.EndsAt == nil || at.Before(*w.win.EndsAt) {
		return nil
	}
	end := *w.win.EndsAt
	w.bal = w.t.Refresh(subSat(w.bal, w.used), 1)
	w.used, w.closed, w.moved = 0, true, true
	if FirstUse(w.d.UsagePeriod) {
		w.win = Window{StartsAt: end}
		return nil
	}
	current, err := Locate(w.d.UsagePeriod, w.anchors, at)
	if err != nil {
		return err
	}
	n, err := windowsBetween(w.d, w.t, w.anchors, end, current, w.bal)
	if err != nil {
		return err
	}
	if current.StartsAt.Before(end) {
		current.StartsAt = end
	}
	w.bal, w.win = w.t.Refresh(w.bal, n), current
	return nil
}

// maxPeriods bounds the billing periods counted between two resets.
const maxPeriods = 1000

// windowsBetween counts the windows of d that start after at, up to and
// including current: the resets owed. Billing periods, each read from the
// customer's account, are counted only until a reset would fill balance.
func windowsBetween(d Definition, t Terms, anchors Anchors, at time.Time, current Window, balance int64) (int64, error) {
	if !current.StartsAt.After(at) {
		return 0, nil
	}
	switch p := d.UsagePeriod; {
	case p.Seconds() > 0:
		width := time.Duration(p.Seconds()) * time.Second
		return int64((current.StartsAt.Sub(at) + width - 1) / width), nil
	case p.Months() > 0:
		months := int64(current.StartsAt.Year()-at.Year())*12 + int64(current.StartsAt.Month()-at.Month())
		return max((months+int64(p.Months())-1)/int64(p.Months()), 1), nil
	}
	enough := int64(1)
	if (t.MaxRollover > 0 || t.PreserveOverage) && t.Amount > 0 && balance < t.Most() {
		enough = min(subSat(t.Most(), balance)/t.Amount+2, maxPeriods)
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

// clockWindow is the window the clock and the customer's anchors place at
// now: nil for an allowance its first use opens or one that never resets.
func clockWindow(d Definition, anchors Anchors, now time.Time) (*Window, error) {
	if FirstUse(d.UsagePeriod) || Never(d.UsagePeriod) {
		return nil, nil
	}
	w, err := Locate(d.UsagePeriod, onGrid(d.UsagePeriod, anchors), now)
	return &w, err
}

// Spent is a settled allowance after an exact use of units at now: its
// window opens at the bucket now falls in when none was open.
func (s Settled) Spent(d Definition, units int64, now time.Time) Settled {
	if !s.Window.Open {
		s.Window = span(useBucket(d, now), d.width())
	}
	s.Start = subSat(s.Start, units)
	s.Balance = subSat(s.Balance, units)
	s.Moved = true
	return s
}

// Next is the allowance's next reset: its start (nil: at the first use
// after the window ends) and what it leaves; nil when it never resets.
func (s Settled) Next(d Definition) (start *time.Time, balance int64, ok bool) {
	if Never(d.UsagePeriod) || !s.Window.Open {
		return nil, 0, false
	}
	if FirstUse(d.UsagePeriod) {
		return nil, d.refilled(s.Balance, 1), true
	}
	return s.Window.EndsAt, d.refilled(s.Balance, 1), s.Window.EndsAt != nil
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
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
