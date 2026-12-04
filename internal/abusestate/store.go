// Package abusestate keeps abuse state: rate-limit windows, admin lockouts,
// captcha challenges, card-testing declines and one-time challenges, and the
// request slots a provider paces (CCBill DataLink's hour per account, NMI's
// send schedule per account). It
// lives in Redis when one is configured, which
// every instance shares, and otherwise in this process's memory, which serves
// one instance only. A configured Redis that stops answering is left for
// memory until it answers again. Never PostgreSQL.
package abusestate

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-rails/openrails/internal/logx"
	"github.com/redis/go-redis/v9"
)

// tableLimit bounds each memory table; a full table drops the entry closest
// to expiry.
const tableLimit = 100_000

// errNotReached is a configured Redis before its first answer.
var errNotReached = errors.New("not reached yet")

// Store is one process's abuse state. Its methods never fail a request: what
// Redis cannot take, memory does.
type Store struct {
	rdb redis.UniversalClient
	now func() time.Time

	counts, holds, marks, values, slots *table

	mu       sync.Mutex
	observed bool
	err      error // the last Redis failure; nil while it answers
	down     atomic.Bool

	fallbacks atomic.Int64
	Log       *slog.Logger

	serving     chan struct{}
	servingOnce sync.Once
}

// New is the store over rdb; nil keeps everything in memory.
func New(logger *slog.Logger, rdb redis.UniversalClient) *Store {
	return &Store{
		rdb: rdb, now: time.Now,
		counts: newTable(tableLimit), holds: newTable(tableLimit), marks: newTable(tableLimit), values: newTable(tableLimit), slots: newTable(tableLimit),
		Log: logger, serving: make(chan struct{}),
	}
}

// MarkServing records that the process serves a route this store protects.
func (s *Store) MarkServing() { s.servingOnce.Do(func() { close(s.serving) }) }

// Serving is closed once the process served a route this store protects.
func (s *Store) Serving() <-chan struct{} { return s.serving }

// SetClock replaces the clock (tests).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// Count adds n to key's current window, a clock-aligned span of window, and
// returns the window's count and the time until it ends. What memory counted
// while Redis was down still counts once it answers again.
func (s *Store) Count(ctx context.Context, key string, n int64, window time.Duration) (int64, time.Duration) {
	now := s.now()
	k, end := windowKey(key, window, now)
	ttl := end.Sub(now)
	if s.redis() {
		pipe := s.rdb.TxPipeline()
		pipe.SetNX(ctx, k, 0, ttl)
		incr := pipe.IncrBy(ctx, k, n)
		_, err := pipe.Exec(ctx)
		if err == nil {
			return incr.Val() + s.counts.get(k, now), ttl
		}
		s.fail(ctx, err)
	}
	return s.counts.add(k, n, end, now), ttl
}

// ResetCounts ends keys' current windows of window.
func (s *Store) ResetCounts(ctx context.Context, window time.Duration, keys ...string) error {
	now := s.now()
	ks := make([]string, len(keys))
	for i, key := range keys {
		ks[i], _ = windowKey(key, window, now)
	}
	return s.release(ctx, s.counts, ks)
}

// Hold holds key for ttl: a lockout or a captcha challenge.
func (s *Store) Hold(ctx context.Context, key string, ttl time.Duration) {
	now := s.now()
	if s.redis() {
		err := s.rdb.Set(ctx, key, 1, ttl).Err()
		if err == nil {
			return
		}
		s.fail(ctx, err)
	}
	s.holds.set(key, now.Add(ttl), now)
}

// Held is how long key is still held; zero when it is not. A hold memory took
// while Redis was down still counts once it answers again.
func (s *Store) Held(ctx context.Context, key string) time.Duration {
	left := s.holds.left(key, s.now())
	if s.redis() {
		d, err := s.rdb.PTTL(ctx, key).Result()
		if err != nil {
			s.fail(ctx, err)
		} else if d > left {
			left = d
		}
	}
	return left
}

// Release ends keys' holds. Memory releases them at once; the error is a
// configured Redis that did not.
func (s *Store) Release(ctx context.Context, keys ...string) error {
	return s.release(ctx, s.holds, keys)
}

// claimSlot is Claim in Redis: the slot opens at the stored instant; one
// caller at a time takes an open one and stores when it opens again.
var claimSlot = redis.NewScript(`
local held = tonumber(redis.call('GET', KEYS[1]))
if held and held > tonumber(ARGV[1]) then return held end
redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
return 0`)

// Claim takes key's slot when it is open at now, the caller's clock, and
// keeps it until next; otherwise it answers when the slot opens. One caller
// takes a slot, across instances with Redis. A slot memory took while Redis
// was down still holds once it answers again. Slots keep whole milliseconds,
// next rounded up, so a slot never opens before next.
func (s *Store) Claim(ctx context.Context, key string, now, next time.Time) (time.Time, bool) {
	if ms := time.UnixMilli(next.UnixMilli()).UTC(); ms.Before(next) {
		next = ms.Add(time.Millisecond)
	}
	keep := max(2*next.Sub(now), time.Second) // the record outlives its slot; the instant decides
	if held, ok := s.slots.held(key, now.UnixMilli(), s.now()); ok {
		return time.UnixMilli(held).UTC(), false
	}
	if s.redis() {
		held, err := claimSlot.Run(ctx, s.rdb, []string{key}, now.UnixMilli(), next.UnixMilli(), keep.Milliseconds()).Int64()
		if err == nil {
			if held != 0 {
				return time.UnixMilli(held).UTC(), false
			}
			return next, true
		}
		s.fail(ctx, err)
	}
	if held, ok := s.slots.claim(key, now.UnixMilli(), next.UnixMilli(), s.now().Add(keep), s.now()); ok {
		return time.UnixMilli(held).UTC(), false
	}
	return next, true
}

// Opens answers when key's slot opens; ok=false when it is open at now, the
// caller's clock. A slot memory took while Redis was down still holds.
func (s *Store) Opens(ctx context.Context, key string, now time.Time) (time.Time, bool) {
	held, ok := s.slots.held(key, now.UnixMilli(), s.now())
	if s.redis() {
		v, err := s.rdb.Get(ctx, key).Int64()
		switch {
		case err == nil && v > now.UnixMilli() && v > held:
			held, ok = v, true
		case err != nil && !errors.Is(err, redis.Nil):
			s.fail(ctx, err)
		}
	}
	if !ok {
		return time.Time{}, false
	}
	return time.UnixMilli(held).UTC(), true
}

// Reopen opens key's slot at once. Memory opens it whatever Redis answers.
func (s *Store) Reopen(ctx context.Context, key string) {
	_ = s.release(ctx, s.slots, []string{key})
}

// reserveSlot is Reserve in Redis: the slot opens at the later of the stored
// instant and ARGV[2]; a caller it opens for within ARGV[4] of ARGV[1] takes
// it and stores it ARGV[3] later.
var reserveSlot = redis.NewScript(`
local now = tonumber(ARGV[1])
local at = tonumber(ARGV[2])
local held = tonumber(redis.call('GET', KEYS[1]))
if held and held > at then at = held end
if at - now > tonumber(ARGV[4]) then return {at, 0} end
local next = at + tonumber(ARGV[3])
redis.call('SET', KEYS[1], string.format('%d', next), 'PX', string.format('%d', math.max(2 * (next - now), 1000)))
return {at, 1}`)

// Reserve takes the first instant at or after now, the caller's clock, that
// key's slot is open, when it is at most ahead of now, and keeps the slot
// until spacing after it: requests a provider paces reserve their send
// instants in turn. Beyond ahead it reserves nothing and answers when the
// slot opens. Claim and Defer keep the same slots.
func (s *Store) Reserve(ctx context.Context, key string, now time.Time, spacing, ahead time.Duration) (time.Time, bool) {
	from := now.UnixMilli()
	if held, ok := s.slots.held(key, from, s.now()); ok {
		from = held
	}
	step, within := max(spacing.Milliseconds(), 1), max(ahead.Milliseconds(), 0)
	if s.redis() {
		got, err := reserveSlot.Run(ctx, s.rdb, []string{key}, now.UnixMilli(), from, step, within).Int64Slice()
		if err == nil && len(got) == 2 {
			return time.UnixMilli(got[0]).UTC(), got[1] == 1
		}
		if err == nil {
			err = errors.New("reserve: unexpected reply")
		}
		s.fail(ctx, err)
	}
	at, ok := s.slots.reserve(key, now.UnixMilli(), from, step, within, s.now())
	return time.UnixMilli(at).UTC(), ok
}

// deferSlot is Defer in Redis: the slot opens no earlier than ARGV[1].
var deferSlot = redis.NewScript(`
local held = tonumber(redis.call('GET', KEYS[1]))
if held and held >= tonumber(ARGV[1]) then return 0 end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
return 1`)

// Defer keeps key's slot shut until until, or longer if it is held longer:
// a provider asked its callers to wait. now is the caller's clock.
func (s *Store) Defer(ctx context.Context, key string, now, until time.Time) {
	ms := ceilMilli(until)
	keep := max(2*time.UnixMilli(ms).Sub(now), time.Second)
	if s.redis() {
		err := deferSlot.Run(ctx, s.rdb, []string{key}, ms, keep.Milliseconds()).Err()
		if err == nil {
			return
		}
		s.fail(ctx, err)
	}
	s.slots.extend(key, ms, s.now().Add(keep), s.now())
}

// ceilMilli is t in whole milliseconds, rounded up: a slot never opens early.
func ceilMilli(t time.Time) int64 {
	ms := t.UnixMilli()
	if t.After(time.UnixMilli(ms)) {
		ms++
	}
	return ms
}

// Put keeps value under key for ttl, until Take spends it.
func (s *Store) Put(ctx context.Context, key string, value []byte, ttl time.Duration) {
	now := s.now()
	if s.redis() {
		err := s.rdb.Set(ctx, key, value, ttl).Err()
		if err == nil {
			return
		}
		s.fail(ctx, err)
	}
	s.values.put(key, value, now.Add(ttl), now)
}

// keepValue is Keep in Redis: store ARGV[1] for ARGV[2] ms if KEYS[1] is absent,
// and always return the value held under KEYS[1] atomically.
var keepValue = redis.NewScript(`
local kept = redis.call('GET', KEYS[1])
if kept ~= false then return kept end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
return ARGV[1]`)

// Keep holds value under key for ttl unless key holds one, and returns the
// value key holds: every caller before its ttl ends reads the first one kept.
func (s *Store) Keep(ctx context.Context, key string, value []byte, ttl time.Duration) []byte {
	now := s.now()
	if s.redis() {
		px := max(ttl.Milliseconds(), 1)
		kept, err := keepValue.Run(ctx, s.rdb, []string{key}, value, px).Text()
		if err == nil {
			return []byte(kept)
		}
		s.fail(ctx, err)
	}
	return s.values.keep(key, value, now.Add(ttl), now)
}

// Take spends key's value: at most one caller gets it, before its ttl ends.
func (s *Store) Take(ctx context.Context, key string) ([]byte, bool) {
	if v, ok := s.values.take(key, s.now()); ok {
		return v, true
	}
	if s.redis() {
		v, err := s.rdb.GetDel(ctx, key).Bytes()
		switch {
		case err == nil:
			return v, true
		case !errors.Is(err, redis.Nil):
			s.fail(ctx, err)
		}
	}
	return nil, false
}

// A Mark puts Member in Set until TTL passes; marking it again restarts it.
type Mark struct {
	Set, Member string
	TTL         time.Duration
}

// Mark records marks at now, the caller's clock.
func (s *Store) Mark(ctx context.Context, now time.Time, marks ...Mark) {
	if s.redis() {
		pipe := s.rdb.Pipeline()
		for _, m := range marks {
			pipe.ZAdd(ctx, m.Set, redis.Z{Score: float64(now.Add(m.TTL).UnixMilli()), Member: m.Member})
			pipe.ZRemRangeByScore(ctx, m.Set, "-inf", strconv.FormatInt(now.UnixMilli(), 10))
			pipe.PExpire(ctx, m.Set, m.TTL)
		}
		_, err := pipe.Exec(ctx)
		if err == nil {
			return
		}
		s.fail(ctx, err)
	}
	for _, m := range marks {
		s.marks.mark(m.Set, m.Member, now.Add(m.TTL), now)
	}
}

// Marked is how many members each set holds at now, the caller's clock: in
// Redis, and in memory what was marked while Redis was down.
func (s *Store) Marked(ctx context.Context, now time.Time, sets ...string) []int64 {
	out := make([]int64, len(sets))
	for i, set := range sets {
		out[i] = int64(s.marks.members(set, now))
	}
	if s.redis() {
		pipe := s.rdb.Pipeline()
		live := "(" + strconv.FormatInt(now.UnixMilli(), 10)
		counts := make([]*redis.IntCmd, len(sets))
		for i, set := range sets {
			counts[i] = pipe.ZCount(ctx, set, live, "+inf")
		}
		if _, err := pipe.Exec(ctx); err != nil {
			s.fail(ctx, err)
			return out
		}
		for i, c := range counts {
			out[i] += c.Val()
		}
	}
	return out
}

func (s *Store) release(ctx context.Context, t *table, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	t.remove(keys)
	if s.rdb == nil {
		return nil
	}
	if s.down.Load() {
		return s.RedisErr()
	}
	// One DEL per key: a cluster refuses one that spans hash slots.
	pipe := s.rdb.Pipeline()
	for _, key := range keys {
		pipe.Del(ctx, key)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		s.fail(ctx, err)
		return err
	}
	return nil
}

// Probe asks Redis whether it answers and records the answer. Nothing to ask
// without Redis.
func (s *Store) Probe(ctx context.Context) error {
	if s.rdb == nil {
		return nil
	}
	err := s.rdb.Ping(ctx).Err()
	// A probe out of time is a Redis that does not answer; a canceled one is
	// shutdown.
	if errors.Is(ctx.Err(), context.Canceled) {
		return err
	}
	s.record(err)
	return err
}

// UsesRedis reports whether a Redis is configured.
func (s *Store) UsesRedis() bool { return s != nil && s.rdb != nil }

// RedisErr is why the configured Redis is not in use; nil while it answers.
func (s *Store) RedisErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.observed {
		return errNotReached
	}
	return s.err
}

// Fallbacks counts the operations memory took because the configured Redis
// did not answer.
func (s *Store) Fallbacks() int64 { return s.fallbacks.Load() }

// redis reports whether to ask Redis; false also counts a fallback.
func (s *Store) redis() bool {
	if s.rdb == nil {
		return false
	}
	if s.down.Load() {
		s.fallbacks.Add(1)
		return false
	}
	return true
}

// fail leaves Redis for memory until Probe hears it again. A request that
// ended is not Redis failing.
func (s *Store) fail(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	s.fallbacks.Add(1)
	s.record(err)
}

func (s *Store) record(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	first, wasUp := !s.observed, s.err == nil
	s.observed, s.err = true, err
	s.down.Store(err != nil)
	switch {
	case err != nil && (first || wasUp):
		s.Log.Error("redis: unreachable; abuse state is in this process's memory until it answers", logx.Err(err))
	case err == nil && !first && !wasUp:
		s.Log.Info("redis: reachable")
	}
}

// windowKey is key's window of window at now, and when it ends.
func windowKey(key string, window time.Duration, now time.Time) (string, time.Time) {
	seconds := max(int64(window/time.Second), 1)
	index := now.Unix() / seconds
	return key + ":" + strconv.FormatInt(seconds, 10) + ":" + strconv.FormatInt(index, 10), time.Unix((index+1)*seconds, 0)
}
