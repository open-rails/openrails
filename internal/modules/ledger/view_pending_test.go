package ledger

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/ratecard"
)

func testUsageWithAmount(priceID uuid.UUID, period time.Time, qty int64) *customerUsage {
	u := newCustomerUsage()
	u.total.set(period, lineKey{meter: "compute", cell: "", version: priceID}, qty, 0)
	return u
}

func testUnitPriceVersion(priceID uuid.UUID, unitAmount int64) versionCard {
	return versionCard{
		card: ratingCard{
			Version:  priceID,
			MeterKey: "compute",
			Price: ratecard.RatePrice{
				Model: catalog.ModelPerUnit,
				PerUnit: &ratecard.PerUnitPrice{
					UnitAmount: unitAmount,
					DivideBy:   1,
				},
			},
		},
		price: priceChain{product: uuid.New(), key: "compute"},
	}
}

func TestViewPendingStaleWhileRevalidateAndIdleFreshness(t *testing.T) {
	mid := uuid.New()
	c1 := uuid.New()
	priceID := uuid.New()
	period := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clockNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	s := NewService(nil, nil)
	s.views.now = clockNow
	s.views.closed = true // keep background goroutine off for deterministic unit testing
	s.views.versions[priceID] = testUnitPriceVersion(priceID, 100)

	var reads atomic.Int32
	s.views.readFn = func(_ context.Context, _ *gen.Queries, _ uuid.UUID, _ string, customers []uuid.UUID, _ time.Time, _ bool, _ map[uuid.UUID][]gen.ListUsagePositionsRow, _ *ChargeSnapshot) (map[uuid.UUID]*customerUsage, error) {
		n := reads.Add(1)
		out := make(map[uuid.UUID]*customerUsage, len(customers))
		for _, c := range customers {
			out[c] = testUsageWithAmount(priceID, period, int64(n)*catalog.Unit)
		}
		return out, nil
	}

	// 1. Cold read populates cache.
	got, err := s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1}, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(100), got[c1])
	require.Equal(t, int32(1), reads.Load())

	// 2. Active view within viewPendingIdleFresh marks entry active (usedAt > readAt).
	advance(500 * time.Millisecond)
	got, err = s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1}, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(100), got[c1])
	require.Equal(t, int32(1), reads.Load())

	// 3. Active view at 4s (< viewPendingFresh=5s) still hits cache if used recently.
	advance(2 * time.Second)
	got, err = s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1}, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(100), got[c1])
	require.Equal(t, int32(1), reads.Load())
	advance(1500 * time.Millisecond) // age = 4s, idle = 1.5s
	got, err = s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1}, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(100), got[c1])
	require.Equal(t, int32(1), reads.Load())

	// 4. Stale-while-revalidate: while refreshing[g] is true, serve cached + local commits up to 15s!
	g := pendingKey{merchant: mid, currency: "USD"}
	s.views.mu.Lock()
	s.views.refreshing[g] = true
	s.views.mu.Unlock()

	s.views.committed(mid, []*eventstore.UsageEvent{{
		CustomerID:     billing.CustomerID(c1),
		Currency:       "USD",
		Outcome:        eventstore.UsageSucceeded,
		PeriodStartsAt: period,
		Charges:        []eventstore.UsageCharge{{Meter: "compute", PriceID: priceID, Quantity: 2 * catalog.Unit}},
	}})

	advance(6 * time.Second) // age = 10s (< viewPendingMaxStale=15s)
	got, err = s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1}, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(300), got[c1], "SWR serves cached usage including local replica commits")
	require.Equal(t, int32(1), reads.Load(), "SWR must not stampede ClickHouse while refreshing")

	// 5. Past viewPendingMaxStale (15s), even while refreshing, fall back to cold read.
	advance(6 * time.Second) // age = 16s
	got, err = s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1}, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(200), got[c1])
	require.Equal(t, int32(2), reads.Load())

	s.views.mu.Lock()
	delete(s.views.refreshing, g)
	s.views.mu.Unlock()

	// 6. Idle account (not used for 3s > viewPendingIdleFresh=2.5s) re-reads on next view.
	advance(3 * time.Second)
	got, err = s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1}, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(300), got[c1])
	require.Equal(t, int32(3), reads.Load())
}

func TestViewPendingCoalescesConcurrentColdReads(t *testing.T) {
	mid := uuid.New()
	c1, c2, c3 := uuid.New(), uuid.New(), uuid.New()
	priceID := uuid.New()
	period := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	s := NewService(nil, nil)
	s.views.closed = true
	s.views.versions[priceID] = testUnitPriceVersion(priceID, 10)

	started := make(chan []uuid.UUID, 4)
	release := make(chan struct{})
	var fetchedMu sync.Mutex
	var fetchedBatches [][]uuid.UUID

	s.views.readFn = func(_ context.Context, _ *gen.Queries, _ uuid.UUID, _ string, customers []uuid.UUID, _ time.Time, _ bool, _ map[uuid.UUID][]gen.ListUsagePositionsRow, _ *ChargeSnapshot) (map[uuid.UUID]*customerUsage, error) {
		batch := slices.Clone(customers)
		fetchedMu.Lock()
		fetchedBatches = append(fetchedBatches, batch)
		fetchedMu.Unlock()
		started <- batch
		<-release
		out := make(map[uuid.UUID]*customerUsage, len(customers))
		for _, c := range customers {
			out[c] = testUsageWithAmount(priceID, period, catalog.Unit)
		}
		return out, nil
	}

	var wg sync.WaitGroup
	var resA, resB map[uuid.UUID]int64
	var errA, errB error

	wg.Add(1)
	go func() {
		defer wg.Done()
		resA, errA = s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1, c2}, nil, nil, nil, nil)
	}()
	batchA := <-started
	require.ElementsMatch(t, []uuid.UUID{c1, c2}, batchA)

	// Concurrent sync asks for [c2, c3]: must claim only disjoint [c3] and wait on c2.
	wg.Add(1)
	go func() {
		defer wg.Done()
		resB, errB = s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c2, c3}, nil, nil, nil, nil)
	}()
	batchB := <-started
	require.Equal(t, []uuid.UUID{c3}, batchB, "overlapping customer c2 must be coalesced, not fetched twice")

	close(release)
	wg.Wait()
	require.NoError(t, errA)
	require.NoError(t, errB)
	require.Equal(t, map[uuid.UUID]int64{c1: 10, c2: 10}, resA)
	require.Equal(t, map[uuid.UUID]int64{c2: 10, c3: 10}, resB)
	require.Len(t, fetchedBatches, 2)
}

func TestViewPendingCoalescingRetriesOnLeaderFailureAndRespectsCancel(t *testing.T) {
	mid := uuid.New()
	c1 := uuid.New()
	priceID := uuid.New()
	period := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	s := NewService(nil, nil)
	s.views.closed = true
	s.views.versions[priceID] = testUnitPriceVersion(priceID, 10)

	inFlight := make(chan struct{})
	releaseLeader := make(chan struct{})
	var calls atomic.Int32
	s.views.readFn = func(_ context.Context, _ *gen.Queries, _ uuid.UUID, _ string, customers []uuid.UUID, _ time.Time, _ bool, _ map[uuid.UUID][]gen.ListUsagePositionsRow, _ *ChargeSnapshot) (map[uuid.UUID]*customerUsage, error) {
		if calls.Add(1) == 1 {
			close(inFlight)
			<-releaseLeader
			return nil, errors.New("clickhouse blip")
		}
		out := make(map[uuid.UUID]*customerUsage, len(customers))
		for _, c := range customers {
			out[c] = testUsageWithAmount(priceID, period, catalog.Unit)
		}
		return out, nil
	}

	var wg sync.WaitGroup
	var errLeader, errPeer error
	var gotPeer map[uuid.UUID]int64

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errLeader = s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1}, nil, nil, nil, nil)
	}()
	<-inFlight

	// A canceled waiter exits promptly with context.Canceled.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, errCanceled := s.viewPendingUsage(canceled, nil, mid, "USD", []uuid.UUID{c1}, nil, nil, nil, nil)
	require.ErrorIs(t, errCanceled, context.Canceled)

	// A live waiter retries after the leader fails.
	wg.Add(1)
	go func() {
		defer wg.Done()
		gotPeer, errPeer = s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1}, nil, nil, nil, nil)
	}()
	// Wait until peer has registered on the in-flight channel.
	time.Sleep(15 * time.Millisecond)
	close(releaseLeader)
	wg.Wait()

	require.ErrorContains(t, errLeader, "clickhouse blip")
	require.NoError(t, errPeer)
	require.Equal(t, int64(10), gotPeer[c1])
	require.Equal(t, int32(2), calls.Load())
}

func TestViewPendingRefreshUsesMerchantWideAt500Customers(t *testing.T) {
	mid := uuid.New()
	priceID := uuid.New()
	period := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	s := NewService(nil, nil)
	s.views.closed = true
	s.views.versions[priceID] = testUnitPriceVersion(priceID, 10)

	customers := make([]uuid.UUID, viewPendingMerchantWide)
	for i := range customers {
		customers[i] = uuid.New()
		s.views.accounts[pendingKey{mid, customers[i], "USD"}] = &pendingEntry{
			usage:  testUsageWithAmount(priceID, period, catalog.Unit),
			readAt: time.Now().Add(-2 * time.Second),
			usedAt: time.Now().Add(-1 * time.Second),
		}
	}

	var gotWide bool
	s.views.readFn = func(_ context.Context, _ *gen.Queries, _ uuid.UUID, _ string, cs []uuid.UUID, _ time.Time, merchantWide bool, _ map[uuid.UUID][]gen.ListUsagePositionsRow, _ *ChargeSnapshot) (map[uuid.UUID]*customerUsage, error) {
		gotWide = merchantWide
		out := make(map[uuid.UUID]*customerUsage, len(cs))
		for _, c := range cs {
			out[c] = testUsageWithAmount(priceID, period, 2*catalog.Unit)
		}
		return out, nil
	}

	s.views.refresh(mid, "USD", customers)
	require.True(t, gotWide, "refresh with >= 500 customers must issue one merchant-wide ClickHouse query")
}

// TestViewPendingPostingRaceNoOverAdmission reproduces the exact Phase 1 /
// Phase 2 interleaving where a posting commits between ReadSnapshot and
// ResolveViewPending:
//   - Pre-posting state: balance = 1000, usage_totals = 0, ClickHouse total = 900
//     (true pending = 900, true remaining = 100).
//   - Post-posting state: balance = 100, usage_totals = 900, vp.posted(k) fires
//     (true pending = 0, true remaining = 100).
//
// Neither a warm Phase 1 view nor a cold Phase 1 view may ever pair pre-posting
// balance (1000) with post-posting usage_totals (900) to over-admit 1000, and a
// pre-posting cold read must never pollute vp.accounts for subsequent views.
func TestViewPendingPostingRaceNoOverAdmission(t *testing.T) {
	mid := uuid.New()
	c1 := uuid.New()
	priceID := uuid.New()
	period := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	k := pendingKey{merchant: mid, customer: c1, currency: "USD"}

	t.Run("warm cache hit in Phase 1 survives vp.posted before Phase 2", func(t *testing.T) {
		s := NewService(nil, nil)
		s.views.closed = true
		s.views.versions[priceID] = testUnitPriceVersion(priceID, 1) // 1 cent per unit

		// Populate warm cache with pre-posting total=900, posted=0.
		now := time.Now()
		s.views.accounts[k] = &pendingEntry{
			usage:  testUsageWithAmount(priceID, period, 900*catalog.Unit),
			readAt: now,
			usedAt: now,
		}

		// Phase 1 (ReadSnapshot): reads pre-posting balance=1000 and captures fresh clone.
		prePostingBalance := int64(1000)
		fresh, cold, gens := s.views.snapshotFresh(mid, "USD", []uuid.UUID{c1})
		require.Empty(t, cold)
		require.Contains(t, fresh, c1)

		// Posting commits between Phase 1 and Phase 2: balance 1000->100, usage_totals 0->900.
		s.views.posted(k)

		// If Phase 2 fell back to post-posting usage_totals=900 it would return pending=0 -> over-admission!
		var fallbackReads atomic.Int32
		s.views.readFn = func(_ context.Context, _ *gen.Queries, _ uuid.UUID, _ string, _ []uuid.UUID, _ time.Time, _ bool, _ map[uuid.UUID][]gen.ListUsagePositionsRow, _ *ChargeSnapshot) (map[uuid.UUID]*customerUsage, error) {
			fallbackReads.Add(1)
			return nil, errors.New("must not fall back when Phase 1 cloned fresh entry")
		}

		// Phase 2 resolves against Phase 1's cloned fresh entry -> pending=900 -> remaining=100.
		pending, err := s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1}, fresh, nil, gens, nil)
		require.NoError(t, err)
		require.Zero(t, fallbackReads.Load())
		require.Equal(t, int64(900), pending[c1])
		require.Equal(t, int64(100), prePostingBalance-pending[c1], "must not over-admit across posting boundary")

		// Cache remains evicted for subsequent post-posting views.
		s.views.mu.Lock()
		_, stillCached := s.views.accounts[k]
		s.views.mu.Unlock()
		require.False(t, stillCached)
	})

	t.Run("cold Phase 1 view with posting before Phase 2 uses preloaded positions and does not pollute cache", func(t *testing.T) {
		s := NewService(nil, nil)
		s.views.closed = true
		s.views.versions[priceID] = testUnitPriceVersion(priceID, 1)

		// Phase 1 (ReadSnapshot): cold account -> preloads pre-posting positions (empty = 0 posted).
		prePostingBalance := int64(1000)
		fresh, cold, gens := s.views.snapshotFresh(mid, "USD", []uuid.UUID{c1})
		require.Empty(t, fresh)
		require.Equal(t, []uuid.UUID{c1}, cold)
		preloaded := map[uuid.UUID][]gen.ListUsagePositionsRow{c1: nil}

		// Posting commits between Phase 1 and Phase 2.
		s.views.posted(k)

		// Phase 2 reads ClickHouse total=900 and applies preloaded positions (0 posted).
		s.views.readFn = func(_ context.Context, _ *gen.Queries, _ uuid.UUID, _ string, customers []uuid.UUID, _ time.Time, _ bool, pre map[uuid.UUID][]gen.ListUsagePositionsRow, _ *ChargeSnapshot) (map[uuid.UUID]*customerUsage, error) {
			out := make(map[uuid.UUID]*customerUsage, len(customers))
			for _, c := range customers {
				u := testUsageWithAmount(priceID, period, 900*catalog.Unit)
				for _, r := range pre[c] {
					u.posted.add(r.PeriodStartsAt.UTC(), lineKey{r.MeterKey, r.Cell, r.VersionID}, r.Quantity, r.Stated)
				}
				out[c] = u
			}
			return out, nil
		}

		pending, err := s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1}, fresh, preloaded, gens, nil)
		require.NoError(t, err)
		require.Equal(t, int64(900), pending[c1])
		require.Equal(t, int64(100), prePostingBalance-pending[c1], "Phase 1 balance paired with Phase 1 positions gives exact remaining=100")

		// Pre-posting result must NOT be installed into vp.accounts for subsequent post-posting views.
		s.views.mu.Lock()
		_, polluted := s.views.accounts[k]
		s.views.mu.Unlock()
		require.False(t, polluted, "pre-posting cold read must not pollute cache after vp.posted")
	})

	t.Run("cold Phase 1 view with posting mid-ClickHouse-read answers caller accurately without polluting cache", func(t *testing.T) {
		s := NewService(nil, nil)
		s.views.closed = true
		s.views.versions[priceID] = testUnitPriceVersion(priceID, 1)

		prePostingBalance := int64(1000)
		fresh, cold, gens := s.views.snapshotFresh(mid, "USD", []uuid.UUID{c1})
		require.Equal(t, []uuid.UUID{c1}, cold)
		preloaded := map[uuid.UUID][]gen.ListUsagePositionsRow{c1: nil}

		s.views.readFn = func(_ context.Context, _ *gen.Queries, _ uuid.UUID, _ string, customers []uuid.UUID, _ time.Time, _ bool, pre map[uuid.UUID][]gen.ListUsagePositionsRow, _ *ChargeSnapshot) (map[uuid.UUID]*customerUsage, error) {
			// Posting commits while ClickHouse read is in flight!
			s.views.posted(k)
			out := make(map[uuid.UUID]*customerUsage, len(customers))
			for _, c := range customers {
				u := testUsageWithAmount(priceID, period, 900*catalog.Unit)
				for _, r := range pre[c] {
					u.posted.add(r.PeriodStartsAt.UTC(), lineKey{r.MeterKey, r.Cell, r.VersionID}, r.Quantity, r.Stated)
				}
				out[c] = u
			}
			return out, nil
		}

		pending, err := s.viewPendingUsage(t.Context(), nil, mid, "USD", []uuid.UUID{c1}, fresh, preloaded, gens, nil)
		require.NoError(t, err)
		require.Equal(t, int64(900), pending[c1])
		require.Equal(t, int64(100), prePostingBalance-pending[c1])

		s.views.mu.Lock()
		_, polluted := s.views.accounts[k]
		s.views.mu.Unlock()
		require.False(t, polluted, "in-flight read spanning vp.posted must not install stale pre-posting totals")
	})
}

func TestEffectiveReadAtCapsSlowReadStaleness(t *testing.T) {
	start := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	fastDone := start.Add(500 * time.Millisecond)
	require.True(t, effectiveReadAt(start, fastDone).Equal(fastDone), "fast read stamps completion time so it is not born stale")

	slowDone := start.Add(12 * time.Second)
	require.True(t, effectiveReadAt(start, slowDone).Equal(start), "genuinely slow read stamps start time so it cannot mask cross-replica staleness")
}

func TestViewPendingCloseViewsStopsRunPromptly(t *testing.T) {
	s := NewService(nil, nil)
	k := pendingKey{merchant: uuid.New(), customer: uuid.New(), currency: "USD"}
	now := s.views.clockNow()
	s.views.mu.Lock()
	s.views.accounts[k] = &pendingEntry{
		usage:  newCustomerUsage(),
		readAt: now,
		usedAt: now,
	}
	s.views.mu.Unlock()

	s.views.start()

	start := time.Now()
	s.CloseViews()
	// Calling CloseViews twice must be idempotent.
	s.CloseViews()

	deadline := time.Now().Add(300 * time.Millisecond)
	for {
		s.views.mu.Lock()
		running := s.views.running
		s.views.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("viewPending.run did not stop promptly after CloseViews (elapsed %s)", time.Since(start))
		}
		time.Sleep(5 * time.Millisecond)
	}
	require.Less(t, time.Since(start), 300*time.Millisecond, "CloseViews must wake run() immediately instead of blocking for viewPendingRefresh")
}
