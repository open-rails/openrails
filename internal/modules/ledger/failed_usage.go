package ledger

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
)

// Failed usage is work that cost the platform and did not deliver. Intake
// charges nothing for it: it counts what each failure stated in the event
// store's limit usage, a customer's own in each of its grace windows (keyed
// with the grace in force and the window's length, eventstore.GraceKey), a
// delegated invoker's in each of its cutoff windows (eventstore.CutoffKey),
// which admission enforces and nothing charges. The windows are fixed,
// aligned to the Unix epoch. Windows that overlap are one family: a posting
// charges a family what its windows hold beyond their graces, each failure
// once, less what postings already charged of it (failed_usage_totals,
// recorded on one of its windows), so a resend, a replayed posting or a
// restore never charges it twice and its charge only grows. A family that
// began before the read range is no longer read whole: what it charged is
// final. Pending money counts what is not posted yet.

// FailedUsageWindow is one grace or cutoff window: at most Limit of failed
// usage per Duration, in the event's currency.
type FailedUsageWindow struct {
	Key      string
	Duration time.Duration
	Limit    int64
}

type failedUsagePeriod struct {
	window     FailedUsageWindow
	start, end time.Time
}

func failedUsagePeriods(windows []FailedUsageWindow, now time.Time) ([]failedUsagePeriod, error) {
	out := make([]failedUsagePeriod, 0, len(windows))
	for _, w := range windows {
		if w.Duration < time.Second || w.Limit < 0 || strings.TrimSpace(w.Key) == "" {
			return nil, fmt.Errorf("invalid failed-usage window %q", w.Key)
		}
		secs := int64(w.Duration / time.Second)
		start := time.Unix(now.Unix()/secs*secs, 0).UTC()
		out = append(out, failedUsagePeriod{window: w, start: start, end: start.Add(time.Duration(secs) * time.Second)})
	}
	return out, nil
}

// FailedUsageCutoffReached reports whether a delegated invoker's failed usage
// has reached any of its cutoff windows, and which.
func (s *Service) FailedUsageCutoffReached(ctx context.Context, customer billing.CustomerID, invoker, currency string, windows []FailedUsageWindow) (bool, string, error) {
	if s == nil || s.db == nil {
		return false, "", fmt.Errorf("money service not initialized")
	}
	if _, err := merchant.Require(ctx); err != nil {
		return false, "", err
	}
	periods, err := failedUsagePeriods(windows, s.now())
	if err != nil {
		return false, "", err
	}
	store := s.db.EventStore()
	if store == nil {
		return false, "", eventstore.Required("a delegated invoker's cutoff")
	}
	cur := normalizeCurrency(currency)
	for _, p := range periods {
		if p.window.Limit <= 0 {
			continue
		}
		rows, err := store.LimitUnits(ctx, billing.CustomerID(customer.UUID()), eventstore.CutoffKey(cur, p.window.Key, invoker), p.start, p.start)
		if err != nil {
			return false, "", err
		}
		var used int64
		for _, r := range rows {
			used = addSat(used, r.Units)
		}
		if used >= p.window.Limit {
			return true, p.window.Key, nil
		}
	}
	return false, "", nil
}

// graceID names a customer's grace window in one currency: the billing
// policy's key for it and its span. A key and a length are one kind of
// window; a policy edit can give a key another length.
type graceID struct {
	window     string
	start, end time.Time
}

// graceWindow is what failed usage holds in a grace window: its units, and
// the smallest grace any of them counted under, so a grace raised mid-window
// (an upgrade, a rate that rose) applies from the next window and a window's
// charge only grows.
type graceWindow struct {
	grace, units int64
}

// graceWindows are a customer's grace windows in one currency.
type graceWindows map[graceID]*graceWindow

// add counts units in a window under grace.
func (g graceWindows) add(id graceID, grace, units int64) {
	w := g[id]
	if w == nil {
		g[id] = &graceWindow{grace: grace, units: units}
		return
	}
	w.grace, w.units = min(w.grace, grace), addSat(w.units, units)
}

// graceCharges are what each window charges beyond the shorter windows it
// takes in, and what each window left out of the charge would.
type graceCharges struct {
	charged   map[graceID]int64
	straddled map[graceID]int64
}

// charges are what each window charges beyond the shorter windows it takes
// in: what it holds beyond its grace, less what they charge, so a failure
// past an hour's grace and a day's is charged once. Kinds (a key and a
// length) go shortest first; each window takes in the windows not yet in a
// longer one that lie wholly in it. A billing policy's lengths nest
// (merchantconfig), so a window that overlaps a longer one without lying in
// it is history across a policy edit that changed a length: it is left out
// of the charge and reported instead (usage.failed_window_straddles), the
// windows it took in are placed again, and a window holding it does not
// count its units. That errs toward charging less: no failure is charged
// twice.
func (g graceWindows) charges() graceCharges {
	out := graceCharges{charged: make(map[graceID]int64, len(g)), straddled: map[graceID]int64{}}
	if len(g) == 0 {
		return out
	}
	type kind struct {
		window string
		length time.Duration
	}
	byKind := map[kind][]graceID{}
	for id := range g {
		k := kind{id.window, id.end.Sub(id.start)}
		byKind[k] = append(byKind[k], id)
	}
	kinds := slices.SortedFunc(maps.Keys(byKind), func(a, b kind) int {
		return cmp.Or(cmp.Compare(a.length, b.length), strings.Compare(a.window, b.window))
	})
	// subtree is what a window and the windows it took in charge.
	subtree := map[graceID]int64{}
	took := map[graceID][]graceID{}
	var roots, dropped []graceID
	for _, k := range kinds {
		ids := byKind[k]
		slices.SortFunc(ids, compareGraceIDs)
		inside := make(map[graceID]int64, len(ids))
		var left []graceID
		for len(roots) > 0 {
			r := roots[len(roots)-1]
			roots = roots[:len(roots)-1]
			// The kind's windows are one length apart: the first ending after r
			// starts is the only one that can hold it.
			i := sort.Search(len(ids), func(i int) bool { return ids[i].end.After(r.start) })
			switch {
			case i == len(ids) || !ids[i].start.Before(r.end):
				left = append(left, r)
			case within(r, ids[i]):
				inside[ids[i]] = addSat(inside[ids[i]], subtree[r])
				took[ids[i]] = append(took[ids[i]], r)
			default:
				dropped = append(dropped, r)
				out.straddled[r], out.charged[r] = out.charged[r], 0
				roots = append(roots, took[r]...)
			}
		}
		for _, id := range ids {
			w := g[id]
			units := max(addSat(w.units, -g.leftOut(id, dropped)), 0)
			total := max(units-w.grace, inside[id], 0)
			subtree[id], out.charged[id] = total, total-inside[id]
		}
		roots = append(left, ids...)
	}
	return out
}

// leftOut is what the windows left out of the charge that lie in id hold,
// each counted in the longest of them only.
func (g graceWindows) leftOut(id graceID, dropped []graceID) int64 {
	var out int64
	for _, d := range dropped {
		if !within(d, id) {
			continue
		}
		outer := false
		for _, e := range dropped {
			if e != d && within(d, e) && within(e, id) && (!within(e, d) || e.window < d.window) {
				outer = true
				break
			}
		}
		if !outer {
			out = addSat(out, g[d].units)
		}
	}
	return out
}

// within reports a window lying wholly in another.
func within(a, b graceID) bool { return !a.start.Before(b.start) && !b.end.Before(a.end) }

func compareGraceIDs(a, b graceID) int {
	return cmp.Or(a.start.Compare(b.start), a.end.Compare(b.end), strings.Compare(a.window, b.window))
}

// graceFamily is grace windows that overlap one another, directly or through
// others. A failure counts in windows of one family only, so a family is
// charged on its own: the sum of its windows' charges. Postings record what
// they charged of it on one of its windows, its root (the one ending last),
// and its posted charge is what all its windows record: a family that grows
// or merges with another keeps what was charged of its parts.
type graceFamily struct {
	start     time.Time
	root      graceID
	windows   []graceID
	charge    int64
	straddled map[graceID]int64
}

// families are its windows' families, earliest first.
func (g graceWindows) families() []graceFamily {
	c := g.charges()
	var out []graceFamily
	var end time.Time
	for _, id := range slices.SortedFunc(maps.Keys(g), compareGraceIDs) {
		if len(out) == 0 || !id.start.Before(end) {
			out = append(out, graceFamily{start: id.start, root: id})
			end = id.end
		}
		f := &out[len(out)-1]
		f.windows = append(f.windows, id)
		f.charge = addSat(f.charge, c.charged[id])
		if share, ok := c.straddled[id]; ok {
			if f.straddled == nil {
				f.straddled = map[graceID]int64{}
			}
			f.straddled[id] = share
		}
		if id.end.After(f.root.end) {
			f.root = id
		}
		if id.end.After(end) {
			end = id.end
		}
	}
	return out
}
