package admissionstate

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// luaCommon formats integers with %d (Lua prints a large double in exponent
// form) and counts: a rate counter is its level in units and the instant
// (ms) it was at, drained at cap per window since; a rolling or fixed one
// its buckets.
const luaCommon = `
local function int(v) return string.format('%d', v) end
local function rateAt(key, t, w, cap)
  local v = redis.call('GET', key)
  if not v then return 0, t end
  local i = string.find(v, ':')
  local level, t0 = tonumber(string.sub(v, 1, i - 1)), tonumber(string.sub(v, i + 1))
  if t0 > t then t = t0 end
  if cap > 0 then level = level - (t - t0) * cap / (w * 1000) end
  if level < 0 then level = 0 end
  return level, t
end
local function level(key, kind, w, b, cap, p, now)
  if kind == '1' then
    local l = rateAt(key, now, w, cap)
    return math.ceil(l - 0.000001), -1
  end
  local from = math.floor((now / 1000 - w) / b) * b
  if kind == '2' then from = math.floor((now / 1000 - p) / b) * b + p end
  local g = redis.call('HGETALL', key)
  local sum, oldest = 0, nil
  for j = 1, #g, 2 do
    local start = tonumber(g[j])
    if start >= from then
      local u = tonumber(g[j + 1])
      sum = sum + u
      if u ~= 0 and (oldest == nil or start < oldest) then oldest = start end
    end
  end
  if oldest == nil then oldest = -1 end
  return sum, oldest
end
local function count(key, kind, w, b, cap, p, at, units, now)
  if kind == '1' then
    local l, t = rateAt(key, at, w, cap)
    l = l + units
    if l <= 0 then redis.call('DEL', key) return end
    local keep = 86400000
    if cap > 0 then keep = math.ceil(l * w * 1000 / cap) + t - now + 1000 end
    if keep > 0 then redis.call('SET', key, string.format('%.6f', l) .. ':' .. int(t), 'PX', int(keep)) else redis.call('DEL', key) end
    return
  end
  local start = math.floor((at / 1000 - p) / b) * b + p
  local keep = (start + b + w) * 1000 - now
  if keep > 0 then
    local fresh = redis.call('HEXISTS', key, int(start)) == 0
    redis.call('HINCRBY', key, int(start), int(units))
    if fresh then
      -- A new bucket: drop the ones past every window.
      local from = math.floor((now / 1000 - w - p) / b) * b + p
      for _, f in ipairs(redis.call('HKEYS', key)) do
        if tonumber(f) < from then redis.call('HDEL', key, f) end
      end
    end
    if redis.call('PTTL', key) < keep then redis.call('PEXPIRE', key, int(keep)) end
  end
end
`

// replaceScript replaces one stream's holds on one customer. KEYS: the
// holds. ARGV: stream, now (ms), lease (ms), idle (ms), sharedEpoch, holds,
// then each hold's allowance, unit and amount.
var replaceScript = redis.NewScript(luaCommon + `
local key, stream = KEYS[1], ARGV[1]
local now, lease, idle, epoch, n = tonumber(ARGV[2]), tonumber(ARGV[3]), tonumber(ARGV[4]), ARGV[5], tonumber(ARGV[6])
local suffix = '|' .. stream
for _, k in ipairs(redis.call('HKEYS', key)) do
  if string.sub(k, 1, 2) == 'h|' and string.sub(k, -#suffix) == suffix then redis.call('HDEL', key, k) end
end
redis.call('HDEL', key, 'x|' .. stream, 'e|' .. stream)
for i = 1, n do
  local a = 6 + (i - 1) * 3
  redis.call('HSET', key, 'h|' .. ARGV[a + 1] .. '|' .. ARGV[a + 2] .. suffix, ARGV[a + 3])
end
if n > 0 then
  redis.call('HSET', key, 'x|' .. stream, int(now + lease))
  if epoch ~= '' then
    redis.call('HSET', key, 'e|' .. stream, epoch)
  end
  redis.call('PEXPIRE', key, idle)
end
return 1`)

// countScript adds counts to throttles. KEYS: each count's throttle. ARGV:
// now (ms), then each count's kind (0 rolling, 1 rate, 2 fixed), window
// (s), bucket (s), capacity, phase (s), at (ms) and units.
var countScript = redis.NewScript(luaCommon + `
local now = tonumber(ARGV[1])
for i = 1, #KEYS do
  local a = 1 + (i - 1) * 7
  count(KEYS[i], ARGV[a + 1], tonumber(ARGV[a + 2]), tonumber(ARGV[a + 3]), tonumber(ARGV[a + 4]), tonumber(ARGV[a + 5]), tonumber(ARGV[a + 6]), tonumber(ARGV[a + 7]), now)
end
return 1`)

// takeScript is Take: every take fits its capacity less its counter's level
// and the live holds of its allowance, or nothing is taken; a counter two
// takes share counts once. KEYS: the holds, the take's record, then each
// take's throttle. ARGV: now (ms), the record's lifetime (ms), then each
// take's kind, window (s), bucket (s), capacity, allowance, units,
// admit-while-positive (1), meter and phase (s). It answers the first take
// that does not fit (from 0), or -1, and records, in a hash, the answer (r),
// now (a) and each counter it counted (k:<key>: kind|window|bucket|capacity|
// units|meter|phase); a recorded take answers as first recorded.
var takeScript = redis.NewScript(luaCommon + `
local now, keep = tonumber(ARGV[1]), tonumber(ARGV[2])
local rec = redis.call('HGET', KEYS[2], 'r')
if rec then return tonumber(rec) end
local f = redis.call('HGETALL', KEYS[1])
local h = {}
for i = 1, #f, 2 do h[f[i]] = f[i + 1] end
local held = {}
for k, v in pairs(h) do
  if string.sub(k, 1, 2) == 'h|' then
    local stream = string.match(k, '|([^|]*)$')
    if tonumber(h['x|' .. stream] or '0') > now then
      local allowance = string.match(string.sub(k, 3), '^([^|]*)')
      held[allowance] = (held[allowance] or 0) + tonumber(v)
    end
  end
end
local refused = -1
for i = 3, #KEYS do
  local a = 2 + (i - 3) * 9
  local kind, w, b, cap = ARGV[a + 1], tonumber(ARGV[a + 2]), tonumber(ARGV[a + 3]), tonumber(ARGV[a + 4])
  local units, awp = tonumber(ARGV[a + 6]), ARGV[a + 7] == '1'
  local used = level(KEYS[i], kind, w, b, cap, tonumber(ARGV[a + 9]), now)
  local left = cap - used - (held[ARGV[a + 5]] or 0)
  if awp and left <= 0 or not awp and left < units then
    refused = i - 3
    break
  end
end
redis.call('HSET', KEYS[2], 'r', int(refused), 'a', int(now))
if refused < 0 then
  for i = 3, #KEYS do
    if redis.call('HEXISTS', KEYS[2], 'k:' .. KEYS[i]) == 0 then
      local a = 2 + (i - 3) * 9
      count(KEYS[i], ARGV[a + 1], tonumber(ARGV[a + 2]), tonumber(ARGV[a + 3]), tonumber(ARGV[a + 4]), tonumber(ARGV[a + 9]), now, tonumber(ARGV[a + 6]), now)
      redis.call('HSET', KEYS[2], 'k:' .. KEYS[i], ARGV[a + 1] .. '|' .. ARGV[a + 2] .. '|' .. ARGV[a + 3] .. '|' .. ARGV[a + 4] .. '|' .. ARGV[a + 6] .. '|' .. ARGV[a + 8] .. '|' .. ARGV[a + 9])
    end
  end
end
redis.call('PEXPIRE', KEYS[2], int(keep))
return refused`)

// releaseScript is Release once its record is read: while the record still
// holds a take that took, it drops the record and gives back what it took
// of the counters named. KEYS: the record, then each counter to give back.
// ARGV: now (ms), then each counter's kind, window (s), bucket (s),
// capacity, phase (s) and units. It answers 1 when it gave back.
var releaseScript = redis.NewScript(luaCommon + `
local now = tonumber(ARGV[1])
local result, at = redis.call('HGET', KEYS[1], 'r'), redis.call('HGET', KEYS[1], 'a')
redis.call('DEL', KEYS[1])
if not result or tonumber(result) ~= -1 then return 0 end
for i = 2, #KEYS do
  local a = 1 + (i - 2) * 6
  count(KEYS[i], ARGV[a + 1], tonumber(ARGV[a + 2]), tonumber(ARGV[a + 3]), tonumber(ARGV[a + 4]), tonumber(ARGV[a + 5]), tonumber(at), -tonumber(ARGV[a + 6]), now)
end
return 1`)

// readScript is Read. KEYS: the holds, then the throttles. ARGV: self stream
// ("" when none), peer streams left out (comma separated), sharedEpoch ("" when
// none), now (ms), then each throttle's kind, window (s), bucket (s), capacity
// and phase (s). A fixed window counts only its current bucket.
var readScript = redis.NewScript(luaCommon + `
local self_stream, req_epoch, now = ARGV[1], ARGV[3], tonumber(ARGV[4])
local except = {}
for s in string.gmatch(ARGV[2], '[^,]+') do except[s] = true end
local out = {}
local f = redis.call('HGETALL', KEYS[1])
local h = {}
for i = 1, #f, 2 do h[f[i]] = f[i + 1] end
local held = {}
for k, v in pairs(h) do
  if string.sub(k, 1, 2) == 'h|' then
    local stream = string.match(k, '|([^|]*)$')
    local excluded = false
    if self_stream ~= '' then
      excluded = (stream == self_stream) or (req_epoch ~= '' and except[stream] and h['e|' .. stream] == req_epoch)
    elseif req_epoch ~= '' then
      excluded = (except[stream] and h['e|' .. stream] == req_epoch)
    else
      excluded = except[stream] == true
    end
    if not excluded and tonumber(h['x|' .. stream] or '0') > now then
      local hk = string.sub(k, 3, #k - #stream - 1)
      held[hk] = (held[hk] or 0) + tonumber(v)
    end
  end
end
local n = 0
for _ in pairs(held) do n = n + 1 end
table.insert(out, n)
for hk, v in pairs(held) do
  table.insert(out, hk)
  table.insert(out, v)
end
for i = 2, #KEYS do
  local a = 4 + (i - 2) * 5
  local used, oldest = level(KEYS[i], ARGV[a + 1], tonumber(ARGV[a + 2]), tonumber(ARGV[a + 3]), tonumber(ARGV[a + 4]), tonumber(ARGV[a + 5]), now)
  table.insert(out, used)
  table.insert(out, oldest)
end
return out`)

// eval runs one script per call in a pipeline, loading it once when Redis
// does not know it.
func (s *Store) eval(ctx context.Context, script *redis.Script, calls []call) ([]*redis.Cmd, error) {
	run := func() ([]*redis.Cmd, error) {
		pipe := s.rdb.Pipeline()
		cmds := make([]*redis.Cmd, len(calls))
		for i, c := range calls {
			cmds[i] = script.EvalSha(ctx, pipe, c.keys, c.args...)
		}
		_, err := pipe.Exec(ctx)
		return cmds, err
	}
	cmds, err := run()
	if err != nil && redis.HasErrorPrefix(err, "NOSCRIPT") {
		if err := script.Load(ctx, s.rdb).Err(); err != nil {
			return nil, fmt.Errorf("admissionstate: load script: %w", err)
		}
		cmds, err = run()
	}
	if err != nil {
		return nil, fmt.Errorf("admissionstate: %w", err)
	}
	return cmds, nil
}

type call struct {
	keys []string
	args []any
}

func (s *Store) redisCount(ctx context.Context, merchant, customer uuid.UUID, now time.Time, counts []Count) error {
	c := call{args: []any{now.UnixMilli()}}
	for _, n := range counts {
		c.keys = append(c.keys, throttleKey(merchant, customer, n.Throttle))
		c.args = append(c.args, n.kind(), n.WindowSeconds, n.BucketSeconds(), clamp(n.Capacity), n.PhaseSeconds, n.At.UnixMilli(), clamp(n.Units))
	}
	_, err := s.eval(ctx, countScript, []call{c})
	return err
}

func (s *Store) redisTake(ctx context.Context, merchant, customer uuid.UUID, now time.Time, id string, takes []Take) (int, error) {
	c := call{keys: []string{holdsKey(merchant, customer), takeKey(merchant, customer, id)}, args: []any{now.UnixMilli(), keepTake(takes).Milliseconds()}}
	for _, t := range takes {
		awp := "0"
		if t.AdmitWhilePositive {
			awp = "1"
		}
		c.keys = append(c.keys, throttleKey(merchant, customer, t.Throttle))
		c.args = append(c.args, t.kind(), t.WindowSeconds, t.BucketSeconds(), clamp(t.Capacity), t.Allowance, clamp(t.Units), awp, t.Meter, t.PhaseSeconds)
	}
	cmds, err := s.eval(ctx, takeScript, []call{c})
	if err != nil {
		return 0, err
	}
	refused, err := cmds[0].Int()
	if err != nil {
		return 0, fmt.Errorf("admissionstate: take: %w", err)
	}
	return refused, nil
}

// redisRelease reads the take's record, then gives back (apply) what it
// recorded that givesBack admits.
func (s *Store) redisRelease(ctx context.Context, merchant, customer uuid.UUID, now time.Time, id string, fixedOnly, apply bool) ([]string, error) {
	record := takeKey(merchant, customer, id)
	fields, err := s.rdb.HGetAll(ctx, record).Result()
	if err != nil {
		return nil, fmt.Errorf("admissionstate: release: %w", err)
	}
	took := fields["r"] == "-1"
	atMS, _ := strconv.ParseInt(fields["a"], 10, 64)
	at := time.UnixMilli(atMS)
	c := call{keys: []string{record}, args: []any{now.UnixMilli()}}
	var gave []string
	for field, spec := range fields {
		key, ok := strings.CutPrefix(field, "k:")
		parts := strings.Split(spec, "|")
		if !ok || len(parts) != 7 || !took {
			continue
		}
		w, _ := strconv.Atoi(parts[1])
		phase, _ := strconv.ParseInt(parts[6], 10, 64)
		t := Throttle{Meter: parts[5], Rate: parts[0] == "1", Fixed: parts[0] == "2", WindowSeconds: w, PhaseSeconds: phase}
		if !givesBack(t, at, now, fixedOnly) {
			continue
		}
		c.keys = append(c.keys, key)
		c.args = append(c.args, parts[0], parts[1], parts[2], parts[3], parts[6], parts[4])
		if !slices.Contains(gave, t.Meter) {
			gave = append(gave, t.Meter)
		}
	}
	if !apply || len(fields) == 0 {
		return gave, nil
	}
	cmds, err := s.eval(ctx, releaseScript, []call{c})
	if err != nil {
		return nil, err
	}
	if applied, err := cmds[0].Int(); err != nil || applied != 1 {
		return nil, err
	}
	return gave, nil
}

func (s *Store) redisRead(ctx context.Context, now time.Time, reqs []ReadRequest) ([]Read, error) {
	calls := make([]call, len(reqs))
	for i, r := range reqs {
		self := ""
		if r.Self != uuid.Nil {
			self = r.Self.String()
		}
		c := call{keys: []string{holdsKey(r.Merchant, r.Customer)}, args: []any{self, exceptOf(r.Except), r.SharedEpoch, now.UnixMilli()}}
		for j, t := range r.Throttles {
			c.keys = append(c.keys, throttleKey(r.Merchant, r.Customer, t))
			c.args = append(c.args, t.kind(), t.WindowSeconds, t.BucketSeconds(), clamp(r.Capacities[j]), t.PhaseSeconds)
		}
		calls[i] = c
	}
	cmds, err := s.eval(ctx, readScript, calls)
	if err != nil {
		return nil, err
	}
	out := make([]Read, len(reqs))
	for i, r := range reqs {
		got, err := cmds[i].Slice()
		if err != nil {
			return nil, fmt.Errorf("admissionstate: read: %w", err)
		}
		if out[i], err = decodeRead(r, got); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func decodeRead(r ReadRequest, got []any) (Read, error) {
	bad := fmt.Errorf("admissionstate: read: unexpected reply %v", got)
	at := 0
	next := func() (int64, bool) {
		if at >= len(got) {
			return 0, false
		}
		v, ok := got[at].(int64)
		at++
		return v, ok
	}
	out := Read{Held: map[HoldKey]int64{}, Levels: make([]Level, len(r.Throttles))}
	n, ok := next()
	if !ok {
		return Read{}, bad
	}
	for range n {
		if at >= len(got) {
			return Read{}, bad
		}
		name, ok := got[at].(string)
		at++
		amount, ok2 := next()
		allowance, unit, ok3 := strings.Cut(name, "|")
		if !ok || !ok2 || !ok3 {
			return Read{}, bad
		}
		out.Held[HoldKey{allowance, unit}] = addSat(out.Held[HoldKey{allowance, unit}], amount)
	}
	for i := range r.Throttles {
		used, ok1 := next()
		oldest, ok2 := next()
		if !ok1 || !ok2 {
			return Read{}, bad
		}
		out.Levels[i].Used = used
		if !r.Throttles[i].Rate && oldest >= 0 {
			t := time.Unix(oldest, 0).UTC()
			out.Levels[i].Oldest = &t
		}
	}
	return out, nil
}

func exceptOf(ids []uuid.UUID) string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != uuid.Nil {
			out = append(out, id.String())
		}
	}
	return strings.Join(out, ",")
}

func (s *Store) redisReplace(ctx context.Context, merchant, stream uuid.UUID, now time.Time, holds []Hold, sharedEpoch string) error {
	index := streamKey(merchant, stream)
	old, err := s.rdb.SMembers(ctx, index).Result()
	if err != nil {
		return fmt.Errorf("admissionstate: replace holds: %w", err)
	}
	// Every customer the stream held on before or holds on now.
	byCustomer := map[uuid.UUID][]Hold{}
	var order []uuid.UUID
	add := func(c uuid.UUID) {
		if _, ok := byCustomer[c]; !ok {
			byCustomer[c] = nil
			order = append(order, c)
		}
	}
	for _, m := range old {
		if c, err := uuid.Parse(m); err == nil {
			add(c)
		}
	}
	for _, h := range holds {
		add(h.Customer)
		byCustomer[h.Customer] = append(byCustomer[h.Customer], h)
	}
	var members []any
	for _, c := range order {
		if len(byCustomer[c]) > 0 {
			members = append(members, c.String())
		}
	}
	calls := make([]call, 0, len(order))
	for _, c := range order {
		hs := byCustomer[c]
		cl := call{keys: []string{holdsKey(merchant, c)}, args: []any{stream.String(), now.UnixMilli(), Lease.Milliseconds(), idle.Milliseconds(), sharedEpoch, len(hs)}}
		for _, h := range hs {
			cl.args = append(cl.args, h.Allowance, h.Unit, h.Amount)
		}
		calls = append(calls, cl)
	}
	if len(calls) > 0 {
		if _, err := s.eval(ctx, replaceScript, calls); err != nil {
			return err
		}
	}
	pipe := s.rdb.TxPipeline()
	pipe.Del(ctx, index)
	if len(members) > 0 {
		pipe.SAdd(ctx, index, members...)
		pipe.PExpire(ctx, index, idle)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("admissionstate: replace holds: %w", err)
	}
	return nil
}
