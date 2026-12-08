package metrics

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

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
