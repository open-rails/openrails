package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/merchantbootstrap"
)

func TestHistQuantilesWithinABucket(t *testing.T) {
	for _, us := range []int64{0, 1, 15, 16, 17, 31, 32, 33, 1000, 123_456, 9_999_999} {
		b := bucketOf(us)
		if lo, hi := bucketLow(b), bucketLow(b+1); us < lo || us >= hi {
			t.Fatalf("%d is in bucket %d [%d, %d)", us, b, lo, hi)
		}
	}
	h := newHist()
	for i := range int64(1000) {
		h.AddUS(i + 1)
	}
	for _, c := range []struct {
		q    float64
		want int64
	}{{0.5, 500}, {0.99, 990}, {1, 1000}} {
		if got := h.Q(c.q); got < c.want*15/16 || got > c.want*17/16 {
			t.Errorf("q%.2f = %d, want about %d", c.q, got, c.want)
		}
	}
	other := newHist()
	other.Add(5 * time.Second)
	h.Merge(other)
	if h.N != 1001 || h.Max != 5_000_000 || h.Q(1) != 5_000_000 {
		t.Fatalf("merged: n %d max %d q1 %d", h.N, h.Max, h.Q(1))
	}
}

func TestOvershootBoundCountsOtherGatesInTheWindow(t *testing.T) {
	s := int64(time.Second)
	adms := []admission{
		{Proc: 0, At: 0, Cost: 100},      // outside the window
		{Proc: 0, At: 7 * s, Cost: 300},  // gate 0
		{Proc: 1, At: 8 * s, Cost: 200},  // gate 1
		{Proc: 2, At: 9 * s, Cost: 50},   // gate 2
		{Proc: 1, At: 10 * s, Cost: 100}, // last
	}
	bound, gates := overshootBound(adms, 4*time.Second, 1000)
	// In [6s, 10s]: gate 0 300, gate 1 300, gate 2 50. The most another
	// gate's view misses is everything but gate 2's own: 600.
	if gates != 3 || bound != 600+3*1000 {
		t.Fatalf("bound %d over %d gates", bound, gates)
	}
	if b, g := overshootBound(nil, time.Second, 1); b != 0 || g != 0 {
		t.Fatalf("no admissions: %d %d", b, g)
	}
}

func TestCrashRequestKinds(t *testing.T) {
	for id, want := range map[string]string{"c0-1": "outbox", "c1-9": "plain", "c2-3": "outbox", "c3-4": "plain"} {
		if got := kindOfPrefix(id); got != want {
			t.Errorf("%s: %s, want %s", id, got, want)
		}
	}
}

func TestFileOutboxReplaysWhatWasNotAcked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.jsonl")
	ctx := context.Background()
	o, err := openOutbox(path)
	if err != nil {
		t.Fatal(err)
	}
	stream := billing.GateSessionID(uuid.Must(uuid.NewV7()))
	items := []billing.OutboxItem{{SessionID: stream, Event: billing.UsageEvent{ID: "a"}}, {SessionID: stream, Event: billing.UsageEvent{ID: "b"}}}
	if err := o.Put(ctx, items); err != nil {
		t.Fatal(err)
	}
	if err := o.Ack(ctx, []billing.UsageEventRef{items[0].Ref()}); err != nil {
		t.Fatal(err)
	}
	o.close()
	reopened, err := openOutbox(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.close()
	pending, _ := reopened.Pending(ctx)
	if len(pending) != 1 || pending[0].Event.ID != "b" {
		t.Fatalf("pending after restart: %+v", pending)
	}
}

func TestParseMB(t *testing.T) {
	for in, want := range map[string]float64{"1.5GiB": 1536, "512MiB": 512, "2048KiB": 2, "0B": 0} {
		if got := parseMB(in); got != want {
			t.Errorf("%s: %v, want %v", in, got, want)
		}
	}
}

func TestSummaryRendersAWorld(t *testing.T) {
	h := newHist()
	h.AddUS(40)
	w := &WorldResult{Name: "http", Mode: "remote",
		Decisions: map[string]*Hist{"steady|hot|local|allowed": h, "steady|hot|server|allowed": h},
		Syncs:     map[string]*Hist{"steady|hot": h}, Counters: map[string]int64{"waited|steady|hot": 1},
		Steps:     []Step{{Rate: 2000, Offered: 2600, Achieved: 2590, Cores: map[string]float64{"server": 1.2}}},
		Checks:    []Check{{Name: "stored-once/hot", OK: true, Detail: "fine"}},
		Overshoot: &Overshoot{Customers: 2, Drained: 2, Max: 300_000, MaxBound: 9_000_000},
		Storage:   []TableStorage{{Table: "usage_events", Rows: 10, Bytes: 400}}}
	r := &Results{Plan: defaultPlan(), Host: map[string]string{"cpus": "4"}, Worlds: map[string]*WorldResult{"http": w},
		Posting: &PostingResult{Syncs: newHist(), TopUpLight: newHist(), PeriodPosting: &PassResult{State: "completed", Seconds: 12}},
		Storage: &StorageResult{Shape: "shape", Worlds: []*StorageWorld{{Name: "aged", Events: 4, Syncs: h,
			Tables:  []TableStorage{{Table: "usage_events", Rows: 4, Compressed: 100, Uncompressed: 400, Bytes: 200}},
			Columns: []ColumnStorage{{Column: "event_id", Compressed: 64, Uncompressed: 64}}, History: &HistoryRows{Rows: 8, DayRows: 2}}}}}
	out := summarize(r)
	for _, want := range []string{"| http | stored-once/hot | yes |", "| hot | local | allowed | 1 | 50.00%", "| 2000 | 0 | 2600 | 2590 |", "Period-end posting at the month's end", "| usage_events | 10 |",
		"| usage_events | 4 | 0 | 0.0 MB | 0.0 MB | 0.0 MB | 25.0 | 100.0 | 50.0 |", "| event_id | 0.0 MB | 0.0 MB | 16.00 |", "one a UTC day would be 2 rows."} {
		if !strings.Contains(out, want) {
			t.Errorf("summary lacks %q:\n%s", want, out)
		}
	}
}

func TestLockWaitsFromThePostgresLog(t *testing.T) {
	log := `2026-12-02 20:39:04.123 UTC [81] LOG:  process 81 still waiting for ShareLock on transaction 9001 after 100.052 ms
2026-12-02 20:39:04.123 UTC [81] DETAIL:  Process holding the lock: 77. Wait queue: 81.
2026-12-02 20:39:06.500 UTC [81] LOG:  process 81 acquired ShareLock on transaction 9001 after 2477.310 ms
2026-12-02 20:39:07.000 UTC [90] LOG:  process 90 detected deadlock while waiting for ShareLock on transaction 9 after 100.000 ms
2026-12-02 20:39:08.000 UTC [92] LOG:  process 92 still waiting for RowExclusiveLock on relation 16400 of database 5 after 101.700 ms`
	if n, longest := lockWaitsIn(log); n != 2 || longest != 2477.310 {
		t.Fatalf("%d waits, longest %v ms", n, longest)
	}
}

func TestScaleGateHoldsWritesToTheReferenceStep(t *testing.T) {
	sp := defaultPlan().Scale
	load := func(xacts, tuples float64) *StepLoad {
		return &StepLoad{Stored: 1000, PGWriteXacts: xacts, PGInserted: tuples, PGWALBytes: 1 << 20, PGLockWaits: 0, CHMaxParts: 12, CHFlushes: 5, CHFlushP99MS: 300}
	}
	steps := []Step{
		{Rate: 4000, BacklogStart: 100, BacklogEnd: 120, Warm: 10, WarmP99US: 40, Load: load(40, 400)},
		{Rate: 10_000, BacklogStart: 100, BacklogEnd: 90, Warm: 10, WarmP99US: 40, Load: load(40, 400)},
		{Rate: 40_000, BacklogStart: 100, BacklogEnd: 100, Warm: 10, WarmP99US: 40, Load: load(44, 440)},
		{Rate: 80_000, BacklogStart: 1000, BacklogEnd: 900_000, Warm: 10, WarmP99US: 400, Load: load(160, 4000)},
	}
	w := &WorldResult{Name: "scale", Steps: steps}
	checkScale(w, sp, "memory")
	ok := map[string]bool{}
	for _, c := range w.Checks {
		ok[c.Name] = c.OK
	}
	for name, want := range map[string]bool{
		"step-10000/settles": true, "step-40000/pg-writes-flat": true, "step-40000/warm-p99": true, "step-40000/ch-flush-p99": true,
		"step-80000/pg-writes-flat": false, "step-80000/settles": false, "step-80000/warm-p99": false, "ramp-complete": false,
	} {
		if got, seen := ok[name]; !seen || got != want {
			t.Errorf("%s: ok %v (reported %v), want %v", name, got, seen, want)
		}
	}
	if _, seen := ok["step-10000/pg-writes-flat"]; seen {
		t.Error("the reference step is held to itself")
	}
	r := &Results{Plan: defaultPlan(), Worlds: map[string]*WorldResult{"scale": w}}
	out := summarize(r)
	for _, want := range []string{"Gate: **FAIL**", "### Postgres at each step", "| 40000 | 1000 (0) | 0.04 | 0.00 | 44.0 |", "### ClickHouse and Redis at each step"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary lacks %q:\n%s", want, out)
		}
	}
}

// WAL is held per stored event: a step that stores four times the events
// may write twice the WAL, never more per event.
func TestScaleGateHoldsWALPerStoredEvent(t *testing.T) {
	sp := defaultPlan().Scale
	load := func(stored, wal float64) *StepLoad {
		return &StepLoad{Stored: stored, PGWriteXacts: 40, PGInserted: 400, PGWALBytes: wal, CHMaxParts: 12, CHFlushes: 5, CHFlushP99MS: 300}
	}
	w := &WorldResult{Name: "scale", Steps: []Step{
		{Rate: 10_000, Warm: 10, WarmP99US: 40, Load: load(1000, 400_000)},
		{Rate: 40_000, Warm: 10, WarmP99US: 40, Load: load(4000, 800_000)},
		{Rate: 80_000, Warm: 10, WarmP99US: 40, Load: load(4000, 2_000_000)},
		{Rate: 150_000, Warm: 10, WarmP99US: 40, Load: load(0, 400_000)},
	}}
	checkScale(w, sp, "")
	got := map[string]Check{}
	for _, c := range w.Checks {
		got[c.Name] = c
	}
	for name, want := range map[string]bool{"step-40000/pg-writes-flat": true, "step-80000/pg-writes-flat": false, "step-150000/pg-writes-flat": false} {
		if c, seen := got[name]; !seen || c.OK != want {
			t.Errorf("%s: ok %v (reported %v), want %v: %s", name, c.OK, seen, want, c.Detail)
		}
	}
}

func TestScalePlanSplitsTheHotMerchant(t *testing.T) {
	plan := defaultPlan()
	plan.DSN, plan.ClickHouse, plan.Worlds = "postgres://x", "x:9000", []string{"scale"}
	if err := plan.validate(); err != nil {
		t.Fatal(err)
	}
	sp := plan.Scale
	if n := sp.hotProcesses(); n != 30 {
		t.Fatalf("%d hot gate processes, want 30 at 5,000 events/s each", n)
	}
	for rate, want := range map[float64]int{4000: 2000, 10_000: 5000, 80_000: 30_000, 150_000: 30_000} {
		if got := activeCustomers(sp.Hot.Customers, sp.CustomerRate, rate); got != want {
			t.Errorf("%v events/s: %d active customers, want %d", rate, got, want)
		}
	}
}

func TestUnsentAtCloseReadsTheGatesCount(t *testing.T) {
	err := errors.New("openrails: gate: closed with 12989 usage items unsent (stream gs_1 items 3183 to 16171): context deadline exceeded")
	if n := unsentAtClose(err); n != 12989 {
		t.Fatalf("%d unsent", n)
	}
	if n := unsentAtClose(errors.New("context deadline exceeded")); n != 0 {
		t.Fatalf("%d unsent", n)
	}
}

func TestWorldPlansPinTheBenchmarkWorlds(t *testing.T) {
	for _, c := range []struct {
		file                       string
		customers, procs, ref, top int
		normal                     int
	}{{"a", 2500, 4, 1000, 16_000, 3}, {"b", 30_000, 30, 10_000, 150_000, 4}} {
		plan := defaultPlan()
		if err := readJSON(filepath.Join("worlds", c.file+".json"), &plan); err != nil {
			t.Fatal(err)
		}
		plan.DSN, plan.ClickHouse = "postgres://x", "x:9000"
		if err := plan.validate(); err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		sp := plan.Scale
		if !slices.Equal(plan.Worlds, []string{"scale"}) || sp.Hot.Customers != c.customers || sp.hotProcesses() != c.procs || len(sp.Normal) != c.normal ||
			!slices.Contains(sp.Ramp, sp.Reference) || sp.Reference != c.ref || slices.Max(sp.Ramp) != c.top {
			t.Errorf("world %s: %+v", c.file, sp)
		}
	}
	for _, f := range []string{"faults", "storage"} {
		plan := defaultPlan()
		if err := readJSON(filepath.Join("worlds", f+".json"), &plan); err != nil || len(plan.Worlds) == 0 {
			t.Errorf("world %s: %v %v", f, plan.Worlds, err)
		}
	}
}

func TestCompareNamesWhatStoppedEachSide(t *testing.T) {
	h := newHist()
	h.AddUS(40)
	slow := newHist()
	slow.AddUS(2_000_000)
	old := &WorldResult{Name: "scale",
		Decisions: map[string]*Hist{"ramp-4000|hot|local|allowed": h, "ramp-4000|hot|cold|unavailable": slow},
		Steps:     []Step{{Rate: 4000, Customers: 2000, Achieved: 4000, Seconds: 30, HotStored: 500, Unavailable: 1300, BacklogStart: 38_069, BacklogEnd: 56_953, Load: &StepLoad{PGWriteXacts: 92, PGLockWaits: 941, PGLockWaitMaxMS: 1990}}},
		Checks: []Check{{Name: "step-4000/settles", Detail: "backlog grew"}, {Name: "step-4000/warm-p99", OK: true}, {Name: "stored-once/hot", OK: true},
			{Name: "ramp-complete", Detail: "steps 150000 did not run"}}}
	nw := &WorldResult{Name: "scale", Decisions: map[string]*Hist{"ramp-4000|hot|local|allowed": h},
		Steps:  []Step{{Rate: 4000, Achieved: 4000, Seconds: 30, HotStored: 3990, Load: &StepLoad{PGWriteXacts: 30, RedisCommands: 4100}}, {Rate: 150_000, Achieved: 150_000, Seconds: 30, HotStored: 149_000, Load: &StepLoad{}}},
		Checks: []Check{{Name: "step-4000/settles", OK: true}, {Name: "step-150000/settles", OK: true}, {Name: "stored-once/hot", OK: true}, {Name: "ramp-complete", OK: true}}}
	var b strings.Builder
	compare(&b, "b", []side{{"e38cf4275", old}, {"rc", nw}})
	out := b.String()
	for _, want := range []string{
		"| 4000 | e38cf4275 | 2000 | 4000 | 500 | 1998.85 | 0.00 | 1.1% | 92.0 |", "| 941 (1990) |", "| settles, available |",
		"| 4000 | rc | 0 | 4000 | 3990 | 0.04 |", "| 4100 | 0% | none |", "| 150000 | e38cf4275 | did not run |",
		"| stopped by: the first step failing a criterion | 4000 events/s: settles: hot backlog 38069 → 56953 events over 30 s (unmeasured false); available: 1300 unavailable and 0 failed of 120000 decisions (at most 1%) | none |",
		"| sustained: hot stored at the highest step meeting every step criterion | no step | 150000 events/s step: 149000/s |",
		"| every step ran | no: ramp-complete: steps 150000 did not run | yes |",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("comparison lacks %q:\n%s", want, out)
		}
	}
}

func TestABacklogBelowZeroSettles(t *testing.T) {
	if !(Step{Rate: 400, BacklogStart: -227, BacklogEnd: 48}).settles() {
		t.Error("a backlog below zero, captures stored before their process reported them, did not settle")
	}
	if (Step{Rate: 400, BacklogUnmeasured: true}).settles() {
		t.Error("an unmeasured backlog settled")
	}
	if (Step{Rate: 400, BacklogStart: 100, BacklogEnd: 2000}).settles() {
		t.Error("a backlog that grew past three seconds of traffic settled")
	}
}

// Every load merchant prices its usage in the currency its customers' credit
// is in, at the price the worlds were built on, and declares nothing more.
func TestLoadMerchantsPriceTheirCreditCurrency(t *testing.T) {
	if _, ok := currency.Lookup(string(loadCurrency)); !ok {
		t.Fatalf("%s is not a registry currency", loadCurrency)
	}
	cfg := embeddedConfig("load_x", "load_x", []string{"hot", "n1"})
	for _, m := range cfg.Merchants {
		if _, refused := merchantbootstrap.ScopeDeclaration(&cfg, m.MerchantDocument); len(refused) > 0 {
			t.Errorf("%s's declaration is refused: %v", m.Slug, refused)
		}
	}
	doc := meteredCatalog(defaultPlan())
	if err := doc.Validate(); err != nil {
		t.Fatal(err)
	}
	price := doc.Products["usage-compute"].Prices["compute"]
	if price.Currency.Value != loadCurrency {
		t.Errorf("usage is priced in %s, not %s", price.Currency.Value, loadCurrency)
	}
	if got := string(price.Metered.Pricing.PerUnit.UnitAmount) + " " + string(price.Currency.Value); got != "0.001 USD" {
		t.Errorf("a unit of compute costs %s, not 0.001 USD", got)
	}
	if got := credits(defaultPlan().DrainFunding); got != "10 USD" {
		t.Errorf("a draining customer is funded %s", got)
	}
}
