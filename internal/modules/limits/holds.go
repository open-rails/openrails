package limits

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/usagedelivery"
)

// Usage stream timing. None is a setting: the bound holds for any value, and only
// speed depends on them.
const (
	// SyncInterval is how often an active gate syncs its stream.
	SyncInterval = time.Second
	// StreamLifetime is how long a stream stays live without a sync.
	StreamLifetime = 10 * time.Second
	// SyncTimeout bounds one sync's transaction.
	SyncTimeout = 5 * time.Second
)

// StreamLiveSince is the oldest last sync of a stream readers count live at
// now.
func StreamLiveSince(now time.Time) time.Time { return now.Add(-StreamLifetime) }

// Claim is what a request asks of one limit: Cost units in Window, against
// the product's allowance or a spend window's capacity. Opens is true when
// usage opens a session or first-use window. Ungranted counts usage toward
// a limit the customer does not hold now (Windows says which).
type Claim struct {
	Key       string
	Unit      string
	Reset     catalog.LimitReset
	Window    Window
	Opens     bool
	Capacity  int64
	Cost      int64
	Overrun   catalog.Overrun
	Ungranted bool
	// Stored: a first-use window has its start stored (Windows sets it).
	Stored bool
	// Members are the keys of the limit's group, which count its usage
	// alike; nil is Key alone.
	Members []string
	// Rated: a rated-spend limit, whose usage is priced from history when
	// read (Holder.Spend), not counted.
	Rated bool
}

// keys are the claim's group's keys.
func (c Claim) keys() []string {
	if len(c.Members) == 0 {
		return []string{c.Key}
	}
	return c.Members
}

// Standing holds the capacity, settled usage and live holds of a limit window.
type Standing struct {
	Capacity int64
	Settled  int64
	Held     int64
}

// Remaining is Capacity - Settled - Held, saturating.
func (s Standing) Remaining() int64 { return subSat(subSat(s.Capacity, s.Settled), s.Held) }

// SpendFunc is what a customer's usage that occurred in each span between
// consecutive edges cost, in unit (a currency): its charges priced, exactly
// at each edge while the raw events are kept, converted.
type SpendFunc func(ctx context.Context, unit string, edges []time.Time) ([]int64, error)

// Holder reads where one customer's limits stand. What usage took of a
// window is its consumptions' and the event store's (Events, else the one
// bound to Q's transaction); Loaded, when set, is the customer's rows of both
// already read; a rated-spend limit's is Spend's. ExceptStream leaves one
// stream's usage holds out of what it reads as held. Exact adds Pending, the
// customer's usage awaiting delivery, where a read would otherwise refuse
// while it waits.
type Holder struct {
	Q            *gen.Queries
	Events       *eventstore.Store
	Loaded       []eventstore.LimitRow
	Exact        bool
	Pending      []eventstore.LimitRow
	MerchantID   uuid.UUID
	CustomerID   uuid.UUID
	Now          time.Time
	ExceptStream *uuid.UUID
	Spend        SpendFunc
}

// ResetsAt is when a refused claim's limit resets.
func (h Holder) ResetsAt(ctx context.Context, c Claim, s Standing) *time.Time {
	h.Now = h.Now.UTC()
	return h.resetsAt(ctx, c, s)
}

// Held is what live gates' usage holds claim of a limit: only in its current
// window (current).
func (h Holder) Held(ctx context.Context, key string, current bool) (int64, error) {
	return h.Q.SumWindowHeld(ctx, gen.SumWindowHeldParams{
		MerchantID: h.MerchantID, CustomerID: h.CustomerID, LimitKey: key, StreamLiveSince: StreamLiveSince(h.Now),
		CurrentWindow: current, ExceptStream: h.ExceptStream,
	})
}

// Standing is where a claim's limit stands in its window, read without
// locking it.
func (h Holder) Standing(ctx context.Context, c Claim) (Standing, error) {
	h.Now = h.Now.UTC()
	return h.standing(ctx, c)
}

// standing reads the held units and usage charged to the claim's window.
func (h Holder) standing(ctx context.Context, c Claim) (Standing, error) {
	s := Standing{Capacity: c.Capacity}
	w, from := c.Window, c.Window.StartsAt
	if c.Reset.Kind == catalog.ResetRolling {
		from = RollingFrom(c.Reset.WindowSeconds, h.Now)
	}
	current := !h.Now.Before(w.StartsAt) && (w.EndsAt == nil || h.Now.Before(*w.EndsAt)) || c.Reset.Kind == catalog.ResetRolling
	// A gate reports a take on the one line it decided it on: the group's
	// reports are each its own.
	for _, key := range c.keys() {
		held, err := h.Held(ctx, key, current)
		if err != nil {
			return s, err
		}
		s.Held = addSat(s.Held, held)
	}
	if c.Rated {
		var err error
		s.Settled, err = h.spent(ctx, c)
		return s, err
	}
	switch c.Reset.Kind {
	case catalog.ResetRolling:
		buckets, err := h.groupUnits(ctx, c, from, h.Now)
		if err != nil {
			return s, err
		}
		for _, b := range buckets {
			s.Settled = addSat(s.Settled, b.Units)
		}
	case catalog.ResetRate:
		buckets, err := h.groupUnits(ctx, c, RateFrom(c.Reset.WindowSeconds, h.Now), h.Now)
		if err != nil {
			return s, err
		}
		s.Settled = RateLevelOf(buckets, c.Capacity, c.Reset.WindowSeconds, h.Now)
	default:
		if !c.Opens {
			units, err := h.groupUnits(ctx, c, w.StartsAt, w.StartsAt)
			if err != nil {
				return s, err
			}
			for _, u := range units {
				s.Settled = addSat(s.Settled, u.Units)
			}
		}
	}
	return s, nil
}

// spent is what usage cost in a rated-spend claim's window, priced from
// history by quarter hour: a rolling or rate limit's span back from now.
func (h Holder) spent(ctx context.Context, c Claim) (int64, error) {
	if c.Opens {
		return 0, nil
	}
	if h.Spend == nil {
		return 0, eventstore.Required("rated spend")
	}
	// Usage awaiting delivery is not in the store yet: a read outside intake
	// waits for it, as Units does.
	if !h.Exact {
		if err := usagedelivery.RequireVisible(ctx, h.Q, h.MerchantID, []uuid.UUID{h.CustomerID}); err != nil {
			return 0, err
		}
	}
	switch c.Reset.Kind {
	case catalog.ResetRolling:
		spans, err := h.Spend(ctx, c.Unit, []time.Time{RollingFrom(c.Reset.WindowSeconds, h.Now), h.Now.Add(SpendSkew)})
		if err != nil {
			return 0, err
		}
		return spans[0], nil
	case catalog.ResetRate:
		// A rate limit drains: its level is read from its buckets' spend.
		buckets, err := h.spentBuckets(ctx, c, RateFrom(c.Reset.WindowSeconds, h.Now))
		if err != nil {
			return 0, err
		}
		return RateLevelOf(buckets, c.Capacity, c.Reset.WindowSeconds, h.Now), nil
	}
	to := h.Now.Add(SpendSkew)
	if c.Window.EndsAt != nil && c.Window.EndsAt.Before(to) {
		to = *c.Window.EndsAt
	}
	if !to.After(c.Window.StartsAt) {
		return 0, nil
	}
	spans, err := h.Spend(ctx, c.Unit, []time.Time{c.Window.StartsAt, to})
	if err != nil {
		return 0, err
	}
	return spans[0], nil
}

// spentBuckets is what usage cost in each of a rolling or rate claim's
// buckets from from through now's, the last also taking usage dated up to
// SpendSkew ahead.
func (h Holder) spentBuckets(ctx context.Context, c Claim, from time.Time) ([]eventstore.LimitRow, error) {
	width := BucketWidth(c.Reset.WindowSeconds)
	edges := []time.Time{from}
	for at := from.Add(width); !at.After(h.Now); at = at.Add(width) {
		edges = append(edges, at)
	}
	last := edges[len(edges)-1].Add(width)
	if ahead := h.Now.Add(SpendSkew); ahead.After(last) {
		last = ahead
	}
	edges = append(edges, last)
	spans, err := h.Spend(ctx, c.Unit, edges)
	if err != nil {
		return nil, err
	}
	out := make([]eventstore.LimitRow, 0, len(spans))
	for i, spent := range spans {
		if spent != 0 {
			out = append(out, eventstore.LimitRow{CustomerID: billing.CustomerID(h.CustomerID), Key: c.Key, WindowStartsAt: edges[i], Units: spent})
		}
	}
	return out, nil
}

// SpendSkew is how far past now rated spend reads usage dated ahead.
const SpendSkew = 5 * time.Minute

// groupUnits is what usage took of a claim's group in each window (or
// bucket) starting within [from, to]: the most any member counted, so a
// member declared mid-window reads what its group used.
func (h Holder) groupUnits(ctx context.Context, c Claim, from, to time.Time) ([]eventstore.LimitRow, error) {
	keys := c.keys()
	if len(keys) == 1 {
		return h.Units(ctx, keys[0], from, to)
	}
	most := map[int64]eventstore.LimitRow{}
	for _, key := range keys {
		rows, err := h.Units(ctx, key, from, to)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			at := r.WindowStartsAt.UnixNano()
			if prior, ok := most[at]; !ok || r.Units > prior.Units {
				r.Key = c.Key
				most[at] = r
			}
		}
	}
	out := slices.Collect(maps.Values(most))
	slices.SortFunc(out, func(a, b eventstore.LimitRow) int { return a.WindowStartsAt.Compare(b.WindowStartsAt) })
	return out, nil
}

// Units is what usage took of one limit in its windows (or buckets) that
// start within [from, to]: its consumptions, and the event store's rows when
// one is attached.
func (h Holder) Units(ctx context.Context, key string, from, to time.Time) ([]eventstore.LimitRow, error) {
	within := func(rows []eventstore.LimitRow) []eventstore.LimitRow {
		var out []eventstore.LimitRow
		for _, r := range rows {
			if r.Key == key && !r.WindowStartsAt.Before(from) && !r.WindowStartsAt.After(to) {
				out = append(out, r)
			}
		}
		return out
	}
	if h.Loaded != nil {
		return MergeRows(within(h.Loaded)), nil
	}
	consumed, err := h.Q.ListConsumedLimitUnits(ctx, gen.ListConsumedLimitUnitsParams{MerchantID: h.MerchantID, CustomerID: h.CustomerID, LimitKey: key, FromAt: from, ToAt: to})
	if err != nil {
		return nil, err
	}
	out := make([]eventstore.LimitRow, 0, len(consumed))
	for _, r := range consumed {
		out = append(out, eventstore.LimitRow{CustomerID: billing.CustomerID(h.CustomerID), Key: key, WindowStartsAt: r.WindowStartsAt.UTC(), Units: r.Units})
	}
	store := h.Events
	if store == nil {
		store = db.EventStoreOf(h.Q)
	}
	if store == nil {
		return MergeRows(out), nil
	}
	if h.Exact {
		out = append(out, within(h.Pending)...)
	} else if err := usagedelivery.RequireVisible(ctx, h.Q, h.MerchantID, []uuid.UUID{h.CustomerID}); err != nil {
		return nil, err
	}
	stored, err := store.LimitUnits(ctx, billing.CustomerID(h.CustomerID), key, from, to)
	if err != nil {
		return nil, err
	}
	return MergeRows(append(out, stored...)), nil
}

// MergeRows sums rows of one window, in window order.
func MergeRows(rows []eventstore.LimitRow) []eventstore.LimitRow {
	slices.SortStableFunc(rows, func(a, b eventstore.LimitRow) int {
		return cmp.Or(strings.Compare(a.CustomerID.String(), b.CustomerID.String()), strings.Compare(a.Key, b.Key), a.WindowStartsAt.Compare(b.WindowStartsAt))
	})
	out := rows[:0]
	for _, r := range rows {
		if n := len(out); n > 0 && out[n-1].CustomerID == r.CustomerID && out[n-1].Key == r.Key && out[n-1].WindowStartsAt.Equal(r.WindowStartsAt) {
			out[n-1].Units = addSat(out[n-1].Units, r.Units)
			continue
		}
		out = append(out, r)
	}
	return out
}

// resetsAt is when a refused claim's limit resets: its window's end, a
// rolling limit's oldest counted bucket leaving it, a rate limit drained,
// never for a lifetime limit.
func (h Holder) resetsAt(ctx context.Context, c Claim, s Standing) *time.Time {
	switch c.Reset.Kind {
	case catalog.ResetLifetime:
		return nil
	case catalog.ResetRate:
		return RateRefilledAt(addSat(s.Settled, s.Held), s.Capacity, c.Reset.WindowSeconds, h.Now)
	case catalog.ResetRolling:
		if at := h.rollingResetsAt(ctx, c); at != nil {
			return at
		}
		return ptr(c.Window.StartsAt.Add(BucketWidth(c.Reset.WindowSeconds) + time.Duration(c.Reset.WindowSeconds)*time.Second))
	}
	return c.Window.EndsAt
}

// rollingResetsAt is when a rolling limit's oldest bucket with usage leaves
// its window; nil when none has usage.
func (h Holder) rollingResetsAt(ctx context.Context, c Claim) *time.Time {
	reset := c.Reset
	var buckets []eventstore.LimitRow
	var err error
	if c.Rated {
		buckets, err = h.spentBuckets(ctx, c, RollingFrom(reset.WindowSeconds, h.Now))
	} else {
		buckets, err = h.groupUnits(ctx, c, RollingFrom(reset.WindowSeconds, h.Now), h.Now)
	}
	if err != nil {
		return nil
	}
	for _, b := range buckets {
		if b.Units != 0 {
			return ptr(b.WindowStartsAt.Add(BucketWidth(reset.WindowSeconds) + time.Duration(reset.WindowSeconds)*time.Second))
		}
	}
	return nil
}

func addSat(a, b int64) int64 {
	switch {
	case b > 0 && a > maxInt64-b:
		return maxInt64
	case b < 0 && a < -maxInt64-1-b:
		return -maxInt64 - 1
	}
	return a + b
}

func subSat(a, b int64) int64 {
	if b == -maxInt64-1 {
		return addSat(addSat(a, maxInt64), 1)
	}
	return addSat(a, -b)
}
