package allowances

import (
	"bytes"
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/eventstore"
)

// An allowance with overage charge includes its meter's usage: a use's units
// are free while they fit every charge allowance on the meter that gives the
// customer an amount at the use's instant, and the meter's metered price
// rates the rest. Each counts all its meter's usage in the window it places
// the use in, against the amount the customer's levels give it then; one
// that gives none bounds nothing, and with none bounding nothing is free.
// Billing judges the meter's charged usage (eventstore.ChargeKey) bucket by
// bucket in time order (Excess), so what is free depends on each use's own
// instant, never on when folds or postings ran; a gate prices a request the
// same way against its lines' room.

// Charge reports an allowance with overage charge.
func (d Definition) Charge() bool { return d.Overage == catalog.OverageCharge }

// boundary is the grid d's windows start and end on: a first-use window's
// buckets, a moving window's grid, a calendar window's within the day.
func boundary(d Definition) time.Duration {
	switch p := d.UsagePeriod; {
	case Never(p), p.Rolling(), p.Rate():
		return 0
	case p.FirstUse():
		return useWidth(d)
	case moves(p):
		return grid(p)
	case p.Months() > 0:
		return 24 * time.Hour
	default:
		return time.Duration(gcd(int64(p.Seconds()), 24*3600)) * time.Second
	}
}

// ChargeGrid is the bucket a meter's charged usage is stamped in: the finest
// grid every charge allowance on it starts and ends its windows on, at most
// a quarter hour, so a quarter hour of usage history is whole buckets; zero
// when no charge allowance is on the meter.
func ChargeGrid(defs []Definition, meter string) time.Duration {
	g := int64(0)
	for _, d := range defs {
		if d.Charge() && d.Meter == meter {
			if b := int64(boundary(d) / time.Second); b > 0 {
				g = gcd(g, b)
			}
		}
	}
	if g == 0 {
		return 0
	}
	return time.Duration(gcd(g, int64(eventstore.HistoryBucket/time.Second))) * time.Second
}

// ChargeBucket is the start of the bucket of grid at falls in.
func ChargeBucket(grid time.Duration, at time.Time) time.Time { return tile(Epoch, at.UTC(), grid) }

// Step is an amount a charge allowance gives the customer from At on.
type Step struct {
	At     time.Time
	Amount int64
}

// Held is an entitlement a customer held from From until To (nil: still).
type Held struct {
	Entitlement string
	From        time.Time
	To          *time.Time
}

// Steps are the amounts def's levels give the customer from from to to, as
// the entitlements it held (held) changed; the first at from. A trust tier
// level reads the tiers it qualifies on now: tiers keep no history.
func (c Customer) Steps(def Definition, held []Held, from, to time.Time) []Step {
	named := map[string]bool{}
	for _, lv := range def.Levels {
		if lv.Entitlement != "" {
			named[lv.Entitlement] = true
		}
	}
	instants := []time.Time{from}
	for _, h := range held {
		if !named[h.Entitlement] {
			continue
		}
		for _, at := range []*time.Time{&h.From, h.To} {
			if at != nil && at.After(from) && at.Before(to) {
				instants = append(instants, at.UTC())
			}
		}
	}
	slices.SortFunc(instants, time.Time.Compare)
	var out []Step
	for _, at := range slices.CompactFunc(instants, time.Time.Equal) {
		e := Entitled{Entitlements: map[string]bool{}}
		for _, h := range held {
			if named[h.Entitlement] && !at.Before(h.From) && (h.To == nil || at.Before(*h.To)) {
				e.Entitlements[h.Entitlement] = true
			}
		}
		amount := c.resolve(def, e).Amount
		if n := len(out); n > 0 && out[n-1].Amount == amount {
			continue
		}
		out = append(out, Step{At: at, Amount: amount})
	}
	return out
}

// Charging is one charge allowance as Excess reads it: d unresolved, the
// anchors of its windows, the amounts its levels give the customer over the
// walk (Steps), the first-use windows folds closed, by start, and its stored
// grant.
type Charging struct {
	Def     Definition
	Anchors Anchors
	Amounts []Step
	Closed  []Window
	Stored  *Stored
}

// ChargeUse is a meter's charged usage in the bucket starting At, on Line.
type ChargeUse struct {
	At    time.Time
	Line  eventstore.ChargeLine
	Units int64
}

// Excess is what of a meter's charged usage (uses, in buckets of grid) its
// charge allowances do not include, by bucket and priced line. Buckets are
// judged in time order, a bucket's usage as one use at its start against the
// highest amount each allowance gives during it (a level that changes inside
// it counts from its start). What a bucket does not include falls on its
// latest usage: a later period's line, then a newer price version's, cells
// of one version pro rata; usage no price took first, which bills nothing.
func Excess(charging []Charging, uses []ChargeUse, grid time.Duration, now time.Time) ([]ChargeUse, error) {
	walks := make([]*charger, len(charging))
	for i, c := range charging {
		walks[i] = newCharger(c)
	}
	slices.SortStableFunc(uses, func(a, b ChargeUse) int { return a.At.Compare(b.At) })
	var out []ChargeUse
	for len(uses) > 0 {
		at := uses[0].At
		n := 1
		for n < len(uses) && uses[n].At.Equal(at) {
			n++
		}
		bucket := uses[:n]
		uses = uses[n:]
		units := int64(0)
		for _, u := range bucket {
			units = addSat(units, max(u.Units, 0))
		}
		judged := minTime(at, now)
		free, bounded := int64(0), false
		for _, w := range walks {
			in, err := w.place(judged)
			if err != nil {
				return nil, err
			}
			if !in {
				continue
			}
			if amount := w.amountDuring(judged, judged.Add(grid)); amount > 0 {
				if left := max(subSat(amount, w.used), 0); !bounded || left < free {
					free = left
				}
				bounded = true
			}
			w.used = addSat(w.used, units)
		}
		if excess := units - min(units, free); excess > 0 {
			out = append(out, attribute(bucket, excess)...)
		}
	}
	return out, nil
}

// attribute places a bucket's excess on its latest usage.
func attribute(bucket []ChargeUse, excess int64) []ChargeUse {
	lines := slices.Clone(bucket)
	slices.SortStableFunc(lines, func(a, b ChargeUse) int {
		if a.Line.Priced() != b.Line.Priced() {
			if a.Line.Priced() {
				return 1
			}
			return -1
		}
		return cmp.Or(b.Line.PeriodStartsAt.Compare(a.Line.PeriodStartsAt), bytes.Compare(b.Line.PriceID[:], a.Line.PriceID[:]),
			strings.Compare(a.Line.Currency, b.Line.Currency), strings.Compare(a.Line.Cell, b.Line.Cell))
	})
	var out []ChargeUse
	for len(lines) > 0 && excess > 0 {
		n := 1
		for n < len(lines) && sameVersion(lines[0].Line, lines[n].Line) {
			n++
		}
		group := lines[:n]
		lines = lines[n:]
		total := int64(0)
		for _, u := range group {
			total = addSat(total, max(u.Units, 0))
		}
		take := min(excess, total)
		excess -= take
		left := take
		for i, u := range group {
			share := proRata(take, max(u.Units, 0), total)
			if i == len(group)-1 {
				share = left
			}
			share = min(share, left)
			left -= share
			if share > 0 && u.Line.Priced() {
				out = append(out, ChargeUse{At: u.At, Line: u.Line, Units: share})
			}
		}
	}
	return out
}

func sameVersion(a, b eventstore.ChargeLine) bool {
	return a.Priced() == b.Priced() && a.PeriodStartsAt.Equal(b.PeriodStartsAt) && a.PriceID == b.PriceID && a.Currency == b.Currency
}

// proRata is part's share of amount out of whole, toward zero.
func proRata(amount, part, whole int64) int64 {
	if whole <= 0 || part >= whole {
		return amount
	}
	return signed(mulDiv(unsigned(amount), unsigned(part), unsigned(whole)))
}

// charger is one charge allowance's walk: the window it is in and the
// meter's usage of it so far.
type charger struct {
	c       Charging
	anchors Anchors
	// known are the windows folds placed, by start: the closed ones and the
	// stored grant's open one.
	known []Window
	next  int
	win   Window
	has   bool
	used  int64
}

func newCharger(c Charging) *charger {
	w := &charger{c: c, anchors: onGrid(c.Def.UsagePeriod, c.Anchors), known: slices.Clone(c.Closed)}
	if s := c.Stored; s != nil && s.Window.Open && s.Window.EndsAt != nil {
		w.known = append(w.known, s.Window)
	}
	slices.SortFunc(w.known, func(a, b Window) int { return a.StartsAt.Compare(b.StartsAt) })
	return w
}

// place moves the walk to the window holding a use at at: the window its
// usage period and anchors place it in; for a first-use allowance, the
// window a fold placed it in, else the open one, else one it opens. It
// reports none before the allowance was declared.
func (w *charger) place(at time.Time) (bool, error) {
	d := w.c.Def
	if at.Before(d.CreatedAt) {
		return false, nil
	}
	if !FirstUse(d.UsagePeriod) {
		if w.has && !at.Before(w.win.StartsAt) && (w.win.EndsAt == nil || at.Before(*w.win.EndsAt)) {
			return true, nil
		}
		win, err := Locate(d.UsagePeriod, w.anchors, at)
		if err != nil {
			return false, err
		}
		w.move(win)
		return true, nil
	}
	for w.next < len(w.known) && !at.Before(*w.known[w.next].EndsAt) {
		w.next++
	}
	if w.next < len(w.known) && !at.Before(w.known[w.next].StartsAt) {
		w.move(w.known[w.next])
		return true, nil
	}
	if w.has && !at.Before(w.win.StartsAt) && at.Before(*w.win.EndsAt) {
		return true, nil
	}
	// A use no open window holds opens one at its bucket, ending at its
	// width or where the next a fold placed starts (a use the fold never
	// saw).
	start := useBucket(d, at)
	if w.has && start.Before(*w.win.EndsAt) {
		start = *w.win.EndsAt
	}
	end := start.Add(d.width())
	if w.next < len(w.known) && w.known[w.next].StartsAt.Before(end) {
		end = w.known[w.next].StartsAt
	}
	w.move(Window{StartsAt: start, EndsAt: &end, Open: true})
	return true, nil
}

func (w *charger) move(win Window) {
	if !w.has || !win.StartsAt.Equal(w.win.StartsAt) {
		w.win, w.has, w.used = win, true, 0
	}
}

// amountDuring is the most the allowance gives the customer in [from, to).
func (w *charger) amountDuring(from, to time.Time) int64 {
	steps := w.c.Amounts
	if len(steps) == 0 {
		return w.c.Def.Amount
	}
	i, found := slices.BinarySearchFunc(steps, from, func(s Step, t time.Time) int { return s.At.Compare(t) })
	if !found {
		i--
	}
	most := int64(0)
	if i >= 0 {
		most = steps[i].Amount
	}
	for j := i + 1; j < len(steps) && steps[j].At.Before(to); j++ {
		most = max(most, steps[j].Amount)
	}
	return most
}
