package limits

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
)

// Usage stream timing. None is a setting: the bound holds for any value, and only
// speed depends on them.
const (
	// SyncInterval is how often an active gate syncs its stream.
	SyncInterval = time.Second
	// StreamLifetime is how long a stream stays live without a sync, and
	// its holds with it.
	StreamLifetime = admissionstate.Lease
	// SyncTimeout bounds one sync's transaction.
	SyncTimeout = 5 * time.Second
)

// StreamLiveSince is the oldest last sync of a stream readers count live at
// now.
func StreamLiveSince(now time.Time) time.Time { return now.Add(-StreamLifetime) }

// Claim is a rate limit's or a rated-spend limit's line in its current
// window.
type Claim struct {
	Key      string
	Meter    string
	Unit     string
	Reset    catalog.LimitReset
	Window   Window
	Capacity int64
	Overrun  catalog.Overrun
	// Rated: a rated-spend limit, whose usage is priced from history when
	// read (Holder.Spend), not counted.
	Rated bool
}

// Throttle reports a rate limit: a rolling or rate reset on a named meter,
// counted in the admission store (admissionstate), never in the event store.
func (c Claim) Throttle() bool { return !c.Rated && IsThrottle(c.Reset) }

// IsThrottle reports a reset a named-meter limit throttles with.
func IsThrottle(r catalog.LimitReset) bool {
	return r.Kind == catalog.ResetRolling || r.Kind == catalog.ResetRate
}

// Counter is where a throttle of meter with reset r counts: the limits of
// one meter and reset count alike.
func Counter(meter string, r catalog.LimitReset) admissionstate.Throttle {
	return admissionstate.Throttle{Meter: meter, Rate: r.Kind == catalog.ResetRate, WindowSeconds: r.WindowSeconds}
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

// Holder reads where one customer's rate limits and rated-spend limits
// stand: a rate limit's count is its counter in Admission, a rated-spend
// limit's is Spend's. Held is what live streams' usage holds claim of each
// limit there (Holds, when set, already read), leaving out ExceptStream's.
type Holder struct {
	Q            *gen.Queries
	MerchantID   uuid.UUID
	CustomerID   uuid.UUID
	Now          time.Time
	ExceptStream *uuid.UUID
	Spend        SpendFunc
	Admission    *admissionstate.Store
	Holds        map[string]int64
}

// ResetsAt is when a refused claim's limit resets.
func (h Holder) ResetsAt(ctx context.Context, c Claim, s Standing) *time.Time {
	h.Now = h.Now.UTC()
	return h.resetsAt(ctx, c, s)
}

// Held is what live streams' synced usage holds claim of a limit: only in
// its current window (current).
func (h Holder) Held(ctx context.Context, key string, current bool) (int64, error) {
	if !current {
		return 0, nil
	}
	holds, err := h.holds(ctx)
	return holds[key], err
}

// holds are Holds, else read from the store.
func (h Holder) holds(ctx context.Context) (map[string]int64, error) {
	if h.Holds != nil || h.Admission == nil {
		return h.Holds, nil
	}
	read, err := h.Admission.Read(ctx, h.Now, []admissionstate.ReadRequest{{Merchant: h.MerchantID, Customer: h.CustomerID, Except: h.except()}})
	if err != nil {
		return nil, err
	}
	return HoldsByLimit(read[0]), nil
}

// HoldsByLimit is what a read's holds claim of each limit, in any unit.
func HoldsByLimit(r admissionstate.Read) map[string]int64 {
	out := map[string]int64{}
	for k, v := range r.Held {
		out[k.Limit] = addSat(out[k.Limit], v)
	}
	return out
}

func (h Holder) except() uuid.UUID {
	if h.ExceptStream == nil {
		return uuid.Nil
	}
	return *h.ExceptStream
}

// level is a throttle's level, read from the store.
func (h Holder) level(ctx context.Context, c Claim) (admissionstate.Level, error) {
	if h.Admission == nil {
		return admissionstate.Level{}, nil
	}
	read, err := h.Admission.Read(ctx, h.Now, []admissionstate.ReadRequest{{Merchant: h.MerchantID, Customer: h.CustomerID,
		Throttles: []admissionstate.Throttle{Counter(c.Meter, c.Reset)}, Capacities: []int64{c.Capacity}}})
	if err != nil {
		return admissionstate.Level{}, err
	}
	return read[0].Levels[0], nil
}

// Standing is where a claim's limit stands in its window, read without
// locking it.
func (h Holder) Standing(ctx context.Context, c Claim) (Standing, error) {
	h.Now = h.Now.UTC()
	return h.standing(ctx, c)
}

// standing reads a claim's count in its window and what is held of it.
func (h Holder) standing(ctx context.Context, c Claim) (Standing, error) {
	s := Standing{Capacity: c.Capacity}
	if c.Throttle() {
		// Its counter counts usage as its sync commits: nothing is held.
		l, err := h.level(ctx, c)
		s.Settled = l.Used
		return s, err
	}
	w := c.Window
	current := !h.Now.Before(w.StartsAt) && (w.EndsAt == nil || h.Now.Before(*w.EndsAt)) || c.Reset.Kind == catalog.ResetRolling
	held, err := h.Held(ctx, c.Key, current)
	if err != nil {
		return s, err
	}
	s.Held = held
	s.Settled, err = h.spent(ctx, c)
	return s, err
}

// spent is what usage cost in a rated-spend claim's window, priced from
// history by quarter hour: a rolling or rate limit's span back from now.
func (h Holder) spent(ctx context.Context, c Claim) (int64, error) {
	if h.Spend == nil {
		return 0, eventstore.Required("rated spend")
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
	if c.Throttle() {
		l, err := h.level(ctx, c)
		if err != nil || l.Oldest == nil {
			return nil
		}
		return ptr(l.Oldest.Add(BucketWidth(reset.WindowSeconds) + time.Duration(reset.WindowSeconds)*time.Second))
	}
	buckets, err := h.spentBuckets(ctx, c, RollingFrom(reset.WindowSeconds, h.Now))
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
