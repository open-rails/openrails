package allowances

import (
	"slices"
	"time"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/eventstore"
)

// A metered entitlement (an allowance) issues a customer a grant on its
// meter each window of its usage period. Its balance is derived, as
// OpenMeter's credit engine derives one: the stored grant (Stored, folded
// through the start of its window) less the event store's usage of each
// window since, every closed window refreshing it. A fold stores that: the
// fold job once a window closes, or the next exact Consume, reversal or
// staff refill under the customer lock. Reads write nothing.

// Balanced reports an allowance kept as a grant: on a named meter, it
// refreshes, neither a throttle nor rated spend.
func (d Definition) Balanced() bool { return !d.Restriction() && !IsThrottle(d.UsagePeriod) }

// Terms are what a grant issues each window and keeps of an ending balance
// at its reset: OpenMeter's min(max rollover, max(min rollover, ending))
// plus the amount. They are the one place a definition's amount and
// rollover bounds are read.
type Terms struct {
	Amount, MaxRollover, MinRollover int64
}

// Terms are d's: with rollover, a reset keeps what fits under MaxBalance.
func (d Definition) Terms() Terms {
	t := Terms{Amount: d.Amount}
	if d.Rollover {
		t.MaxRollover = max(subSat(d.MaxBalance, d.Amount), 0)
	}
	return t
}

// Most is the most a reset leaves the grant holding.
func (t Terms) Most() int64 { return addSat(t.MaxRollover, t.Amount) }

// Refresh is a balance after n resets.
func (t Terms) Refresh(balance, n int64) int64 {
	if n <= 0 {
		return balance
	}
	first := addSat(min(t.MaxRollover, max(t.MinRollover, balance)), t.Amount)
	if n == 1 {
		return first
	}
	return min(t.Most(), addSat(first, mulSat(n-1, t.Amount)))
}

// Most is the most a reset leaves the allowance holding.
func (d Definition) Most() int64 { return d.Terms().Most() }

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

// LimitKey is where the event store counts usage toward d: its meter's line,
// which every allowance on the meter shares (they share a usage period, and
// the larger applies).
func LimitKey(d Definition) string { return eventstore.AllowancePrefix + d.Meter }

// Stamp is where usage admitted at at counts toward d in the event store:
// its usage period's window, or for a window its first use opens the bucket
// at falls in (useBucket), ending where a window opened there would.
func Stamp(d Definition, anchors Anchors, at time.Time) (Window, error) {
	if opened(d) {
		return span(useBucket(d, at), time.Duration(d.UsagePeriod.WindowSeconds)*time.Second), nil
	}
	return Locate(d.UsagePeriod, anchors, at)
}

// useBucket is the start of the bucket at falls in for a window its first
// use opens: tiles from the epoch of the largest width that divides the
// window and is at most a sixtieth of it, so a window opened at one ends at
// one and a bucket never straddles a window's end.
func useBucket(d Definition, at time.Time) time.Time {
	seconds := max(d.UsagePeriod.WindowSeconds, 1)
	width := max(seconds/RollingBuckets, 1)
	for seconds%width != 0 {
		width--
	}
	return tile(Epoch, at.UTC(), time.Duration(width)*time.Second)
}

// opened reports an allowance whose windows its uses open: a session, or
// fixed tiles from the first use.
func opened(d Definition) bool { return FirstUse(d.UsagePeriod) }

// Use is the event store's usage of one window of an allowance's line, or of
// one bucket of a window its first use opens.
type Use struct {
	Start time.Time
	Units int64
}

// Stored is an allowance grant as stored: Balance held at the start of
// Window less the exact consumptions since, issued by Key at Amount. The
// event store's usage of Window and of later windows is not in it. A Window
// not Open is a session or first-use window that closed with none opened
// since: its start bounds where the next use may open one.
type Stored struct {
	Key     string
	Balance int64
	Amount  int64
	Window  Window
}

// Settled is an allowance at an instant: Balance is what it holds now, Start
// what it held at Window's start less exact consumptions (what a fold
// stores) and Used the event store's usage of Window. A Window not Open (a
// session ended, or a first-use or session allowance never used) opens at
// the next use, holding Balance. Moved reports a grant whose stored form
// changed: a window closed or its terms changed since.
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
	return Stored{Key: d.Key, Balance: s.Start, Amount: d.Amount, Window: s.Window}
}

// Settle is where allowance d stands at now, its grant settled from prior
// (nil: never stored) through each window's usage in uses. from is when d
// began to apply to the customer (nil: unknown); was is the definition that
// issued prior when another (nil: no longer declared). A grant never stored
// counts d's windows from the one from falls in (a window its first use
// opens, from one that could still be open then), else from its first use:
// a use is stamped only while the customer holds an allowance on the meter.
// A stored one settles under
// was up to from, then under d: without rollover it moves by the difference
// between d's amount and the one it was issued at (so what was used this
// window stays used), at most to d's amount. Usage the store places before
// the stored window counts toward none; a clock behind prior's never moves
// it back.
func Settle(d Definition, prior *Stored, was *Definition, anchors Anchors, now time.Time, from *time.Time, uses []Use) (Settled, error) {
	now = now.UTC()
	w := walk{d: d, t: d.Terms(), anchors: anchors, bal: d.Amount}
	switch {
	case prior != nil:
		w.bal, w.win = prior.Balance, prior.Window
		if now.Before(w.win.StartsAt) {
			now = w.win.StartsAt
		}
	case d.UsagePeriod.Kind == catalog.PeriodLifetime:
		w.win = Window{StartsAt: Epoch, Open: true}
	case opened(d):
		width := time.Duration(d.UsagePeriod.WindowSeconds) * time.Second
		w.win = Window{StartsAt: now.Add(-width)}
		switch first, ok := firstUse(uses); {
		case from != nil:
			w.win.StartsAt = useBucket(d, from.Add(-width))
		case ok:
			w.win.StartsAt = first
		}
	default:
		at := now
		if from != nil {
			at = from.UTC()
		} else if first, ok := firstUse(uses); ok {
			at = first
		}
		at = minTime(at, now)
		first, err := Locate(d.UsagePeriod, anchors, at)
		if err != nil {
			return Settled{}, err
		}
		w.win = first
	}
	uses = w.counted(uses, now)
	if prior != nil && prior.Key != d.Key {
		// Another allowance applies since change: settle under the old one
		// until then (one no longer declared: d's usage period at its
		// stored amount, without rollover).
		w.t = Terms{Amount: prior.Amount}
		if was != nil && was.Balanced() {
			w.t = was.Terms()
		}
		change := prior.Window.StartsAt
		if from != nil && from.After(change) {
			change = from.UTC()
		}
		change = minTime(change, now)
		var err error
		if uses, err = w.through(uses, change); err != nil {
			return Settled{}, err
		}
		base := prior.Amount
		if w.closed {
			base = w.t.Amount
		}
		if !d.Rollover {
			w.bal = min(addSat(w.bal, subSat(d.Amount, base)), d.Amount)
		}
		w.t, w.moved = d.Terms(), true
	}
	if _, err := w.through(uses, now); err != nil {
		return Settled{}, err
	}
	if prior != nil && prior.Key == d.Key && !w.closed && prior.Amount != d.Amount && !d.Rollover {
		w.bal, w.moved = addSat(w.bal, subSat(d.Amount, prior.Amount)), true
	}
	out := Settled{Key: d.Key, Start: w.bal, Used: w.used, Window: w.win, Moved: w.moved}
	out.Balance = subSat(w.bal, w.used)
	return out, nil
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
// or after its window's start (every one, for a lifetime allowance), any
// dated past now counted at now.
func (w *walk) counted(uses []Use, now time.Time) []Use {
	out := make([]Use, 0, len(uses))
	for _, u := range uses {
		if u.Start.Before(w.win.StartsAt) && w.d.UsagePeriod.Kind != catalog.PeriodLifetime || u.Units == 0 {
			continue
		}
		out = append(out, Use{Start: minTime(u.Start.UTC(), now), Units: u.Units})
	}
	slices.SortStableFunc(out, func(a, b Use) int { return a.Start.Compare(b.Start) })
	return out
}

// through counts the uses before at, each in its window, and brings the walk
// to at; it answers the uses left.
func (w *walk) through(uses []Use, at time.Time) ([]Use, error) {
	for len(uses) > 0 && uses[0].Start.Before(at) {
		u := uses[0]
		uses = uses[1:]
		if err := w.to(u.Start); err != nil {
			return nil, err
		}
		if !w.win.Open {
			// The first use after a window closed opens the next.
			w.win, w.moved = span(u.Start, w.width()), true
		}
		w.used = addSat(w.used, u.Units)
	}
	return uses, w.to(at)
}

func (w *walk) width() time.Duration {
	return time.Duration(w.d.UsagePeriod.WindowSeconds) * time.Second
}

// to closes every window that ends by at, each burning its usage before it
// refreshes, and opens the one at falls in: none for a session, which the
// next use opens.
func (w *walk) to(at time.Time) error {
	if !w.win.Open || w.win.EndsAt == nil || at.Before(*w.win.EndsAt) {
		return nil
	}
	end := *w.win.EndsAt
	w.bal = w.t.Refresh(subSat(w.bal, w.used), 1)
	w.used, w.closed, w.moved = 0, true, true
	defer func() {
		// A window never reaches back over the one that closed: anchors that
		// moved since (a first subscription, a renewal's) place the next one
		// from its end, so usage stamped under either counts once.
		if w.win.Open && w.win.StartsAt.Before(end) {
			w.win.StartsAt = end
		}
	}()
	switch {
	case w.d.UsagePeriod.Kind == catalog.PeriodSession:
		w.win = Window{StartsAt: end}
		return nil
	case opened(w.d):
		n := int64(at.Sub(end) / w.width())
		w.bal = w.t.Refresh(w.bal, n)
		w.win = span(end.Add(time.Duration(n)*w.width()), w.width())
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
	w.bal, w.win = w.t.Refresh(w.bal, n), current
	return nil
}

// maxPeriods bounds the billing periods counted between two refreshes.
const maxPeriods = 1000

// windowsBetween counts the windows of d that start after at, up to and
// including current: the resets owed. Billing periods, each read from the
// customer's account, are counted only until a reset would fill balance.
func windowsBetween(d Definition, t Terms, anchors Anchors, at time.Time, current Window, balance int64) (int64, error) {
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
		return max(months, 1), nil
	}
	enough := int64(1)
	if t.Amount > 0 && balance < t.Most() {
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
// now: nil for an allowance its first use opens (session, first use).
func clockWindow(d Definition, anchors Anchors, now time.Time) (*Window, error) {
	if opened(d) {
		return nil, nil
	}
	w, err := Locate(d.UsagePeriod, anchors, now)
	return &w, err
}

// Spent is a settled allowance after an exact use of units at now: its
// window opens at the bucket now falls in when none was open.
func (s Settled) Spent(d Definition, units int64, now time.Time) Settled {
	if !s.Window.Open {
		s.Window = span(useBucket(d, now), time.Duration(d.UsagePeriod.WindowSeconds)*time.Second)
	}
	s.Start = subSat(s.Start, units)
	s.Balance = subSat(s.Balance, units)
	s.Moved = true
	return s
}

// Next is the allowance's next reset: its start (nil: at the first use
// after the window ends) and what it leaves; nil when it never resets.
func (s Settled) Next(d Definition) (start *time.Time, balance int64, ok bool) {
	if d.UsagePeriod.Kind == catalog.PeriodLifetime || !s.Window.Open {
		return nil, 0, false
	}
	next := d.Terms().Refresh(s.Balance, 1)
	if d.UsagePeriod.Kind == catalog.PeriodSession {
		return nil, next, true
	}
	return s.Window.EndsAt, next, s.Window.EndsAt != nil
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
