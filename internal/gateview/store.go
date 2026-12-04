// Package gateview is the view an app's gates share in the host's Redis
// (openrails.GateDeps.Redis).
//
// Each line's window is one hash: the standing of the freshest answer
// (standing, asof, drain and, for a rate limit, used, cap and window) and,
// per live stream, its hold (h:) and lease (x:). A stream's sync names the
// app's other live streams as its peers, and its answer leaves out every
// app stream's holds, so a line's room is its standing, drained or refilled
// since its answer, less every live hold. Leases are timed by Redis's clock.
//
// held is what the stream holds on each line, by key: what a rewrite sets
// there. Usage a sync settled stays in it until the publish that takes it
// out of the hold lands. Admissions, flushes and publishes share rw; a
// rewrite takes it alone, so no write is built before it and lands after.
package gateview

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/open-rails/openrails/internal/modules/limits"
)

// Timing. None is a setting.
const (
	// timeout bounds one call to Redis.
	timeout = 250 * time.Millisecond
	// batch is how long hold changes gather into one write.
	batch = 5 * time.Millisecond
	// idle is how long a line's record outlives its last write.
	idle = time.Hour
	// rewriteEvery rewrites the stream's holds outright, so whatever Redis
	// lost (a restart, a failover, an eviction) or a call of unknown outcome
	// left is set right within it.
	rewriteEvery = limits.StreamLifetime / 2
)

// DefaultPrefix prefixes the keys when the host names none.
const DefaultPrefix = "openrails:gate:"

// ErrDown is Redis out of reach: the gate decides on its own view.
var ErrDown = errors.New("openrails: gate: the shared view's Redis is out of reach")

var errNoScript = errors.New("gateview: Redis lost its scripts")

// Store is one stream's part of the shared view.
type Store struct {
	rdb    redis.UniversalClient
	prefix string
	scope  string
	stream string

	rw        sync.RWMutex
	mu        sync.Mutex
	held      map[string]int64
	pending   map[string]int64
	settling  map[string]int64
	peers     []string
	downUntil time.Time
	stale     bool
	kick      chan struct{}
}

// New is stream's part of the view of the merchant (scope) under prefix.
func New(rdb redis.UniversalClient, prefix, scope, stream string) *Store {
	if prefix == "" {
		prefix = DefaultPrefix
	}
	return &Store{rdb: rdb, prefix: prefix, scope: scope, stream: stream, held: map[string]int64{}, pending: map[string]int64{},
		settling: map[string]int64{}, kick: make(chan struct{}, 1)}
}

// Key names a customer's line in a window (its start; nil for a line whose
// window never ends). A customer's lines share a Redis Cluster slot, so one
// call decides them together.
func (s *Store) Key(customer, limit, unit, meter string, window *time.Time) string {
	w := "-"
	if window != nil {
		w = strconv.FormatInt(window.UnixMilli(), 10)
	}
	return s.prefix + "{" + s.scope + ":" + customer + "}:" + limit + ":" + unit + ":" + meter + ":" + w
}

// Answer is what a sync answered of a line: what is left, as of when, how
// a balance drains, and a rate limit's level and refill.
type Answer struct {
	Standing int64
	AsOf     time.Time
	Drain    int64
	Rate     Rate
}

// Rate is a rate limit's level at its answer and how it drains; zero for
// another limit.
type Rate struct{ Used, Capacity, WindowMS int64 }

// Claim is what a decision asks of a line, with the gate's own answer for
// it: the newer answer is the line's standing.
type Claim struct {
	Key           string
	Cost, Credit  int64
	WhilePositive bool
	Answer
}

const now = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
`

// room is a line's room in h, its fields: the standing, drained or refilled
// since its answer, less every live hold. Expired streams' fields go.
const room = `
local function room(key, h, now)
  local r = tonumber(h['standing'])
  local since = now - tonumber(h['asof'])
  local drain = tonumber(h['drain'] or '0')
  if drain > 0 and since > 0 then r = r - math.ceil(drain * since / 3600000) end
  local used, cap, window = tonumber(h['used'] or '0'), tonumber(h['cap'] or '0'), tonumber(h['window'] or '0')
  if used > 0 and cap > 0 and window > 0 and since > 0 then
    if since >= window then r = r + math.min(used, cap)
    else r = r + math.min(used, math.floor(cap * since / window)) end
  end
  for k, v in pairs(h) do
    if string.sub(k, 1, 2) == 'x:' then
      local s = string.sub(k, 3)
      if tonumber(v) > now then
        r = r - tonumber(h['h:' .. s] or '0')
      else
        redis.call('HDEL', key, k, 'h:' .. s)
      end
    end
  end
  return r
end
`

// admitScript decides claims together, all or none. KEYS: the lines.
// ARGV: stream, lease, idle, then per line its cost, while positive, credit
// line, and the gate's answer: standing, as-of instant (ms), drain per hour,
// a rate limit's level, capacity and window (ms). A newer answer than the
// line's is written as its standing. It answers 0 when every line fits,
// else the first that does not.
var admitScript = redis.NewScript(now + room + `
local me, lease, idle = ARGV[1], tonumber(ARGV[2]), ARGV[3]
local refused = 0
for i = 1, #KEYS do
  local a = 3 + (i - 1) * 9
  local key = KEYS[i]
  local f = redis.call('HGETALL', key)
  local h = {}
  for j = 1, #f, 2 do h[f[j]] = f[j + 1] end
  if h['asof'] == nil or tonumber(ARGV[a + 5]) > tonumber(h['asof']) then
    redis.call('HSET', key, 'standing', ARGV[a + 4], 'asof', ARGV[a + 5], 'drain', ARGV[a + 6], 'used', ARGV[a + 7], 'cap', ARGV[a + 8], 'window', ARGV[a + 9])
    redis.call('PEXPIRE', key, idle)
    h['standing'], h['asof'], h['drain'], h['used'], h['cap'], h['window'] = ARGV[a + 4], ARGV[a + 5], ARGV[a + 6], ARGV[a + 7], ARGV[a + 8], ARGV[a + 9]
  end
  local r = room(key, h, now) + tonumber(ARGV[a + 3])
  local cost, awp = tonumber(ARGV[a + 1]), ARGV[a + 2] == '1'
  if refused == 0 and ((awp and r <= 0) or ((not awp) and r < cost)) then refused = i end
end
if refused > 0 then return refused end
for i = 1, #KEYS do
  local a = 3 + (i - 1) * 9
  redis.call('HINCRBY', KEYS[i], 'h:' .. me, ARGV[a + 1])
  redis.call('HSET', KEYS[i], 'x:' .. me, string.format('%d', now + lease))
  redis.call('PEXPIRE', KEYS[i], idle)
end
return 0`)

// writeScript writes one line: an answer, unless a newer one is there;
// else, the line unanswered, the usage the stream settled out of its
// standing (a newer answer already counts it); the stream's hold, added to
// or set outright; its lease. KEYS: the line. ARGV: stream, lease, idle,
// mode (add|set), hold, then the answer ("" for none): standing, as-of,
// drain, level, capacity, window; and the usage settled.
var writeScript = redis.NewScript(now + `
local key, me = KEYS[1], ARGV[1]
if ARGV[6] ~= '' then
  local at = redis.call('HGET', key, 'asof')
  if not at or tonumber(ARGV[7]) >= tonumber(at) then
    redis.call('HSET', key, 'standing', ARGV[6], 'asof', ARGV[7], 'drain', ARGV[8], 'used', ARGV[9], 'cap', ARGV[10], 'window', ARGV[11])
  end
elseif tonumber(ARGV[12]) > 0 and redis.call('HEXISTS', key, 'standing') == 1 then
  redis.call('HINCRBY', key, 'standing', -tonumber(ARGV[12]))
end
local h
if ARGV[4] == 'set' then
  h = tonumber(ARGV[5])
  redis.call('HSET', key, 'h:' .. me, ARGV[5])
else
  h = redis.call('HINCRBY', key, 'h:' .. me, ARGV[5])
end
if h <= 0 then
  redis.call('HDEL', key, 'h:' .. me, 'x:' .. me)
else
  redis.call('HSET', key, 'x:' .. me, string.format('%d', now + tonumber(ARGV[2])))
end
if redis.call('EXISTS', key) == 1 then redis.call('PEXPIRE', key, ARGV[3]) end
return 1`)

// peersScript renews the stream's lease among the app's streams and
// answers the others that are live. KEYS: the streams. ARGV: stream, lease
// (0 leaves).
var peersScript = redis.NewScript(now + `
local me, lease = ARGV[1], tonumber(ARGV[2])
if lease > 0 then redis.call('HSET', KEYS[1], me, string.format('%d', now + lease)) else redis.call('HDEL', KEYS[1], me) end
local out = {}
local f = redis.call('HGETALL', KEYS[1])
for j = 1, #f, 2 do
  if tonumber(f[j + 1]) <= now then redis.call('HDEL', KEYS[1], f[j])
  elseif f[j] ~= me then table.insert(out, f[j]) end
end
if lease > 0 then redis.call('PEXPIRE', KEYS[1], lease * 2) end
return out`)

func (s *Store) streamsKey() string { return s.prefix + "streams:" + s.scope }

// Peers are the app's other live streams, as the last write found them;
// none while Redis is out of reach, when the gate decides on views that
// count the peers' holds.
func (s *Store) Peers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.downUntil) {
		return nil
	}
	return append([]string(nil), s.peers...)
}

// Up reports whether to use Redis now: it answers, or it is time to try it
// again; a stale view first rewrites the stream's holds there.
func (s *Store) Up(ctx context.Context) bool {
	s.mu.Lock()
	until, stale := s.downUntil, s.stale
	s.mu.Unlock()
	if time.Now().Before(until) {
		return false
	}
	if stale && s.Rewrite(ctx, false) != nil {
		if ctx.Err() == nil {
			s.fail()
		}
		return false
	}
	return true
}

// fail leaves Redis for a sync interval; the holds are rewritten after.
func (s *Store) fail() {
	s.mu.Lock()
	s.downUntil, s.stale = time.Now().Add(limits.SyncInterval), true
	s.mu.Unlock()
}

func (s *Store) markStale() {
	s.mu.Lock()
	s.stale = true
	s.mu.Unlock()
}

// Admit decides claims in one call: -1 when every one fits, else the index
// of the first that does not. A call whose context ends answers its error:
// what it held, if it landed, goes with the next rewrite.
func (s *Store) Admit(ctx context.Context, claims []Claim) (int, error) {
	for attempt := 0; ; attempt++ {
		if !s.Up(ctx) {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			return 0, ErrDown
		}
		got, err := s.admit(ctx, claims)
		if errors.Is(err, errNoScript) && attempt == 0 {
			continue
		}
		if err != nil {
			return 0, err
		}
		return got - 1, nil
	}
}

func (s *Store) admit(ctx context.Context, claims []Claim) (int, error) {
	s.rw.RLock()
	defer s.rw.RUnlock()
	keys := make([]string, len(claims))
	args := []any{s.stream, limits.StreamLifetime.Milliseconds(), idle.Milliseconds()}
	s.mu.Lock()
	for i, c := range claims {
		keys[i] = c.Key
		s.held[c.Key] += c.Cost
		awp := 0
		if c.WhilePositive {
			awp = 1
		}
		args = append(args, c.Cost, awp, c.Credit, c.Standing, c.AsOf.UnixMilli(), c.Drain, c.Rate.Used, c.Rate.Capacity, c.Rate.WindowMS)
	}
	s.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	got, err := s.eval(cctx, admitScript, keys, args...).Int()
	if err != nil || got != 0 {
		s.mu.Lock()
		for _, c := range claims {
			s.held[c.Key] -= c.Cost
		}
		s.mu.Unlock()
	}
	switch {
	case err == nil:
		return got, nil
	case errors.Is(err, errNoScript):
		return 0, err
	case ctx.Err() != nil:
		return 0, ctx.Err()
	}
	s.fail()
	return 0, errors.Join(ErrDown, err)
}

// eval runs a script by its hash. Redis without it lost its scripts, and so
// what it held: the holds are rewritten before it decides again.
func (s *Store) eval(ctx context.Context, script *redis.Script, keys []string, args ...any) *redis.Cmd {
	cmd := script.EvalSha(ctx, s.rdb, keys, args...)
	if err := cmd.Err(); err != nil && redis.HasErrorPrefix(err, "NOSCRIPT") {
		s.markStale()
		_ = script.Load(ctx, s.rdb).Err()
		cmd = redis.NewCmd(ctx)
		cmd.SetErr(errNoScript)
	}
	return cmd
}

// Move changes what the stream holds on a line, written with the next
// batch.
func (s *Store) Move(key string, delta int64) {
	if key == "" || delta == 0 {
		return
	}
	s.mu.Lock()
	s.held[key] += delta
	s.pending[key] += delta
	s.mu.Unlock()
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// write is one writeScript call.
type write struct {
	set     bool
	hold    int64
	answer  *Answer
	settled int64
}

// exec writes lines, each in one call, with the stream's lease among the
// app's streams, and answers the lines that landed. A batch is never sent
// again: what did not land is rewritten.
func (s *Store) exec(ctx context.Context, writes map[string]*write, lease time.Duration) (map[string]bool, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	pipe := s.rdb.Pipeline()
	cmds := make(map[string]*redis.Cmd, len(writes))
	for key, w := range writes {
		mode, standing, asOf, drain, rate := "add", "", int64(0), int64(0), Rate{}
		if w.set {
			mode = "set"
		}
		if a := w.answer; a != nil {
			standing, asOf, drain, rate = strconv.FormatInt(a.Standing, 10), a.AsOf.UnixMilli(), a.Drain, a.Rate
		}
		cmds[key] = writeScript.EvalSha(cctx, pipe, []string{key}, s.stream, limits.StreamLifetime.Milliseconds(), idle.Milliseconds(),
			mode, w.hold, standing, asOf, drain, rate.Used, rate.Capacity, rate.WindowMS, w.settled)
	}
	peers := peersScript.EvalSha(cctx, pipe, []string{s.streamsKey()}, s.stream, lease.Milliseconds())
	_, err := pipe.Exec(cctx)
	landed := make(map[string]bool, len(cmds))
	noScript := false
	for key, c := range cmds {
		landed[key] = c.Err() == nil
		noScript = noScript || c.Err() != nil && redis.HasErrorPrefix(c.Err(), "NOSCRIPT")
	}
	if list, perr := peers.StringSlice(); perr == nil {
		s.mu.Lock()
		s.peers = list
		s.mu.Unlock()
	} else {
		noScript = noScript || redis.HasErrorPrefix(perr, "NOSCRIPT")
	}
	if noScript {
		_ = writeScript.Load(cctx, s.rdb).Err()
		_ = peersScript.Load(cctx, s.rdb).Err()
		return landed, errNoScript
	}
	return landed, err
}

// done records a batch that did not all land: Redis out of reach is left
// for a sync interval; either way the holds are rewritten before the next
// write.
func (s *Store) done(ctx context.Context, err error) error {
	switch {
	case err == nil:
	case errors.Is(err, errNoScript) || ctx.Err() != nil:
		s.markStale()
	default:
		s.fail()
	}
	return err
}

// Flush writes the pending changes.
func (s *Store) Flush(ctx context.Context) error {
	if !s.Up(ctx) {
		return ErrDown
	}
	s.rw.RLock()
	defer s.rw.RUnlock()
	s.mu.Lock()
	writes := make(map[string]*write, len(s.pending))
	for k, d := range s.pending {
		writes[k] = &write{hold: d}
	}
	clear(s.pending)
	s.mu.Unlock()
	if len(writes) == 0 {
		return nil
	}
	_, err := s.exec(ctx, writes, limits.StreamLifetime)
	return s.done(ctx, err)
}

// Publish writes a sync: its answers, the usage it settled out of the
// stream's holds (with any an earlier publish did not land), the pending
// changes, and the leases of every line the stream holds.
func (s *Store) Publish(ctx context.Context, answers map[string]Answer, settled map[string]int64) {
	s.mu.Lock()
	for k, n := range settled {
		s.settling[k] += n
	}
	s.mu.Unlock()
	if !s.Up(ctx) {
		return
	}
	s.rw.RLock()
	defer s.rw.RUnlock()
	s.mu.Lock()
	writes := map[string]*write{}
	w := func(k string) *write {
		if writes[k] == nil {
			writes[k] = &write{}
		}
		return writes[k]
	}
	for k, d := range s.pending {
		w(k).hold = d
	}
	clear(s.pending)
	for k, h := range s.held {
		if h != 0 {
			w(k)
		} else {
			delete(s.held, k)
		}
	}
	for k, a := range answers {
		w(k).answer = &a
	}
	carried := make(map[string]int64, len(s.settling))
	for k, n := range s.settling {
		carried[k] = n
		w(k).settled = n
		w(k).hold -= n
	}
	s.mu.Unlock()
	landed, err := s.exec(ctx, writes, limits.StreamLifetime)
	s.mu.Lock()
	for k, n := range carried {
		if landed[k] {
			s.held[k] -= n
			if s.settling[k] -= n; s.settling[k] == 0 {
				delete(s.settling, k)
			}
		}
	}
	s.mu.Unlock()
	_ = s.done(ctx, err)
}

// Rewrite sets the stream's hold on every line it holds or changed from
// held, alone: no other write of the stream is in flight. Closing, it
// leaves every line and the app's streams. Setting is idempotent: a batch
// Redis lost its scripts for is sent again.
func (s *Store) Rewrite(ctx context.Context, closing bool) error {
	s.rw.Lock()
	defer s.rw.Unlock()
	s.mu.Lock()
	writes := map[string]*write{}
	for k := range s.pending {
		writes[k] = &write{set: true}
	}
	clear(s.pending)
	for k, h := range s.held {
		if h == 0 || closing {
			delete(s.held, k)
		}
		writes[k] = &write{set: true, hold: max(h, 0)}
		if closing {
			writes[k].hold = 0
		}
	}
	if closing {
		clear(s.settling)
	}
	s.mu.Unlock()
	lease := limits.StreamLifetime
	if closing {
		lease = 0
	}
	_, err := s.exec(ctx, writes, lease)
	if errors.Is(err, errNoScript) {
		_, err = s.exec(ctx, writes, lease)
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.stale = false
	s.mu.Unlock()
	return nil
}

// Run writes pending changes in batches, and rewrites the holds every
// rewriteEvery, until stop closes; while Redis is out of reach it tries
// again every sync interval.
func (s *Store) Run(stop <-chan struct{}) {
	var retry <-chan time.Time
	rewrite := time.NewTicker(rewriteEvery)
	defer rewrite.Stop()
	for {
		select {
		case <-stop:
			return
		case <-s.kick:
		case <-retry:
		case <-rewrite.C:
			s.markStale()
		}
		retry = nil
		select {
		case <-stop:
			return
		case <-time.After(batch):
		}
		if s.Flush(context.Background()) != nil {
			retry = time.After(limits.SyncInterval)
		}
	}
}

// Held is what the stream holds on a line.
func (s *Store) Held(key string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held[key]
}

// Recorded is what Redis holds for the stream on a line.
func (s *Store) Recorded(ctx context.Context, key string) (int64, error) {
	n, err := s.rdb.HGet(ctx, key, "h:"+s.stream).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return n, err
}
