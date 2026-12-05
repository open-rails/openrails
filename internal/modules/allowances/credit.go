package allowances

import (
	"slices"
	"strconv"
	"time"

	"github.com/open-rails/openrails/internal/eventstore"
)

// A credit allowance (an amount in a declared unit, no meter) issues a
// customer a wallet grant for each window of its usage period the customer
// uses: its own read or a spend of the unit's wallet, or usage priced in the
// unit (stamped in its window, CreditKey). Its windows lie on the calendar;
// it neither opens at a first use nor rolls over. The grant is free,
// effective at the window's start and expiring at its end, and holds the
// largest amount the customer's levels gave it at any instant of the window
// so far (CreditLevel). A raise inside the window issues the difference as a
// second grant. A window nobody used issues nothing. The ledger writes the
// grants; this file places their windows and amounts.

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
// place it on the calendar.
func CreditWindow(d Definition, anchors Anchors, at time.Time) (Window, error) {
	return Locate(d.UsagePeriod, anchors, at.UTC())
}

// CreditUsed are the windows of credit allowance d its stamps (their starts)
// fall in, in order and once each.
func CreditUsed(d Definition, anchors Anchors, stamps []time.Time) ([]Window, error) {
	var out []Window
	for _, at := range stamps {
		w, err := CreditWindow(d, anchors, at)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(out, func(o Window) bool { return o.StartsAt.Equal(w.StartsAt) }) {
			out = append(out, w)
		}
	}
	slices.SortFunc(out, func(a, b Window) int { return a.StartsAt.Compare(b.StartsAt) })
	return out, nil
}

// CreditLevel is def (unresolved) at the most its levels gave the customer
// at any instant of w through now (or its end): the amount its window
// issues. Its versions and the customer's history (h) say what was in force
// when.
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
