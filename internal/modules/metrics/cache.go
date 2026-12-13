package metrics

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// CacheTTL is how long a result of a plan reading the MRR log or the live
// revenue schedules is served again: each is computed from the whole record
// when read, and a change counts at most this late. Writes do not clear it.
const CacheTTL = 10 * time.Minute

// BooksCacheTTL is how long a dashboard batch result of a books, payments,
// attempts, or health plan is served again before re-reading PostgreSQL.
const BooksCacheTTL = 2 * time.Minute

// memoryEntries bounds the process cache: past it, expired entries go, then
// all.
const memoryEntries = 1024

// resultCache holds the results of plans reading the MRR facts or the live
// revenue schedules (cached), by merchant
// and plan, in Redis while it answers and in process memory otherwise. Each
// key computes once at a time: in this process, and across processes while
// one holds its Redis lock.
type resultCache struct {
	rdb        redis.UniversalClient
	redisUp    func() bool
	onRedisErr func(context.Context, error)
	now        func() time.Time

	mu      sync.Mutex
	memory  map[string]cachedResult
	pending map[string]*flight
}

// redisOpTimeout bounds each best-effort Redis cache operation so a blackholed
// Redis never stalls metrics queries for seconds before failing over to memory.
const redisOpTimeout = 500 * time.Millisecond

type cachedResult struct {
	At   time.Time       `json:"At"`
	TTL  time.Duration   `json:"TTL,omitempty"`
	Body json.RawMessage `json:"Body"`
}

func (e cachedResult) effectiveTTL() time.Duration {
	if e.TTL > 0 {
		return e.TTL
	}
	return CacheTTL
}

type flight struct {
	done chan struct{}
	res  *Result
	err  error
}

// Cache keeps the cached reports for CacheTTL on now's clock: in rdb while
// redisUp, the runtime's last word on Redis, says it answers; in process
// memory otherwise. onRedisErr, when non-nil, is notified on operational Redis
// errors so shared health state fails over immediately.
func (s *Service) Cache(rdb redis.UniversalClient, now func() time.Time, redisUp func() bool, onRedisErr func(context.Context, error)) {
	s.cache = &resultCache{rdb: rdb, redisUp: redisUp, onRedisErr: onRedisErr, now: now, memory: map[string]cachedResult{}, pending: map[string]*flight{}}
}

// cached reports a plan any of whose measures reads the MRR facts, the
// members or runs the live revenue schedules forward: reads that grow with
// subscriptions.
// The books' rollups are cached in dashboard batches for BooksCacheTTL and
// remain uncached on direct single-query reads.
func cached(plan *Plan) bool {
	for _, m := range plan.Measures {
		for _, leaf := range m.components() {
			switch leaf.Family {
			case FamMRR, FamMRRFlows, FamMRRBase, FamExpansion, FamPlanMoves, FamEntries, FamMRRTrailing, FamScheduled, FamCommitted, FamCommittedNRR, FamUnconfirmed, FamMembers, FamMemberMoves, FamCohort, FamCancellations, FamRisk, FamRiskMoves, FamRunoff, FamRenewalsDue, FamForecast, FamNewSalesForecast:
				return true
			}
		}
	}
	return false
}

// cacheKey is the schema, the merchant and a hash of what the plan answers:
// its measures, dimensions, filters, grain, range (an hour-based relative
// window by what was asked), zone, comparison, order and limit; never the
// instant it is asked at. A restored merchant keeps its id in another schema:
// the schema keeps their results apart.
func cacheKey(schema string, merchantID uuid.UUID, plan *Plan) string {
	names := make([]string, len(plan.Measures))
	for i, m := range plan.Measures {
		names[i] = m.Name
	}
	filters := make([][]string, 0, len(plan.Filters))
	for _, d := range sortedFilterDims(plan.Filters) {
		filters = append(filters, append([]string{d}, plan.Filters[d]...))
	}
	from, to := plan.From.UTC(), plan.To.UTC()
	if plan.Window != "" {
		from, to = time.Time{}, time.Time{}
	}
	body, _ := json.Marshal(struct {
		Measures []string
		Dims     []string
		Filters  [][]string
		HasTime  bool
		Grain    string
		From, To time.Time
		Window   string `json:",omitempty"`
		Zone     string
		Compare  string
		Order    []OrderTerm
		Limit    int
	}{names, plan.Dims, filters, plan.HasTime, plan.Grain, from, to, plan.Window, plan.zone().String(), plan.Compare, plan.Order, plan.Limit})
	sum := sha256.Sum256(body)
	return "openrails:metrics:" + schema + ":" + merchantID.String() + ":" + hex.EncodeToString(sum[:])
}

// fresh reports an entry computed less than ttl before now.
func (c *resultCache) freshFor(e cachedResult, ttl time.Duration) bool {
	if ttl <= 0 {
		return false
	}
	age := c.now().Sub(e.At)
	return age >= 0 && age < ttl
}

func (c *resultCache) fresh(e cachedResult) bool {
	return c.freshFor(e, e.effectiveTTL())
}

func (c *resultCache) redisAvailable() bool {
	return c.rdb != nil && (c.redisUp == nil || c.redisUp())
}

func (c *resultCache) reportRedisErr(parentCtx context.Context, err error) {
	if err == nil || errors.Is(err, redis.Nil) || parentCtx.Err() != nil {
		return
	}
	if c.onRedisErr != nil {
		c.onRedisErr(parentCtx, err)
	}
}

// get is key's fresh result under CacheTTL, if any.
func (c *resultCache) get(ctx context.Context, key string) (*Result, bool) {
	return c.getTTL(ctx, key, CacheTTL)
}

// getTTL is key's fresh result under ttl, if any.
func (c *resultCache) getTTL(ctx context.Context, key string, ttl time.Duration) (*Result, bool) {
	var e cachedResult
	if c.redisAvailable() {
		opCtx, cancel := context.WithTimeout(ctx, redisOpTimeout)
		raw, err := c.rdb.Get(opCtx, key).Bytes()
		cancel()
		if err == nil {
			if err := json.Unmarshal(raw, &e); err != nil {
				e = cachedResult{}
			}
		} else {
			c.reportRedisErr(ctx, err)
		}
	}
	if e.Body == nil || !c.freshFor(e, ttl) {
		c.mu.Lock()
		e = c.memory[key]
		c.mu.Unlock()
	}
	if e.Body == nil || !c.freshFor(e, ttl) {
		return nil, false
	}
	// Numbers stay as written: a count is not read back as a float.
	dec := json.NewDecoder(bytes.NewReader(e.Body))
	dec.UseNumber()
	var res Result
	if dec.Decode(&res) != nil {
		return nil, false
	}
	return &res, true
}

// put keeps res under key for CacheTTL; a cache that refuses it costs only
// the next computation.
func (c *resultCache) put(ctx context.Context, key string, res *Result) {
	c.putTTL(ctx, key, res, CacheTTL)
}

// putTTL keeps res under key for ttl; a cache that refuses it costs only the
// next computation.
func (c *resultCache) putTTL(ctx context.Context, key string, res *Result, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	body, err := json.Marshal(res)
	if err != nil {
		return
	}
	e := cachedResult{At: c.now(), TTL: ttl, Body: body}
	if c.redisAvailable() {
		if raw, err := json.Marshal(e); err == nil {
			opCtx, cancel := context.WithTimeout(ctx, redisOpTimeout)
			err = c.rdb.Set(opCtx, key, raw, ttl).Err()
			cancel()
			if err == nil {
				return
			}
			c.reportRedisErr(ctx, err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.memory) >= memoryEntries {
		for k, old := range c.memory {
			if !c.fresh(old) {
				delete(c.memory, k)
			}
		}
		if len(c.memory) >= memoryEntries {
			c.memory = map[string]cachedResult{}
		}
	}
	c.memory[key] = e
}

// lockPoll is how often a process waiting on another's computation looks.
const lockPoll = 50 * time.Millisecond

// computeLockTTL bounds how long a single computation holds its cross-replica
// Redis lock so a crashed replica cannot stall other replicas for CacheTTL.
const computeLockTTL = 30 * time.Second

// computeUnlockTimeout bounds the Redis unlock call after compute finishes so
// a hung Redis cannot wedge the local singleflight flight indefinitely.
const computeUnlockTimeout = 2 * time.Second

// releaseLock deletes KEYS[1] only if it still holds our attempt's token ARGV[1].
var releaseLock = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
    return redis.call('DEL', KEYS[1])
end
return 0`)

// do answers key from the cache under CacheTTL, or computes it once.
func (c *resultCache) do(ctx context.Context, key string, compute func(context.Context) (*Result, error)) (*Result, error) {
	return c.doTTL(ctx, key, CacheTTL, compute)
}

// doTTL answers key from the cache under ttl, or computes it once: a caller
// finding the key computing in this process waits for it, and with Redis one
// finding it computing elsewhere waits until it lands or the lock lapses. A
// waiter whose computation's caller went away computes it itself.
func (c *resultCache) doTTL(ctx context.Context, key string, ttl time.Duration, compute func(context.Context) (*Result, error)) (*Result, error) {
	if res, ok := c.getTTL(ctx, key, ttl); ok {
		return res, nil
	}
	c.mu.Lock()
	if f, ok := c.pending[key]; ok {
		c.mu.Unlock()
		select {
		case <-f.done:
			if f.err != nil && ctx.Err() == nil && (errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded)) {
				return c.doTTL(ctx, key, ttl, compute)
			}
			return f.res, f.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &flight{done: make(chan struct{})}
	c.pending[key] = f
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		close(f.done)
	}()
	f.res, f.err = c.computeOnce(ctx, key, ttl, compute)
	return f.res, f.err
}

// computeOnce computes key under its Redis lock when there is one.
func (c *resultCache) computeOnce(ctx context.Context, key string, ttl time.Duration, compute func(context.Context) (*Result, error)) (*Result, error) {
	if c.redisAvailable() {
		lock := key + ":computing"
		token := uuid.NewString()
		for {
			opCtx, cancel := context.WithTimeout(ctx, redisOpTimeout)
			taken, err := c.rdb.SetNX(opCtx, lock, token, computeLockTTL).Result()
			cancel()
			if err != nil {
				// Redis failed: trip shared health state and fall back to computing locally.
				c.reportRedisErr(ctx, err)
				break
			}
			if taken {
				defer func() {
					if !c.redisAvailable() {
						return
					}
					unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), computeUnlockTimeout)
					defer cancel()
					if err := releaseLock.Run(unlockCtx, c.rdb, []string{lock}, token).Err(); err != nil {
						c.reportRedisErr(context.WithoutCancel(ctx), err)
					}
				}()
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(lockPoll):
			}
			if res, ok := c.getTTL(ctx, key, ttl); ok {
				return res, nil
			}
		}
		if res, ok := c.getTTL(ctx, key, ttl); ok {
			return res, nil
		}
	}
	res, err := compute(ctx)
	if err != nil {
		return nil, err
	}
	c.putTTL(ctx, key, res, ttl)
	return res, nil
}

// inFlight reports whether key is currently being computed by another caller
// in this process.
func (c *resultCache) inFlight(key string) bool {
	c.mu.Lock()
	_, ok := c.pending[key]
	c.mu.Unlock()
	return ok
}

// uncached reports a plan any of whose measures reads live operational state
// (such as open incidents) that must never be served from the result cache.
func uncached(plan *Plan) bool {
	for _, m := range plan.Measures {
		for _, leaf := range m.components() {
			if leaf.Family == FamIncidents {
				return true
			}
		}
	}
	return false
}

// cacheTTL returns the cache TTL for plan under merchantID. Direct Execute
// calls cache MRR/members/forecast/cohort/cancellations plans for CacheTTL;
// dashboard Batch calls also cache books/payments/health plans for
// BooksCacheTTL so warm reloads avoid re-scanning payments and attempts.
// Live operational incident counts (FamIncidents) are never cached so triage
// gauges and category pills always reflect the current inbox.
func (s *Service) cacheTTL(plan *Plan, merchantID uuid.UUID, batch bool) time.Duration {
	if s.cache == nil || merchantID == uuid.Nil || uncached(plan) {
		return 0
	}
	if cached(plan) {
		return CacheTTL
	}
	if batch {
		return BooksCacheTTL
	}
	return 0
}

// cacheable reports whether plan's results are cached for merchantID on direct
// Execute reads.
func (s *Service) cacheable(plan *Plan, merchantID uuid.UUID) bool {
	return s.cacheTTL(plan, merchantID, false) > 0
}
