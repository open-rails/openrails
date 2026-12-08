package abusestate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// fakeRedisHook backs a go-redis client entirely in memory with a switchable
// outage flag, so unit and -race tests can simulate Redis blips and multi-pod
// clears without external sockets.
type fakeRedisHook struct {
	down atomic.Bool

	mu       sync.Mutex
	counts   map[string]int64
	holds    map[string]time.Time
	slots    map[string]int64
	values   map[string][]byte
	sets     map[string]map[string]float64
	setTTLs  map[string]time.Duration
	keysSeen []string
	evals    int
	now      func() time.Time
}

func newFakeRedisHook(now func() time.Time) *fakeRedisHook {
	return &fakeRedisHook{
		counts:  map[string]int64{},
		holds:   map[string]time.Time{},
		slots:   map[string]int64{},
		values:  map[string][]byte{},
		sets:    map[string]map[string]float64{},
		setTTLs: map[string]time.Duration{},
		now:     now,
	}
}

func (h *fakeRedisHook) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("fake redis never dials")
	}
}

func (h *fakeRedisHook) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		if h.down.Load() {
			err := errors.New("redis unreachable")
			cmd.SetErr(err)
			return err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.exec(cmd)
	}
}

func (h *fakeRedisHook) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		if h.down.Load() {
			err := errors.New("redis unreachable")
			for _, cmd := range cmds {
				cmd.SetErr(err)
			}
			return err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		var firstErr error
		for _, cmd := range cmds {
			if err := h.exec(cmd); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}
}

func (h *fakeRedisHook) exec(cmd redis.Cmder) error {
	name := strings.ToLower(cmd.Name())
	args := cmd.Args()
	switch name {
	case "ping":
		cmd.(*redis.StatusCmd).SetVal("PONG")
	case "set":
		key := fmt.Sprint(args[1])
		h.keysSeen = append(h.keysSeen, key)
		val := fmt.Sprint(args[2])
		var ttl time.Duration
		if len(args) >= 5 {
			switch strings.ToLower(fmt.Sprint(args[3])) {
			case "px":
				ms, _ := strconv.ParseInt(fmt.Sprint(args[4]), 10, 64)
				ttl = time.Duration(ms) * time.Millisecond
			case "ex":
				sec, _ := strconv.ParseInt(fmt.Sprint(args[4]), 10, 64)
				ttl = time.Duration(sec) * time.Second
			}
		}
		if bcmd, ok := cmd.(*redis.BoolCmd); ok {
			// SetNX sends SET key val EX/PX ttl NX as a BoolCmd.
			if val == "1" {
				if exp, exists := h.holds[key]; exists && exp.After(h.now()) {
					bcmd.SetVal(false)
					return nil
				}
				h.holds[key] = h.now().Add(ttl)
				bcmd.SetVal(true)
				return nil
			}
			if _, exists := h.counts[key]; !exists {
				h.counts[key] = 0
				bcmd.SetVal(true)
			} else {
				bcmd.SetVal(false)
			}
			return nil
		}
		if ttl > 0 && val == "1" {
			h.holds[key] = h.now().Add(ttl)
		}
		switch v := args[2].(type) {
		case []byte:
			h.values[key] = append([]byte(nil), v...)
		default:
			h.values[key] = []byte(val)
		}
		cmd.(*redis.StatusCmd).SetVal("OK")
	case "pttl":
		key := fmt.Sprint(args[1])
		h.keysSeen = append(h.keysSeen, key)
		if exp, ok := h.holds[key]; ok && exp.After(h.now()) {
			cmd.(*redis.DurationCmd).SetVal(exp.Sub(h.now()))
		} else {
			cmd.(*redis.DurationCmd).SetVal(-2)
		}
	case "get":
		key := fmt.Sprint(args[1])
		h.keysSeen = append(h.keysSeen, key)
		if v, ok := h.slots[key]; ok {
			cmd.(*redis.StringCmd).SetVal(strconv.FormatInt(v, 10))
		} else {
			cmd.(*redis.StringCmd).SetErr(redis.Nil)
			return redis.Nil
		}
	case "del":
		for _, a := range args[1:] {
			k := fmt.Sprint(a)
			h.keysSeen = append(h.keysSeen, k)
			delete(h.counts, k)
			delete(h.holds, k)
			delete(h.slots, k)
			delete(h.values, k)
			delete(h.sets, k)
			delete(h.setTTLs, k)
		}
		cmd.(*redis.IntCmd).SetVal(1)
	case "setnx":
		key := fmt.Sprint(args[1])
		h.keysSeen = append(h.keysSeen, key)
		if _, ok := h.counts[key]; !ok {
			h.counts[key] = 0
			cmd.(*redis.BoolCmd).SetVal(true)
		} else {
			cmd.(*redis.BoolCmd).SetVal(false)
		}
	case "incrby":
		key := fmt.Sprint(args[1])
		h.keysSeen = append(h.keysSeen, key)
		n, _ := strconv.ParseInt(fmt.Sprint(args[2]), 10, 64)
		h.counts[key] += n
		cmd.(*redis.IntCmd).SetVal(h.counts[key])
	case "zcount":
		set := fmt.Sprint(args[1])
		h.keysSeen = append(h.keysSeen, set)
		minRaw := strings.TrimPrefix(fmt.Sprint(args[2]), "(")
		minScore, _ := strconv.ParseFloat(minRaw, 64)
		var n int64
		for _, sc := range h.sets[set] {
			if sc > minScore {
				n++
			}
		}
		cmd.(*redis.IntCmd).SetVal(n)
	case "evalsha", "eval":
		return h.execScript(cmd)
	}
	return nil
}

func (h *fakeRedisHook) execScript(cmd redis.Cmder) error {
	args := cmd.Args()
	// args: [evalsha, sha, numkeys, key, argv...]
	key := fmt.Sprint(args[3])
	h.keysSeen = append(h.keysSeen, key)
	h.evals++
	sha := fmt.Sprint(args[1])
	switch sha {
	case claimSlot.Hash():
		nowMS, _ := strconv.ParseInt(fmt.Sprint(args[4]), 10, 64)
		nextMS, _ := strconv.ParseInt(fmt.Sprint(args[5]), 10, 64)
		if held, ok := h.slots[key]; ok && held > nowMS {
			cmd.(*redis.Cmd).SetVal(held)
			return nil
		}
		h.slots[key] = nextMS
		cmd.(*redis.Cmd).SetVal(int64(0))
	case reserveSlot.Hash():
		nowMS, _ := strconv.ParseInt(fmt.Sprint(args[4]), 10, 64)
		atMS, _ := strconv.ParseInt(fmt.Sprint(args[5]), 10, 64)
		step, _ := strconv.ParseInt(fmt.Sprint(args[6]), 10, 64)
		ahead, _ := strconv.ParseInt(fmt.Sprint(args[7]), 10, 64)
		if held, ok := h.slots[key]; ok && held > atMS {
			atMS = held
		}
		if atMS-nowMS > ahead {
			cmd.(*redis.Cmd).SetVal([]any{atMS, int64(0)})
			return nil
		}
		h.slots[key] = atMS + step
		cmd.(*redis.Cmd).SetVal([]any{atMS, int64(1)})
	case deferSlot.Hash():
		untilMS, _ := strconv.ParseInt(fmt.Sprint(args[4]), 10, 64)
		if held, ok := h.slots[key]; ok && held >= untilMS {
			cmd.(*redis.Cmd).SetVal(int64(0))
			return nil
		}
		h.slots[key] = untilMS
		cmd.(*redis.Cmd).SetVal(int64(1))
	case keepValue.Hash():
		if kept, ok := h.values[key]; ok {
			cmd.(*redis.Cmd).SetVal(string(kept))
			return nil
		}
		var val string
		if b, ok := args[4].([]byte); ok {
			val = string(b)
		} else {
			val = fmt.Sprint(args[4])
		}
		h.values[key] = []byte(val)
		cmd.(*redis.Cmd).SetVal(val)
	case decrCount.Hash():
		n, _ := strconv.ParseInt(fmt.Sprint(args[4]), 10, 64)
		cur, ok := h.counts[key]
		if !ok || cur <= 0 {
			cmd.(*redis.Cmd).SetVal(int64(0))
			return nil
		}
		next := cur - n
		if next <= 0 {
			delete(h.counts, key)
			cmd.(*redis.Cmd).SetVal(int64(0))
			return nil
		}
		h.counts[key] = next
		cmd.(*redis.Cmd).SetVal(next)
	case markMember.Hash():
		expireMS, _ := strconv.ParseFloat(fmt.Sprint(args[4]), 64)
		member := fmt.Sprint(args[5])
		nowMS, _ := strconv.ParseFloat(fmt.Sprint(args[6]), 64)
		ttlMS, _ := strconv.ParseInt(fmt.Sprint(args[7]), 10, 64)
		capN, _ := strconv.ParseInt(fmt.Sprint(args[8]), 10, 64)
		if h.sets[key] == nil {
			h.sets[key] = map[string]float64{}
		}
		h.sets[key][member] = expireMS
		for m, sc := range h.sets[key] {
			if sc <= nowMS {
				delete(h.sets[key], m)
			}
		}
		if capN > 0 {
			for int64(len(h.sets[key])) > capN {
				var oldestM string
				var oldestScore float64
				first := true
				for m, sc := range h.sets[key] {
					if first || sc < oldestScore {
						first, oldestM, oldestScore = false, m, sc
					}
				}
				delete(h.sets[key], oldestM)
			}
		}
		if ttl := time.Duration(ttlMS) * time.Millisecond; ttl > h.setTTLs[key] {
			h.setTTLs[key] = ttl
		}
		cmd.(*redis.Cmd).SetVal(int64(1))
	default:
		return fmt.Errorf("unexpected script %s", sha)
	}
	return nil
}

func newFakeRedisStore(t *testing.T, now func() time.Time) (*Store, *fakeRedisHook) {
	t.Helper()
	hook := newFakeRedisHook(now)
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: 0})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })
	s := New(slog.New(slog.DiscardHandler), rdb)
	s.SetClock(now)
	return s, hook
}

func TestRedisRecoveryClearsLocalFallbackTables(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	podA, hook := newFakeRedisStore(t, clock)

	// Start healthy so Redis is observed up.
	require.NoError(t, podA.Probe(ctx))

	// Brief Redis blip on Pod A: every fallback table records local entries.
	hook.down.Store(true)
	require.Error(t, podA.Probe(ctx))

	podA.Hold(ctx, "lockout:alice", 2*time.Hour)
	require.Greater(t, podA.Held(ctx, "lockout:alice"), time.Hour)

	c, _ := podA.Count(ctx, "rate:alice", 5, time.Hour)
	require.EqualValues(t, 5, c)

	_, ok := podA.Claim(ctx, "slot:ccbill", now, now.Add(time.Hour))
	require.True(t, ok)
	_, openHeld := podA.Opens(ctx, "slot:ccbill", now)
	require.True(t, openHeld)

	podA.Mark(ctx, now, Mark{Set: "card:burst", Member: "f1", TTL: 24 * time.Hour})
	require.Equal(t, []int64{1}, podA.Marked(ctx, now, "card:burst"))

	require.Equal(t, "local-only", string(podA.Keep(ctx, "kept:tok", []byte("local-only"), time.Hour)))
	require.True(t, podA.ClaimOnce(ctx, "once:tok", time.Hour))

	// Redis recovers on Pod A (while Pod B never had those local entries, or
	// executed Unlock / ResetCounts / Reopen in Redis).
	hook.down.Store(false)
	require.NoError(t, podA.Probe(ctx))

	// Authoritative Redis reads must not merge or retain stale local fallback entries.
	require.Zero(t, podA.Held(ctx, "lockout:alice"), "stale local hold must not survive Redis recovery")
	c, _ = podA.Count(ctx, "rate:alice", 1, time.Hour)
	require.EqualValues(t, 1, c, "stale local count must not add to Redis count")
	_, openHeld = podA.Opens(ctx, "slot:ccbill", now)
	require.False(t, openHeld, "stale local slot must not block after Redis recovery")
	_, ok = podA.Claim(ctx, "slot:ccbill", now, now.Add(time.Hour))
	require.True(t, ok, "slot must be claimable in Redis after recovery")
	_, ok = podA.Reserve(ctx, "slot:pace", now, 100*time.Millisecond, time.Second)
	require.True(t, ok)
	require.Equal(t, []int64{0}, podA.Marked(ctx, now, "card:burst"), "stale local mark must not add phantom count")
	require.Equal(t, "redis-value", string(podA.Keep(ctx, "kept:tok", []byte("redis-value"), time.Hour)), "stale local kept value must not survive Redis recovery")
	require.True(t, podA.ClaimOnce(ctx, "once:tok", time.Hour), "stale local ClaimOnce must not block after Redis recovery")

	// Even if Redis goes down a second time, the cleared local fallback tables
	// must NOT resurrect the first outage's entries.
	hook.down.Store(true)
	require.Error(t, podA.Probe(ctx))
	require.Zero(t, podA.Held(ctx, "lockout:alice"))
	require.Equal(t, []int64{0}, podA.Marked(ctx, now, "card:burst"))
	require.Equal(t, "fresh-local", string(podA.Keep(ctx, "kept:tok", []byte("fresh-local"), time.Hour)))
	require.True(t, podA.ClaimOnce(ctx, "once:tok", time.Hour))
	_, openHeld = podA.Opens(ctx, "slot:ccbill", now)
	require.False(t, openHeld)
}

func TestRedisRecoveryConcurrentRace(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	s, hook := newFakeRedisStore(t, func() time.Time { return now })
	require.NoError(t, s.Probe(ctx))

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 40 {
			hook.down.Store(i%2 == 0)
			_ = s.Probe(ctx)
			time.Sleep(time.Millisecond)
		}
		hook.down.Store(false)
		_ = s.Probe(ctx)
		close(stop)
	}()

	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := fmt.Sprintf("k-%d", id)
			for {
				select {
				case <-stop:
					return
				default:
				}
				s.Hold(ctx, key, time.Hour)
				_ = s.Held(ctx, key)
				_, _ = s.Count(ctx, key, 1, time.Minute)
				_, _ = s.Claim(ctx, "slot:"+key, now, now.Add(time.Minute))
				_, _ = s.Opens(ctx, "slot:"+key, now)
				_, _ = s.Reserve(ctx, "res:"+key, now, 10*time.Millisecond, time.Second)
				s.Mark(ctx, now, Mark{Set: "set:" + key, Member: "m", TTL: time.Hour})
				_ = s.Marked(ctx, now, "set:"+key)
				_ = s.Keep(ctx, "val:"+key, []byte("x"), time.Minute)
				_ = s.ClaimOnce(ctx, "once:"+key, time.Minute)
			}
		}(g)
	}
	wg.Wait()
}
