package allowances

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// An allowance with overage charge includes its meter's usage: a use's units
// are free while they fit every charge allowance on the meter that gives the
// customer an amount at the use's instant, and the meter's metered price
// rates the rest. Each counts all its meter's usage in the window it places
// the use in, against the amount the customer's levels and the allowance's
// definition gave it then; one that gives none bounds nothing, and with none
// bounding nothing is free. One walk (Walk) judges the meter's charged usage
// (eventstore.ChargeKey) bucket by bucket in time order, so what is free
// depends on each use's own instant, never on when folds or postings ran;
// billing reads what it leaves, and a gate the room it stands at now
// (Standings).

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
// when no charge allowance is on the meter. It divides a day.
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

// FirstUseStart is where a use at at opens a window of a first-use usage
// period: the start of its bucket, as billing places it.
func FirstUseStart(p catalog.UsagePeriod, at time.Time) time.Time {
	return useBucket(Definition{UsagePeriod: p}, at)
}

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

// GrantVersion is a catalog grant from From on: the boolean entitlements
// every customer (Tier "") or one trust tier's customers hold.
type GrantVersion struct {
	Tier         string
	Entitlements []string
	From         time.Time
}

// TierSet is the trust tiers a customer qualifies on from At on.
type TierSet struct {
	At    time.Time
	Tiers []string
}

// History is what a customer's levels read over time: the entitlements its
// products gave it, the catalog's grants, and its trust tiers (none: the
// tiers it qualifies on now, throughout).
type History struct {
	Held   []Held
	Grants []GrantVersion
	Tiers  []TierSet
}

// Version is an allowance's amount and levels from From on.
type Version struct {
	From   time.Time
	Amount int64
	Levels []Level
}

// LoadVersions are the revisions of allowances among keys, by key, oldest
// first.
func LoadVersions(ctx context.Context, q *gen.Queries, merchant uuid.UUID, keys []string) (map[string][]Version, error) {
	out := map[string][]Version{}
	if len(keys) == 0 {
		return out, nil
	}
	rows, err := q.ListCatalogAllowanceVersions(ctx, gen.ListCatalogAllowanceVersionsParams{MerchantID: merchant, Keys: keys})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		v := Version{From: r.EffectiveFrom.UTC(), Amount: r.Amount}
		if err := json.Unmarshal(r.Levels, &v.Levels); err != nil {
			return nil, fmt.Errorf("decode allowance %q version levels: %w", r.AllowanceKey, err)
		}
		out[r.AllowanceKey] = append(out[r.AllowanceKey], v)
	}
	return out, nil
}

// inForce is def as its version in force at at declares it: the latest
// from at or before it, else the first; def itself without versions.
func inForce(def Definition, versions []Version, at time.Time) Definition {
	if len(versions) == 0 {
		return def
	}
	v := versions[0]
	for _, next := range versions[1:] {
		if next.From.After(at) {
			break
		}
		v = next
	}
	def.Amount, def.Levels = v.Amount, v.Levels
	return def
}

// tiersAt are the trust tiers the customer qualified on at at.
func (h History) tiersAt(at time.Time, now []string) []string {
	if len(h.Tiers) == 0 {
		return now
	}
	out := []string{merchantconfig.DefaultTrustLevel}
	for _, s := range h.Tiers {
		if s.At.After(at) {
			break
		}
		out = s.Tiers
	}
	return out
}

// entitledAt is what the customer's levels read at at: what its products
// gave it then, and the catalog grants in force then to everyone and to the
// tiers it qualified on.
func (h History) entitledAt(at time.Time, tiers []string) Entitled {
	e := Entitled{Entitlements: map[string]bool{}}
	for _, held := range h.Held {
		if !at.Before(held.From) && (held.To == nil || at.Before(*held.To)) {
			e.Entitlements[held.Entitlement] = true
		}
	}
	grants := map[string][]string{}
	for _, g := range h.Grants {
		if !g.From.After(at) {
			grants[g.Tier] = g.Entitlements
		}
	}
	for tier, keys := range grants {
		if tier == "" || slices.Contains(tiers, tier) {
			for _, k := range keys {
				e.Entitlements[k] = true
			}
		}
	}
	return e
}

// Steps are the amounts def gives the customer from from to to, as its
// definition (versions, by From) and what its levels read (h) changed; the
// first at from.
func (c Customer) Steps(def Definition, versions []Version, h History, from, to time.Time) []Step {
	instants := []time.Time{from}
	add := func(at time.Time) {
		if at.After(from) && at.Before(to) {
			instants = append(instants, at.UTC())
		}
	}
	for _, v := range versions {
		add(v.From)
	}
	for _, held := range h.Held {
		add(held.From)
		if held.To != nil {
			add(*held.To)
		}
	}
	for _, g := range h.Grants {
		add(g.From)
	}
	for _, s := range h.Tiers {
		add(s.At)
	}
	slices.SortFunc(instants, time.Time.Compare)
	var out []Step
	for _, at := range slices.CompactFunc(instants, time.Time.Equal) {
		reader := c
		reader.Tiers = h.tiersAt(at, c.Tiers)
		amount := reader.resolve(inForce(def, versions, at), h.entitledAt(at, reader.Tiers)).Amount
		if n := len(out); n > 0 && out[n-1].Amount == amount {
			continue
		}
		out = append(out, Step{At: at, Amount: amount})
	}
	return out
}

// Charging is one charge allowance as a walk reads it: d unresolved, the
// anchors of its windows, the amounts it gives the customer over the walk
// (Steps), the first-use windows folds closed, by start, and its stored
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

// ChargeState is where a meter's charge allowances stand at Through: the
// window each is in that ends after it, with the meter's usage of it so far.
// A walk resumed from it judges what follows as the walk that reached it
// would have.
type ChargeState struct {
	Through time.Time      `json:"through"`
	Windows []ChargeWindow `json:"windows"`
}

// ChargeWindow is one charge allowance's window in a ChargeState, under the
// usage period it was placed by.
type ChargeWindow struct {
	Allowance string    `json:"allowance"`
	Period    string    `json:"period"`
	StartsAt  time.Time `json:"starts_at"`
	EndsAt    time.Time `json:"ends_at"`
	Used      int64     `json:"used,string"`
}

// ChargeStanding is where a charge allowance stands at an instant: the
// window a use then counts in (nil: a first-use window none is open, which
// the use opens), the meter's usage of it, and the most the allowance gives
// the customer in the instant's bucket.
type ChargeStanding struct {
	Allowance string
	Window    *Window
	Amount    int64
	Used      int64
}

// periodKey names a usage period in a ChargeWindow.
func periodKey(p catalog.UsagePeriod) string {
	return p.Interval + "/" + string(p.Anchor) + "/" + string(p.Kind)
}

// Walk judges a meter's charged usage in time order against its charge
// allowances, from the start or from a stored state.
type Walk struct {
	chargers []*charger
	grid     time.Duration
	now      time.Time
	through  time.Time
}

// NewWalk is a walk of charging's meter, in buckets of grid, judging usage
// dated past now at now, resumed from from (nil: from the start).
func NewWalk(charging []Charging, grid time.Duration, now time.Time, from *ChargeState) *Walk {
	w := &Walk{grid: grid, now: now.UTC()}
	for _, c := range charging {
		ch := newCharger(c)
		if from != nil {
			for _, s := range from.Windows {
				if s.Allowance == c.Def.Key && s.Period == periodKey(c.Def.UsagePeriod) && s.EndsAt.After(from.Through) {
					end := s.EndsAt.UTC()
					ch.win, ch.has, ch.used = Window{StartsAt: s.StartsAt.UTC(), EndsAt: &end, Open: true}, true, s.Used
				}
			}
		}
		w.chargers = append(w.chargers, ch)
	}
	if from != nil {
		w.through = from.Through.UTC()
	}
	return w
}

// Take judges uses (buckets at or after where the walk stands) before stop
// (zero: all of them), in time order, and answers what the allowances leave
// of them, by bucket and priced line. A bucket's usage is judged as one use
// at its start against the highest amount each allowance gives during it (a
// level that changes inside it counts from its start). What a bucket does
// not include falls on its latest usage: a later period's line, then a newer
// price version's, cells of one version pro rata; usage no price took
// first, which bills nothing.
func (w *Walk) Take(uses []ChargeUse, stop time.Time) ([]ChargeUse, error) {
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
		if at.Before(w.through) {
			continue
		}
		if !stop.IsZero() && !at.Before(stop) {
			break
		}
		units := int64(0)
		for _, u := range bucket {
			units = addSat(units, max(u.Units, 0))
		}
		judged := minTime(at, w.now)
		free, bounded := int64(0), false
		for _, c := range w.chargers {
			in, err := c.place(judged)
			if err != nil {
				return nil, err
			}
			if !in {
				continue
			}
			if amount := c.amountDuring(judged, judged.Add(w.grid)); amount > 0 {
				if left := max(subSat(amount, c.used), 0); !bounded || left < free {
					free = left
				}
				bounded = true
			}
			c.used = addSat(c.used, units)
		}
		if excess := units - min(units, free); excess > 0 {
			out = append(out, attribute(bucket, excess)...)
		}
	}
	if !stop.IsZero() && stop.After(w.through) {
		w.through = stop.UTC()
	}
	return out, nil
}

// State is where the walk stands at at, past every use it took: each
// allowance's window that ends after at.
func (w *Walk) State(at time.Time) ChargeState {
	out := ChargeState{Through: at.UTC(), Windows: []ChargeWindow{}}
	for _, c := range w.chargers {
		if c.has && c.win.EndsAt != nil && c.win.EndsAt.After(at) {
			out.Windows = append(out.Windows, ChargeWindow{Allowance: c.c.Def.Key, Period: periodKey(c.c.Def.UsagePeriod), StartsAt: c.win.StartsAt,
				EndsAt: *c.win.EndsAt, Used: c.used})
		}
	}
	return out
}

// Standings are where each allowance stands for a use at at, past every
// use the walk took, judged as a use of at's bucket would be.
func (w *Walk) Standings(at time.Time) ([]ChargeStanding, error) {
	at = at.UTC()
	bucket := at
	if w.grid > 0 {
		bucket = ChargeBucket(w.grid, at)
	}
	out := make([]ChargeStanding, 0, len(w.chargers))
	for _, c := range w.chargers {
		s := ChargeStanding{Allowance: c.c.Def.Key, Amount: c.amountDuring(bucket, bucket.Add(w.grid))}
		win, used, err := c.standing(bucket)
		if err != nil {
			return nil, err
		}
		s.Window, s.Used = win, used
		out = append(out, s)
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
		if w.holds(at) {
			return true, nil
		}
		win, err := Locate(d.UsagePeriod, w.anchors, at)
		if err != nil {
			return false, err
		}
		w.move(win)
		return true, nil
	}
	if k, ok := w.knownAt(at); ok {
		w.move(k)
		return true, nil
	}
	if w.holds(at) {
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

// standing is the window a use at at counts in and its usage so far,
// moving nothing: for a first-use allowance with none open, none.
func (w *charger) standing(at time.Time) (*Window, int64, error) {
	d := w.c.Def
	if FirstUse(d.UsagePeriod) {
		if k, ok := w.knownAt(at); ok {
			if w.has && w.win.StartsAt.Equal(k.StartsAt) {
				return &k, w.used, nil
			}
			return &k, 0, nil
		}
		if w.holds(at) {
			win := w.win
			return &win, w.used, nil
		}
		return nil, 0, nil
	}
	if w.holds(at) {
		win := w.win
		return &win, w.used, nil
	}
	win, err := Locate(d.UsagePeriod, w.anchors, at)
	if err != nil {
		return nil, 0, err
	}
	return &win, 0, nil
}

// holds reports at in the walk's window.
func (w *charger) holds(at time.Time) bool {
	return w.has && !at.Before(w.win.StartsAt) && (w.win.EndsAt == nil || at.Before(*w.win.EndsAt))
}

// knownAt is the window a fold placed that holds at, passing those that end
// by it.
func (w *charger) knownAt(at time.Time) (Window, bool) {
	for w.next < len(w.known) && !at.Before(*w.known[w.next].EndsAt) {
		w.next++
	}
	if w.next < len(w.known) && !at.Before(w.known[w.next].StartsAt) {
		return w.known[w.next], true
	}
	return Window{}, false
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
