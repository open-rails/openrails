package abusestate

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestAllRedisKeysHaveOpenRailsPrefix(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	s, hook := newFakeRedisStore(t, func() time.Time { return now })
	require.NoError(t, s.Probe(ctx))

	s.Count(ctx, "rl:purchase:ip:abc", 1, time.Minute)
	s.CountAt(ctx, "rl:purchase:ip:abc", -1, time.Minute, now)
	require.NoError(t, s.ResetCounts(ctx, time.Minute, "rl:purchase:ip:abc"))
	s.Hold(ctx, "captcha:challenge:sub", time.Minute)
	_ = s.Held(ctx, "captcha:challenge:sub")
	require.NoError(t, s.Release(ctx, "captcha:challenge:sub"))
	_, _ = s.Claim(ctx, "ccbill:slot", now, now.Add(time.Minute))
	_, _ = s.Opens(ctx, "ccbill:slot", now)
	s.Reopen(ctx, "ccbill:slot")
	_, _ = s.Reserve(ctx, "nmi:pace", now, 100*time.Millisecond, time.Second)
	s.Defer(ctx, "nmi:pace", now, now.Add(time.Second))
	_ = s.Keep(ctx, "client_network_key:{m}:2026-12-07", []byte("secret"), time.Hour)
	_ = s.ClaimOnce(ctx, "invoice_card_decline:m:op", 24*time.Hour)
	s.Mark(ctx, now, Mark{Set: "card_attack:{m}:failures", Member: "f1", TTL: 24 * time.Hour, MaxMembers: 100})
	_ = s.Marked(ctx, now, "card_attack:{m}:failures")
	_ = s.HashAddress(ctx, "203.0.113.10")

	hook.mu.Lock()
	defer hook.mu.Unlock()
	require.NotEmpty(t, hook.keysSeen)
	for _, k := range hook.keysSeen {
		require.True(t, strings.HasPrefix(k, "openrails:"), "key %q missing openrails: prefix", k)
		require.NotContains(t, k, "203.0.113.10", "raw IP must not appear in Redis key %q", k)
	}
}

func TestMarkCapAndDecayInMemoryAndRedis(t *testing.T) {
	run := func(t *testing.T, makeStore func(*time.Time) (*Store, func() int)) {
		ctx := t.Context()
		now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
		s, setSize := makeStore(&now)

		// Flood 250 failures with cap 100 at t=0.
		for i := range 250 {
			s.Mark(ctx, now, Mark{Set: "card_attack:{m}:failures", Member: "m-" + time.Duration(i).String(), TTL: 24 * time.Hour, MaxMembers: 100})
		}
		require.Equal(t, []int64{100}, s.Marked(ctx, now, "card_attack:{m}:failures"))
		if setSize != nil {
			require.Equal(t, 100, setSize(), "underlying Redis ZSet must stay capped at MaxMembers")
		}

		// Add 1 more failure at t=+12h: replaces 1 oldest entry; total remains 100.
		now = now.Add(12 * time.Hour)
		s.Mark(ctx, now, Mark{Set: "card_attack:{m}:failures", Member: "late", TTL: 24 * time.Hour, MaxMembers: 100})
		require.Equal(t, []int64{100}, s.Marked(ctx, now, "card_attack:{m}:failures"))

		// At t=+24h+1s, all t=0 entries expire, leaving only the t=+12h entry (count = 1).
		now = now.Add(12*time.Hour + time.Second)
		require.Equal(t, []int64{1}, s.Marked(ctx, now, "card_attack:{m}:failures"))
	}

	t.Run("memory", func(t *testing.T) {
		run(t, func(now *time.Time) (*Store, func() int) {
			s := New(slog.New(slog.DiscardHandler), nil)
			s.SetClock(func() time.Time { return *now })
			return s, nil
		})
	})

	t.Run("redis", func(t *testing.T) {
		run(t, func(now *time.Time) (*Store, func() int) {
			s, hook := newFakeRedisStore(t, func() time.Time { return *now })
			require.NoError(t, s.Probe(t.Context()))
			return s, func() int {
				hook.mu.Lock()
				defer hook.mu.Unlock()
				return len(hook.sets["openrails:card_attack:{m}:failures"])
			}
		})
	})
}

func TestClaimOnceAcrossUTCMidnight(t *testing.T) {
	run := func(t *testing.T, makeStore func(*time.Time) *Store) {
		ctx := t.Context()
		now := time.Date(2026, 12, 7, 23, 59, 59, 0, time.UTC)
		s := makeStore(&now)

		require.True(t, s.ClaimOnce(ctx, "invoice_card_decline:m:op1", 24*time.Hour))
		// 2 seconds later across UTC midnight: still deduplicated.
		now = now.Add(2 * time.Second)
		require.False(t, s.ClaimOnce(ctx, "invoice_card_decline:m:op1", 24*time.Hour))
		// After 24h TTL expires: claimable again.
		now = now.Add(24 * time.Hour)
		require.True(t, s.ClaimOnce(ctx, "invoice_card_decline:m:op1", 24*time.Hour))
	}

	t.Run("memory", func(t *testing.T) {
		run(t, func(now *time.Time) *Store {
			s := New(slog.New(slog.DiscardHandler), nil)
			s.SetClock(func() time.Time { return *now })
			return s
		})
	})

	t.Run("redis", func(t *testing.T) {
		run(t, func(now *time.Time) *Store {
			s, _ := newFakeRedisStore(t, func() time.Time { return *now })
			require.NoError(t, s.Probe(t.Context()))
			return s
		})
	})
}

func TestCountAtHourBoundaryRollbackAndClamp(t *testing.T) {
	run := func(t *testing.T, makeStore func(*time.Time) *Store) {
		ctx := t.Context()
		now := time.Date(2026, 12, 7, 12, 59, 59, 0, time.UTC)
		s := makeStore(&now)

		at := s.Now()
		c, _ := s.CountAt(ctx, "customer_message:m:c", 1, time.Hour, at)
		require.EqualValues(t, 1, c)

		// Clock advances into next hour before rollback fires.
		now = now.Add(2 * time.Second) // 13:00:01
		c, left := s.CountAt(ctx, "customer_message:m:c", -1, time.Hour, at)
		require.EqualValues(t, 0, c)
		require.Zero(t, left)

		// Next hour's window must start clean at 1, never 0 (from a -1 write).
		nextAt := s.Now()
		c, _ = s.CountAt(ctx, "customer_message:m:c", 1, time.Hour, nextAt)
		require.EqualValues(t, 1, c)

		// Rolling back more than counted in the same hour clamps at 0.
		c, _ = s.CountAt(ctx, "customer_message:m:c", -5, time.Hour, nextAt)
		require.EqualValues(t, 0, c)
		c, _ = s.CountAt(ctx, "customer_message:m:c", 1, time.Hour, nextAt)
		require.EqualValues(t, 1, c)
	}

	t.Run("memory", func(t *testing.T) {
		run(t, func(now *time.Time) *Store {
			s := New(slog.New(slog.DiscardHandler), nil)
			s.SetClock(func() time.Time { return *now })
			return s
		})
	})

	t.Run("redis", func(t *testing.T) {
		run(t, func(now *time.Time) *Store {
			s, _ := newFakeRedisStore(t, func() time.Time { return *now })
			require.NoError(t, s.Probe(t.Context()))
			return s
		})
	})
}

func TestHashAddressCachesKeyAndHidesRawIP(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	s, hook := newFakeRedisStore(t, func() time.Time { return now })
	require.NoError(t, s.Probe(ctx))

	require.Equal(t, "unknown", s.HashAddress(ctx, ""))
	require.Equal(t, "unknown", s.HashAddress(ctx, "   "))

	h1 := s.HashAddress(ctx, "203.0.113.10")
	h2 := s.HashAddress(ctx, "203.0.113.10")
	h3 := s.HashAddress(ctx, "203.0.113.11")
	require.Equal(t, h1, h2)
	require.NotEqual(t, h1, h3)
	require.NotContains(t, h1, "203.0.113.10")

	hook.mu.Lock()
	evals := hook.evals
	hook.mu.Unlock()
	require.Equal(t, 1, evals, "address HMAC key should be cached in memory for 1 minute")
}

func TestReportRedisErrTripsHealthState(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	s, _ := newFakeRedisStore(t, func() time.Time { return now })
	require.NoError(t, s.Probe(ctx))
	require.NoError(t, s.RedisErr())

	// redis.Nil and canceled contexts must not trip health state.
	s.ReportRedisErr(ctx, redis.Nil)
	require.NoError(t, s.RedisErr())

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	s.ReportRedisErr(canceled, errors.New("boom"))
	require.NoError(t, s.RedisErr())

	// An operational Redis error on a live context trips health state immediately.
	s.ReportRedisErr(ctx, errors.New("i/o timeout"))
	require.Error(t, s.RedisErr())
}
