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

	mu     sync.Mutex
	counts map[string]int64
	holds  map[string]time.Time
	slots  map[string]int64
	values map[string][]byte
	sets   map[string]map[string]float64
	now    func() time.Time
}

func newFakeRedisHook(now func() time.Time) *fakeRedisHook {
	return &fakeRedisHook{
		counts: map[string]int64{},
		holds:  map[string]time.Time{},
		slots:  map[string]int64{},
		values: map[string][]byte{},
		sets:   map[string]map[string]float64{},
		now:    now,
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
		val := fmt.Sprint(args[2])
		if bcmd, ok := cmd.(*redis.BoolCmd); ok {
			// SetNX sends SET key val EX/PX ttl NX as a BoolCmd.
			if _, exists := h.counts[key]; !exists {
				h.counts[key] = 0
				bcmd.SetVal(true)
			} else {
				bcmd.SetVal(false)
			}
			return nil
		}
		if len(args) >= 5 {
			var ttl time.Duration
			switch strings.ToLower(fmt.Sprint(args[3])) {
			case "px":
				ms, _ := strconv.ParseInt(fmt.Sprint(args[4]), 10, 64)
				ttl = time.Duration(ms) * time.Millisecond
			case "ex":
				sec, _ := strconv.ParseInt(fmt.Sprint(args[4]), 10, 64)
				ttl = time.Duration(sec) * time.Second
			}
			if val == "1" {
				h.holds[key] = h.now().Add(ttl)
			}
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
		if exp, ok := h.holds[key]; ok && exp.After(h.now()) {
			cmd.(*redis.DurationCmd).SetVal(exp.Sub(h.now()))
		} else {
			cmd.(*redis.DurationCmd).SetVal(-2)
		}
	case "get":
		key := fmt.Sprint(args[1])
		if v, ok := h.slots[key]; ok {
			cmd.(*redis.StringCmd).SetVal(strconv.FormatInt(v, 10))
		} else {
			cmd.(*redis.StringCmd).SetErr(redis.Nil)
			return redis.Nil
		}
	case "getdel":
		key := fmt.Sprint(args[1])
		if v, ok := h.values[key]; ok {
			delete(h.values, key)
			cmd.(*redis.StringCmd).SetVal(string(v))
		} else {
			cmd.(*redis.StringCmd).SetErr(redis.Nil)
			return redis.Nil
		}
	case "del":
		for _, a := range args[1:] {
			k := fmt.Sprint(a)
			delete(h.counts, k)
			delete(h.holds, k)
			delete(h.slots, k)
			delete(h.values, k)
			delete(h.sets, k)
		}
		cmd.(*redis.IntCmd).SetVal(1)
	case "setnx":
		key := fmt.Sprint(args[1])
		if _, ok := h.counts[key]; !ok {
			h.counts[key] = 0
			cmd.(*redis.BoolCmd).SetVal(true)
		} else {
			cmd.(*redis.BoolCmd).SetVal(false)
		}
	case "incrby":
		key := fmt.Sprint(args[1])
		n, _ := strconv.ParseInt(fmt.Sprint(args[2]), 10, 64)
		h.counts[key] += n
		cmd.(*redis.IntCmd).SetVal(h.counts[key])
	case "zadd":
		set := fmt.Sprint(args[1])
		score, _ := strconv.ParseFloat(fmt.Sprint(args[2]), 64)
		member := fmt.Sprint(args[3])
		if h.sets[set] == nil {
			h.sets[set] = map[string]float64{}
		}
		h.sets[set][member] = score
		cmd.(*redis.IntCmd).SetVal(1)
	case "zremrangebyscore":
		set := fmt.Sprint(args[1])
		maxScore, _ := strconv.ParseFloat(fmt.Sprint(args[3]), 64)
		for m, sc := range h.sets[set] {
			if sc <= maxScore {
				delete(h.sets[set], m)
			}
		}
		cmd.(*redis.IntCmd).SetVal(0)
	case "pexpire":
		cmd.(*redis.BoolCmd).SetVal(true)
	case "zcount":
		set := fmt.Sprint(args[1])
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
		val := fmt.Sprint(args[4])
		h.values[key] = []byte(val)
		cmd.(*redis.Cmd).SetVal(val)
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

	podA.Put(ctx, "challenge:tok", []byte("local-only"), time.Hour)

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
	_, took := podA.Take(ctx, "challenge:tok")
	require.False(t, took, "stale local value must not be returned after Redis recovery")

	// Even if Redis goes down a second time, the cleared local fallback tables
	// must NOT resurrect the first outage's entries.
	hook.down.Store(true)
	require.Error(t, podA.Probe(ctx))
	require.Zero(t, podA.Held(ctx, "lockout:alice"))
	require.Equal(t, []int64{0}, podA.Marked(ctx, now, "card:burst"))
	_, took = podA.Take(ctx, "challenge:tok")
	require.False(t, took)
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
				s.Put(ctx, "val:"+key, []byte("x"), time.Minute)
				_, _ = s.Take(ctx, "val:"+key)
			}
		}(g)
	}
	wg.Wait()
}
