package nmi

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/gatewaybackoff"
	"github.com/open-rails/openrails/internal/nmimock"
)

type countingBackoffStore struct {
	inner gatewaybackoff.Store
	reads atomic.Int64
}

func (c *countingBackoffStore) Read(ctx context.Context, key string) (time.Time, bool) {
	c.reads.Add(1)
	return c.inner.Read(ctx, key)
}

func (c *countingBackoffStore) Record(ctx context.Context, key string, until time.Time) {
	c.inner.Record(ctx, key, until)
}

func newSharedBackoffTestClient(t *testing.T, gateway *nmimock.Mock, merchant uuid.UUID) *NMIClient {
	t.Helper()
	client, err := NewAccountClient(slog.New(slog.DiscardHandler), merchant, uuid.New(), "gateway", &config.NMIProviderSettings{
		SecurityKey: "key",
		Environment: config.EnvironmentTest,
	})
	require.NoError(t, err)
	client.LoopbackFixture = true
	client.V5BaseURL = "http://127.0.0.1:9/api/v5"
	client.DirectPostURL = "http://127.0.0.1:9/api/transact.php"
	client.QueryURL = "http://127.0.0.1:9/api/query.php"
	client.UseTransport(gateway.Transport())
	return client
}

func TestSharedBackoffPropagatesAcrossPodsEndToEnd(t *testing.T) {
	sharedBacking := gatewaybackoff.NewSlotStore(abusestate.New(slog.New(slog.DiscardHandler), nil))
	restoreA := ShareBackoff(gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond))
	t.Cleanup(restoreA)

	gateway := nmimock.NewUnstarted(nmimock.Options{})
	gateway.TooManyRequests(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/query.php") }, 1, 10*time.Minute)

	merchant := uuid.New()
	clientA := newSharedBackoffTestClient(t, gateway, merchant)

	// Pod A hits NMI and receives HTTP 429 with Retry-After: 600s.
	_, err := clientA.ReadSchedules(Bulk(t.Context()), []string{"1001"})
	var backoff *Backoff
	require.ErrorAs(t, err, &backoff)
	require.ErrorIs(t, err, ErrRateLimited)
	arrivalsAfterPodA := len(gateway.Arrivals())
	require.Equal(t, 1, arrivalsAfterPodA)

	// Simulate Pod B: fresh local pacer + fresh local memorySchedule + fresh
	// Cached wrapper over the exact same shared backing store.
	paceKey := clientA.pacer().key
	pacers.Delete(paceKey)
	restoreSched := SharePacing(&memorySchedule{next: map[string]time.Time{}})
	t.Cleanup(restoreSched)
	restoreB := ShareBackoff(gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond))
	t.Cleanup(restoreB)

	clientB := newSharedBackoffTestClient(t, gateway, merchant)

	// Pod B live read must fail fast with *Backoff without sending a doomed request.
	start := time.Now()
	err = clientB.ProbeCredentials(t.Context())
	require.ErrorAs(t, err, &backoff)
	require.ErrorIs(t, err, ErrRateLimited)
	require.Less(t, time.Since(start), 300*time.Millisecond)
	require.True(t, backoff.BackoffUntil().After(start.Add(9*time.Minute)))
	require.Equal(t, arrivalsAfterPodA, len(gateway.Arrivals()), "Pod B must not send a doomed request while Pod A's shared backoff is active")

	// Pod B bulk read also fails fast and enters throttled mode.
	_, err = clientB.ReadSchedules(Bulk(t.Context()), []string{"1001"})
	require.ErrorAs(t, err, &backoff)
	require.Equal(t, arrivalsAfterPodA, len(gateway.Arrivals()))
	require.True(t, clientB.pacer().isThrottled())
}

func TestSharedBackoffIsolatedPacersMonotonicAndZeroPerRequestReads(t *testing.T) {
	sharedBacking := gatewaybackoff.NewSlotStore(abusestate.New(slog.New(slog.DiscardHandler), nil))

	const paceKey = "nmi:pace:isolated-acct"
	const backoffKey = "nmi:backoff:isolated-acct"

	schedA := &memorySchedule{next: map[string]time.Time{}}
	podA := newAccountPacer(paceKey, backoffKey)
	podA.sched = schedA
	podA.store = gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond)

	schedB := &memorySchedule{next: map[string]time.Time{}}
	podB := newAccountPacer(paceKey, backoffKey)
	podB.sched = schedB
	podB.store = gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond)

	// Pod A gets a 2-second 429; Pod B fails fast when caller deadline is 100ms.
	hdr := http.Header{}
	hdr.Set("Retry-After", "2")
	_ = podA.limited(t.Context(), hdr)

	shortCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := podB.admit(shortCtx, false)
	var backoff *Backoff
	require.ErrorAs(t, err, &backoff)
	require.ErrorIs(t, err, ErrRateLimited)
	require.True(t, podB.isThrottled(), "Pod B must throttle bulk reads after observing peer 429")

	// Shorter remote backoff must never shorten a longer local backoff on Pod B.
	longLocal := time.Now().Add(2 * time.Minute)
	schedB.Defer(t.Context(), paceKey, time.Now(), longLocal)
	sharedBacking.Record(t.Context(), backoffKey, time.Now().Add(5*time.Second))
	podB.syncSharedBackoff(t.Context())
	at, ok := schedB.Reserve(t.Context(), paceKey, time.Now(), readSpacing, 0)
	require.False(t, ok)
	require.True(t, at.Equal(longLocal), "shorter remote backoff must never shorten local backoff: got %v, want %v", at, longLocal)

	// Happy path: multiple admits within pollInterval trigger at most 1 backend Read.
	spy := &countingBackoffStore{
		inner: gatewaybackoff.NewSlotStore(abusestate.New(slog.New(slog.DiscardHandler), nil)),
	}
	podHappy := newAccountPacer("nmi:pace:happy", "nmi:backoff:happy")
	podHappy.sched = &memorySchedule{next: map[string]time.Time{}}
	podHappy.store = gatewaybackoff.NewCached(spy, 500*time.Millisecond)
	for range 3 {
		rel, err := podHappy.admit(Bulk(t.Context()), false)
		require.NoError(t, err)
		rel()
	}
	require.Equal(t, int64(1), spy.reads.Load(), "steady-state NMI traffic within pollInterval must hit backend once")
}

func TestSharedBackoffFailsOpenOnRedisErrorAndConcurrentAccess(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{
		Addr:         "127.0.0.1:1",
		DialTimeout:  30 * time.Millisecond,
		ReadTimeout:  30 * time.Millisecond,
		WriteTimeout: 30 * time.Millisecond,
		MaxRetries:   -1,
	})
	t.Cleanup(func() { _ = rdb.Close() })

	abuse := abusestate.New(slog.New(slog.DiscardHandler), rdb)
	slotStore := gatewaybackoff.NewSlotStore(abuse)
	slotStore.SetTimeout(time.Second)

	podFail := newAccountPacer("nmi:pace:failopen", "nmi:backoff:failopen")
	podFail.sched = &memorySchedule{next: map[string]time.Time{}}
	podFail.store = gatewaybackoff.NewCached(slotStore, 10*time.Millisecond)

	rel, err := podFail.admit(t.Context(), true)
	require.NoError(t, err)
	rel()
	require.Greater(t, abuse.Fallbacks(), int64(0))

	// Concurrent access across two pods with shared backing store must be race-free.
	sharedBacking := gatewaybackoff.NewSlotStore(abusestate.New(slog.New(slog.DiscardHandler), nil))
	podA := newAccountPacer("nmi:pace:race", "nmi:backoff:race")
	podA.sched = &memorySchedule{next: map[string]time.Time{}}
	podA.store = gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond)

	podB := newAccountPacer("nmi:pace:race", "nmi:backoff:race")
	podB.sched = &memorySchedule{next: map[string]time.Time{}}
	podB.store = gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond)

	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
			defer cancel()
			if rel, err := podA.admit(ctx, false); err == nil {
				rel()
				podA.answered()
			}
		})
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(Bulk(t.Context()), 150*time.Millisecond)
			defer cancel()
			if rel, err := podB.admit(ctx, false); err == nil {
				rel()
			}
		})
	}
	hdr := http.Header{}
	hdr.Set("Retry-After", "1")
	_ = podA.limited(t.Context(), hdr)
	wg.Wait()
}

type spySchedule struct {
	inner  *memorySchedule
	defers atomic.Int64
}

func (s *spySchedule) Reserve(ctx context.Context, key string, now time.Time, spacing, ahead time.Duration) (time.Time, bool) {
	return s.inner.Reserve(ctx, key, now, spacing, ahead)
}

func (s *spySchedule) Defer(ctx context.Context, key string, now, until time.Time) {
	s.defers.Add(1)
	s.inner.Defer(ctx, key, now, until)
}

func TestSyncSharedBackoffDeduplicatesScheduleDefer(t *testing.T) {
	sharedBacking := gatewaybackoff.NewSlotStore(abusestate.New(slog.New(slog.DiscardHandler), nil))

	const paceKey = "nmi:pace:dedup-acct"
	const backoffKey = "nmi:backoff:dedup-acct"

	schedA := &spySchedule{inner: &memorySchedule{next: map[string]time.Time{}}}
	podA := newAccountPacer(paceKey, backoffKey)
	podA.sched = schedA
	podA.store = sharedBacking

	schedB := &spySchedule{inner: &memorySchedule{next: map[string]time.Time{}}}
	podB := newAccountPacer(paceKey, backoffKey)
	podB.sched = schedB
	podB.store = sharedBacking

	// Pod A records a 10s backoff (1 Defer on schedA).
	hdr := http.Header{}
	hdr.Set("Retry-After", "10")
	_ = podA.limited(t.Context(), hdr)
	require.Equal(t, int64(1), schedA.defers.Load())

	// Subsequent syncSharedBackoff on Pod A seeing its own deadline must NOT re-Defer.
	for range 5 {
		podA.syncSharedBackoff(t.Context())
	}
	require.Equal(t, int64(1), schedA.defers.Load(), "Pod A must not re-Defer its own already-applied backoff")

	// Pod B syncing 10 times for the same shared deadline calls Schedule.Defer ONCE.
	for range 10 {
		podB.syncSharedBackoff(t.Context())
	}
	require.Equal(t, int64(1), schedB.defers.Load(), "Pod B must deduplicate identical shared backoffs instead of spamming Schedule.Defer")
	require.True(t, podB.isThrottled())

	// When a peer publishes a strictly longer backoff, Pod B applies Defer once more.
	sharedBacking.Record(t.Context(), backoffKey, time.Now().Add(30*time.Second))
	for range 5 {
		podB.syncSharedBackoff(t.Context())
	}
	require.Equal(t, int64(2), schedB.defers.Load(), "longer shared backoff must advance Schedule.Defer exactly once")
}
