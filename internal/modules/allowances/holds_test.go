package allowances

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
)

type admissionRoundTripHook struct {
	pipelines atomic.Int64
	lastSkip  string
	oldest    int64
}

func (h *admissionRoundTripHook) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no dial") }
}

func (h *admissionRoundTripHook) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(context.Context, redis.Cmder) error { return nil }
}

func (h *admissionRoundTripHook) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		h.pipelines.Add(1)
		for _, cmd := range cmds {
			c, ok := cmd.(*redis.Cmd)
			if !ok {
				continue
			}
			args := cmd.Args()
			numKeys := 0
			if n, ok := args[2].(int); ok {
				numKeys = n
			}
			// args: [evalsha, sha, numkeys, key1..keyN, except, nowMS, skipHolds, ...]
			skipIdx := 3 + numKeys + 2
			if len(args) > skipIdx {
				h.lastSkip = fmt.Sprint(args[skipIdx])
			}
			reply := []any{int64(0)}
			for range max(numKeys-1, 0) {
				reply = append(reply, int64(4), h.oldest)
			}
			c.SetVal(reply)
		}
		return nil
	}
}

func TestStandingsBatchesThrottleReadsAndReusesOldest(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	oldest := now.Add(-10 * time.Second).Unix()

	hook := &admissionRoundTripHook{oldest: oldest}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: 0})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	store := admissionstate.New(rdb)
	mid, cid := uuid.New(), uuid.New()
	defs := []Definition{
		{Key: "roll-a", Meter: "api", Unit: "api", Amount: 10, Overage: catalog.OverageRefuse, UsagePeriod: catalog.UsagePeriod{Interval: "1 minute", Kind: catalog.PeriodRolling}},
		{Key: "rate-a", Meter: "api", Unit: "api", Amount: 20, Overage: catalog.OverageRefuse, UsagePeriod: catalog.UsagePeriod{Interval: "1 minute", Kind: catalog.PeriodRate}},
		{Key: "fix-a", Meter: "api", Unit: "api", Amount: 30, Overage: catalog.OverageRefuse, UsagePeriod: catalog.UsagePeriod{Interval: "1 hour", Kind: catalog.PeriodFixed}},
	}
	ent := &Entitled{Entitlements: map[string]bool{}}

	// Without pre-read Holds/Levels: Customer.Standings issues ONE single Redis
	// round-trip for holds + all 3 throttles, and reuses Oldest for ResetsAt.
	cust := Customer{
		MerchantID: mid,
		CustomerID: cid,
		Now:        now,
		Admission:  store,
		Entitled:   ent,
	}
	lines, err := cust.Standings(ctx, defs)
	require.NoError(t, err)
	require.Len(t, lines, 3)
	require.EqualValues(t, 1, hook.pipelines.Load(), "Standings must batch holds + all throttles + rolling Oldest into 1 round-trip")
	for _, l := range lines {
		require.EqualValues(t, 4, l.Used)
		if l.Allowance == "roll-a" {
			require.NotNil(t, l.ResetsAt)
			wantReset := time.Unix(oldest, 0).UTC().Add(BucketWidth(60) + 60*time.Second)
			require.True(t, l.ResetsAt.Equal(wantReset))
		}
	}

	// With pre-populated Holds and Levels (as usagestreams does): ZERO Redis round-trips!
	hook.pipelines.Store(0)
	throttles, caps := ResolveThrottles(defs, cid, *ent, nil)
	preLevels := map[LevelKey]admissionstate.Level{}
	oldestTime := time.Unix(oldest, 0).UTC()
	for i, th := range throttles {
		preLevels[LevelKey{Throttle: th, Capacity: caps[i]}] = admissionstate.Level{Used: 4, Oldest: &oldestTime}
	}
	custPre := Customer{
		MerchantID: mid,
		CustomerID: cid,
		Now:        now,
		Admission:  store,
		Entitled:   ent,
		Holds:      map[string]int64{},
		Levels:     preLevels,
	}
	lines2, err := custPre.Standings(ctx, defs)
	require.NoError(t, err)
	require.Len(t, lines2, 3)
	require.Zero(t, hook.pipelines.Load(), "pre-read Holds+Levels must make zero additional Redis round-trips")

	// Direct Holder.Standing sets SkipHolds=true and populates Oldest so ResetsAt makes zero extra calls.
	hook.pipelines.Store(0)
	h := Holder{MerchantID: mid, CustomerID: cid, Now: now, Admission: store}
	claim := Claim{Key: "roll-a", Meter: "api", Unit: "api", UsagePeriod: catalog.UsagePeriod{Interval: "1 minute", Kind: catalog.PeriodRolling}, Capacity: 10}
	st, err := h.Standing(ctx, claim)
	require.NoError(t, err)
	require.EqualValues(t, 1, hook.pipelines.Load())
	require.Equal(t, "1", hook.lastSkip, "Holder.level must set SkipHolds=true")
	require.NotNil(t, st.Oldest)
	resetAt := h.ResetsAt(ctx, claim, st)
	require.NotNil(t, resetAt)
	require.EqualValues(t, 1, hook.pipelines.Load(), "ResetsAt must reuse Standing.Oldest without a second Redis EVALSHA")
}
