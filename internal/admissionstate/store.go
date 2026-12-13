// Package admissionstate keeps what every replica's views count beyond
// PostgreSQL and the event store: the usage holds syncs report, and rate
// allowances' counters. In Redis when one is configured, otherwise in this
// process's memory, which serves one node. Never PostgreSQL.
//
// Only the server writes it: a sync replaces its stream's holds once it
// commits, and intake counts rate allowances (rolling and rate usage periods on a
// named meter) once the event store took its events, whether its sync commits or
// not. Every instant is the server's clock, passed in, as stream liveness is.
package admissionstate

import (
	"context"
	"math"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	// Lease is how long a stream's holds count after its last sync.
	Lease = 10 * time.Second
	// idle is how long a customer's records are kept after their last write.
	idle = 24 * time.Hour
	// MaxAmount bounds every amount the store takes: Redis's scripts count in
	// doubles, exact to 2^53.
	MaxAmount = int64(1) << 53
)

// Store is the admission state of every merchant.
type Store struct {
	rdb redis.UniversalClient
	mem *memory
}

// New is the store over rdb; nil keeps it in memory.
func New(rdb redis.UniversalClient) *Store {
	if rdb == nil {
		return &Store{mem: newMemory()}
	}
	return &Store{rdb: rdb}
}

// Throttle is a counter allowance's counter: the allowances of one named
// meter with one usage period count alike.
type Throttle struct {
	Meter string
	// Rate refills continuously over the window; Fixed counts each window of
	// a day or less, tiled from the Unix epoch shifted by PhaseSeconds (the
	// customer's); otherwise the window rolls over buckets of BucketSeconds.
	Rate          bool
	Fixed         bool
	WindowSeconds int
	PhaseSeconds  int64
}

// BucketSeconds is a rolling window's bucket: a sixtieth of it, at least a
// second. A fixed window is one bucket.
func (t Throttle) BucketSeconds() int64 {
	if t.Fixed {
		return int64(t.WindowSeconds)
	}
	return int64(max(t.WindowSeconds/60, 1))
}

// kind is the throttle's shape as the scripts read it.
func (t Throttle) kind() string {
	switch {
	case t.Rate:
		return "1"
	case t.Fixed:
		return "2"
	}
	return "0"
}

// Count is units counted in a throttle at an instant: a rolling or fixed
// allowance's in the bucket At falls in, a rate allowance's level from At,
// draining at Capacity per window. A rate level is kept in units, so a
// capacity edit changes how fast it drains, never what was used. When ID is
// non-empty, repeating a count with the same (merchant, customer, ID,
// Throttle, bucket) while its counter window is live applies at most once.
type Count struct {
	Throttle
	Capacity int64
	At       time.Time
	Units    int64
	ID       string
}

// AddCount adds n to counts, once per throttle (and id): the allowances of one
// meter and usage period (a group) count a use once, at the largest of their
// capacities.
func AddCount(counts []Count, n Count) []Count {
	for i, c := range counts {
		if c.Throttle == n.Throttle && c.ID == n.ID {
			counts[i].Capacity = max(c.Capacity, n.Capacity)
			return counts
		}
	}
	return append(counts, n)
}

// Take is units an exact consumption takes of one allowance's counter:
// taken only when they fit Capacity less the counter's level and what live
// streams hold of Allowance (any unit); with AdmitWhilePositive, while any
// of it is left.
type Take struct {
	Throttle
	Allowance          string
	Capacity           int64
	Units              int64
	AdmitWhilePositive bool
}

// Take takes every take at now, all or none, in one step: refused is the
// index of the first that does not fit (nothing taken), or -1. Takes that
// share a counter (one meter, shape and window) are each checked and counted
// once. The step is recorded under id while its counters last, with the
// counters it took: a retry with id answers the first result and takes
// nothing again.
func (s *Store) Take(ctx context.Context, merchant, customer uuid.UUID, now time.Time, id string, takes []Take) (refused int, err error) {
	if len(takes) == 0 {
		return -1, nil
	}
	if s.rdb == nil {
		return s.mem.take(merchant, customer, now, id, takes), nil
	}
	return s.redisTake(ctx, merchant, customer, now, id, takes)
}

// Release gives back, once, what the take recorded under id took of each
// counter it recorded, at the instant it took it: of a fixed window only
// while that window lasts, and with fixedOnly of fixed windows alone (a
// rate counter drains by itself). gave names the meters it gave back to;
// none for a refused, released, lapsed or unrecorded take.
func (s *Store) Release(ctx context.Context, merchant, customer uuid.UUID, now time.Time, id string, fixedOnly bool) (gave []string, err error) {
	if s.rdb == nil {
		return s.mem.release(merchant, customer, now, id, fixedOnly, true), nil
	}
	return s.redisRelease(ctx, merchant, customer, now, id, fixedOnly, true)
}

// Releasable is what Release would give back now, giving nothing.
func (s *Store) Releasable(ctx context.Context, merchant, customer uuid.UUID, now time.Time, id string, fixedOnly bool) (gave []string, err error) {
	if s.rdb == nil {
		return s.mem.release(merchant, customer, now, id, fixedOnly, false), nil
	}
	return s.redisRelease(ctx, merchant, customer, now, id, fixedOnly, false)
}

// givesBack reports whether a release at now gives a counter's units taken
// at at back: never a rate counter with fixedOnly, a fixed window only while
// it lasts.
func givesBack(t Throttle, at, now time.Time, fixedOnly bool) bool {
	switch {
	case fixedOnly && !t.Fixed:
		return false
	case t.Fixed:
		return bucketOf(t, at) == bucketOf(t, now)
	}
	return true
}

// keepTake is how long a take is recorded: past its longest counter.
func keepTake(takes []Take) time.Duration {
	longest := int64(0)
	for _, t := range takes {
		longest = max(longest, int64(t.WindowSeconds)+t.BucketSeconds())
	}
	return time.Duration(longest+1) * time.Second
}

// Hold is a usage hold a sync reports.
type Hold struct {
	Customer        uuid.UUID
	Allowance, Unit string
	Amount          int64
}

// HoldKey names what a hold claims: an allowance (the balance) in a unit
// (its currency).
type HoldKey struct{ Allowance, Unit string }

// ReadRequest asks where one customer stands: the holds of every live
// stream but Except (unless SkipHolds is set), and the level of each throttle
// at its capacity.
type ReadRequest struct {
	Merchant, Customer uuid.UUID
	Except             uuid.UUID
	SkipHolds          bool
	Throttles          []Throttle
	Capacities         []int64
}

// CountRequest is one customer's throttle counts for CountBatch.
type CountRequest struct {
	Merchant, Customer uuid.UUID
	Counts             []Count
}

// Level is a throttle's level; Oldest is a rolling allowance's oldest bucket
// with usage, nil when none has.
type Level struct {
	Used   int64
	Oldest *time.Time
}

// Read is where one customer stands.
type Read struct {
	Held   map[HoldKey]int64
	Levels []Level
}

// HeldOf is what the holds claim of an allowance, in any unit.
func (r Read) HeldOf(allowance string) int64 {
	var out int64
	for k, v := range r.Held {
		if k.Allowance == allowance {
			out = addSat(out, v)
		}
	}
	return out
}

// ReplaceHolds makes holds the stream's usage holds at now, each lapsing a
// Lease after it. No holds clears them.
func (s *Store) ReplaceHolds(ctx context.Context, merchant, stream uuid.UUID, now time.Time, holds []Hold) error {
	holds = merged(holds)
	if s.rdb == nil {
		s.mem.replace(merchant, stream, now, holds)
		return nil
	}
	return s.redisReplace(ctx, merchant, stream, now, holds)
}

// Count adds each count to its throttle.
func (s *Store) Count(ctx context.Context, merchant, customer uuid.UUID, now time.Time, counts []Count) error {
	if len(counts) == 0 {
		return nil
	}
	return s.CountBatch(ctx, now, []CountRequest{{Merchant: merchant, Customer: customer, Counts: counts}})
}

// CountBatch adds each customer's counts to their throttles in one round-trip.
func (s *Store) CountBatch(ctx context.Context, now time.Time, reqs []CountRequest) error {
	if len(reqs) == 0 {
		return nil
	}
	if s.rdb == nil {
		s.mem.countBatch(now, reqs)
		return nil
	}
	return s.redisCountBatch(ctx, now, reqs)
}

// Read is where each customer stands at now.
func (s *Store) Read(ctx context.Context, now time.Time, reqs []ReadRequest) ([]Read, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	if s.rdb == nil {
		return s.mem.read(now, reqs), nil
	}
	return s.redisRead(ctx, now, reqs)
}

// merged sums the holds of one customer, allowance and unit, and drops empty
// ones.
func merged(holds []Hold) []Hold {
	type key struct {
		customer        uuid.UUID
		allowance, unit string
	}
	at := map[key]int{}
	var out []Hold
	for _, h := range holds {
		if h.Amount <= 0 {
			continue
		}
		k := key{h.Customer, h.Allowance, h.Unit}
		if i, ok := at[k]; ok {
			out[i].Amount = addSat(out[i].Amount, h.Amount)
			continue
		}
		at[k] = len(out)
		h.Amount = clamp(h.Amount)
		out = append(out, h)
	}
	return out
}

// Keys. One customer's keys share a Redis Cluster slot.
const prefix = "openrails:admission:"

func tag(merchant, customer uuid.UUID) string {
	return prefix + "{" + merchant.String() + ":" + customer.String() + "}:"
}

func holdsKey(merchant, customer uuid.UUID) string { return tag(merchant, customer) + "holds" }

func throttleKey(merchant, customer uuid.UUID, t Throttle) string {
	kind := "rolling:"
	switch {
	case t.Rate:
		// rate2: a level in units; rate: keys of the drain-time form lapse.
		kind = "rate2:"
	case t.Fixed:
		kind = "fixed:"
	}
	return tag(merchant, customer) + kind + t.Meter + ":" + strconv.Itoa(t.WindowSeconds)
}

// takeKey records a take.
func takeKey(merchant, customer uuid.UUID, id string) string {
	return tag(merchant, customer) + "take:" + id
}

// countDedupKey deduplicates a count within (merchant, customer, throttle,
// bucket, id), sharing the customer's Redis Cluster slot.
func countDedupKey(merchant, customer uuid.UUID, t Throttle, bucket int64, id string) string {
	return tag(merchant, customer) + "seen:" + t.kind() + ":" + t.Meter + ":" + strconv.Itoa(t.WindowSeconds) + ":" + strconv.FormatInt(bucket, 10) + ":" + id
}

// streamKey indexes the customers a stream's holds are on.
func streamKey(merchant, stream uuid.UUID) string {
	return prefix + "{" + merchant.String() + "}:stream:" + stream.String()
}

func clamp(v int64) int64 { return min(max(v, -MaxAmount), MaxAmount) }

// addSat is a+b, saturating at int64's bounds: several streams' holds, each
// within MaxAmount, may add up past it.
func addSat(a, b int64) int64 {
	switch {
	case b > 0 && a > math.MaxInt64-b:
		return math.MaxInt64
	case b < 0 && a < math.MinInt64-b:
		return math.MinInt64
	}
	return a + b
}

// BucketStart is the start (Unix seconds) of the bucket at falls in: tiled
// from the epoch, a fixed window's shifted by its phase.
func (t Throttle) BucketStart(at time.Time) int64 {
	return bucketOf(t, at)
}

// bucketOf is the start (Unix seconds) of the bucket at falls in: tiled
// from the epoch, a fixed window's shifted by its phase.
func bucketOf(t Throttle, at time.Time) int64 {
	b, sec := t.BucketSeconds(), at.Unix()-t.PhaseSeconds
	start := sec / b * b
	if sec < 0 && sec%b != 0 {
		start -= b
	}
	return start + t.PhaseSeconds
}

// fromOf is the start of the oldest bucket a window counts at now: a fixed
// window's own.
func fromOf(t Throttle, now time.Time) int64 {
	if t.Fixed {
		return bucketOf(t, now)
	}
	return bucketOf(t, now.Add(-time.Duration(t.WindowSeconds)*time.Second))
}
