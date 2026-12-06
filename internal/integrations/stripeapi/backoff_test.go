package stripeapi

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/gatewaybackoff"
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

func TestSharedBackoffPropagatesAcrossPodsEndToEnd(t *testing.T) {
	sharedBacking := gatewaybackoff.NewSlotStore(abusestate.New(slog.New(slog.DiscardHandler), nil))
	podStore := gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond)
	restore := ShareBackoff(podStore)
	t.Cleanup(restore)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	t.Cleanup(srv.Close)

	factory := NewFactory(HostRewriteTransport(srv.URL), nil)
	client := factory.ReadOnlyClient(10 * time.Second)
	secret := "sk_test_shared_" + strings.ReplaceAll(uuid.NewString(), "-", "")

	doGet := func(ctx context.Context) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, APIBase+"/v1/customers", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+secret)
		return client.Do(req)
	}

	// Pod A hits Stripe and receives HTTP 429 with Retry-After: 600.
	resp, err := doGet(t.Context())
	if resp != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	var backoff *Backoff
	require.ErrorAs(t, err, &backoff)
	require.ErrorIs(t, err, ErrRateLimited)
	require.Equal(t, int32(1), hits.Load())

	// Simulate Pod B: fresh in-process pacer map + fresh local cache over the same shared backend.
	accountPacersMu.Lock()
	clear(accountPacers)
	accountPacersMu.Unlock()
	restoreB := ShareBackoff(gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond))
	t.Cleanup(restoreB)

	// Pod B live request must see Pod A's shared backoff and fail fast without hitting Stripe.
	start := time.Now()
	resp, err = doGet(t.Context())
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorAs(t, err, &backoff)
	require.ErrorIs(t, err, ErrRateLimited)
	require.Less(t, time.Since(start), 300*time.Millisecond)
	require.True(t, backoff.BackoffUntil().After(start.Add(9*time.Minute)))
	require.Equal(t, int32(1), hits.Load(), "Pod B must not send a doomed request while Pod A's shared backoff is active")

	// Pod B bulk request also fails fast without hitting Stripe.
	resp, err = doGet(Bulk(t.Context()))
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorAs(t, err, &backoff)
	require.Equal(t, int32(1), hits.Load())
}

func TestSharedBackoffIsolatesPodsWaitsShortBackoffAndPreservesMonotonicity(t *testing.T) {
	sharedBacking := gatewaybackoff.NewSlotStore(abusestate.New(slog.New(slog.DiscardHandler), nil))

	const paceKey = "stripe:pace:test-acct"
	const backoffKey = "stripe:backoff:test-acct"

	podA := newAccountPacer(paceKey, backoffKey, time.Now())
	podA.store = gatewaybackoff.NewCached(sharedBacking, 15*time.Millisecond)

	podB := newAccountPacer(paceKey, backoffKey, time.Now())
	podB.store = gatewaybackoff.NewCached(sharedBacking, 15*time.Millisecond)

	// Pod A records a short 120ms 429 backoff.
	hdr := http.Header{}
	hdr.Set("Retry-After", "0.12")
	untilA, _ := podA.limited(t.Context(), hdr)
	require.True(t, untilA.After(time.Now()))

	// Pod B waits out Pod A's short backoff before admitting a live request.
	start := time.Now()
	release, err := podB.admit(t.Context(), false, false, 10*time.Second)
	require.NoError(t, err)
	release()
	require.GreaterOrEqual(t, time.Since(start), 90*time.Millisecond, "Pod B must wait out Pod A's shared backoff")
	require.True(t, podB.isThrottled(time.Now()), "Pod B bulk traffic must enter conservative cooldown after seeing a peer 429")

	// Shorter remote backoff must never shorten a longer local backoff on Pod B.
	longLocal := time.Now().Add(2 * time.Minute)
	podB.mergeBackoff(longLocal)
	shortRemote := time.Now().Add(5 * time.Second)
	sharedBacking.Record(t.Context(), backoffKey, shortRemote)
	podB.syncSharedBackoff(t.Context())
	got, past := podB.backoffPast(time.Now().Add(time.Minute))
	require.True(t, past)
	require.True(t, got.Equal(longLocal), "shorter remote backoff must never shorten local backoff")
}

func TestSharedBackoffZeroPerRequestBackendReadsOnHappyPath(t *testing.T) {
	spy := &countingBackoffStore{
		inner: gatewaybackoff.NewSlotStore(abusestate.New(slog.New(slog.DiscardHandler), nil)),
	}
	pod := newAccountPacer("stripe:pace:happy", "stripe:backoff:happy", time.Now())
	pod.store = gatewaybackoff.NewCached(spy, 500*time.Millisecond)

	for range 15 {
		release, err := pod.admit(t.Context(), false, false, 10*time.Second)
		require.NoError(t, err)
		release()
	}
	require.Equal(t, int64(1), spy.reads.Load(), "steady-state traffic within poll interval must issue at most one backend read")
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

	podA := newAccountPacer("stripe:pace:failopen", "stripe:backoff:failopen", time.Now())
	podA.store = gatewaybackoff.NewCached(slotStore, 20*time.Millisecond)

	podB := newAccountPacer("stripe:pace:failopen", "stripe:backoff:failopen", time.Now())
	podB.store = gatewaybackoff.NewCached(slotStore, 20*time.Millisecond)

	// Unreachable Redis must fail open and never break live checkouts.
	release, err := podA.admit(t.Context(), true, false, 10*time.Second)
	require.NoError(t, err)
	release()
	require.Greater(t, abuse.Fallbacks(), int64(0))

	// Concurrent access across two pods with shared backing store must be race-free.
	sharedBacking := gatewaybackoff.NewSlotStore(abusestate.New(slog.New(slog.DiscardHandler), nil))
	podA.store = gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond)
	podB.store = gatewaybackoff.NewCached(sharedBacking, 10*time.Millisecond)

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 10 {
				rel, err := podA.admit(t.Context(), false, false, 10*time.Second)
				if err == nil {
					rel()
				}
				podA.answered()
			}
		})
		wg.Go(func() {
			for range 10 {
				rel, err := podB.admit(t.Context(), false, true, 10*time.Second)
				if err == nil {
					rel()
				}
			}
		})
	}
	hdr := http.Header{}
	hdr.Set("Retry-After", "0.02")
	_, _ = podA.limited(t.Context(), hdr)
	wg.Wait()
}
