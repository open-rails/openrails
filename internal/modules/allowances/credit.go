package allowances

import (
	"slices"
	"strconv"
	"time"

	"github.com/open-rails/openrails/internal/eventstore"
)

// A credit allowance (an amount in a declared unit, no meter) issues a
// customer a wallet grant for each window of its usage period the customer
// uses: a read or spend of the unit's wallet, or usage priced in the unit
// (stamped in its window, CreditKey). The grant is free, effective at the
// window's start and expiring at its end, and holds the largest amount the
// customer's levels gave it at any instant of the window so far
// (CreditLevel), plus what the window before carried over (Terms.Carry). A
// raise inside the window issues the difference as a second grant. A window
// nobody used issues nothing. The ledger writes the grants; this file places
// their windows and amounts.

// CreditKey is where usage priced in credit allowance d's unit is stamped.
func CreditKey(d Definition) string { return eventstore.CreditPrefix + d.Key }

// CreditSource is the source of every grant a credit allowance issues.
const CreditSource = "allowance"

// CreditSourceID is the once-only key of the grant credit allowance key
// issues for the window starting at start: its first at level 0, a raise to
// level apart.
func CreditSourceID(key string, start time.Time, level int64) string {
	id := CreditSource + ":" + key + ":" + start.UTC().Format(time.RFC3339)
	if level > 0 {
		id += ":" + strconv.FormatInt(level, 10)
	}
	return id
}

// CreditWindow is the window of credit allowance d at falls in, as anchors
// place it on its grid; for a first-use period, last (the latest window
// opened, nil: none) while at is inside it, else the one at's bucket opens.
func CreditWindow(d Definition, anchors Anchors, last *Window, at time.Time) (Window, error) {
	at = at.UTC()
	if FirstUse(d.UsagePeriod) {
		if last != nil && last.EndsAt != nil && !at.Before(last.StartsAt) && at.Before(*last.EndsAt) {
			return *last, nil
		}
		return span(useBucket(d, at), d.width()), nil
	}
	return Locate(d.UsagePeriod, onGrid(d.UsagePeriod, anchors), at)
}

// CreditStamp is where usage priced in credit allowance d's unit at at is
// stamped: Stamp's bucket, ending where the window at falls in ends under
// anchors (a first-use window opened at the bucket), so the posting due
// then issues it.
func CreditStamp(d Definition, anchors Anchors, at time.Time) (Window, error) {
	w, err := Stamp(d, anchors, at)
	if err != nil || !moves(d.UsagePeriod) {
		return w, err
	}
	placed, err := Locate(d.UsagePeriod, onGrid(d.UsagePeriod, anchors), at)
	w.EndsAt = placed.EndsAt
	return w, err
}

// CreditUsed are the windows of credit allowance d its stamps (their starts)
// fall in, in order and once each. known are its windows already issued: a
// first-use stamp inside the latest window opened at or before it (known or
// stamped) counts there, and one after that window ended opens the next.
func CreditUsed(d Definition, anchors Anchors, known []Window, stamps []time.Time) ([]Window, error) {
	sorted := slices.Clone(stamps)
	slices.SortFunc(sorted, time.Time.Compare)
	opened := slices.Clone(known)
	var out []Window
	for _, at := range sorted {
		w, err := CreditWindow(d, anchors, LatestWindow(opened, at), at)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(out, func(o Window) bool { return o.StartsAt.Equal(w.StartsAt) }) {
			out = append(out, w)
		}
		if !slices.ContainsFunc(opened, func(o Window) bool { return o.StartsAt.Equal(w.StartsAt) }) {
			opened = append(opened, w)
		}
	}
	slices.SortFunc(out, func(a, b Window) int { return a.StartsAt.Compare(b.StartsAt) })
	return out, nil
}

// LatestWindow is the window among windows that starts last at or before
// at; nil when none does.
func LatestWindow(windows []Window, at time.Time) *Window {
	var out *Window
	for i := range windows {
		if w := windows[i]; !w.StartsAt.After(at) && (out == nil || w.StartsAt.After(out.StartsAt)) {
			out = &windows[i]
		}
	}
	return out
}

// CreditLevel is def (unresolved) at the most its levels gave the customer
// at any instant of w through now (or its end): the amount its window
// issues, with the rollover amounts of the level that gave it. Its versions
// and the customer's history (h) say what was in force when.
func (c Customer) CreditLevel(def Definition, versions []Version, h History, w Window, now time.Time) Definition {
	to := now.UTC()
	if w.EndsAt != nil && !to.Before(*w.EndsAt) {
		to = w.EndsAt.Add(-time.Microsecond)
	}
	from := w.StartsAt
	if to.Before(from) {
		to = from
	}
	best := Step{At: from, Amount: -1}
	for _, s := range c.Steps(def, versions, h, from, to) {
		if s.Amount > best.Amount {
			best = s
		}
	}
	reader := c
	reader.Tiers = h.tiersAt(best.At, c.Tiers)
	return reader.resolve(inForce(def, versions, best.At), h.entitledAt(best.At, reader.Tiers))
}

// Carry is what a window keeps of the remaining the window before ended
// with: OpenMeter's min(max rollover, max(min rollover, remaining)), none
// without rollover.
func (t Terms) Carry(remaining int64) int64 {
	return max(min(t.MaxRollover, max(t.MinRollover, remaining)), 0)
}
