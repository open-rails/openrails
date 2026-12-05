// Package gateview is the view an app's gates share in the host's Redis
// (openrails.GateDeps.Redis).
//
// Each line's window is one hash: the standing of the newest server-ordered
// answer (standing, ver, cov, src, src_seq, asof, drain and, for a rate
// allowance, used, cap and window), each live stream's unsettled hold (h:)
// and lease (x:), and each stream's recently settled debits (d:) not yet
// guaranteed covered by the standing's server commit watermark (cov).
// Standings are ordered lexicographically by (cov, ver, src_seq) so cov never
// regresses after debits have been pruned.
//
// A stream's sync names the app's other live streams as SyncUsageParams.Peers
// along with SharedEpoch (the Redis instance epoch, totally ordered as
// <created_ms>:<seq>:<uuid>). OpenRails leaves a peer's holds out of the
// sync's views only when the peer reported holds under that same non-empty
// epoch, so a replica cut off from Redis or a wiped Redis never leaves holds
// uncounted.
//
// Each customer's line keys share a Redis Cluster hash slot with a per-customer
// sentinel key storing the ordered epoch. Every Admit checks the sentinel and
// (for known keys) the key's epoch field, detecting both full Redis wipes and
// volatile-* single-key evictions immediately: on detection, the store advances
// the epoch via CAS, broadcasts on Pub/Sub so live peers rewrite their holds
// within milliseconds, refuses stale writers from older epochs, and continues
// returning ErrWiped while any prior peer remains unreseeded unless the claim
// carries a fresh answer fetched under the current epoch.
//
// held is what the stream holds on each line, by key: what a rewrite sets
// there. Usage a sync settled stays in held until the publish that moves it
// atomically from h: to d: lands. Admissions, flushes and publishes share rw; a
// rewrite takes it alone, so no write is built before it and lands after.
package gateview

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/open-rails/openrails/internal/modules/allowances"
)

// Timing. None is a setting.
const (
	// timeout bounds one call to Redis.
	timeout = 250 * time.Millisecond
	// batch is how long hold changes gather into one write.
	batch = 5 * time.Millisecond
	// idle is how long a line's record outlives its last write.
	idle = time.Hour
	// peerHeartbeat renews a live stream's peer entry in Redis.
	peerHeartbeat = 500 * time.Millisecond
	// peerLease is how long a stream stays listed as a peer without a
	// heartbeat or write; strictly shorter than holdLease so a peer drops
	// out of Peers before its Redis holds expire.
	peerLease = 2 * time.Second
	// holdLease is how long a stream's per-line hold stays live in Redis
	// without renewal; strictly longer than peerLease and shorter than
	// allowances.StreamLifetime.
	holdLease = 4 * time.Second
	// rewriteEvery rewrites the stream's holds outright, renewing holdLease
	// and repairing any lost or ambiguous writes.
	rewriteEvery = 2 * time.Second
	// settledTTL bounds how long a settled debit stays in Redis if no
	// higher-watermark view ever arrives to prune it.
	settledTTL = 30 * time.Second
	// reseedWait is how long a replica waits for prior peers to rewrite
	// their holds into a new epoch after a Redis wipe or eviction before
	// returning ErrWiped.
	reseedWait = 300 * time.Millisecond
	// reseedPoll is the poll interval during reseedWait.
	reseedPoll = 5 * time.Millisecond
	// maxDebitEntries bounds the number of settled-debit chunks kept per
	// stream per line key.
	maxDebitEntries = 16
	// pubsubBackoff paces reconnects if the wipe subscriber disconnects.
	pubsubBackoff = 250 * time.Millisecond
)

// DefaultPrefix prefixes the keys when the host names none.
const DefaultPrefix = "openrails:gate:"

// ErrDown is Redis out of reach: the gate decides on its own view.
var ErrDown = errors.New("openrails: gate: the shared view's Redis is out of reach")

// ErrWiped is Redis having lost state (wipe or key eviction) while one or
// more prior peers have not yet rewritten their holds into the new epoch.
// Callers must not blindly admit against a stale peer-excluded local view.
var ErrWiped = errors.New("openrails: gate: the shared view was wiped and peers have not yet reseeded")

var (
	errNoScript     = errors.New("gateview: Redis lost its scripts")
	errEpochChanged = errors.New("gateview: Redis epoch changed")
)

type settledChunk struct {
	amount int64
	seq    int64
}

type debitEntry struct {
	amount int64
	seq    int64
	exp    time.Time
}

type knownKey struct {
	epoch string
	at    time.Time
}

// Store is one stream's part of the shared view.
type Store struct {
	rdb    redis.UniversalClient
	prefix string
	scope  string
	stream string

	rw              sync.RWMutex
	mu              sync.Mutex
	held            map[string]int64
	pending         map[string]int64
	settling        map[string][]settledChunk
	recentDebits    map[string][]debitEntry
	known           map[string]knownKey
	knownSentinels  map[string]knownKey
	unreseeded      map[string]bool
	unreseededEpoch string
	reseededKeys    map[string]string
	peers           []string
	epoch           string
	lastActive      time.Time
	downUntil       time.Time
	stale           bool
	kick            chan struct{}
}

// New is stream's part of the view of the merchant (scope) under prefix.
func New(rdb redis.UniversalClient, prefix, scope, stream string) *Store {
	if prefix == "" {
		prefix = DefaultPrefix
	}
	return &Store{
		rdb:            rdb,
		prefix:         prefix,
		scope:          scope,
		stream:         stream,
		held:           map[string]int64{},
		pending:        map[string]int64{},
		settling:       map[string][]settledChunk{},
		recentDebits:   map[string][]debitEntry{},
		known:          map[string]knownKey{},
		knownSentinels: map[string]knownKey{},
		unreseeded:     map[string]bool{},
		reseededKeys:   map[string]string{},
		kick:           make(chan struct{}, 1),
	}
}

// Key names a customer's line in a window (its start; nil for a line whose
// window never ends). A customer's lines share a Redis Cluster slot, so one
// call decides them together.
func (s *Store) Key(customer, allowance, unit, meter string, window *time.Time) string {
	w := "-"
	if window != nil {
		w = strconv.FormatInt(window.UnixMilli(), 10)
	}
	return s.prefix + "{" + s.scope + ":" + customer + "}:" + allowance + ":" + unit + ":" + meter + ":" + w
}

// sentinelKey returns the per-customer sentinel key sharing the Redis Cluster
// hash slot of lineKey.
func sentinelKey(lineKey string) string {
	i := strings.IndexByte(lineKey, '{')
	if i < 0 {
		return lineKey + ":sentinel"
	}
	j := strings.IndexByte(lineKey[i+1:], '}')
	if j < 0 {
		return lineKey + ":sentinel"
	}
	return lineKey[:i+1+j+1] + ":sentinel"
}

func (s *Store) epochKey() string    { return s.prefix + "{streams:" + s.scope + "}:epoch" }
func (s *Store) streamsKey() string  { return s.prefix + "{streams:" + s.scope + "}:list" }
func (s *Store) wipeChannel() string { return s.prefix + "wipe:" + s.scope }

// Answer is what a sync answered of a line: what is left, server-ordered
// snapshot version and commit watermark, the current sync's own CommitSeq
// included in the answer (0 if the sync carried no events), the SharedEpoch
// under which the sync ran, as-of instant for drain/refill, how a balance
// drains, and a rate allowance's level and refill.
type Answer struct {
	Standing   int64
	AsOf       time.Time
	Version    int64
	CoveredSeq int64
	OwnSeq     int64
	Epoch      string
	Drain      int64
	Rate       Rate
}

// Rate is a rate allowance's level at its answer and how it drains; zero for
// another allowance.
type Rate struct{ Used, Capacity, WindowMS int64 }

// Claim is what a decision asks of a line, with the gate's own answer for
// it: the newer server-ordered answer is the line's standing.
type Claim struct {
	Key           string
	Cost, Credit  int64
	WhilePositive bool
	Answer
}

const luaCommon = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

local function int(v) return string.format('%d', v) end

local function splitEpoch(ep)
  if not ep or ep == '' then return 0, 0, '' end
  local ms, seq, id = string.match(ep, '^(%d+):(%d+):(.*)$')
  if not ms then return 0, 0, ep end
  return tonumber(ms), tonumber(seq), id
end

local function epochGT(a, b)
  local ams, aseq, aid = splitEpoch(a)
  local bms, bseq, bid = splitEpoch(b)
  if ams ~= bms then return ams > bms end
  if aseq ~= bseq then return aseq > bseq end
  return aid > bid
end

local function parseDebits(raw)
  local list = {}
  if not raw or raw == '' then return list end
  for item in string.gmatch(raw, '[^,]+') do
    local a, s, e = string.match(item, '^([^@]+)@([^@]+)@([^@]+)$')
    if a and s and e then
      table.insert(list, {tonumber(a), tonumber(s), tonumber(e)})
    end
  end
  return list
end

local function encodeDebits(list)
  local parts = {}
  for i = 1, #list do
    parts[i] = string.format('%d@%d@%d', list[i][1], list[i][2], list[i][3])
  end
  return table.concat(parts, ',')
end

local function shouldReplace(h, ver, cov, asof, src, src_seq, allowEq)
  if h['standing'] == nil then return true end
  local old_ver = tonumber(h['ver'] or '0')
  local old_cov = tonumber(h['cov'] or '0')
  local old_asof = tonumber(h['asof'] or '0')
  local old_src = h['src'] or ''
  local old_src_seq = tonumber(h['src_seq'] or '0')
  if ver > 0 then
    if old_ver == 0 then return true end
    if cov < old_cov then return false end
    if cov > old_cov then return true end
    if ver > old_ver then return true end
    if ver < old_ver then return false end
    if src == old_src and src_seq > old_src_seq then return true end
    if allowEq and src == old_src and src_seq == old_src_seq and asof >= old_asof then return true end
    return false
  end
  if old_ver > 0 then return false end
  if allowEq then return asof >= old_asof end
  return asof > old_asof
end

local function setStanding(key, h, ep, standing, asof, ver, cov, src, src_seq, drain, used, cap, window)
  redis.call('HSET', key,
    'ep', ep,
    'standing', standing,
    'asof', asof,
    'ver', ver,
    'cov', cov,
    'src', src,
    'src_seq', src_seq,
    'drain', drain,
    'used', used,
    'cap', cap,
    'window', window)
  h['ep'], h['standing'], h['asof'] = ep, standing, asof
  h['ver'], h['cov'], h['src'], h['src_seq'] = ver, cov, src, src_seq
  h['drain'], h['used'], h['cap'], h['window'] = drain, used, cap, window
end

local function addDebit(key, h, me, amt, seq, exp, now)
  if amt <= 0 then return end
  local cov = tonumber(h['cov'] or '0')
  if cov > 0 and seq > 0 and seq < cov then return end
  local list = parseDebits(h['d:' .. me])
  local kept = {}
  local merged = false
  for i = 1, #list do
    local a, s, e = list[i][1], list[i][2], list[i][3]
    if e > now and not (cov > 0 and s > 0 and s < cov) then
      if s == seq then
        a = a + amt
        if exp > e then e = exp end
        merged = true
      end
      table.insert(kept, {a, s, e})
    end
  end
  if not merged then
    table.insert(kept, {amt, seq, exp})
  end
  while #kept > 16 do
    kept[1] = {kept[1][1] + kept[2][1], math.max(kept[1][2], kept[2][2]), math.max(kept[1][3], kept[2][3])}
    table.remove(kept, 2)
  end
  local enc = encodeDebits(kept)
  redis.call('HSET', key, 'd:' .. me, enc)
  h['d:' .. me] = enc
end

local function room(key, h, now)
  local r = tonumber(h['standing'])
  local since = now - tonumber(h['asof'] or '0')
  local drain = tonumber(h['drain'] or '0')
  if drain > 0 and since > 0 then r = r - math.ceil(drain * since / 3600000) end
  local used, cap, window = tonumber(h['used'] or '0'), tonumber(h['cap'] or '0'), tonumber(h['window'] or '0')
  if used > 0 and cap > 0 and window > 0 and since > 0 then
    if since >= window then r = r + math.min(used, cap)
    else r = r + math.min(used, math.floor(cap * since / window)) end
  end
  local cov = tonumber(h['cov'] or '0')
  local src = h['src'] or ''
  local src_seq = tonumber(h['src_seq'] or '0')
  for k, v in pairs(h) do
    if string.sub(k, 1, 2) == 'x:' then
      local s = string.sub(k, 3)
      if tonumber(v) > now then
        r = r - tonumber(h['h:' .. s] or '0')
      else
        redis.call('HDEL', key, k, 'h:' .. s)
      end
    elseif string.sub(k, 1, 2) == 'd:' then
      local s = string.sub(k, 3)
      local list = parseDebits(v)
      local kept = {}
      local changed = false
      for i = 1, #list do
        local amt, seq, exp = list[i][1], list[i][2], list[i][3]
        if exp <= now or (cov > 0 and seq > 0 and seq < cov) then
          changed = true
        else
          table.insert(kept, list[i])
          if not (s == src and src_seq > 0 and seq == src_seq) then
            r = r - amt
          end
        end
      end
      if changed then
        if #kept == 0 then
          redis.call('HDEL', key, k)
        else
          redis.call('HSET', key, k, encodeDebits(kept))
        end
      end
    end
  end
  return r
end

local function hasOtherLive(h, me, now)
  for k, v in pairs(h) do
    if string.sub(k, 1, 2) == 'x:' then
      local s = string.sub(k, 3)
      if s ~= me and tonumber(v) > now and tonumber(h['h:' .. s] or '0') > 0 then
        return true
      end
    elseif string.sub(k, 1, 2) == 'd:' then
      local s = string.sub(k, 3)
      if s ~= me then
        local list = parseDebits(v)
        for i = 1, #list do
          if list[i][1] > 0 and list[i][3] > now then
            return true
          end
        end
      end
    end
  end
  return false
end
`

// admitScript decides claims together, all or none.
// KEYS[1]: customer sentinel key; KEYS[2..#KEYS]: line keys (same Cluster slot).
// ARGV: stream, expectedEpoch, holdLeaseMs, idleMs, expectSentinel (0|1),
// initSentinel (0|1), then 15 args per line:
// cost, awp, credit, expectExists, standing, asof, ver, cov, ownSeq, drain,
// used, cap, window, pendingDelta, freshAnswer (0|1).
//
// Return codes:
//
//	0   : admitted (holds updated)
//	>0  : 1-based index of the first refused line
//	-1  : sentinel missing (when expected) or newer epoch mismatch -> wipe/stale detected
//	-2  : expected line key missing or wrong epoch -> single-key eviction detected
//	-3  : sentinel missing and not yet initialized (cold customer check)
//	-4  : line key holds live state from an older epoch and claim answer is not fresh -> ErrWiped
var admitScript = redis.NewScript(luaCommon + `
local me, ep = ARGV[1], ARGV[2]
local lease, idle = tonumber(ARGV[3]), ARGV[4]
local expectSentinel, initSentinel = ARGV[5] == '1', ARGV[6] == '1'
local cur_ep = redis.call('GET', KEYS[1])
if not cur_ep then
  if expectSentinel then return -1 end
  if not initSentinel then return -3 end
elseif cur_ep ~= ep then
  if not epochGT(ep, cur_ep) then return -1 end
end
local hashes = {}
local upgrade = {}
for i = 2, #KEYS do
  local a = 6 + (i - 2) * 15
  local key = KEYS[i]
  local expectExists = ARGV[a + 4] == '1'
  local freshAnswer = ARGV[a + 15] == '1'
  local f = redis.call('HGETALL', key)
  local h = {}
  for j = 1, #f, 2 do h[f[j]] = f[j + 1] end
  if expectExists and (h['ep'] ~= ep) then
    return -2
  end
  if h['ep'] ~= nil and h['ep'] ~= ep then
    if not epochGT(ep, h['ep']) then
      return -1
    end
    if (not freshAnswer) and hasOtherLive(h, me, now) then
      return -4
    end
    upgrade[i] = true
  end
  hashes[i] = h
end
if cur_ep ~= ep then
  redis.call('SET', KEYS[1], ep)
end
for i = 2, #KEYS do
  if upgrade[i] then
    redis.call('DEL', KEYS[i])
    hashes[i] = {}
  end
end
local refused = 0
for i = 2, #KEYS do
  local a = 6 + (i - 2) * 15
  local key = KEYS[i]
  local h = hashes[i]
  local delta = tonumber(ARGV[a + 14])
  if delta ~= 0 then
    local nv = redis.call('HINCRBY', key, 'h:' .. me, delta)
    if nv <= 0 then
      redis.call('HDEL', key, 'h:' .. me, 'x:' .. me)
      h['h:' .. me], h['x:' .. me] = nil, nil
    else
      local exp = int(now + lease)
      redis.call('HSET', key, 'ep', ep, 'x:' .. me, exp)
      h['ep'], h['h:' .. me], h['x:' .. me] = ep, tostring(nv), exp
    end
    if redis.call('EXISTS', key) == 1 then redis.call('PEXPIRE', key, idle) end
  end
  local ver, cov, asof, own_seq = tonumber(ARGV[a + 7]), tonumber(ARGV[a + 8]), tonumber(ARGV[a + 6]), tonumber(ARGV[a + 9])
  if shouldReplace(h, ver, cov, asof, me, own_seq, false) then
    setStanding(key, h, ep, ARGV[a + 5], ARGV[a + 6], ARGV[a + 7], ARGV[a + 8], me, ARGV[a + 9], ARGV[a + 10], ARGV[a + 11], ARGV[a + 12], ARGV[a + 13])
    redis.call('PEXPIRE', key, idle)
  end
  local r = room(key, h, now) + tonumber(ARGV[a + 3])
  local cost, awp = tonumber(ARGV[a + 1]), ARGV[a + 2] == '1'
  if refused == 0 and ((awp and r <= 0) or ((not awp) and r < cost)) then refused = i - 1 end
end
if refused > 0 then return refused end
for i = 2, #KEYS do
  local a = 6 + (i - 2) * 15
  local key = KEYS[i]
  redis.call('HSET', key, 'ep', ep)
  redis.call('HINCRBY', key, 'h:' .. me, ARGV[a + 1])
  redis.call('HSET', key, 'x:' .. me, int(now + lease))
  redis.call('PEXPIRE', key, idle)
end
return 0`)

// writeScript writes one line: an optional answer (installed if server-newer),
// optional settled debits (added atomically as hold decreases, or replaced
// outright on set), and the stream's hold and lease. Stale writers whose epoch
// is not strictly newer than an existing different sentinel/key epoch are
// refused (-1) and never overwrite the sentinel or delete sibling holds.
// KEYS[1]: customer sentinel key; KEYS[2]: line key (same Cluster slot).
// ARGV: stream, expectedEpoch, holdLeaseMs, idleMs, mode (add|set), hold,
// standing ("" for none), asof, ver, cov, ownSeq, drain, used, cap, window,
// settledDebits ("amt@seq@ttlMs,..." or ""), replaceDebits (0|1).
//
// Return codes:
//
//	2  : landed and line key exists in Redis under ep
//	1  : landed and line key does not exist in Redis (e.g. hold cleared to 0)
//	-1 : sentinel or key epoch mismatch (stale writer refused)
var writeScript = redis.NewScript(luaCommon + `
local sentinelKey, key = KEYS[1], KEYS[2]
local me, ep = ARGV[1], ARGV[2]
local lease, idle, mode = tonumber(ARGV[3]), ARGV[4], ARGV[5]
local f = redis.call('HGETALL', key)
local h = {}
for j = 1, #f, 2 do h[f[j]] = f[j + 1] end
local canUpgrade = (mode == 'set') or (ARGV[7] ~= '') or (not hasOtherLive(h, me, now))
local cur_ep = redis.call('GET', sentinelKey)
if cur_ep and cur_ep ~= ep then
  if not (canUpgrade and epochGT(ep, cur_ep)) then
    return -1
  end
end
if h['ep'] and h['ep'] ~= ep then
  if not (canUpgrade and epochGT(ep, h['ep'])) then
    return -1
  end
  redis.call('DEL', key)
  h = {}
end
if cur_ep ~= ep then
  redis.call('SET', sentinelKey, ep)
end
local touched = false
if ARGV[7] ~= '' then
  local ver, cov, asof, own_seq = tonumber(ARGV[9]), tonumber(ARGV[10]), tonumber(ARGV[8]), tonumber(ARGV[11])
  if shouldReplace(h, ver, cov, asof, me, own_seq, true) then
    setStanding(key, h, ep, ARGV[7], ARGV[8], ARGV[9], ARGV[10], me, ARGV[11], ARGV[12], ARGV[13], ARGV[14], ARGV[15])
    touched = true
  end
end
local debitsRaw, replaceDebits = ARGV[16], ARGV[17] == '1'
if replaceDebits then
  if debitsRaw ~= '' then
    local cov = tonumber(h['cov'] or '0')
    local kept = {}
    for item in string.gmatch(debitsRaw, '[^,]+') do
      local a, s, ttl = string.match(item, '^([^@]+)@([^@]+)@([^@]+)$')
      if a and s and ttl then
        local amt, seq, ttlMs = tonumber(a), tonumber(s), tonumber(ttl)
        if amt > 0 and ttlMs > 0 and not (cov > 0 and seq > 0 and seq < cov) then
          table.insert(kept, {amt, seq, now + ttlMs})
        end
      end
    end
    if #kept > 0 then
      redis.call('HSET', key, 'ep', ep, 'd:' .. me, encodeDebits(kept))
      touched = true
    end
  end
elseif debitsRaw ~= '' then
  for item in string.gmatch(debitsRaw, '[^,]+') do
    local a, s, ttl = string.match(item, '^([^@]+)@([^@]+)@([^@]+)$')
    if a and s and ttl then
      local amt, seq, ttlMs = tonumber(a), tonumber(s), tonumber(ttl)
      if amt > 0 and ttlMs > 0 then
        addDebit(key, h, me, amt, seq, now + ttlMs, now)
        redis.call('HSET', key, 'ep', ep)
        touched = true
      end
    end
  end
end
local holdArg = tonumber(ARGV[6])
local hval
if mode == 'set' then
  hval = holdArg
  if hval > 0 then
    redis.call('HSET', key, 'ep', ep, 'h:' .. me, ARGV[6])
    touched = true
  else
    redis.call('HDEL', key, 'h:' .. me, 'x:' .. me)
  end
else
  if holdArg ~= 0 then
    hval = redis.call('HINCRBY', key, 'h:' .. me, ARGV[6])
  else
    hval = tonumber(h['h:' .. me] or '0')
  end
  if hval <= 0 then
    redis.call('HDEL', key, 'h:' .. me, 'x:' .. me)
  else
    redis.call('HSET', key, 'ep', ep)
    touched = true
  end
end
if hval > 0 then
  redis.call('HSET', key, 'x:' .. me, int(now + lease))
end
if redis.call('EXISTS', key) == 1 then
  redis.call('PEXPIRE', key, idle)
  return 2
end
return 1`)

// peersScript checks/initializes the global ordered epoch key and renews the
// stream's lease among the app's streams (tagged with the active epoch),
// returning {epoch, changed (0|1), peer1, peer2, ...} where only peers
// matching epoch and with an unexpired lease are returned.
// KEYS[1]: epochKey; KEYS[2]: streamsKey (same {streams:<scope>} slot).
// ARGV: stream, expectedEpoch ("" if initializing), candidateUUID,
// peerLeaseMs (0 leaves), adopt (1 to register even if epoch differed).
var peersScript = redis.NewScript(luaCommon + `
local me, expected, cand = ARGV[1], ARGV[2], ARGV[3]
local lease, adopt = tonumber(ARGV[4]), ARGV[5] == '1'
local cur = redis.call('GET', KEYS[1])
local changed = 0
if not cur then
  local ems, eseq = splitEpoch(expected)
  local ms = math.max(now, ems)
  local seq = eseq + 1
  cur = int(ms) .. ':' .. int(seq) .. ':' .. cand
  redis.call('SET', KEYS[1], cur)
  if expected ~= '' then changed = 1 end
elseif expected ~= '' and cur ~= expected then
  changed = 1
end
if lease <= 0 then
  redis.call('HDEL', KEYS[2], me)
elseif changed == 0 or adopt then
  redis.call('HSET', KEYS[2], me, int(now + lease) .. ':' .. cur)
  redis.call('PEXPIRE', KEYS[2], int(lease * 4))
end
local out = {cur, changed}
local f = redis.call('HGETALL', KEYS[2])
for j = 1, #f, 2 do
  local sid, val = f[j], f[j + 1]
  local expStr, sep = string.match(val, '^([^:]+):(.*)$')
  local exp = tonumber(expStr or '0')
  if exp <= now then
    redis.call('HDEL', KEYS[2], sid)
  elseif sid ~= me and sep == cur then
    table.insert(out, sid)
  end
end
return out`)

// bumpEpochScript atomically advances epochKey from oldEpoch (or missing) to
// a strictly greater ordered epoch so concurrent detectors converge on one
// new epoch and stale writers from earlier epochs are refused.
// KEYS[1]: epochKey. ARGV[1]: oldEpoch, ARGV[2]: candidateUUID.
var bumpEpochScript = redis.NewScript(luaCommon + `
local old, cand = ARGV[1], ARGV[2]
local cur = redis.call('GET', KEYS[1])
if not cur then
  local oms, oseq = splitEpoch(old)
  local ms = math.max(now, oms)
  local next = int(ms) .. ':' .. int(oseq + 1) .. ':' .. cand
  redis.call('SET', KEYS[1], next)
  return next
end
if cur == old then
  local cms, cseq, cid = splitEpoch(cur)
  local next = int(cms) .. ':' .. int(cseq + 1) .. ':' .. cid
  redis.call('SET', KEYS[1], next)
  return next
end
return cur`)

// Epoch is the Redis instance epoch this stream is currently sharing, or ""
// while Redis is down or uninitialized.
func (s *Store) Epoch() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.downUntil) {
		return ""
	}
	return s.epoch
}

// Peers are the app's other live streams in the current epoch, as the last
// Redis call found them; none while Redis is out of reach.
func (s *Store) Peers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.downUntil) || s.epoch == "" {
		return nil
	}
	return append([]string(nil), s.peers...)
}

// SyncPeers actively checks Redis liveness and returns the current live peers
// and SharedEpoch to send on SyncUsageParams. If Redis is unreachable, it
// returns (nil, "") so OpenRails never excludes holds of peers not proven live
// in the same epoch.
func (s *Store) SyncPeers(ctx context.Context) ([]string, string) {
	if !s.Up(ctx) {
		return nil, ""
	}
	ep, changed, peers, err := s.runPeers(ctx, peerLease, false)
	if err != nil {
		if ctx.Err() == nil {
			s.fail()
		}
		return nil, ""
	}
	if changed {
		if err := s.adoptEpochAndRewrite(ctx, ep); err != nil {
			return nil, ""
		}
		return s.Peers(), s.Epoch()
	}
	return peers, ep
}

// Up reports whether to use Redis now: it answers, or it is time to try it
// again; an uninitialized epoch is learned first, and a stale view rewrites
// the stream's holds before returning true.
func (s *Store) Up(ctx context.Context) bool {
	s.mu.Lock()
	until, stale, ep := s.downUntil, s.stale, s.epoch
	s.mu.Unlock()
	if time.Now().Before(until) {
		return false
	}
	if ep == "" {
		if err := s.initEpoch(ctx); err != nil {
			if ctx.Err() == nil {
				s.fail()
			}
			return false
		}
	}
	if stale && s.Rewrite(ctx, false) != nil {
		if ctx.Err() == nil {
			s.fail()
		}
		return false
	}
	return true
}

func (s *Store) initEpoch(ctx context.Context) error {
	ep, _, _, err := s.runPeers(ctx, peerLease, true)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.epoch == "" {
		s.epoch = ep
	}
	s.mu.Unlock()
	return nil
}

// fail leaves Redis for a sync interval; holds are rewritten once it returns.
func (s *Store) fail() {
	s.mu.Lock()
	s.downUntil = time.Now().Add(allowances.SyncInterval)
	s.stale = true
	s.peers = nil
	s.mu.Unlock()
}

func (s *Store) markStale() {
	s.mu.Lock()
	s.stale = true
	s.mu.Unlock()
}

func (s *Store) touchActive() {
	s.mu.Lock()
	s.lastActive = time.Now()
	s.mu.Unlock()
}

func (s *Store) isKnownKeyLocked(key, ep string, now time.Time) bool {
	k, ok := s.known[key]
	if !ok || k.epoch != ep {
		return false
	}
	if now.Sub(k.at) > idle/2 {
		delete(s.known, key)
		return false
	}
	return true
}

func (s *Store) isKnownSentinelLocked(sent, ep string, now time.Time) bool {
	k, ok := s.knownSentinels[sent]
	if !ok || k.epoch != ep {
		return false
	}
	if now.Sub(k.at) > idle/2 {
		delete(s.knownSentinels, sent)
		return false
	}
	return true
}

func (s *Store) markKnownLocked(key, ep string, now time.Time) {
	s.known[key] = knownKey{epoch: ep, at: now}
	s.knownSentinels[sentinelKey(key)] = knownKey{epoch: ep, at: now}
}

// recordEpochTransitionLocked updates s.epoch to newEpoch and records every
// previously live peer as unreseeded in newEpoch so Admit will continue to
// refuse stale-epoch views until those peers rewrite into newEpoch or a fresh
// OpenRails sync answers under newEpoch.
func (s *Store) recordEpochTransitionLocked(newEpoch string) {
	if s.epoch == newEpoch {
		return
	}
	if s.epoch != "" {
		for _, p := range s.peers {
			if p != "" && p != s.stream {
				s.unreseeded[p] = true
			}
		}
		if len(s.unreseeded) > 0 {
			s.unreseededEpoch = newEpoch
		} else {
			s.unreseededEpoch = ""
		}
		clear(s.reseededKeys)
	}
	s.epoch = newEpoch
	clear(s.known)
	clear(s.knownSentinels)
}

func (s *Store) markPeersSeenLocked(ep string, list []string) {
	if s.unreseededEpoch != ep || len(s.unreseeded) == 0 {
		return
	}
	for _, p := range list {
		delete(s.unreseeded, p)
	}
	if len(s.unreseeded) == 0 {
		s.unreseededEpoch = ""
	}
}

// claimsReseededLocked reports whether every claim carries an answer fetched
// under the current epoch (or whose key has already had an answer from the
// current epoch published), meaning OpenRails already accounted for any dead
// peers from earlier epochs.
func (s *Store) claimsReseededLocked(claims []Claim) bool {
	if s.epoch == "" {
		return false
	}
	for _, c := range claims {
		if c.Answer.Epoch != s.epoch && s.reseededKeys[c.Key] != s.epoch {
			return false
		}
	}
	return true
}

// checkUnreseeded returns ErrWiped if prior peers from an earlier epoch have
// not yet rewritten into s.epoch and claims do not carry fresh answers from
// s.epoch.
func (s *Store) checkUnreseeded(ctx context.Context, claims []Claim) error {
	s.mu.Lock()
	pending := len(s.unreseeded) > 0 && !s.claimsReseededLocked(claims)
	s.mu.Unlock()
	if !pending {
		return nil
	}
	// Poll once in case missing peers checked into the new epoch since last call.
	ep, changed, _, err := s.runPeers(ctx, peerLease, true)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.fail()
		return errors.Join(ErrDown, err)
	}
	if changed {
		if aerr := s.adoptEpochAndRewrite(ctx, ep); aerr != nil {
			return aerr
		}
	}
	s.mu.Lock()
	stillPending := len(s.unreseeded) > 0 && !s.claimsReseededLocked(claims)
	s.mu.Unlock()
	if stillPending {
		return ErrWiped
	}
	return nil
}

// Admit decides claims in one call: -1 when every one fits, else the index
// of the first that does not. On Redis wipe or key eviction it immediately
// coordinates a peer rewrite into a new epoch and retries; if prior peers do
// not reseed in time it returns ErrWiped (and continues returning ErrWiped on
// subsequent calls with pre-wipe answers until prior peers reseed or a fresh
// OpenRails sync answers under the new epoch).
func (s *Store) Admit(ctx context.Context, claims []Claim) (int, error) {
	if len(claims) == 0 {
		return -1, nil
	}
	s.touchActive()
	initSentinel := false
	recovered := false
	for attempt := 0; attempt < 4; attempt++ {
		if !s.Up(ctx) {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			return 0, ErrDown
		}
		if err := s.checkUnreseeded(ctx, claims); err != nil {
			return 0, err
		}
		got, ep, err := s.admit(ctx, claims, initSentinel)
		if errors.Is(err, errNoScript) {
			continue
		}
		if err != nil {
			return 0, err
		}
		switch {
		case got >= 0:
			return got - 1, nil
		case got == -3:
			// Cold customer: verify global epoch before initializing sentinel.
			cur, gerr := s.getEpoch(ctx)
			if gerr != nil {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				s.fail()
				return 0, errors.Join(ErrDown, gerr)
			}
			if cur == ep {
				initSentinel = true
				continue
			}
			// Global epoch is missing or changed: Redis was wiped!
			if recovered {
				return 0, ErrWiped
			}
			if rerr := s.handleLoss(ctx, ep); rerr != nil {
				return 0, rerr
			}
			recovered = true
			initSentinel = true
			continue
		case got == -4:
			return 0, ErrWiped
		case got == -1 || got == -2:
			// -1: sentinel missing/mismatched (wipe); -2: known key evicted.
			if recovered {
				return 0, ErrWiped
			}
			if rerr := s.handleLoss(ctx, ep); rerr != nil {
				return 0, rerr
			}
			recovered = true
			initSentinel = true
			continue
		}
	}
	return 0, ErrWiped
}

func (s *Store) admit(ctx context.Context, claims []Claim, initSentinel bool) (int, string, error) {
	s.rw.RLock()
	defer s.rw.RUnlock()
	now := time.Now()
	sent := sentinelKey(claims[0].Key)
	keys := make([]string, 1+len(claims))
	keys[0] = sent
	s.mu.Lock()
	ep := s.epoch
	expectSent := 0
	if !initSentinel && s.isKnownSentinelLocked(sent, ep, now) {
		expectSent = 1
	}
	initFlag := 0
	if initSentinel {
		initFlag = 1
	}
	args := []any{s.stream, ep, holdLease.Milliseconds(), idle.Milliseconds(), expectSent, initFlag}
	deltas := make([]int64, len(claims))
	for i, c := range claims {
		keys[1+i] = c.Key
		s.held[c.Key] += c.Cost
		if d := s.pending[c.Key]; d != 0 {
			deltas[i] = d
			delete(s.pending, c.Key)
		}
		awp := 0
		if c.WhilePositive {
			awp = 1
		}
		expectExists := 0
		if s.isKnownKeyLocked(c.Key, ep, now) {
			expectExists = 1
		}
		freshAnswer := 0
		if ep != "" && (c.Answer.Epoch == ep || s.reseededKeys[c.Key] == ep) {
			freshAnswer = 1
		}
		args = append(args, c.Cost, awp, c.Credit, expectExists,
			c.Standing, c.AsOf.UnixMilli(), c.Version, c.CoveredSeq, c.OwnSeq,
			c.Drain, c.Rate.Used, c.Rate.Capacity, c.Rate.WindowMS, deltas[i], freshAnswer)
	}
	s.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	got, err := s.eval(cctx, admitScript, keys, args...).Int()
	if err != nil || got != 0 {
		s.mu.Lock()
		for i, c := range claims {
			s.held[c.Key] -= c.Cost
			if (err != nil || got < 0) && deltas[i] != 0 {
				s.pending[c.Key] += deltas[i]
			}
		}
		s.mu.Unlock()
	} else {
		s.mu.Lock()
		if s.epoch == ep {
			for _, c := range claims {
				s.markKnownLocked(c.Key, ep, now)
			}
		}
		s.mu.Unlock()
	}
	switch {
	case err == nil:
		return got, ep, nil
	case errors.Is(err, errNoScript):
		return 0, ep, err
	case ctx.Err() != nil:
		return 0, ep, ctx.Err()
	}
	s.fail()
	return 0, ep, errors.Join(ErrDown, err)
}

// getEpoch reads the global epoch key from Redis.
func (s *Store) getEpoch(ctx context.Context) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	val, err := s.rdb.Get(cctx, s.epochKey()).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return val, err
}

// handleLoss responds to a detected wipe or key eviction: CAS-advances the
// ordered epoch so all detectors converge on one new epoch, records prior
// live peers as unreseeded, rewrites this stream's holds into the new epoch,
// notifies peers via Pub/Sub, and waits briefly for prior live peers to
// rewrite into the new epoch.
func (s *Store) handleLoss(ctx context.Context, oldEpoch string) error {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	cand := uuid.NewString()
	newEpoch, err := s.evalLoad(cctx, bumpEpochScript, []string{s.epochKey()}, oldEpoch, cand).Text()
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.fail()
		return errors.Join(ErrDown, err)
	}
	if err := s.adoptEpochAndRewrite(ctx, newEpoch); err != nil {
		return err
	}
	// Wake all live peers immediately via Pub/Sub.
	pctx, pcancel := context.WithTimeout(ctx, timeout)
	_ = s.rdb.Publish(pctx, s.wipeChannel(), newEpoch).Err()
	pcancel()

	s.mu.Lock()
	needWait := len(s.unreseeded) > 0
	s.mu.Unlock()
	if !needWait {
		return nil
	}
	deadline := time.Now().Add(reseedWait)
	for {
		_, _, _, perr := s.runPeers(ctx, peerLease, true)
		if perr == nil {
			s.mu.Lock()
			done := len(s.unreseeded) == 0
			s.mu.Unlock()
			if done {
				return nil
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return ErrWiped
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(reseedPoll):
		}
	}
}

func (s *Store) adoptEpochAndRewrite(ctx context.Context, newEpoch string) error {
	s.mu.Lock()
	s.recordEpochTransitionLocked(newEpoch)
	s.stale = true
	s.mu.Unlock()
	if err := s.Rewrite(ctx, false); err != nil {
		if ctx.Err() == nil {
			s.fail()
		}
		return err
	}
	return nil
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

// evalLoad runs a script by its hash, loading and retrying once on NOSCRIPT.
func (s *Store) evalLoad(ctx context.Context, script *redis.Script, keys []string, args ...any) *redis.Cmd {
	cmd := script.EvalSha(ctx, s.rdb, keys, args...)
	if err := cmd.Err(); err != nil && redis.HasErrorPrefix(err, "NOSCRIPT") {
		if lerr := script.Load(ctx, s.rdb).Err(); lerr != nil {
			return cmd
		}
		cmd = script.EvalSha(ctx, s.rdb, keys, args...)
	}
	return cmd
}

func (s *Store) runPeers(ctx context.Context, lease time.Duration, adopt bool) (epoch string, changed bool, peers []string, err error) {
	s.mu.Lock()
	expected := s.epoch
	s.mu.Unlock()
	adoptFlag := 0
	if adopt {
		adoptFlag = 1
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cand := uuid.NewString()
	cmd := s.evalLoad(cctx, peersScript, []string{s.epochKey(), s.streamsKey()}, s.stream, expected, cand, lease.Milliseconds(), adoptFlag)
	res, err := cmd.Slice()
	if err != nil {
		return "", false, nil, err
	}
	ep, ch, list, err := decodePeers(res)
	if err != nil {
		return "", false, nil, err
	}
	s.mu.Lock()
	if !ch || adopt {
		if s.epoch == "" {
			s.epoch = ep
		} else if adopt && s.epoch != ep {
			s.recordEpochTransitionLocked(ep)
		}
		s.markPeersSeenLocked(ep, list)
		s.peers = list
	}
	s.mu.Unlock()
	return ep, ch, list, nil
}

func decodePeers(res []any) (epoch string, changed bool, peers []string, err error) {
	if len(res) < 2 {
		return "", false, nil, fmt.Errorf("gateview: malformed peers reply")
	}
	ep, ok1 := res[0].(string)
	ch, ok2 := res[1].(int64)
	if !ok1 || !ok2 {
		return "", false, nil, fmt.Errorf("gateview: malformed peers reply")
	}
	peers = make([]string, 0, len(res)-2)
	for _, v := range res[2:] {
		if str, ok := v.(string); ok && str != "" {
			peers = append(peers, str)
		}
	}
	return ep, ch != 0, peers, nil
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
	s.lastActive = time.Now()
	s.mu.Unlock()
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// write is one writeScript call.
type write struct {
	set           bool
	hold          int64
	answer        *Answer
	debits        []debitSpec
	replaceDebits bool
}

type debitSpec struct {
	amount int64
	seq    int64
	ttlMS  int64
}

func encodeDebitSpecs(specs []debitSpec) string {
	if len(specs) == 0 {
		return ""
	}
	var b strings.Builder
	for i, d := range specs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(d.amount, 10))
		b.WriteByte('@')
		b.WriteString(strconv.FormatInt(d.seq, 10))
		b.WriteByte('@')
		b.WriteString(strconv.FormatInt(d.ttlMS, 10))
	}
	return b.String()
}

// exec writes lines, each in one call, with the stream's lease among the
// app's streams, and answers the lines that landed. A batch is never sent
// again: what did not land is rewritten.
func (s *Store) exec(ctx context.Context, writes map[string]*write, lease time.Duration, adopt bool) (map[string]bool, error) {
	s.mu.Lock()
	ep := s.epoch
	s.mu.Unlock()
	if ep == "" && lease > 0 {
		if err := s.initEpoch(ctx); err != nil {
			return nil, err
		}
		s.mu.Lock()
		ep = s.epoch
		s.mu.Unlock()
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	pipe := s.rdb.Pipeline()
	cmds := make(map[string]*redis.Cmd, len(writes))
	for key, w := range writes {
		mode, standing, asOf, ver, cov, ownSeq, drain, rate := "add", "", int64(0), int64(0), int64(0), int64(0), int64(0), Rate{}
		if w.set {
			mode = "set"
		}
		if a := w.answer; a != nil {
			standing = strconv.FormatInt(a.Standing, 10)
			asOf = a.AsOf.UnixMilli()
			ver = a.Version
			cov = a.CoveredSeq
			ownSeq = a.OwnSeq
			drain = a.Drain
			rate = a.Rate
		}
		repFlag := 0
		if w.replaceDebits {
			repFlag = 1
		}
		cmds[key] = writeScript.EvalSha(cctx, pipe, []string{sentinelKey(key), key},
			s.stream, ep, holdLease.Milliseconds(), idle.Milliseconds(),
			mode, w.hold, standing, asOf, ver, cov, ownSeq, drain, rate.Used, rate.Capacity, rate.WindowMS,
			encodeDebitSpecs(w.debits), repFlag)
	}
	adoptFlag := 0
	if adopt {
		adoptFlag = 1
	}
	peersCmd := peersScript.EvalSha(cctx, pipe, []string{s.epochKey(), s.streamsKey()},
		s.stream, ep, uuid.NewString(), lease.Milliseconds(), adoptFlag)
	_, err := pipe.Exec(cctx)
	landed := make(map[string]bool, len(cmds))
	exists := make(map[string]bool, len(cmds))
	noScript := false
	epochMismatch := false
	now := time.Now()
	for key, c := range cmds {
		if cerr := c.Err(); cerr == nil {
			v, _ := c.Int()
			if v >= 1 {
				landed[key] = true
				if v == 2 {
					exists[key] = true
				}
			} else if v == -1 {
				epochMismatch = true
			}
		} else if redis.HasErrorPrefix(cerr, "NOSCRIPT") {
			noScript = true
		}
	}
	var newEp string
	var seenPeers []string
	if res, perr := peersCmd.Slice(); perr == nil {
		if curEp, ch, list, derr := decodePeers(res); derr == nil {
			seenPeers = list
			if ch {
				epochMismatch = true
				newEp = curEp
			} else {
				s.mu.Lock()
				if s.epoch == "" {
					s.epoch = curEp
				}
				s.markPeersSeenLocked(curEp, list)
				s.peers = list
				for key := range landed {
					if s.epoch == ep {
						if exists[key] {
							s.markKnownLocked(key, ep, now)
						} else {
							delete(s.known, key)
							s.knownSentinels[sentinelKey(key)] = knownKey{epoch: ep, at: now}
						}
					}
				}
				s.mu.Unlock()
			}
		}
	} else if redis.HasErrorPrefix(perr, "NOSCRIPT") {
		noScript = true
	}
	if noScript {
		_ = writeScript.Load(cctx, s.rdb).Err()
		_ = peersScript.Load(cctx, s.rdb).Err()
		return nil, errNoScript
	}
	if epochMismatch {
		if newEp != "" {
			s.mu.Lock()
			s.recordEpochTransitionLocked(newEp)
			s.markPeersSeenLocked(newEp, seenPeers)
			s.stale = true
			s.mu.Unlock()
		} else {
			s.markStale()
		}
		return nil, errEpochChanged
	}
	return landed, err
}

// done records a batch that did not all land: Redis out of reach is left
// for a sync interval; either way the holds are rewritten before the next
// write.
func (s *Store) done(ctx context.Context, err error) error {
	switch {
	case err == nil:
	case errors.Is(err, errNoScript) || errors.Is(err, errEpochChanged) || ctx.Err() != nil:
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
	_, err := s.exec(ctx, writes, peerLease, false)
	return s.done(ctx, err)
}

// Publish writes a sync: its answers, the usage it settled (at commitSeq)
// moving atomically from the stream's hold into its settled debit record
// (with any an earlier publish did not land), the pending changes, and the
// leases of every line the stream holds.
func (s *Store) Publish(ctx context.Context, answers map[string]Answer, settled map[string]int64, commitSeq int64) {
	s.touchActive()
	s.mu.Lock()
	for k, n := range settled {
		if n > 0 {
			s.settling[k] = appendSettledChunk(s.settling[k], settledChunk{amount: n, seq: commitSeq})
		}
	}
	s.mu.Unlock()
	for attempt := 0; attempt < 2; attempt++ {
		if !s.Up(ctx) {
			return
		}
		err := s.publishOnce(ctx, answers)
		if !errors.Is(err, errEpochChanged) && !errors.Is(err, errNoScript) {
			return
		}
	}
}

func (s *Store) publishOnce(ctx context.Context, answers map[string]Answer) error {
	s.rw.RLock()
	defer s.rw.RUnlock()
	s.mu.Lock()
	ep := s.epoch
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
		if a.Epoch != "" && ep != "" && a.Epoch != ep {
			continue
		}
		ans := a
		w(k).answer = &ans
	}
	carried := make(map[string][]settledChunk, len(s.settling))
	for k, chunks := range s.settling {
		cp := append([]settledChunk(nil), chunks...)
		carried[k] = cp
		wk := w(k)
		for _, ch := range cp {
			wk.hold -= ch.amount
			wk.debits = append(wk.debits, debitSpec{amount: ch.amount, seq: ch.seq, ttlMS: settledTTL.Milliseconds()})
		}
	}
	s.mu.Unlock()
	landed, err := s.exec(ctx, writes, peerLease, false)
	now := time.Now()
	s.mu.Lock()
	for k, a := range answers {
		if landed[k] && a.Epoch != "" && a.Epoch == ep && s.epoch == ep {
			s.reseededKeys[k] = ep
		}
	}
	for k, chunks := range carried {
		if landed[k] {
			var total int64
			for _, ch := range chunks {
				total += ch.amount
				s.recentDebits[k] = appendDebitEntry(s.recentDebits[k], debitEntry{amount: ch.amount, seq: ch.seq, exp: now.Add(settledTTL)}, now)
			}
			s.held[k] -= total
			s.settling[k] = subtractSettledChunks(s.settling[k], chunks)
			if len(s.settling[k]) == 0 {
				delete(s.settling, k)
			}
		}
	}
	s.mu.Unlock()
	return s.done(ctx, err)
}

func appendSettledChunk(list []settledChunk, ch settledChunk) []settledChunk {
	for i := range list {
		if list[i].seq == ch.seq {
			list[i].amount += ch.amount
			return list
		}
	}
	return append(list, ch)
}

func subtractSettledChunks(list, done []settledChunk) []settledChunk {
	for _, d := range done {
		for i := range list {
			if list[i].seq == d.seq {
				list[i].amount -= d.amount
				break
			}
		}
	}
	out := list[:0]
	for _, ch := range list {
		if ch.amount > 0 {
			out = append(out, ch)
		}
	}
	return out
}

func appendDebitEntry(list []debitEntry, entry debitEntry, now time.Time) []debitEntry {
	out := make([]debitEntry, 0, len(list)+1)
	merged := false
	for _, e := range list {
		if !e.exp.After(now) {
			continue
		}
		if e.seq == entry.seq {
			e.amount += entry.amount
			if entry.exp.After(e.exp) {
				e.exp = entry.exp
			}
			merged = true
		}
		out = append(out, e)
	}
	if !merged {
		out = append(out, entry)
	}
	for len(out) > maxDebitEntries {
		out[0].amount += out[1].amount
		if out[1].seq > out[0].seq {
			out[0].seq = out[1].seq
		}
		if out[1].exp.After(out[0].exp) {
			out[0].exp = out[1].exp
		}
		out = append(out[:1], out[2:]...)
	}
	return out
}

// refreshEpochOnly learns or initializes the active global epoch without
// registering this stream in streamsKey yet, so peers never observe this
// stream in the new epoch before its Rewrite holds have landed.
func (s *Store) refreshEpochOnly(ctx context.Context) error {
	cur, err := s.getEpoch(ctx)
	if err != nil {
		return err
	}
	if cur == "" {
		s.mu.Lock()
		oldEp := s.epoch
		s.mu.Unlock()
		cctx, cancel := context.WithTimeout(ctx, timeout)
		cur, err = s.evalLoad(cctx, bumpEpochScript, []string{s.epochKey()}, oldEp, uuid.NewString()).Text()
		cancel()
		if err != nil {
			return err
		}
	}
	s.mu.Lock()
	if s.epoch == "" {
		s.epoch = cur
	} else if s.epoch != cur {
		s.recordEpochTransitionLocked(cur)
	}
	s.mu.Unlock()
	return nil
}

// Rewrite sets the stream's hold (and live settled debits) on every line it
// holds or changed from held, alone: no other write of the stream is in
// flight. Before writing, it refreshes the active Redis epoch without
// registering in streamsKey yet so peers never see this stream in the new
// epoch before its holds have landed. Closing, it leaves every line and the
// app's streams. Setting is idempotent: a batch Redis lost its scripts for or
// whose epoch advanced concurrently is sent again.
func (s *Store) Rewrite(ctx context.Context, closing bool) error {
	s.rw.Lock()
	defer s.rw.Unlock()
	if !closing {
		if err := s.refreshEpochOnly(ctx); err != nil {
			return err
		}
	}
	now := time.Now()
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
		clear(s.recentDebits)
	} else {
		for k, debits := range s.recentDebits {
			var live []debitEntry
			var specs []debitSpec
			for _, d := range debits {
				if rem := d.exp.Sub(now); rem > 0 && d.amount > 0 {
					live = append(live, d)
					specs = append(specs, debitSpec{amount: d.amount, seq: d.seq, ttlMS: rem.Milliseconds()})
				}
			}
			if len(live) == 0 {
				delete(s.recentDebits, k)
				continue
			}
			s.recentDebits[k] = live
			wk := writes[k]
			if wk == nil {
				wk = &write{set: true, hold: max(s.held[k], 0)}
				writes[k] = wk
			}
			wk.debits = specs
			wk.replaceDebits = true
		}
	}
	s.mu.Unlock()
	lease := peerLease
	if closing {
		lease = 0
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		_, err = s.exec(ctx, writes, lease, true)
		if !errors.Is(err, errNoScript) && !errors.Is(err, errEpochChanged) {
			break
		}
		if !closing && errors.Is(err, errEpochChanged) {
			if rerr := s.refreshEpochOnly(ctx); rerr != nil {
				return rerr
			}
		}
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.stale = false
	s.mu.Unlock()
	return nil
}

// Run writes pending changes in batches, maintains the stream's short peer
// heartbeat, subscribes to wipe/eviction broadcasts for immediate peer
// rewrites, and rewrites holds every rewriteEvery until stop closes. It
// waits for its wipe subscriber to close before returning.
func (s *Store) Run(stop <-chan struct{}) {
	var wg sync.WaitGroup
	wg.Go(func() { s.watchWipes(stop) })
	defer wg.Wait()

	var retry <-chan time.Time
	heartbeat := time.NewTicker(peerHeartbeat)
	defer heartbeat.Stop()
	rewrite := time.NewTicker(rewriteEvery)
	defer rewrite.Stop()
	for {
		select {
		case <-stop:
			return
		case <-s.kick:
			retry = nil
			select {
			case <-stop:
				return
			case <-time.After(batch):
			}
			if s.Flush(context.Background()) != nil {
				retry = time.After(allowances.SyncInterval)
			}
		case <-retry:
			retry = nil
			if s.Flush(context.Background()) != nil {
				retry = time.After(allowances.SyncInterval)
			}
		case <-heartbeat.C:
			if s.shouldHeartbeat() {
				ep, changed, _, err := s.runPeers(context.Background(), peerLease, false)
				if err != nil {
					s.fail()
					retry = time.After(allowances.SyncInterval)
				} else if changed {
					_ = s.adoptEpochAndRewrite(context.Background(), ep)
				}
			}
		case <-rewrite.C:
			if s.shouldRewrite() {
				s.markStale()
				if s.Flush(context.Background()) != nil {
					retry = time.After(allowances.SyncInterval)
				}
			}
		}
	}
}

func (s *Store) shouldHeartbeat() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.downUntil) || s.epoch == "" {
		return false
	}
	return len(s.held) > 0 || len(s.recentDebits) > 0 || time.Since(s.lastActive) < 2*peerLease
}

func (s *Store) shouldRewrite() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.downUntil) {
		return false
	}
	return len(s.held) > 0 || len(s.pending) > 0 || len(s.recentDebits) > 0 || s.stale
}

func (s *Store) watchWipes(stop <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-stop
		cancel()
	}()
	for {
		select {
		case <-stop:
			return
		default:
		}
		ps := s.rdb.Subscribe(ctx, s.wipeChannel())
		ch := ps.Channel()
	readLoop:
		for {
			select {
			case <-stop:
				_ = ps.Close()
				return
			case msg, ok := <-ch:
				if !ok {
					break readLoop
				}
				newEpoch := msg.Payload
				if newEpoch == "" {
					continue
				}
				s.mu.Lock()
				same := s.epoch == newEpoch && !s.stale
				s.mu.Unlock()
				if !same {
					_ = s.adoptEpochAndRewrite(ctx, newEpoch)
				}
			}
		}
		_ = ps.Close()
		select {
		case <-stop:
			return
		case <-time.After(pubsubBackoff):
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
