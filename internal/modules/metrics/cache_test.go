package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestReportCacheDuringRedisOutage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		redisUp   func() bool
		usesRedis bool
	}{
		{name: "known outage", redisUp: func() bool { return false }},
		{name: "Redis misses and refuses the write", redisUp: func() bool { return true }, usesRedis: true},
		{name: "nil redisUp assumes Redis is available", redisUp: nil, usesRedis: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rdb := &reportCacheRedis{err: errors.New("Redis unavailable")}
			now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
			var service Service
			service.Cache(rdb, func() time.Time { return now }, tc.redisUp)
			ctx := t.Context()
			const key = "test-report"
			queries := 0
			count := json.Number("9007199254740993")
			compute := func(context.Context) (*Result, error) {
				queries++
				return &Result{Rows: [][]any{{count}}}, nil
			}

			_, err := service.cache.do(ctx, key, compute)
			require.NoError(t, err)
			cached, err := service.cache.do(ctx, key, compute)
			require.NoError(t, err)
			require.Equal(t, [][]any{{count}}, cached.Rows)
			require.Equal(t, 1, queries)
			if tc.usesRedis {
				require.Positive(t, rdb.reads)
				require.Equal(t, 1, rdb.writes)
			} else {
				require.Zero(t, rdb.reads+rdb.claims+rdb.writes)
			}

			now = now.Add(CacheTTL)
			_, err = service.cache.do(ctx, key, compute)
			require.NoError(t, err)
			require.Equal(t, 2, queries)
		})
	}
}

type reportCacheRedis struct {
	redis.UniversalClient
	err                   error
	reads, claims, writes int
}

func (r *reportCacheRedis) Get(context.Context, string) *redis.StringCmd {
	r.reads++
	return redis.NewStringResult("", redis.Nil)
}

func (r *reportCacheRedis) SetNX(context.Context, string, any, time.Duration) *redis.BoolCmd {
	r.claims++
	return redis.NewBoolResult(false, r.err)
}

func (r *reportCacheRedis) Set(context.Context, string, any, time.Duration) *redis.StatusCmd {
	r.writes++
	return redis.NewStatusResult("", r.err)
}
