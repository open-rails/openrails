//go:build integration

package abusestate

import (
	"context"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestRedisLuaScriptsAndNamespacePrefix(t *testing.T) {
	url := os.Getenv("OPENRAILS_CRITICAL_REDIS_URL")
	if url == "" {
		t.Fatal("OPENRAILS_CRITICAL_REDIS_URL must name a disposable Redis")
	}
	opts, err := redis.ParseURL(url)
	require.NoError(t, err)
	rdb := redis.NewClient(opts)
	tag := "itest:" + uuid.NewString()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		iter := rdb.Scan(ctx, 0, keyPrefix+"*"+tag+"*", 1000).Iterator()
		for iter.Next(ctx) {
			rdb.Del(ctx, iter.Val())
		}
		_ = rdb.Close()
	})

	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	s := New(slog.New(slog.DiscardHandler), rdb)
	s.SetClock(func() time.Time { return now })
	require.NoError(t, s.Probe(ctx))

	// Atomic Lua Mark with MaxMembers cap and guaranteed TTL.
	setKey := "card_attack:{" + tag + "}:failures"
	for i := range 25 {
		s.Mark(ctx, now, Mark{Set: setKey, Member: "m-" + strconv.Itoa(i), TTL: 24 * time.Hour, MaxMembers: 10})
	}
	require.Zero(t, s.Fallbacks(), "Lua markMember must run without Redis errors")
	require.Equal(t, []int64{10}, s.Marked(ctx, now, setKey))
	require.EqualValues(t, 10, rdb.ZCard(ctx, redisKey(setKey)).Val(), "ZSet must be capped at MaxMembers in Redis")
	require.Greater(t, rdb.PTTL(ctx, redisKey(setKey)).Val(), 23*time.Hour, "ZSet must always have a positive TTL")
	require.EqualValues(t, 0, rdb.Exists(ctx, setKey).Val(), "unprefixed key must not exist in Redis")

	// Atomic ClaimOnce via SET NX EX.
	onceKey := "invoice_card_decline:" + tag
	require.True(t, s.ClaimOnce(ctx, onceKey, time.Hour))
	require.False(t, s.ClaimOnce(ctx, onceKey, time.Hour))
	require.EqualValues(t, 1, rdb.Exists(ctx, redisKey(onceKey)).Val())

	// CountAt + Lua decrCount clamps at 0 and deletes key rather than going negative.
	cntKey := "customer_message:" + tag
	c, _ := s.CountAt(ctx, cntKey, 2, time.Hour, now)
	require.EqualValues(t, 2, c)
	c, _ = s.CountAt(ctx, cntKey, -1, time.Hour, now)
	require.EqualValues(t, 1, c)
	c, _ = s.CountAt(ctx, cntKey, -5, time.Hour, now)
	require.EqualValues(t, 0, c)
	require.Zero(t, s.Fallbacks(), "Lua decrCount must run without Redis errors")
	wk, _ := windowKey(cntKey, time.Hour, now)
	require.EqualValues(t, 0, rdb.Exists(ctx, redisKey(wk)).Val(), "zeroed counter key must be deleted")

	// Verify every key created for this test has the openrails: prefix.
	iter := rdb.Scan(ctx, 0, "*"+tag+"*", 1000).Iterator()
	found := 0
	for iter.Next(ctx) {
		found++
		require.True(t, strings.HasPrefix(iter.Val(), keyPrefix), "key %q missing %q prefix", iter.Val(), keyPrefix)
	}
	require.NoError(t, iter.Err())
	require.Greater(t, found, 0)
}
