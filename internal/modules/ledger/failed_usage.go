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
// aligned to the Unix epoch. A posting charges each grace window what it
// holds beyond its grace, less what the shorter windows inside it charged,
// less what postings already charged of it (failed_usage_totals): one
// position per window, so a resend, a replayed posting or a restore never
// charges it twice. Pending money counts what is not posted yet.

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

// graceCharges are what each grace window charges in all, and what windows
// left out of the charge would have charged.
type graceCharges struct {
	charged   map[graceID]int64
	straddled map[graceID]int64
}

// charges are what each window charges in all: what it holds beyond its
// grace, less what the shorter windows inside it charge, so a failure past
// an hour's grace and a day's is charged once. Kinds go shortest first; each
// window takes in the windows not yet inside a longer one that lie wholly in
// it. A billing policy's lengths nest (merchantconfig), so a window that
// overlaps a longer one without lying in it is history across a policy edit
// that changed a length: it is left out of the charge, with the windows that
// hold it not counting its units, and is reported instead
// (usage.failed_window_straddles). Each window's charge only grows as
// failures arrive, so what postings charge in all does not depend on when
// they ran.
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
	byStart := func(ids []graceID) {
		slices.SortFunc(ids, func(a, b graceID) int {
			return cmp.Or(a.start.Compare(b.start), a.end.Compare(b.end), strings.Compare(a.window, b.window))
		})
	}
	// subtree is what a window and the windows inside it charge.
	subtree := map[graceID]int64{}
	var roots, dropped []graceID
	for _, k := range kinds {
		ids := byKind[k]
		byStart(ids)
		inside := make(map[graceID]int64, len(ids))
		var left []graceID
		for _, r := range roots {
			// The kind's windows are one length apart: the first ending after r
			// starts is the only one that can hold it.
			i := sort.Search(len(ids), func(i int) bool { return ids[i].end.After(r.start) })
			switch {
			case i == len(ids) || !ids[i].start.Before(r.end):
				left = append(left, r)
			case !ids[i].start.After(r.start) && !r.end.After(ids[i].end):
				inside[ids[i]] = addSat(inside[ids[i]], subtree[r])
			default:
				dropped = append(dropped, r)
				out.straddled[r], out.charged[r] = out.charged[r], 0
			}
		}
		for _, id := range ids {
			w := g[id]
			units := w.units
			for _, d := range dropped {
				if !d.start.Before(id.start) && !id.end.Before(d.end) {
					units = addSat(units, -g[d].units)
				}
			}
			total := max(units-w.grace, inside[id], 0)
			subtree[id], out.charged[id] = total, total-inside[id]
		}
		roots = append(left, ids...)
		byStart(roots)
	}
	return out
}
