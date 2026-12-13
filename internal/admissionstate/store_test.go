package admissionstate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestMemory(t *testing.T) { exercise(t, New(nil)) }

func exercise(t *testing.T, s *Store) {
	t.Run("holds", func(t *testing.T) { holdsCase(t, s) })
	t.Run("throttles", func(t *testing.T) { throttleCase(t, s) })
	t.Run("takes", func(t *testing.T) { takeCase(t, s) })
	t.Run("clamp_and_skip_holds", func(t *testing.T) { clampAndSkipHoldsCase(t, s) })
	t.Run("count_batch", func(t *testing.T) { countBatchCase(t, s) })
	t.Run("count_idempotency", func(t *testing.T) { countIdempotencyCase(t, s) })
}

// must is v, panicking (failing the test) on err.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

var t0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func holdsCase(t *testing.T, s *Store) {
	ctx := t.Context()
	m, c, stream, other := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	read := func(at time.Time, except uuid.UUID) Read {
		t.Helper()
		return must(s.Read(ctx, at, []ReadRequest{{Merchant: m, Customer: c, Except: except}}))[0]
	}
	holds := []Hold{{Customer: c, Allowance: "votes", Unit: "votes", Amount: 3}, {Customer: c, Allowance: "votes", Unit: "votes", Amount: 2},
		{Customer: c, Allowance: "balance", Unit: "USD", Amount: 100}}
	if err := s.ReplaceHolds(ctx, m, stream, t0, holds); err != nil {
		t.Fatal(err)
	}
	if got := read(t0, other); got.HeldOf("votes") != 5 || got.Held[HoldKey{"balance", "USD"}] != 100 {
		t.Fatalf("read = %+v", got)
	}
	if got := read(t0, stream); len(got.Held) != 0 {
		t.Fatalf("the stream's own holds read as %+v", got.Held)
	}
	if got := read(t0.Add(Lease), other); len(got.Held) != 0 {
		t.Fatalf("a lapsed stream still holds %+v", got.Held)
	}
	if err := s.ReplaceHolds(ctx, m, stream, t0, []Hold{{Customer: c, Allowance: "votes", Unit: "votes", Amount: 1}}); err != nil {
		t.Fatal(err)
	}
	if got := read(t0, other); got.HeldOf("votes") != 1 || got.Held[HoldKey{"balance", "USD"}] != 0 {
		t.Fatalf("after replacing = %+v", got)
	}
	if err := s.ReplaceHolds(ctx, m, stream, t0, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(t0, other); len(got.Held) != 0 {
		t.Fatalf("after clearing = %+v", got)
	}
	// Each stream's hold is within the bound; together they pass it.
	for _, s2 := range []uuid.UUID{stream, uuid.New()} {
		if err := s.ReplaceHolds(ctx, m, s2, t0, []Hold{{Customer: c, Allowance: "balance", Unit: "USD", Amount: MaxAmount}}); err != nil {
			t.Fatal(err)
		}
	}
	if got := read(t0, other).Held[HoldKey{"balance", "USD"}]; got != 2*MaxAmount {
		t.Fatalf("two streams at the bound hold %d, want %d", got, 2*MaxAmount)
	}
}

func takeCase(t *testing.T, s *Store) {
	ctx := t.Context()
	m, c := uuid.New(), uuid.New()
	daily := Throttle{Meter: "votes", Fixed: true, WindowSeconds: 86400}
	take := func(at time.Time, id string, units int64) int {
		t.Helper()
		return must(s.Take(ctx, m, c, at, id, []Take{{Throttle: daily, Allowance: "votes", Capacity: 3, Units: units}}))
	}
	used := func(at time.Time) int64 {
		t.Helper()
		return must(s.Read(ctx, at, []ReadRequest{{Merchant: m, Customer: c, Throttles: []Throttle{daily}, Capacities: []int64{3}}}))[0].Levels[0].Used
	}
	if got := take(t0, "a", 2); got != -1 {
		t.Fatalf("a take that fits refused at %d", got)
	}
	if got := take(t0, "a", 2); got != -1 || used(t0) != 2 {
		t.Fatalf("a retried take = %d, used %d: it answers as first and takes nothing again", got, used(t0))
	}
	if got := take(t0, "b", 2); got != 0 {
		t.Fatalf("a take past the capacity = %d", got)
	}
	// Another stream's live hold leaves no room for the last unit.
	if err := s.ReplaceHolds(ctx, m, uuid.New(), t0, []Hold{{Customer: c, Allowance: "votes", Unit: "votes", Amount: 1}}); err != nil {
		t.Fatal(err)
	}
	if got := take(t0, "c", 1); got != 0 {
		t.Fatalf("a take over a live hold = %d", got)
	}
	if got := take(t0.Add(Lease), "d", 1); got != -1 {
		t.Fatalf("a take once the hold lapsed refused at %d", got)
	}
	// A release gives a take back once; a refused take gives nothing.
	for i := range 2 {
		if gave := must(s.Release(ctx, m, c, t0.Add(Lease), "d", true)); (len(gave) == 1) != (i == 0) {
			t.Fatalf("release %d gave back to %v", i, gave)
		}
	}
	if gave := must(s.Release(ctx, m, c, t0.Add(Lease), "c", true)); len(gave) != 0 {
		t.Fatal("a refused take gave units back")
	}
	if got := used(t0.Add(Lease)); got != 2 {
		t.Fatalf("after releases = %d", got)
	}
	// A fixed window that has turned gives nothing back.
	if got := take(t0.Add(Lease), "f", 1); got != -1 {
		t.Fatalf("take f refused at %d", got)
	}
	if gave := must(s.Releasable(ctx, m, c, t0.Add(24*time.Hour), "f", true)); len(gave) != 0 {
		t.Fatalf("a turned window would give back to %v", gave)
	}
	// A phased window gives back until its own end, not the hour's.
	hourly := Throttle{Meter: "hourly", Fixed: true, WindowSeconds: 3600, PhaseSeconds: 30 * 60}
	if got := must(s.Take(ctx, m, c, t0.Add(20*time.Minute), "p", []Take{{Throttle: hourly, Allowance: "hourly", Capacity: 5, Units: 1}})); got != -1 {
		t.Fatalf("take p refused at %d", got)
	}
	if gave := must(s.Releasable(ctx, m, c, t0.Add(29*time.Minute), "p", true)); len(gave) != 1 {
		t.Fatalf("a phased window before its end would give back to %v", gave)
	}
	if gave := must(s.Releasable(ctx, m, c, t0.Add(31*time.Minute), "p", true)); len(gave) != 0 {
		t.Fatalf("a phased window past its end would give back to %v", gave)
	}
	// A reversal gives a rate counter nothing back: it drains by itself.
	pace := Throttle{Meter: "pace", Rate: true, WindowSeconds: 60}
	if got := must(s.Take(ctx, m, c, t0, "g", []Take{{Throttle: pace, Allowance: "pace", Capacity: 10, Units: 10}})); got != -1 {
		t.Fatalf("take g refused at %d", got)
	}
	if gave := must(s.Release(ctx, m, c, t0.Add(time.Second), "g", true)); len(gave) != 0 {
		t.Fatalf("a reversal gave a rate counter back: %v", gave)
	}
	steady := Throttle{Meter: "steady", Rate: true, WindowSeconds: 60}
	if got := must(s.Take(ctx, m, c, t0, "h", []Take{{Throttle: steady, Allowance: "steady", Capacity: 10, Units: 10}})); got != -1 {
		t.Fatalf("take h refused at %d", got)
	}
	if gave := must(s.Release(ctx, m, c, t0, "h", false)); len(gave) != 1 {
		t.Fatalf("a rollback gave a rate counter back to %v", gave)
	}
	// Two allowances on one counter: each checked, counted once.
	minute := Throttle{Meter: "calls", Fixed: true, WindowSeconds: 60}
	both := []Take{{Throttle: minute, Allowance: "small", Capacity: 5, Units: 1}, {Throttle: minute, Allowance: "large", Capacity: 50, Units: 1}}
	if got := must(s.Take(ctx, m, c, t0, "e", both)); got != -1 {
		t.Fatalf("a shared counter refused at %d", got)
	}
	if got := must(s.Read(ctx, t0, []ReadRequest{{Merchant: m, Customer: c, Throttles: []Throttle{minute}, Capacities: []int64{5}}}))[0].Levels[0].Used; got != 1 {
		t.Fatalf("a shared counter counted %d", got)
	}
	// A rate counter keeps its used units when its capacity changes.
	rate := Throttle{Meter: "calls", Rate: true, WindowSeconds: 10}
	if err := s.Count(ctx, m, c, t0, []Count{{Throttle: rate, Capacity: 10, At: t0, Units: 6}}); err != nil {
		t.Fatal(err)
	}
	if got := must(s.Read(ctx, t0, []ReadRequest{{Merchant: m, Customer: c, Throttles: []Throttle{rate}, Capacities: []int64{100}}}))[0].Levels[0].Used; got != 6 {
		t.Fatalf("a rate level read at a new capacity = %d", got)
	}
}

func TestAddCountCountsAGroupOnce(t *testing.T) {
	th := Throttle{Meter: "calls", WindowSeconds: 60}
	got := AddCount(AddCount(nil, Count{Throttle: th, Capacity: 10, Units: 4}), Count{Throttle: th, Capacity: 20, Units: 4})
	if len(got) != 1 || got[0].Units != 4 || got[0].Capacity != 20 {
		t.Fatalf("counts = %+v", got)
	}
}

func throttleCase(t *testing.T, s *Store) {
	ctx := t.Context()
	m, c := uuid.New(), uuid.New()
	rolling := Throttle{Meter: "calls", WindowSeconds: 120}
	rate := Throttle{Meter: "calls", Rate: true, WindowSeconds: 10}
	level := func(at time.Time, th Throttle, capacity int64) Level {
		t.Helper()
		return must(s.Read(ctx, at, []ReadRequest{{Merchant: m, Customer: c, Throttles: []Throttle{th}, Capacities: []int64{capacity}}}))[0].Levels[0]
	}
	if err := s.Count(ctx, m, c, t0, []Count{{Throttle: rolling, Capacity: 10, At: t0, Units: 3}, {Throttle: rate, Capacity: 10, At: t0, Units: 5}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Count(ctx, m, c, t0.Add(5*time.Second), []Count{{Throttle: rolling, Capacity: 10, At: t0.Add(5 * time.Second), Units: 2}}); err != nil {
		t.Fatal(err)
	}
	if got := level(t0.Add(5*time.Second), rolling, 10); got.Used != 5 || got.Oldest == nil || !got.Oldest.Equal(t0) {
		t.Fatalf("rolling = %+v", got)
	}
	// Ten a ten-second window drains one a second.
	if got := level(t0.Add(2*time.Second), rate, 10); got.Used != 3 {
		t.Fatalf("rate after two seconds = %+v", got)
	}
	if got := level(t0.Add(5*time.Second), rate, 10); got.Used != 0 {
		t.Fatalf("rate drained = %+v", got)
	}
	// Past the window from its bucket's end, a bucket counts no more.
	if got := level(t0.Add(126*time.Second), rolling, 10); got.Used != 0 || got.Oldest != nil {
		t.Fatalf("rolling past its window = %+v", got)
	}
	// A fixed minute without a phase counts only the minute now falls in.
	fixed := Throttle{Meter: "calls", Fixed: true, WindowSeconds: 60}
	if err := s.Count(ctx, m, c, t0.Add(59*time.Second), []Count{{Throttle: fixed, Capacity: 10, At: t0.Add(59 * time.Second), Units: 4}}); err != nil {
		t.Fatal(err)
	}
	if got := level(t0.Add(59*time.Second), fixed, 10); got.Used != 4 {
		t.Fatalf("fixed in its minute = %+v", got)
	}
	if got := level(t0.Add(60*time.Second), fixed, 10); got.Used != 0 {
		t.Fatalf("fixed in the next minute = %+v", got)
	}
	// A phased hour starts at its phase past the hour, not on it.
	phased := Throttle{Meter: "phased", Fixed: true, WindowSeconds: 3600, PhaseSeconds: 17 * 60}
	at := t0.Add(16 * time.Minute)
	if err := s.Count(ctx, m, c, at, []Count{{Throttle: phased, Capacity: 10, At: at, Units: 2}}); err != nil {
		t.Fatal(err)
	}
	if got := level(at, phased, 10); got.Used != 2 {
		t.Fatalf("phased before its turn = %+v", got)
	}
	at = t0.Add(17 * time.Minute)
	if err := s.Count(ctx, m, c, at, []Count{{Throttle: phased, Capacity: 10, At: at, Units: 3}}); err != nil {
		t.Fatal(err)
	}
	if got := level(at, phased, 10); got.Used != 3 {
		t.Fatalf("phased at its turn = %+v", got)
	}
	if got := level(t0.Add(76*time.Minute+59*time.Second), phased, 10); got.Used != 3 {
		t.Fatalf("phased to its end = %+v", got)
	}
	if got := level(t0.Add(77*time.Minute), phased, 10); got.Used != 0 {
		t.Fatalf("phased past its end = %+v", got)
	}
	// Usage counted after its bucket left the window counts nowhere.
	if err := s.Count(ctx, m, c, t0.Add(10*time.Minute), []Count{{Throttle: rolling, Capacity: 10, At: t0, Units: 7}}); err != nil {
		t.Fatal(err)
	}
	if got := level(t0, rolling, 10); got.Used != 5 {
		t.Fatalf("a late count = %+v", got)
	}
}

func clampAndSkipHoldsCase(t *testing.T, s *Store) {
	ctx := t.Context()
	m, c := uuid.New(), uuid.New()
	rolling := Throttle{Meter: "calls", WindowSeconds: 120}
	fixed := Throttle{Meter: "daily", Fixed: true, WindowSeconds: 86400}

	// Negative count on an empty bucket must clamp at 0 and never go negative.
	if err := s.Count(ctx, m, c, t0, []Count{
		{Throttle: rolling, Capacity: 10, At: t0, Units: -5},
		{Throttle: fixed, Capacity: 10, At: t0, Units: -3},
	}); err != nil {
		t.Fatal(err)
	}
	rd := must(s.Read(ctx, t0, []ReadRequest{{
		Merchant:   m,
		Customer:   c,
		Throttles:  []Throttle{rolling, fixed},
		Capacities: []int64{10, 10},
	}}))[0]
	if rd.Levels[0].Used != 0 || rd.Levels[0].Oldest != nil || rd.Levels[1].Used != 0 {
		t.Fatalf("negative count on empty bucket = %+v", rd.Levels)
	}

	// Partial decrement past 0 clamps at 0 and clears Oldest.
	if err := s.Count(ctx, m, c, t0, []Count{
		{Throttle: rolling, Capacity: 10, At: t0, Units: 3},
		{Throttle: fixed, Capacity: 10, At: t0, Units: 4},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Count(ctx, m, c, t0, []Count{
		{Throttle: rolling, Capacity: 10, At: t0, Units: -10},
		{Throttle: fixed, Capacity: 10, At: t0, Units: -2},
	}); err != nil {
		t.Fatal(err)
	}
	rd = must(s.Read(ctx, t0, []ReadRequest{{
		Merchant:   m,
		Customer:   c,
		Throttles:  []Throttle{rolling, fixed},
		Capacities: []int64{10, 10},
	}}))[0]
	if rd.Levels[0].Used != 0 || rd.Levels[0].Oldest != nil || rd.Levels[1].Used != 2 {
		t.Fatalf("after clamped decrements = %+v", rd.Levels)
	}

	// SkipHolds returns empty Held while still returning accurate throttle Levels.
	stream := uuid.New()
	if err := s.ReplaceHolds(ctx, m, stream, t0, []Hold{{Customer: c, Allowance: "votes", Unit: "votes", Amount: 7}}); err != nil {
		t.Fatal(err)
	}
	withHolds := must(s.Read(ctx, t0, []ReadRequest{{
		Merchant:   m,
		Customer:   c,
		Throttles:  []Throttle{fixed},
		Capacities: []int64{10},
	}}))[0]
	if withHolds.HeldOf("votes") != 7 || withHolds.Levels[0].Used != 2 {
		t.Fatalf("withHolds = %+v", withHolds)
	}
	skipped := must(s.Read(ctx, t0, []ReadRequest{{
		Merchant:   m,
		Customer:   c,
		SkipHolds:  true,
		Throttles:  []Throttle{fixed},
		Capacities: []int64{10},
	}}))[0]
	if len(skipped.Held) != 0 || skipped.Levels[0].Used != 2 {
		t.Fatalf("SkipHolds = %+v", skipped)
	}
}

func countBatchCase(t *testing.T, s *Store) {
	ctx := t.Context()
	m, c1, c2 := uuid.New(), uuid.New(), uuid.New()
	th := Throttle{Meter: "api", WindowSeconds: 60}
	if err := s.CountBatch(ctx, t0, []CountRequest{
		{Merchant: m, Customer: c1, Counts: []Count{{Throttle: th, Capacity: 10, At: t0, Units: 3}}},
		{Merchant: m, Customer: c2, Counts: []Count{{Throttle: th, Capacity: 10, At: t0, Units: 5}}},
	}); err != nil {
		t.Fatal(err)
	}
	reads := must(s.Read(ctx, t0, []ReadRequest{
		{Merchant: m, Customer: c1, SkipHolds: true, Throttles: []Throttle{th}, Capacities: []int64{10}},
		{Merchant: m, Customer: c2, SkipHolds: true, Throttles: []Throttle{th}, Capacities: []int64{10}},
	}))
	if reads[0].Levels[0].Used != 3 || reads[1].Levels[0].Used != 5 {
		t.Fatalf("CountBatch reads = %+v", reads)
	}
}

func countIdempotencyCase(t *testing.T, s *Store) {
	ctx := t.Context()
	m, c1, c2 := uuid.New(), uuid.New(), uuid.New()
	rolling := Throttle{Meter: "idem_roll", WindowSeconds: 120}
	fixed := Throttle{Meter: "idem_fix", Fixed: true, WindowSeconds: 3600}
	rate := Throttle{Meter: "idem_rate", Rate: true, WindowSeconds: 60}

	ev1 := uuid.New().String()
	ev2 := uuid.New().String()
	counts := []Count{
		{Throttle: rolling, Capacity: 100, At: t0, Units: 4, ID: ev1},
		{Throttle: fixed, Capacity: 100, At: t0, Units: 3, ID: ev1},
		{Throttle: rate, Capacity: 100, At: t0, Units: 5, ID: ev1},
	}
	// Duplicate within same CountBatch and repeated Count calls count at most once.
	if err := s.CountBatch(ctx, t0, []CountRequest{
		{Merchant: m, Customer: c1, Counts: append(append([]Count(nil), counts...), counts...)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Count(ctx, m, c1, t0.Add(time.Second), counts); err != nil {
		t.Fatal(err)
	}
	// Distinct event ID counts normally; same event ID on another customer counts for that customer.
	if err := s.CountBatch(ctx, t0, []CountRequest{
		{Merchant: m, Customer: c1, Counts: []Count{{Throttle: rolling, Capacity: 100, At: t0, Units: 2, ID: ev2}}},
		{Merchant: m, Customer: c2, Counts: []Count{{Throttle: rolling, Capacity: 100, At: t0, Units: 4, ID: ev1}}},
	}); err != nil {
		t.Fatal(err)
	}
	reads := must(s.Read(ctx, t0, []ReadRequest{
		{Merchant: m, Customer: c1, SkipHolds: true, Throttles: []Throttle{rolling, fixed, rate}, Capacities: []int64{100, 100, 100}},
		{Merchant: m, Customer: c2, SkipHolds: true, Throttles: []Throttle{rolling}, Capacities: []int64{100}},
	}))
	if reads[0].Levels[0].Used != 6 || reads[0].Levels[1].Used != 3 || reads[0].Levels[2].Used != 5 {
		t.Fatalf("c1 levels = %+v, want rolling=6 fixed=3 rate=5", reads[0].Levels)
	}
	if reads[1].Levels[0].Used != 4 {
		t.Fatalf("c2 rolling = %d, want 4", reads[1].Levels[0].Used)
	}

	// Negative correction delta with ID applies once even when retried.
	neg := []Count{{Throttle: rolling, At: t0, Units: -4, ID: "corr:" + ev1}}
	for range 2 {
		if err := s.Count(ctx, m, c1, t0, neg); err != nil {
			t.Fatal(err)
		}
	}
	afterNeg := must(s.Read(ctx, t0, []ReadRequest{
		{Merchant: m, Customer: c1, SkipHolds: true, Throttles: []Throttle{rolling}, Capacities: []int64{100}},
	}))[0]
	if afterNeg.Levels[0].Used != 2 {
		t.Fatalf("rolling after idempotent negative delta = %d, want 2", afterNeg.Levels[0].Used)
	}
}

func TestMemoryKeepUntilRetainsLongWindowsPastIdle(t *testing.T) {
	ctx := t.Context()
	s := New(nil)
	m := uuid.New()
	cRoll, cRate, cTake, cShort := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	weekRolling := Throttle{Meter: "week_roll", WindowSeconds: 7 * 86400}
	weekRate := Throttle{Meter: "week_rate", Rate: true, WindowSeconds: 7 * 86400}
	shortFixed := Throttle{Meter: "short_fix", Fixed: true, WindowSeconds: 3600}

	if err := s.Count(ctx, m, cRoll, t0, []Count{{Throttle: weekRolling, Capacity: 100, At: t0, Units: 40, ID: "r1"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Count(ctx, m, cRate, t0, []Count{{Throttle: weekRate, Capacity: 70, At: t0, Units: 70, ID: "rt1"}}); err != nil {
		t.Fatal(err)
	}
	if refused := must(s.Take(ctx, m, cTake, t0, "tk-week", []Take{{Throttle: weekRolling, Allowance: "wk", Capacity: 100, Units: 25}})); refused != -1 {
		t.Fatalf("week take refused at %d", refused)
	}
	if err := s.Count(ctx, m, cShort, t0, []Count{{Throttle: shortFixed, Capacity: 10, At: t0, Units: 2}}); err != nil {
		t.Fatal(err)
	}

	// After 3 days idle (>24h): short customer is swept, while 7d rolling,
	// draining 7d rate, and 7d take customers survive intact.
	day3 := t0.Add(3 * 24 * time.Hour)
	reads := must(s.Read(ctx, day3, []ReadRequest{
		{Merchant: m, Customer: cRoll, SkipHolds: true, Throttles: []Throttle{weekRolling}, Capacities: []int64{100}},
		{Merchant: m, Customer: cRate, SkipHolds: true, Throttles: []Throttle{weekRate}, Capacities: []int64{70}},
		{Merchant: m, Customer: cTake, SkipHolds: true, Throttles: []Throttle{weekRolling}, Capacities: []int64{100}},
		{Merchant: m, Customer: cShort, SkipHolds: true, Throttles: []Throttle{shortFixed}, Capacities: []int64{10}},
	}))
	if reads[0].Levels[0].Used != 40 {
		t.Fatalf("7d rolling after 3d idle = %d, want 40", reads[0].Levels[0].Used)
	}
	if reads[1].Levels[0].Used != 40 {
		t.Fatalf("7d rate after 3d idle = %d, want 40 (70 - 30 drained)", reads[1].Levels[0].Used)
	}
	if reads[2].Levels[0].Used != 25 {
		t.Fatalf("7d take after 3d idle = %d, want 25", reads[2].Levels[0].Used)
	}
	// Take idempotency also survives >24h idle.
	if refused := must(s.Take(ctx, m, cTake, day3, "tk-week", []Take{{Throttle: weekRolling, Allowance: "wk", Capacity: 100, Units: 25}})); refused != -1 {
		t.Fatalf("replayed 7d take refused at %d", refused)
	}
	if got := must(s.Read(ctx, day3, []ReadRequest{{Merchant: m, Customer: cTake, SkipHolds: true, Throttles: []Throttle{weekRolling}, Capacities: []int64{100}}}))[0].Levels[0].Used; got != 25 {
		t.Fatalf("replayed 7d take double-counted: %d", got)
	}
	s.mem.mu.Lock()
	_, shortExists := s.mem.customers[[2]uuid.UUID{m, cShort}]
	_, rollExists := s.mem.customers[[2]uuid.UUID{m, cRoll}]
	s.mem.mu.Unlock()
	if shortExists {
		t.Fatal("short-window customer should have been swept after >24h idle")
	}
	if !rollExists {
		t.Fatal("7d rolling customer should not have been swept at day 3")
	}

	// Past 7d + bucket: all long-window customers are cleanly swept too.
	day8 := t0.Add(8 * 24 * time.Hour)
	_ = must(s.Read(ctx, day8, []ReadRequest{{Merchant: m, Customer: uuid.New(), SkipHolds: true}}))
	s.mem.mu.Lock()
	remaining := len(s.mem.customers)
	expHeap := len(s.mem.expireHeap)
	lruHeap := len(s.mem.customerHeap)
	s.mem.mu.Unlock()
	if remaining != 0 || expHeap != 0 || lruHeap != 0 {
		t.Fatalf("after day 8 sweep: customers=%d expireHeap=%d lruHeap=%d, want all 0", remaining, expHeap, lruHeap)
	}
}

func TestMemoryReplacePrunesExpiredStreams(t *testing.T) {
	ctx := t.Context()
	s := New(nil)
	m, c, dead, live := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := s.ReplaceHolds(ctx, m, dead, t0, []Hold{{Customer: c, Allowance: "votes", Unit: "votes", Amount: 5}}); err != nil {
		t.Fatal(err)
	}
	// After dead's lease expires, live replaces its own holds on the same customer.
	if err := s.ReplaceHolds(ctx, m, live, t0.Add(Lease), []Hold{{Customer: c, Allowance: "votes", Unit: "votes", Amount: 2}}); err != nil {
		t.Fatal(err)
	}
	s.mem.mu.Lock()
	mc := s.mem.customers[[2]uuid.UUID{m, c}]
	_, deadLease := mc.leases[dead]
	holdCount := len(mc.holds)
	_, deadStream := s.mem.streams[[2]uuid.UUID{m, dead}]
	s.mem.mu.Unlock()
	if deadLease || holdCount != 1 || deadStream {
		t.Fatalf("expired stream not pruned: deadLease=%v holdCount=%d deadStream=%v", deadLease, holdCount, deadStream)
	}
}

func TestMemorySweepsExpiredStreamsAndEnforcesCaps(t *testing.T) {
	ctx := t.Context()

	t.Run("sweeps abandoned rotating streams after lease expiry", func(t *testing.T) {
		s := New(nil)
		m := uuid.New()
		for i := range 200 {
			stream := uuid.New()
			customer := uuid.New()
			if err := s.ReplaceHolds(ctx, m, stream, t0.Add(time.Duration(i)*time.Second), []Hold{
				{Customer: customer, Allowance: "votes", Unit: "votes", Amount: 1},
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Advance past every stream's lease; any subsequent operation sweeps them all.
		if _, err := s.Read(ctx, t0.Add(200*time.Second+Lease), []ReadRequest{{Merchant: m, Customer: uuid.New()}}); err != nil {
			t.Fatal(err)
		}
		s.mem.mu.Lock()
		streamCount := len(s.mem.streams)
		heapCount := len(s.mem.streamHeap)
		s.mem.mu.Unlock()
		if streamCount != 0 || heapCount != 0 {
			t.Fatalf("expired streams lingered: map=%d heap=%d", streamCount, heapCount)
		}
	})

	t.Run("enforces hard caps on customers and streams", func(t *testing.T) {
		const capLimit = 8
		s := &Store{mem: newMemoryWithLimits(capLimit, capLimit)}
		m := uuid.New()
		th := Throttle{Meter: "api", Fixed: true, WindowSeconds: 60}

		customers := make([]uuid.UUID, capLimit+5)
		for i := range customers {
			customers[i] = uuid.New()
			at := t0.Add(time.Duration(i) * time.Millisecond)
			if err := s.Count(ctx, m, customers[i], at, []Count{{Throttle: th, Capacity: 10, At: at, Units: 1}}); err != nil {
				t.Fatal(err)
			}
		}
		s.mem.mu.Lock()
		gotCustomers := len(s.mem.customers)
		gotCustomerHeap := len(s.mem.customerHeap)
		_, oldestStillPresent := s.mem.customers[[2]uuid.UUID{m, customers[0]}]
		_, newestStillPresent := s.mem.customers[[2]uuid.UUID{m, customers[len(customers)-1]}]
		s.mem.mu.Unlock()
		if gotCustomers != capLimit || gotCustomerHeap != capLimit {
			t.Fatalf("customers exceeded cap: map=%d heap=%d want=%d", gotCustomers, gotCustomerHeap, capLimit)
		}
		if oldestStillPresent || !newestStillPresent {
			t.Fatalf("expected oldest customer evicted and newest retained: oldest=%v newest=%v", oldestStillPresent, newestStillPresent)
		}

		// Exceed stream cap within a single Lease window so eviction must trigger.
		c := customers[len(customers)-1]
		streams := make([]uuid.UUID, capLimit+5)
		for i := range streams {
			streams[i] = uuid.New()
			at := t0.Add(time.Duration(i) * time.Millisecond)
			if err := s.ReplaceHolds(ctx, m, streams[i], at, []Hold{{Customer: c, Allowance: "votes", Unit: "votes", Amount: 1}}); err != nil {
				t.Fatal(err)
			}
		}
		s.mem.mu.Lock()
		gotStreams := len(s.mem.streams)
		gotStreamHeap := len(s.mem.streamHeap)
		_, oldestStreamPresent := s.mem.streams[[2]uuid.UUID{m, streams[0]}]
		_, newestStreamPresent := s.mem.streams[[2]uuid.UUID{m, streams[len(streams)-1]}]
		s.mem.mu.Unlock()
		if gotStreams != capLimit || gotStreamHeap != capLimit {
			t.Fatalf("streams exceeded cap: map=%d heap=%d want=%d", gotStreams, gotStreamHeap, capLimit)
		}
		if oldestStreamPresent || !newestStreamPresent {
			t.Fatalf("expected earliest-expiring stream evicted and newest retained: oldest=%v newest=%v", oldestStreamPresent, newestStreamPresent)
		}
	})
}

type pipelineCountingHook struct {
	pipelines atomic.Int64
	lastCmds  []redis.Cmder
}

func (h *pipelineCountingHook) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no dial") }
}

func (h *pipelineCountingHook) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(context.Context, redis.Cmder) error { return nil }
}

func (h *pipelineCountingHook) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		h.pipelines.Add(1)
		h.lastCmds = cmds
		for _, cmd := range cmds {
			if c, ok := cmd.(*redis.Cmd); ok {
				args := cmd.Args()
				if len(args) >= 2 && fmt.Sprint(args[1]) == readScript.Hash() {
					// Return empty holds (0) + one level (used=0, oldest=-1) per throttle key.
					numKeys := 0
					if n, ok := args[2].(int); ok {
						numKeys = n
					}
					reply := []any{int64(0)}
					for range max(numKeys-1, 0) {
						reply = append(reply, int64(0), int64(-1))
					}
					c.SetVal(reply)
				} else {
					c.SetVal(int64(1))
				}
			}
		}
		return nil
	}
}

func TestRedisCountBatchUsesSinglePipelineRoundTripAndReadSkipHoldsFlag(t *testing.T) {
	ctx := t.Context()
	hook := &pipelineCountingHook{}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: 0})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	s := New(rdb)
	m := uuid.New()
	th := Throttle{Meter: "api", WindowSeconds: 60}
	reqs := make([]CountRequest, 5)
	for i := range reqs {
		reqs[i] = CountRequest{Merchant: m, Customer: uuid.New(), Counts: []Count{{Throttle: th, Capacity: 10, At: t0, Units: 1}}}
	}
	if err := s.CountBatch(ctx, t0, reqs); err != nil {
		t.Fatal(err)
	}
	if got := hook.pipelines.Load(); got != 1 {
		t.Fatalf("CountBatch executed %d pipelines, want 1", got)
	}
	if len(hook.lastCmds) != 5 {
		t.Fatalf("CountBatch sent %d pipelined EVALSHA commands, want 5", len(hook.lastCmds))
	}

	// Verify SkipHolds passes ARGV[3] == "1" to readScript.
	if _, err := s.Read(ctx, t0, []ReadRequest{{
		Merchant:   m,
		Customer:   uuid.New(),
		SkipHolds:  true,
		Throttles:  []Throttle{th},
		Capacities: []int64{10},
	}}); err != nil {
		t.Fatal(err)
	}
	args := hook.lastCmds[0].Args()
	// args: [evalsha, sha, numkeys=2, key1, key2, except, nowMS, skipHolds, ...]
	if len(args) < 8 || fmt.Sprint(args[7]) != "1" {
		t.Fatalf("expected skipHolds arg '1' at index 7, got args=%v", args)
	}
}
