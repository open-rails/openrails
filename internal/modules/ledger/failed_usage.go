package ledger

import (
	"cmp"
	"context"
	"fmt"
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
// with the grace in force, eventstore.GraceKey), a delegated invoker's in
// each of its cutoff windows (eventstore.CutoffKey), which admission
// enforces and nothing charges. The windows are fixed, aligned to the Unix
// epoch. A posting charges each grace window what it holds beyond its grace,
// less what the shorter windows starting in it charged, less what postings
// already charged of it (failed_usage_totals): one position per window, so a
// resend, a replayed posting or a restore never charges it twice. Pending
// money counts what is not posted yet.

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
// policy's key for it and its start.
type graceID struct {
	window string
	start  time.Time
}

// graceWindow is what failed usage holds in a grace window: its units, and
// the largest grace any of them counted under.
type graceWindow struct {
	end          time.Time
	grace, units int64
}

// graceWindows are a customer's grace windows in one currency.
type graceWindows map[graceID]*graceWindow

// add counts units in a window under grace.
func (g graceWindows) add(id graceID, end time.Time, grace, units int64) {
	w := g[id]
	if w == nil {
		g[id] = &graceWindow{end: end, grace: grace, units: units}
		return
	}
	w.end, w.grace, w.units = later(w.end, end), max(w.grace, grace), addSat(w.units, units)
}

// charges are what each window charges in all: what it holds beyond its
// grace, less what the shorter windows starting in it charge, so a failure
// past an hour's grace and a day's is charged once. Window kinds (the
// policy's keys) go shortest first; each window takes in the windows not yet
// inside a longer one whose start it holds. Where kinds nest (an hour in a
// day) this forgives the most each window's grace allows.
func (g graceWindows) charges() map[graceID]int64 {
	out := make(map[graceID]int64, len(g))
	if len(g) == 0 {
		return out
	}
	lengths := map[string]time.Duration{}
	byKind := map[string][]graceID{}
	for id, w := range g {
		lengths[id.window] = max(lengths[id.window], w.end.Sub(id.start))
		byKind[id.window] = append(byKind[id.window], id)
	}
	kinds := make([]string, 0, len(byKind))
	for k := range byKind {
		kinds = append(kinds, k)
	}
	slices.SortFunc(kinds, func(a, b string) int { return cmp.Or(cmp.Compare(lengths[a], lengths[b]), strings.Compare(a, b)) })
	byStart := func(ids []graceID) {
		slices.SortFunc(ids, func(a, b graceID) int { return cmp.Or(a.start.Compare(b.start), strings.Compare(a.window, b.window)) })
	}
	// subtree is what a window and the windows inside it charge.
	subtree := map[graceID]int64{}
	var roots []graceID
	for _, kind := range kinds {
		ids := byKind[kind]
		byStart(ids)
		inside := make(map[graceID]int64, len(ids))
		var left []graceID
		for _, r := range roots {
			// The latest window of the kind starting at or before r.
			i := sort.Search(len(ids), func(i int) bool { return ids[i].start.After(r.start) }) - 1
			if i < 0 || !g[ids[i]].end.After(r.start) {
				left = append(left, r)
				continue
			}
			inside[ids[i]] = addSat(inside[ids[i]], subtree[r])
		}
		for _, id := range ids {
			w := g[id]
			total := max(w.units-w.grace, inside[id], 0)
			subtree[id], out[id] = total, total-inside[id]
		}
		roots = append(left, ids...)
		byStart(roots)
	}
	return out
}
