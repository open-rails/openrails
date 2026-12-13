package metrics

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
)

type slowOrErrorRedisHook struct {
	delay time.Duration
	err   error
	calls atomic.Int64
}

func (h *slowOrErrorRedisHook) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no dial") }
}

func (h *slowOrErrorRedisHook) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "ping" {
			cmd.(*redis.StatusCmd).SetVal("PONG")
			return nil
		}
		h.calls.Add(1)
		if h.delay > 0 {
			select {
			case <-time.After(h.delay):
			case <-ctx.Done():
				cmd.SetErr(ctx.Err())
				return ctx.Err()
			}
		}
		if h.err != nil {
			cmd.SetErr(h.err)
			return h.err
		}
		return nil
	}
}

func (h *slowOrErrorRedisHook) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(context.Context, []redis.Cmder) error { return h.err }
}

func TestResultCachePropagatesRedisErrorAndAvoidsRepeatedStalls(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	hook := &slowOrErrorRedisHook{delay: 5 * time.Second} // simulates blackholed Redis
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: 0})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	abuse := abusestate.New(slog.New(slog.DiscardHandler), rdb)
	require.NoError(t, abuse.Probe(ctx))
	require.NoError(t, abuse.RedisErr())

	svc := &Service{}
	svc.Cache(rdb, func() time.Time { return now }, func() bool { return abuse.RedisErr() == nil }, abuse.ReportRedisErr)

	start := time.Now()
	computed := 0
	res, err := svc.cache.do(ctx, "openrails:metrics:test:k1", func(context.Context) (*Result, error) {
		computed++
		return &Result{Rows: [][]any{{int64(42)}}}, nil
	})
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 1, computed)
	// First failed Redis get hits redisOpTimeout (500ms) and immediately trips
	// abuseState, so computeOnce + put bypass Redis instead of stalling 6s+.
	require.Less(t, elapsed, 2*time.Second, "blackholed Redis must not stall metrics for multiple timeouts")
	require.Error(t, abuse.RedisErr(), "metrics Redis failure must trip shared abuseState health")
	require.EqualValues(t, 1, hook.calls.Load(), "once get trips abuseState, SetNX and Set must not hit Redis")

	// Second call hits local memory cache immediately with zero Redis calls.
	res2, err := svc.cache.do(ctx, "openrails:metrics:test:k1", func(context.Context) (*Result, error) {
		computed++
		return nil, errors.New("should be cached in memory")
	})
	require.NoError(t, err)
	require.NotNil(t, res2)
	require.Equal(t, 1, computed)
	require.EqualValues(t, 1, hook.calls.Load())
}

func TestResultCacheIgnoresCanceledCallerContext(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	hook := &slowOrErrorRedisHook{delay: time.Second}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: 0})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	abuse := abusestate.New(slog.New(slog.DiscardHandler), rdb)
	require.NoError(t, abuse.Probe(ctx))

	svc := &Service{}
	svc.Cache(rdb, func() time.Time { return now }, func() bool { return abuse.RedisErr() == nil }, abuse.ReportRedisErr)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, ok := svc.cache.get(canceled, "openrails:metrics:test:k2")
	require.False(t, ok)
	require.NoError(t, abuse.RedisErr(), "a canceled caller context must not mark Redis down")
}

func TestCacheTTLDirectVsBatchAndBooksExpiration(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC)
	mid := uuid.New()

	svc := &Service{}
	svc.Cache(nil, func() time.Time { return now }, nil, nil)

	mustPlan := func(q billing.QueryMetricsParams) *Plan {
		t.Helper()
		p, invalid := ValidateIn(&q, now, time.UTC)
		require.Nil(t, invalid, "%+v", invalid)
		return p
	}
	rng := &billing.MetricsRange{Last: "30d"}

	for _, name := range []string{"mrr", "mrr_movements", "cancellations", "members", "mrr_at_risk"} {
		p := mustPlan(billing.QueryMetricsParams{Measures: []string{name}, Range: rng})
		require.Equal(t, CacheTTL, svc.cacheTTL(p, mid, false), "%s direct TTL", name)
		require.Equal(t, CacheTTL, svc.cacheTTL(p, mid, true), "%s batch TTL", name)
	}
	for _, name := range []string{"cash", "payments", "authorization_rate", "card_testers", "processing_error_rate", "dunning_recovery_rate", "vamp_ratio"} {
		p := mustPlan(billing.QueryMetricsParams{Measures: []string{name}, Range: rng})
		require.Zero(t, svc.cacheTTL(p, mid, false), "%s stays uncached on direct Execute", name)
		require.Equal(t, BooksCacheTTL, svc.cacheTTL(p, mid, true), "%s uses BooksCacheTTL in Batch", name)
	}
	incPlan := mustPlan(billing.QueryMetricsParams{
		Measures: []string{"open_incidents"},
		By:       []string{"incident_group", "incident_type", "needs_person", "severity"},
		Range:    &billing.MetricsRange{Last: "1d"},
	})
	require.Zero(t, svc.cacheTTL(incPlan, mid, false), "open_incidents stays uncached on direct Execute")
	require.Zero(t, svc.cacheTTL(incPlan, mid, true), "open_incidents stays uncached in Batch so triage counts never skew")

	// Books entries expire after BooksCacheTTL while MRR entries stay fresh until CacheTTL.
	booksKey := cacheKey("billing", mid, mustPlan(billing.QueryMetricsParams{Measures: []string{"cash"}, Range: rng}))
	mrrKey := cacheKey("billing", mid, mustPlan(billing.QueryMetricsParams{Measures: []string{"mrr"}, Range: rng}))

	booksComputes, mrrComputes := 0, 0
	_, err := svc.cache.doTTL(ctx, booksKey, BooksCacheTTL, func(context.Context) (*Result, error) {
		booksComputes++
		return &Result{Rows: [][]any{{int64(100)}}}, nil
	})
	require.NoError(t, err)
	_, err = svc.cache.doTTL(ctx, mrrKey, CacheTTL, func(context.Context) (*Result, error) {
		mrrComputes++
		return &Result{Rows: [][]any{{int64(200)}}}, nil
	})
	require.NoError(t, err)

	// 1 minute later: both hit cache.
	now = now.Add(time.Minute)
	_, err = svc.cache.doTTL(ctx, booksKey, BooksCacheTTL, func(context.Context) (*Result, error) {
		booksComputes++
		return &Result{Rows: [][]any{{int64(101)}}}, nil
	})
	require.NoError(t, err)
	_, err = svc.cache.doTTL(ctx, mrrKey, CacheTTL, func(context.Context) (*Result, error) {
		mrrComputes++
		return &Result{Rows: [][]any{{int64(201)}}}, nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, booksComputes)
	require.Equal(t, 1, mrrComputes)

	// Past BooksCacheTTL (2m total): books recomputes, MRR still hits cache.
	now = now.Add(time.Minute)
	_, err = svc.cache.doTTL(ctx, booksKey, BooksCacheTTL, func(context.Context) (*Result, error) {
		booksComputes++
		return &Result{Rows: [][]any{{int64(102)}}}, nil
	})
	require.NoError(t, err)
	_, err = svc.cache.doTTL(ctx, mrrKey, CacheTTL, func(context.Context) (*Result, error) {
		mrrComputes++
		return &Result{Rows: [][]any{{int64(202)}}}, nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, booksComputes)
	require.Equal(t, 1, mrrComputes)

	// cutAt plans keep a stable cache key across changing AsOf instants.
	cutAt := time.Date(2026, 12, 10, 23, 55, 16, 860054000, time.UTC)
	p1, invalid := ValidateIn(&billing.QueryMetricsParams{Measures: []string{"cash"}, Range: rng}, now, time.UTC)
	require.Nil(t, invalid)
	p2, invalid := ValidateIn(&billing.QueryMetricsParams{Measures: []string{"cash"}, Range: rng}, now.Add(30*time.Second), time.UTC)
	require.Nil(t, invalid)
	require.Equal(t, cacheKey("billing", mid, p1.cutAt(cutAt)), cacheKey("billing", mid, p2.cutAt(cutAt)))
}

func TestCacheKeyHourWindowsShareAKeyWithinTheirLength(t *testing.T) {
	now := time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC)
	mid := uuid.New()
	key := func(rng billing.MetricsRange, at time.Time) string {
		t.Helper()
		p, invalid := ValidateIn(&billing.QueryMetricsParams{Measures: []string{"cash"}, Range: &rng}, at, time.UTC)
		require.Nil(t, invalid, "%+v", invalid)
		return cacheKey("billing", mid, p)
	}
	last24 := key(billing.MetricsRange{Last: "24h"}, now)
	require.Equal(t, last24, key(billing.MetricsRange{Last: "24h"}, now.Add(time.Second)), "the same hour window asked a second later shares the key")
	require.Equal(t, last24, key(billing.MetricsRange{Last: "PT24H"}, now.Add(time.Second)), "24h and PT24H are one window")
	require.NotEqual(t, last24, key(billing.MetricsRange{Last: "25h"}, now), "another length is another key")
	require.NotEqual(t, last24, key(billing.MetricsRange{Next: "24h"}, now), "next is never last")
	require.Equal(t, key(billing.MetricsRange{Next: "24h"}, now), key(billing.MetricsRange{Next: "24h"}, now.Add(time.Minute)))
	day := key(billing.MetricsRange{Last: "30d"}, now)
	require.Equal(t, day, key(billing.MetricsRange{Last: "30d"}, now.Add(time.Second)), "a day window keeps its key within the day")
	require.NotEqual(t, day, key(billing.MetricsRange{Last: "30d"}, now.Add(24*time.Hour)), "a day window still keys by its days")

	p, invalid := ValidateIn(&billing.QueryMetricsParams{Measures: []string{"cash"}, Range: &billing.MetricsRange{Last: "24h"}}, now, time.UTC)
	require.Nil(t, invalid)
	require.NotEqual(t, cacheKey("billing", mid, p), cacheKey("billing", mid, p.cutAt(now.Add(-time.Hour))), "a cut plan keys by its own span")
}
