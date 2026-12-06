// Package gatewaybackoff shares outbound provider HTTP 429 backoff windows
// across cluster replicas while keeping steady-state request pacing local and
// free of per-request network round-trips.
package gatewaybackoff

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultPollInterval is the minimum interval between backend Read checks
	// for the same key. Steady traffic performs zero per-request backend calls
	// while still observing a peer replica's 429 within a fraction of a second.
	DefaultPollInterval = 500 * time.Millisecond

	// DefaultOpTimeout bounds one backend Read or Record call so a slow Redis
	// blip never stalls live checkouts.
	DefaultOpTimeout = 250 * time.Millisecond

	// maxCachedKeys bounds the local cache map in long-lived processes.
	maxCachedKeys = 2048
)

// Store reads and records shared gateway 429 backoff instants keyed by provider
// account or RPC chain. Implementations must fail open on transient errors so a
// store outage never breaks live checkouts.
type Store interface {
	// Read returns the active shared backoff deadline for key when it is in the
	// future, or (time.Time{}, false) when none is active.
	Read(ctx context.Context, key string) (time.Time, bool)
	// Record publishes a 429 backoff deadline for key without shortening a
	// longer deadline already stored.
	Record(ctx context.Context, key string, until time.Time)
}

type bindingEntry struct {
	store Store
}

// Binding holds the active process-wide Store with a lock-free Load fast path
// and order-independent restore semantics: closing runtimes in LIFO or FIFO
// order always leaves the newest still-active Store bound (or nil when none
// remains), and calling restore more than once is a no-op.
type Binding struct {
	mu      sync.Mutex
	active  []*bindingEntry
	current atomic.Pointer[bindingEntry]
}

// Share installs s as the active Store until restore is called. A nil s is
// tracked explicitly so overlapping Share(nil) scopes unwind cleanly.
func (b *Binding) Share(s Store) (restore func()) {
	entry := &bindingEntry{store: s}
	b.mu.Lock()
	b.active = append(b.active, entry)
	b.current.Store(entry)
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			idx := -1
			for i, e := range b.active {
				if e == entry {
					idx = i
					break
				}
			}
			if idx < 0 {
				return
			}
			copy(b.active[idx:], b.active[idx+1:])
			b.active[len(b.active)-1] = nil
			b.active = b.active[:len(b.active)-1]
			if len(b.active) == 0 {
				b.current.Store(nil)
				return
			}
			b.current.Store(b.active[len(b.active)-1])
		})
	}
}

// Load returns the active Store, or nil when none is bound.
func (b *Binding) Load() Store {
	if e := b.current.Load(); e != nil {
		return e.store
	}
	return nil
}

// Slots is the minimal subset of a shared slot store (such as abusestate.Store)
// needed to persist monotonic gateway 429 backoff timestamps across replicas.
type Slots interface {
	Opens(ctx context.Context, key string, now time.Time) (time.Time, bool)
	Defer(ctx context.Context, key string, now, until time.Time)
}

// SlotStore adapts a Slots backend into a bounded-timeout, fail-open Store.
type SlotStore struct {
	slots   Slots
	timeout time.Duration
	now     func() time.Time
}

// NewSlotStore returns a Store backed by slots with DefaultOpTimeout.
func NewSlotStore(slots Slots) *SlotStore {
	return &SlotStore{
		slots:   slots,
		timeout: DefaultOpTimeout,
		now:     time.Now,
	}
}

// SetClock replaces the clock (tests).
func (s *SlotStore) SetClock(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// SetTimeout overrides the per-operation backend timeout.
func (s *SlotStore) SetTimeout(d time.Duration) {
	if d > 0 {
		s.timeout = d
	}
}

// Read returns the active shared backoff deadline for key, failing open on
// canceled contexts or transient backend errors.
func (s *SlotStore) Read(ctx context.Context, key string) (time.Time, bool) {
	if s == nil || s.slots == nil || key == "" {
		return time.Time{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return time.Time{}, false
	}
	rctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	return s.slots.Opens(rctx, key, s.now())
}

// Record monotonically extends key's shared backoff deadline to until.
func (s *SlotStore) Record(ctx context.Context, key string, until time.Time) {
	if s == nil || s.slots == nil || key == "" {
		return
	}
	now := s.now()
	if !until.After(now) {
		return
	}
	base := context.Background()
	if ctx != nil {
		base = context.WithoutCancel(ctx)
	}
	rctx, cancel := context.WithTimeout(base, s.timeout)
	defer cancel()
	s.slots.Defer(rctx, key, now, until)
}

type cacheEntry struct {
	until     time.Time
	checkedAt time.Time
}

// Cached wraps a backing Store with a per-key poll interval so steady traffic
// makes zero per-request backend calls while still converging on peer 429s
// within pollInterval.
type Cached struct {
	backing      Store
	pollInterval time.Duration
	now          func() time.Time

	mu      sync.Mutex
	entries map[string]*cacheEntry
}

// NewCached wraps backing with a local read cache refreshed at most once per
// pollInterval per key. When pollInterval <= 0, DefaultPollInterval is used.
func NewCached(backing Store, pollInterval time.Duration) *Cached {
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	return &Cached{
		backing:      backing,
		pollInterval: pollInterval,
		now:          time.Now,
		entries:      make(map[string]*cacheEntry),
	}
}

// SetClock replaces the clock (tests).
func (c *Cached) SetClock(now func() time.Time) {
	if now != nil {
		c.now = now
	}
}

// Read returns the cached shared backoff deadline for key, polling backing at
// most once per pollInterval per key and never shortening an active deadline.
func (c *Cached) Read(ctx context.Context, key string) (time.Time, bool) {
	if c == nil || key == "" {
		return time.Time{}, false
	}
	now := c.now()
	if ctx != nil && ctx.Err() != nil {
		c.mu.Lock()
		var until time.Time
		if e, ok := c.entries[key]; ok {
			until = e.until
		}
		c.mu.Unlock()
		if until.After(now) {
			return until, true
		}
		return time.Time{}, false
	}

	c.mu.Lock()
	e, ok := c.entries[key]
	if ok && !e.checkedAt.IsZero() && now.Sub(e.checkedAt) < c.pollInterval {
		until := e.until
		c.mu.Unlock()
		if until.After(now) {
			return until, true
		}
		return time.Time{}, false
	}
	if !ok {
		if len(c.entries) >= maxCachedKeys {
			c.evictLocked(now)
		}
		e = &cacheEntry{}
		c.entries[key] = e
	}
	// Mark checked before unlocking so concurrent requests on the same key do
	// not stampede the backend or head-of-line block on a slow read.
	e.checkedAt = now
	best := e.until
	c.mu.Unlock()

	if c.backing != nil {
		if remote, ok := c.backing.Read(ctx, key); ok && remote.After(best) {
			best = remote
			c.mu.Lock()
			if cur, exists := c.entries[key]; exists {
				if remote.After(cur.until) {
					cur.until = remote
				}
				best = cur.until
			}
			c.mu.Unlock()
		}
	}
	if best.After(now) {
		return best, true
	}
	return time.Time{}, false
}

// Record updates the local cache monotonically and publishes until to backing.
func (c *Cached) Record(ctx context.Context, key string, until time.Time) {
	if c == nil || key == "" {
		return
	}
	now := c.now()
	if !until.After(now) {
		return
	}

	c.mu.Lock()
	e, ok := c.entries[key]
	if !ok {
		if len(c.entries) >= maxCachedKeys {
			c.evictLocked(now)
		}
		e = &cacheEntry{}
		c.entries[key] = e
	}
	if until.After(e.until) {
		e.until = until
	}
	c.mu.Unlock()

	if c.backing != nil {
		c.backing.Record(ctx, key, until)
	}
}

func (c *Cached) evictLocked(now time.Time) {
	var (
		oldestInactiveKey   string
		oldestInactiveTime  time.Time
		earliestActiveKey   string
		earliestActiveUntil time.Time
	)
	for k, e := range c.entries {
		active := e.until.After(now)
		if !active && (e.checkedAt.IsZero() || now.Sub(e.checkedAt) >= c.pollInterval) {
			delete(c.entries, k)
			continue
		}
		if !active {
			if oldestInactiveKey == "" || e.checkedAt.Before(oldestInactiveTime) {
				oldestInactiveKey = k
				oldestInactiveTime = e.checkedAt
			}
			continue
		}
		if earliestActiveKey == "" || e.until.Before(earliestActiveUntil) {
			earliestActiveKey = k
			earliestActiveUntil = e.until
		}
	}
	if len(c.entries) < maxCachedKeys {
		return
	}
	if oldestInactiveKey != "" {
		delete(c.entries, oldestInactiveKey)
		return
	}
	if earliestActiveKey != "" {
		delete(c.entries, earliestActiveKey)
	}
}
