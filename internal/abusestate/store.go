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
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-rails/openrails/internal/logx"
	"github.com/redis/go-redis/v9"
)

// keyPrefix namespaces every key abusestate writes in Redis so OpenRails never
// collides with a host application sharing the same Redis database.
const keyPrefix = "openrails:"

func redisKey(key string) string { return keyPrefix + key }

// addressKeyTTL is the life of the fleet's rotating address HMAC key.
const addressKeyTTL = 7 * 24 * time.Hour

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

	probeMu  sync.Mutex
	addrMu   sync.Mutex
	addrMAC  []byte
	addrRead time.Time

	mu       sync.Mutex
	observed bool
	err      error // the last Redis failure; nil while it answers
	down     atomic.Bool

	fallbacks atomic.Int64
	Log       *slog.Logger
}

// New is the store over rdb; nil keeps everything in memory.
func New(logger *slog.Logger, rdb redis.UniversalClient) *Store {
	return &Store{
		rdb: rdb, now: time.Now,
		counts: newTable(tableLimit), holds: newTable(tableLimit), marks: newTable(tableLimit), values: newTable(tableLimit), slots: newTable(tableLimit),
		Log: logger,
	}
}

// SetClock replaces the clock (tests).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// Now returns the store's current instant.
func (s *Store) Now() time.Time { return s.now() }

// decrCount decrements KEYS[1] by ARGV[1], deleting it rather than going
// negative and never creating a missing key.
var decrCount = redis.NewScript(`
local cur = tonumber(redis.call('GET', KEYS[1]))
if not cur or cur <= 0 then return 0 end
local next = cur - tonumber(ARGV[1])
if next <= 0 then
  redis.call('DEL', KEYS[1])
  return 0
end
return redis.call('DECRBY', KEYS[1], ARGV[1])`)

// Count adds n to key's current window, a clock-aligned span of window, and
// returns the window's count and the time until it ends.
func (s *Store) Count(ctx context.Context, key string, n int64, window time.Duration) (int64, time.Duration) {
	return s.CountAt(ctx, key, n, window, s.now())
}

// CountAt adds n to key's window containing at, a clock-aligned span of
// window, and returns the window's count and the time until it ends. A
// negative n never drops a window below 0 or resurrects an expired window.
func (s *Store) CountAt(ctx context.Context, key string, n int64, window time.Duration, at time.Time) (int64, time.Duration) {
	now := s.now()
	k, end := windowKey(key, window, at)
	ttl := end.Sub(now)
	if ttl <= 0 {
		return 0, 0
	}
	if n < 0 {
		if s.redis() {
			val, err := decrCount.Run(ctx, s.rdb, []string{redisKey(k)}, -n).Int64()
			if err == nil {
				return val, ttl
			}
			s.fail(ctx, err)
		}
		return s.counts.sub(k, -n, now), ttl
	}
	if s.redis() {
		rk := redisKey(k)
		pipe := s.rdb.TxPipeline()
		pipe.SetNX(ctx, rk, 0, ttl)
		incr := pipe.IncrBy(ctx, rk, n)
		_, err := pipe.Exec(ctx)
		if err == nil {
			return incr.Val(), ttl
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
		err := s.rdb.Set(ctx, redisKey(key), 1, ttl).Err()
		if err == nil {
			return
		}
		s.fail(ctx, err)
	}
	s.holds.set(key, now.Add(ttl), now)
}

// ClaimOnce claims key for ttl if it is not already claimed, returning true
// for the first caller and false for subsequent callers until ttl elapses.
func (s *Store) ClaimOnce(ctx context.Context, key string, ttl time.Duration) bool {
	if ttl <= 0 {
		return false
	}
	now := s.now()
	if s.redis() {
		ok, err := s.rdb.SetNX(ctx, redisKey(key), 1, ttl).Result()
		if err == nil {
			return ok
		}
		s.fail(ctx, err)
	}
	return s.holds.claimOnce(key, now.Add(ttl), now)
}

// AcquireProbe takes an expiring lease. A configured Redis must grant it.
func (s *Store) AcquireProbe(ctx context.Context, key, token string, ttl time.Duration) bool {
	if s.rdb != nil {
		ok, err := s.rdb.SetNX(ctx, redisKey(key), token, ttl).Result()
		if err != nil {
			s.fail(ctx, err)
		}
		return err == nil && ok
	}
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	now := s.now()
	return string(s.values.keep(key, []byte(token), now.Add(ttl), now)) == token
}

var releaseProbe = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0`)

// ReleaseProbe releases only the lease the caller acquired.
func (s *Store) ReleaseProbe(ctx context.Context, key, token string) {
	if s.rdb != nil {
		if err := releaseProbe.Run(ctx, s.rdb, []string{redisKey(key)}, token).Err(); err != nil {
			s.fail(ctx, err)
		}
		return
	}
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	s.values.deleteValue(key, token, s.now())
}

var openProbeCircuit = redis.NewScript(`
local old = tonumber(redis.call('GET', KEYS[1]))
if not old or old < tonumber(ARGV[1]) then
  redis.call('SET', KEYS[1], ARGV[1])
end
return 1`)

// OpenProbeCircuit keeps the deadline until a successful probe closes the
// breaker. A replica arriving after cooldown still needs the recovery lease.
func (s *Store) OpenProbeCircuit(ctx context.Context, key string, until time.Time) bool {
	ms := ceilMilli(until)
	if s.rdb != nil {
		if err := openProbeCircuit.Run(ctx, s.rdb, []string{redisKey(key)}, ms).Err(); err != nil {
			s.fail(ctx, err)
			return false
		}
		return true
	}
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	s.slots.extend(key, ms, breakerDeadlineExpiry, s.now())
	return true
}

var breakerDeadlineExpiry = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

var completeProbe = redis.NewScript(`
if redis.call('GET', KEYS[2]) ~= ARGV[1] then return 0 end
local until_at = tonumber(ARGV[2])
if until_at == 0 then
  redis.call('DEL', KEYS[1])
else
  local old = tonumber(redis.call('GET', KEYS[1]))
  if not old or old < until_at then
    redis.call('SET', KEYS[1], ARGV[2])
  end
end
redis.call('DEL', KEYS[2])
return 1`)

// CompleteProbe updates the deadline and releases the probe under the same
// ownership check, so expired probes cannot change a newer probe's circuit.
func (s *Store) CompleteProbe(ctx context.Context, key, token string, until time.Time) bool {
	probe := key + ":probe"
	var ms int64
	if !until.IsZero() {
		ms = ceilMilli(until)
	}
	if s.rdb != nil {
		completed, err := completeProbe.Run(ctx, s.rdb, []string{redisKey(key), redisKey(probe)}, token, ms).Int()
		if err != nil {
			s.fail(ctx, err)
			return false
		}
		return completed == 1
	}
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if !s.values.deleteValue(probe, token, s.now()) {
		return false
	}
	if until.IsZero() {
		s.slots.remove([]string{key})
	} else {
		s.slots.extend(key, ms, breakerDeadlineExpiry, s.now())
	}
	return true
}

// ProbeDeadline reads a breaker deadline even after its cooldown. An
// unavailable Redis cannot say whether the breaker is safe to dispatch.
func (s *Store) ProbeDeadline(ctx context.Context, key string) (time.Time, error) {
	if s.rdb != nil {
		value, err := s.rdb.Get(ctx, redisKey(key)).Int64()
		if errors.Is(err, redis.Nil) {
			return time.Time{}, nil
		}
		if err != nil {
			s.fail(ctx, err)
			return time.Time{}, err
		}
		return time.UnixMilli(value).UTC(), nil
	}
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if value, ok := s.slots.held(key, time.Time{}.UnixMilli(), s.now()); ok {
		return time.UnixMilli(value).UTC(), nil
	}
	return time.Time{}, nil
}

func (s *Store) ProbeBusy(ctx context.Context, key string) bool {
	if s.rdb != nil {
		n, err := s.rdb.Exists(ctx, redisKey(key)).Result()
		if err != nil {
			s.fail(ctx, err)
		}
		return err != nil || n != 0
	}
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	return s.values.left(key, s.now()) > 0
}

// Held is how long key is still held; zero when it is not.
func (s *Store) Held(ctx context.Context, key string) time.Duration {
	if s.redis() {
		d, err := s.rdb.PTTL(ctx, redisKey(key)).Result()
		if err == nil {
			return max(d, 0)
		}
		s.fail(ctx, err)
	}
	return s.holds.left(key, s.now())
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
// takes a slot, across instances with Redis. Slots keep whole milliseconds,
// next rounded up, so a slot never opens before next.
func (s *Store) Claim(ctx context.Context, key string, now, next time.Time) (time.Time, bool) {
	if ms := time.UnixMilli(next.UnixMilli()).UTC(); ms.Before(next) {
		next = ms.Add(time.Millisecond)
	}
	keep := max(2*next.Sub(now), time.Second) // the record outlives its slot; the instant decides
	if s.redis() {
		held, err := claimSlot.Run(ctx, s.rdb, []string{redisKey(key)}, now.UnixMilli(), next.UnixMilli(), keep.Milliseconds()).Int64()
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
// caller's clock.
func (s *Store) Opens(ctx context.Context, key string, now time.Time) (time.Time, bool) {
	if s.redis() {
		v, err := s.rdb.Get(ctx, redisKey(key)).Int64()
		switch {
		case err == nil && v > now.UnixMilli():
			return time.UnixMilli(v).UTC(), true
		case err == nil || errors.Is(err, redis.Nil):
			return time.Time{}, false
		default:
			s.fail(ctx, err)
		}
	}
	if held, ok := s.slots.held(key, now.UnixMilli(), s.now()); ok {
		return time.UnixMilli(held).UTC(), true
	}
	return time.Time{}, false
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
	step, within := max(spacing.Milliseconds(), 1), max(ahead.Milliseconds(), 0)
	if s.redis() {
		got, err := reserveSlot.Run(ctx, s.rdb, []string{redisKey(key)}, now.UnixMilli(), from, step, within).Int64Slice()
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
	if !until.After(now) {
		return
	}
	ms := ceilMilli(until)
	keep := max(2*time.UnixMilli(ms).Sub(now), time.Second)
	if s.redis() {
		err := deferSlot.Run(ctx, s.rdb, []string{redisKey(key)}, ms, keep.Milliseconds()).Err()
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
		kept, err := keepValue.Run(ctx, s.rdb, []string{redisKey(key)}, value, px).Text()
		if err == nil {
			return []byte(kept)
		}
		s.fail(ctx, err)
	}
	return s.values.keep(key, value, now.Add(ttl), now)
}

// HashAddress returns a keyed HMAC-SHA256 tag of addr under a fleet-shared
// rotating key kept in the store, so raw client IP addresses are never stored
// in Redis keys. Empty addr returns "unknown".
func (s *Store) HashAddress(ctx context.Context, addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "unknown"
	}
	key := s.addressKey(ctx)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(addr))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

func (s *Store) addressKey(ctx context.Context) []byte {
	now := s.now()
	s.addrMu.Lock()
	key, read := s.addrMAC, s.addrRead
	s.addrMu.Unlock()
	if len(key) > 0 && !now.Before(read) && now.Sub(read) <= time.Minute {
		return key
	}
	fresh := make([]byte, 32)
	_, _ = rand.Read(fresh)
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	key = s.Keep(kctx, "ratelimit_address_key", fresh, addressKeyTTL)
	cancel()
	s.addrMu.Lock()
	s.addrMAC, s.addrRead = key, now
	s.addrMu.Unlock()
	return key
}

// markMember records ARGV[2] in sorted set KEYS[1] with expiry score ARGV[1] (ms),
// prunes expired members at or before ARGV[3] (now ms), optionally trims to at
// most ARGV[5] newest members, and extends PEXPIRE to at least ARGV[4] (ttl ms)
// atomically so a ZSet is never left without a TTL.
var markMember = redis.NewScript(`
local expireAt = tonumber(ARGV[1])
local member = ARGV[2]
local now = tonumber(ARGV[3])
local ttl = tonumber(ARGV[4])
local cap = tonumber(ARGV[5])
redis.call('ZADD', KEYS[1], expireAt, member)
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
if cap > 0 then
  local card = redis.call('ZCARD', KEYS[1])
  if card > cap then
    redis.call('ZREMRANGEBYRANK', KEYS[1], 0, card - cap - 1)
  end
end
if ttl > 0 then
  local pttl = redis.call('PTTL', KEYS[1])
  if pttl < ttl then
    redis.call('PEXPIRE', KEYS[1], ttl)
  end
end
return 1`)

// A Mark puts Member in Set until TTL passes; marking it again restarts it.
// MaxMembers, when positive, caps the set at that many newest members (by
// expiry score) after pruning expired ones.
type Mark struct {
	Set, Member string
	TTL         time.Duration
	MaxMembers  int64
}

// Mark records marks at now, the caller's clock.
func (s *Store) Mark(ctx context.Context, now time.Time, marks ...Mark) {
	if len(marks) == 0 {
		return
	}
	if s.redis() {
		nowMS := now.UnixMilli()
		run := func() error {
			pipe := s.rdb.Pipeline()
			for _, m := range marks {
				expireMS := now.Add(m.TTL).UnixMilli()
				ttlMS := max(m.TTL.Milliseconds(), 1)
				markMember.EvalSha(ctx, pipe, []string{redisKey(m.Set)}, expireMS, m.Member, nowMS, ttlMS, m.MaxMembers)
			}
			_, err := pipe.Exec(ctx)
			return err
		}
		err := run()
		if err != nil && redis.HasErrorPrefix(err, "NOSCRIPT") {
			if loadErr := markMember.Load(ctx, s.rdb).Err(); loadErr != nil {
				err = loadErr
			} else {
				err = run()
			}
		}
		if err == nil {
			return
		}
		s.fail(ctx, err)
	}
	for _, m := range marks {
		s.marks.mark(m.Set, m.Member, now.Add(m.TTL), now, m.MaxMembers)
	}
}

// Marked is how many members each set holds at now, the caller's clock.
func (s *Store) Marked(ctx context.Context, now time.Time, sets ...string) []int64 {
	out := make([]int64, len(sets))
	if s.redis() {
		pipe := s.rdb.Pipeline()
		live := "(" + strconv.FormatInt(now.UnixMilli(), 10)
		counts := make([]*redis.IntCmd, len(sets))
		for i, set := range sets {
			counts[i] = pipe.ZCount(ctx, redisKey(set), live, "+inf")
		}
		if _, err := pipe.Exec(ctx); err == nil {
			for i, c := range counts {
				out[i] = c.Val()
			}
			return out
		} else {
			s.fail(ctx, err)
		}
	}
	for i, set := range sets {
		out[i] = int64(s.marks.members(set, now))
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
		pipe.Del(ctx, redisKey(key))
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

// ReportRedisErr records an operational Redis failure observed by a sibling
// subsystem sharing the same Redis client so callers fail over to memory
// immediately instead of stalling until the next Probe tick.
func (s *Store) ReportRedisErr(ctx context.Context, err error) {
	if s == nil || s.rdb == nil || err == nil || errors.Is(err, redis.Nil) {
		return
	}
	s.fail(ctx, err)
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
	recovered := err == nil && !first && !wasUp
	if recovered {
		s.clearFallback()
	}
	s.down.Store(err != nil)
	if recovered {
		s.clearFallback()
	}
	switch {
	case err != nil && (first || wasUp):
		s.Log.Error("redis: unreachable; abuse state is in this process's memory until it answers", logx.Err(err))
	case recovered:
		s.Log.Info("redis: reachable")
	}
}

func (s *Store) clearFallback() {
	s.counts.clear()
	s.holds.clear()
	s.marks.clear()
	s.values.clear()
	s.slots.clear()
	s.addrMu.Lock()
	s.addrMAC = nil
	s.addrRead = time.Time{}
	s.addrMu.Unlock()
}

// windowKey is key's window of window at now, and when it ends.
func windowKey(key string, window time.Duration, now time.Time) (string, time.Time) {
	seconds := max(int64(window/time.Second), 1)
	index := now.Unix() / seconds
	return key + ":" + strconv.FormatInt(seconds, 10) + ":" + strconv.FormatInt(index, 10), time.Unix((index+1)*seconds, 0)
}
