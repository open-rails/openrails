package allowances

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/metering"
)

// Usage stream timing. None is a setting: the bound holds for any value, and only
// speed depends on them.
const (
	// SyncInterval is how often an active gate syncs its stream.
	SyncInterval = metering.SyncInterval
	// StreamLifetime is how long a stream stays live without a sync, and
	// its holds with it.
	StreamLifetime = admissionstate.Lease
	// SyncTimeout bounds one sync's transaction.
	SyncTimeout = 5 * time.Second
)

// Compile-time check that metering.StreamLifetime stays equal to admissionstate.Lease.
const (
	_ uint = uint(metering.StreamLifetime - admissionstate.Lease)
	_ uint = uint(admissionstate.Lease - metering.StreamLifetime)
)

// StreamLiveSince is the oldest last sync of a stream readers count live at
// now.
func StreamLiveSince(now time.Time) time.Time { return now.Add(-StreamLifetime) }

// Claim is a rate allowance's or a rated-spend allowance's line in its current
// window.
type Claim struct {
	Key         string
	Meter       string
	Unit        string
	UsagePeriod catalog.UsagePeriod
	Window      Window
	Capacity    int64
	Overrun     catalog.Overrun
	// Rated: a rated-spend allowance, whose usage is priced from history when
	// read (Holder.Spend), not counted.
	Rated bool
}

// Throttle reports a counter allowance on a named meter, counted in the
// admission store (admissionstate), never in the event store.
func (c Claim) Throttle() bool { return !c.Rated && IsThrottle(c.UsagePeriod) }

// MaxCounterSeconds is the longest fixed window counted in the admission
// store: a day.
const MaxCounterSeconds = metering.MaxCounterSeconds

// IsThrottle reports a usage period a named-meter allowance counts in the
// admission store: rolling, rate, or a fixed window of a day or less.
func IsThrottle(r catalog.UsagePeriod) bool {
	return metering.IsThrottle(r)
}

// Counter is where customer's counter of meter with usage period r counts:
// the allowances of one meter and usage period count alike, a fixed window
// shifted by the customer's phase.
func Counter(meter string, r catalog.UsagePeriod, customer uuid.UUID) admissionstate.Throttle {
	t := admissionstate.Throttle{Meter: meter, Rate: r.Rate(), Fixed: r.Kind == catalog.PeriodFixed, WindowSeconds: r.Seconds()}
	if t.Fixed {
		t.PhaseSeconds = int64(PhaseOf(customer).Offset(int64(t.WindowSeconds)) / time.Second)
	}
	return t
}

// LevelKey identifies a pre-read throttle level: its counter and capacity.
type LevelKey struct {
	Throttle admissionstate.Throttle
	Capacity int64
}

// Standing holds the capacity, settled usage and live holds of an allowance window.
// For a rolling throttle, Oldest is the oldest bucket with usage (nil when none).
type Standing struct {
	Capacity int64
	Settled  int64
	Held     int64
	Oldest   *time.Time
}

// Remaining is Capacity - Settled - Held, saturating.
func (s Standing) Remaining() int64 { return subSat(subSat(s.Capacity, s.Settled), s.Held) }

// SpendFunc is what a customer's usage that occurred in each span between
// consecutive edges cost, in unit (a currency): its charges priced, exactly
// at each edge while the raw events are kept, converted.
type SpendFunc func(ctx context.Context, unit string, edges []time.Time) ([]int64, error)

// Holder reads where one customer's rate allowances and rated-spend allowances
// stand: a rate allowance's count is its counter in Admission, a rated-spend
// allowance's is Spend's. Held is what live streams' usage holds claim of each
// allowance there (Holds, when set, already read), leaving out ExceptStream's.
type Holder struct {
	Q            *gen.Queries
	MerchantID   uuid.UUID
	CustomerID   uuid.UUID
	Now          time.Time
	ExceptStream *uuid.UUID
	Spend        SpendFunc
	Admission    *admissionstate.Store
	Holds        map[string]int64
	Levels       map[LevelKey]admissionstate.Level
}

// ResetsAt is when a refused claim's allowance resets.
func (h Holder) ResetsAt(ctx context.Context, c Claim, s Standing) *time.Time {
	h.Now = h.Now.UTC()
	return h.resetsAt(ctx, c, s)
}

// Held is what live streams' synced usage holds claim of an allowance: only in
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
	return HoldsByAllowance(read[0]), nil
}

// HoldsByAllowance is what a read's holds claim of each allowance, in any unit.
func HoldsByAllowance(r admissionstate.Read) map[string]int64 {
	out := map[string]int64{}
	for k, v := range r.Held {
		out[k.Allowance] = addSat(out[k.Allowance], v)
	}
	return out
}

func (h Holder) except() uuid.UUID {
	if h.ExceptStream == nil {
		return uuid.Nil
	}
	return *h.ExceptStream
}

// level is a throttle's level, from Levels when already read, else from the store.
func (h Holder) level(ctx context.Context, c Claim) (admissionstate.Level, error) {
	if h.Admission == nil {
		return admissionstate.Level{}, nil
	}
	th := Counter(c.Meter, c.UsagePeriod, h.CustomerID)
	if h.Levels != nil {
		if l, ok := h.Levels[LevelKey{Throttle: th, Capacity: c.Capacity}]; ok {
			return l, nil
		}
	}
	read, err := h.Admission.Read(ctx, h.Now, []admissionstate.ReadRequest{{
		Merchant:   h.MerchantID,
		Customer:   h.CustomerID,
		SkipHolds:  true,
		Throttles:  []admissionstate.Throttle{th},
		Capacities: []int64{c.Capacity},
	}})
	if err != nil {
		return admissionstate.Level{}, err
	}
	return read[0].Levels[0], nil
}

// Standing is where a claim's allowance stands in its window, read without
// locking it.
func (h Holder) Standing(ctx context.Context, c Claim) (Standing, error) {
	h.Now = h.Now.UTC()
	return h.standing(ctx, c)
}

// standing reads a claim's count in its window and what is held of it.
func (h Holder) standing(ctx context.Context, c Claim) (Standing, error) {
	s := Standing{Capacity: c.Capacity}
	if c.Throttle() {
		// Its counter counts usage as the event store takes it: nothing is held.
		l, err := h.level(ctx, c)
		s.Settled = l.Used
		s.Oldest = l.Oldest
		return s, err
	}
	w := c.Window
	current := !h.Now.Before(w.StartsAt) && (w.EndsAt == nil || h.Now.Before(*w.EndsAt)) || c.UsagePeriod.Rolling()
	held, err := h.Held(ctx, c.Key, current)
	if err != nil {
		return s, err
	}
	s.Held = held
	s.Settled, err = h.spent(ctx, c)
	return s, err
}

// spent is what usage cost in a rated-spend claim's window, priced from
// history by quarter hour: a rolling or rate allowance's span back from now.
func (h Holder) spent(ctx context.Context, c Claim) (int64, error) {
	if h.Spend == nil {
		return 0, eventstore.Required("rated spend")
	}
	switch seconds := c.UsagePeriod.Seconds(); {
	case c.UsagePeriod.Rolling():
		spans, err := h.Spend(ctx, c.Unit, []time.Time{RollingFrom(seconds, h.Now), h.Now.Add(SpendSkew)})
		if err != nil {
			return 0, err
		}
		return spans[0], nil
	case c.UsagePeriod.Rate():
		// A rate allowance drains: its level is read from its buckets' spend.
		buckets, err := h.spentBuckets(ctx, c, RateFrom(seconds, h.Now))
		if err != nil {
			return 0, err
		}
		return RateLevelOf(buckets, c.Capacity, seconds, h.Now), nil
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
	width := BucketWidth(c.UsagePeriod.Seconds())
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

// resetsAt is when a refused claim's allowance resets: its window's end, a
// rolling allowance's oldest counted bucket leaving it, a rate allowance
// drained, never for one that never resets.
func (h Holder) resetsAt(ctx context.Context, c Claim, s Standing) *time.Time {
	seconds := c.UsagePeriod.Seconds()
	switch {
	case Never(c.UsagePeriod):
		return nil
	case c.UsagePeriod.Rate():
		return RateRefilledAt(addSat(s.Settled, s.Held), s.Capacity, seconds, h.Now)
	case c.UsagePeriod.Rolling():
		if at := h.rollingResetsAt(ctx, c, s); at != nil {
			return at
		}
		return ptr(c.Window.StartsAt.Add(BucketWidth(seconds) + time.Duration(seconds)*time.Second))
	}
	return c.Window.EndsAt
}

func rollingResetFromOldest(oldest *time.Time, seconds int) *time.Time {
	if oldest == nil {
		return nil
	}
	return ptr(oldest.Add(BucketWidth(seconds) + time.Duration(seconds)*time.Second))
}

// rollingResetsAt is when a rolling allowance's oldest bucket with usage leaves
// its window; nil when none has usage.
func (h Holder) rollingResetsAt(ctx context.Context, c Claim, s Standing) *time.Time {
	seconds := c.UsagePeriod.Seconds()
	if c.Throttle() {
		if s.Oldest != nil {
			return rollingResetFromOldest(s.Oldest, seconds)
		}
		l, err := h.level(ctx, c)
		if err != nil || l.Oldest == nil {
			return nil
		}
		return rollingResetFromOldest(l.Oldest, seconds)
	}
	buckets, err := h.spentBuckets(ctx, c, RollingFrom(seconds, h.Now))
	if err != nil {
		return nil
	}
	for _, b := range buckets {
		if b.Units != 0 {
			return ptr(b.WindowStartsAt.Add(BucketWidth(seconds) + time.Duration(seconds)*time.Second))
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
