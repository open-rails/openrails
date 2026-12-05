package admissionstate

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestMemory(t *testing.T) { exercise(t, New(nil)) }

func exercise(t *testing.T, s *Store) {
	t.Run("holds", func(t *testing.T) { holdsCase(t, s) })
	t.Run("shared-epoch", func(t *testing.T) { sharedEpochCase(t, s) })
	t.Run("throttles", func(t *testing.T) { throttleCase(t, s) })
	t.Run("takes", func(t *testing.T) { takeCase(t, s) })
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
		return must(s.Read(ctx, at, []ReadRequest{{Merchant: m, Customer: c, Except: []uuid.UUID{except}}}))[0]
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

func sharedEpochCase(t *testing.T, s *Store) {
	ctx := t.Context()
	m, c := uuid.New(), uuid.New()
	a, b, reader := uuid.New(), uuid.New(), uuid.New()
	if err := s.ReplaceHoldsWithEpoch(ctx, m, a, t0, []Hold{{Customer: c, Allowance: "balance", Unit: "USD", Amount: 100}}, "E1"); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceHoldsWithEpoch(ctx, m, b, t0, []Hold{{Customer: c, Allowance: "balance", Unit: "USD", Amount: 50}}, "E1"); err != nil {
		t.Fatal(err)
	}
	read := func(self uuid.UUID, peers []uuid.UUID, epoch string) int64 {
		t.Helper()
		return must(s.Read(ctx, t0, []ReadRequest{{Merchant: m, Customer: c, Self: self, Except: peers, SharedEpoch: epoch}}))[0].Held[HoldKey{"balance", "USD"}]
	}
	// Matching epoch excludes both peers.
	if got := read(reader, []uuid.UUID{a, b}, "E1"); got != 0 {
		t.Fatalf("matching epoch held = %d, want 0", got)
	}
	// Stream A loses Redis and syncs with empty epoch: A's hold is immediately
	// counted for reader even if reader still lists A in Except.
	if err := s.ReplaceHoldsWithEpoch(ctx, m, a, t0, []Hold{{Customer: c, Allowance: "balance", Unit: "USD", Amount: 100}}, ""); err != nil {
		t.Fatal(err)
	}
	if got := read(reader, []uuid.UUID{a, b}, "E1"); got != 100 {
		t.Fatalf("unshared peer held = %d, want 100", got)
	}
	// Redis wiped (epoch E2): neither A nor B matches E2, so both are counted.
	if got := read(reader, []uuid.UUID{a, b}, "E2"); got != 150 {
		t.Fatalf("mismatched epoch held = %d, want 150", got)
	}
	// Self is always excluded even with empty SharedEpoch.
	if got := read(a, []uuid.UUID{b}, ""); got != 50 {
		t.Fatalf("self with empty epoch held = %d, want 50", got)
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
