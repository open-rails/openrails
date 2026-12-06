package gatewaybackoff

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type spyStore struct {
	mu      sync.Mutex
	dead    map[string]time.Time
	reads   atomic.Int64
	records atomic.Int64
	now     func() time.Time
	onRead  func(ctx context.Context, key string) (time.Time, bool)
}

func newSpyStore(now func() time.Time) *spyStore {
	return &spyStore{
		dead: make(map[string]time.Time),
		now:  now,
	}
}

func (s *spyStore) Read(ctx context.Context, key string) (time.Time, bool) {
	s.reads.Add(1)
	if s.onRead != nil {
		return s.onRead(ctx, key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.dead[key]
	if !ok || !until.After(s.now()) {
		return time.Time{}, false
	}
	return until, true
}

func (s *spyStore) Record(_ context.Context, key string, until time.Time) {
	s.records.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.dead[key]; ok && !until.After(cur) {
		return
	}
	s.dead[key] = until
}

type spySlots struct {
	mu      sync.Mutex
	held    map[string]time.Time
	opens   atomic.Int64
	defers  atomic.Int64
	blockOn chan struct{}
}

func (s *spySlots) Opens(ctx context.Context, key string, now time.Time) (time.Time, bool) {
	s.opens.Add(1)
	if s.blockOn != nil {
		select {
		case <-s.blockOn:
		case <-ctx.Done():
			return time.Time{}, false
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.held[key]
	if !ok || !u.After(now) {
		return time.Time{}, false
	}
	return u, true
}

func (s *spySlots) Defer(_ context.Context, key string, now, until time.Time) {
	s.defers.Add(1)
	if !until.After(now) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.held[key]; ok && !until.After(cur) {
		return
	}
	if s.held == nil {
		s.held = make(map[string]time.Time)
	}
	s.held[key] = until
}

func TestCachedRateLimitsReadsAndPropagatesAcrossPods(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	shared := newSpyStore(clock)
	podA := NewCached(shared, 500*time.Millisecond)
	podA.SetClock(clock)
	podB := NewCached(shared, 500*time.Millisecond)
	podB.SetClock(clock)

	// Pod B reads 50 times within the poll window: only 1 backend Read occurs.
	for range 50 {
		until, ok := podB.Read(t.Context(), "stripe:backoff:acct1")
		require.False(t, ok)
		require.True(t, until.IsZero())
	}
	require.Equal(t, int64(1), shared.reads.Load(), "steady-state reads within pollInterval must hit backend once")

	// Pod A records a 30s backoff at t=100ms.
	advance(100 * time.Millisecond)
	target := clock().Add(30 * time.Second)
	podA.Record(t.Context(), "stripe:backoff:acct1", target)
	require.Equal(t, int64(1), shared.records.Load())

	// Pod B still inside its 500ms poll window does zero backend reads.
	_, ok := podB.Read(t.Context(), "stripe:backoff:acct1")
	require.False(t, ok)
	require.Equal(t, int64(1), shared.reads.Load())

	// Once pollInterval elapses, Pod B sees Pod A's backoff on the next Read.
	advance(400 * time.Millisecond)
	got, ok := podB.Read(t.Context(), "stripe:backoff:acct1")
	require.True(t, ok)
	require.True(t, got.Equal(target), "got %v, want %v", got, target)
	require.Equal(t, int64(2), shared.reads.Load())

	// Repeated reads on Pod B while backed off stay cached until next pollInterval.
	for range 20 {
		got, ok = podB.Read(t.Context(), "stripe:backoff:acct1")
		require.True(t, ok)
		require.True(t, got.Equal(target), "got %v, want %v", got, target)
	}
	require.Equal(t, int64(2), shared.reads.Load())
}

func TestCachedNeverShortensLongerBackoff(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	shared := newSpyStore(clock)
	c := NewCached(shared, 500*time.Millisecond)
	c.SetClock(clock)

	longUntil := now.Add(60 * time.Second)
	shortUntil := now.Add(5 * time.Second)

	c.Record(t.Context(), "k", longUntil)
	c.Record(t.Context(), "k", shortUntil)

	got, ok := c.Read(t.Context(), "k")
	require.True(t, ok)
	require.True(t, got.Equal(longUntil), "got %v, want %v", got, longUntil)

	// Past deadlines are ignored without hitting the backend.
	recordsBefore := shared.records.Load()
	c.Record(t.Context(), "k", now.Add(-time.Second))
	require.Equal(t, recordsBefore, shared.records.Load())
}

func TestSlotStoreBoundsTimeoutAndIgnoresExpired(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	blocker := make(chan struct{})
	defer close(blocker)

	slots := &spySlots{blockOn: blocker}
	store := NewSlotStore(slots)
	store.SetClock(clock)
	store.SetTimeout(25 * time.Millisecond)

	start := time.Now()
	until, ok := store.Read(t.Context(), "stripe:backoff:hung")
	elapsed := time.Since(start)
	require.False(t, ok, "hung backend must fail open")
	require.True(t, until.IsZero())
	require.Less(t, elapsed, 250*time.Millisecond)

	// Pre-canceled context returns immediately without touching backend.
	opensBefore := slots.opens.Load()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, ok = store.Read(canceled, "stripe:backoff:hung")
	require.False(t, ok)
	require.Equal(t, opensBefore, slots.opens.Load())

	// Record with already-expired deadline does not write.
	store.Record(t.Context(), "stripe:backoff:past", now.Add(-time.Second))
	require.Equal(t, int64(0), slots.defers.Load())

	// Record with canceled caller ctx still publishes using detached context.
	store.Record(canceled, "stripe:backoff:live", now.Add(15*time.Second))
	require.Equal(t, int64(1), slots.defers.Load())
}

func TestCachedConcurrentAccessRaceFree(t *testing.T) {
	shared := newSpyStore(time.Now)
	c := NewCached(shared, 10*time.Millisecond)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 50 {
				key := "k:" + string(rune('a'+(i+j)%4))
				if j%10 == 0 {
					c.Record(t.Context(), key, time.Now().Add(50*time.Millisecond))
				} else {
					_, _ = c.Read(t.Context(), key)
				}
			}
		})
	}
	wg.Wait()
}

func TestBindingOrderIndependentRestoreNilAndIdempotent(t *testing.T) {
	s1 := newSpyStore(time.Now)
	s2 := newSpyStore(time.Now)

	t.Run("FIFO close never resurrects closed store", func(t *testing.T) {
		var b Binding
		require.Nil(t, b.Load())

		r1 := b.Share(s1)
		require.Equal(t, Store(s1), b.Load())

		r2 := b.Share(s2)
		require.Equal(t, Store(s2), b.Load())

		// Close runtime 1 first (FIFO): runtime 2 remains bound.
		r1()
		require.Equal(t, Store(s2), b.Load())

		// Close runtime 2: must return to nil, never resurrecting s1.
		r2()
		require.Nil(t, b.Load())

		// Double restore is a no-op even after a new store is bound.
		r3 := b.Share(s1)
		r1()
		r2()
		require.Equal(t, Store(s1), b.Load())
		r3()
		require.Nil(t, b.Load())
	})

	t.Run("LIFO close restores previous store", func(t *testing.T) {
		var b Binding
		r1 := b.Share(s1)
		r2 := b.Share(s2)
		r2()
		require.Equal(t, Store(s1), b.Load())
		r1()
		require.Nil(t, b.Load())
	})

	t.Run("overlapping Share(nil) unwinds cleanly", func(t *testing.T) {
		var b Binding
		r1 := b.Share(s1)
		rNil1 := b.Share(nil)
		require.Nil(t, b.Load())
		rNil2 := b.Share(nil)
		require.Nil(t, b.Load())

		rNil1()
		require.Nil(t, b.Load(), "second Share(nil) is still active")
		rNil2()
		require.Equal(t, Store(s1), b.Load(), "unwinding both Share(nil) restores s1")
		r1()
		require.Nil(t, b.Load())
	})

	t.Run("concurrent Share Load and restore race-free", func(t *testing.T) {
		var b Binding
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for j := range 25 {
					var s Store = s1
					if j%3 == 0 {
						s = nil
					} else if j%2 == 0 {
						s = s2
					}
					restore := b.Share(s)
					_ = b.Load()
					restore()
					restore()
				}
			})
		}
		wg.Wait()
		require.Nil(t, b.Load())
	})
}

func TestCachedReadDoesNotConsumePollWindowOnCanceledContext(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	shared := newSpyStore(clock)
	target := now.Add(30 * time.Second)
	shared.Record(t.Context(), "acct", target)

	podB := NewCached(shared, 500*time.Millisecond)
	podB.SetClock(clock)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	// Pre-canceled ctx must not call backend or consume the 500ms poll window.
	until, ok := podB.Read(canceled, "acct")
	require.False(t, ok)
	require.True(t, until.IsZero())
	require.Equal(t, int64(0), shared.reads.Load())

	// Immediate follow-up with a live ctx must poll backend and observe backoff.
	until, ok = podB.Read(t.Context(), "acct")
	require.True(t, ok)
	require.True(t, until.Equal(target), "got %v, want %v", until, target)
	require.Equal(t, int64(1), shared.reads.Load())

	// Once cached, even a canceled ctx still sees the active local deadline
	// without hitting the backend.
	until, ok = podB.Read(canceled, "acct")
	require.True(t, ok)
	require.True(t, until.Equal(target), "got %v, want %v", until, target)
	require.Equal(t, int64(1), shared.reads.Load())
}

func TestCachedEvictionPrefersInactiveBeforeActive(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	t.Run("evicts inactive entry instead of active backoff with older checkedAt", func(t *testing.T) {
		c := NewCached(nil, 500*time.Millisecond)
		c.SetClock(clock)

		// One actively backed-off entry with an older checkedAt.
		activeUntil := now.Add(60 * time.Second)
		c.entries["active"] = &cacheEntry{
			until:     activeUntil,
			checkedAt: now.Add(-100 * time.Millisecond),
		}
		// Fill remaining slots with fresh inactive entries (still within pollInterval).
		for i := range maxCachedKeys - 1 {
			c.entries[fmt.Sprintf("inactive-%d", i)] = &cacheEntry{
				checkedAt: now.Add(-time.Duration(i) * time.Nanosecond),
			}
		}
		require.Len(t, c.entries, maxCachedKeys)

		// Inserting one more key triggers eviction: active entry MUST survive.
		c.Record(t.Context(), "new-active", now.Add(10*time.Second))
		require.Len(t, c.entries, maxCachedKeys)
		_, ok := c.entries["active"]
		require.True(t, ok, "actively backed-off entry must not be evicted while inactive entries exist")
	})

	t.Run("when all entries are active evicts earliest expiring backoff", func(t *testing.T) {
		c := NewCached(nil, 500*time.Millisecond)
		c.SetClock(clock)

		for i := range maxCachedKeys {
			c.entries[fmt.Sprintf("active-%d", i)] = &cacheEntry{
				until:     now.Add(time.Duration(i+1) * time.Second),
				checkedAt: now,
			}
		}
		require.Len(t, c.entries, maxCachedKeys)

		c.Record(t.Context(), "new-active", now.Add(time.Hour))
		require.Len(t, c.entries, maxCachedKeys)
		_, evictedExists := c.entries["active-0"]
		require.False(t, evictedExists, "earliest-expiring active entry should be evicted when cache is all-active")
		_, longestExists := c.entries[fmt.Sprintf("active-%d", maxCachedKeys-1)]
		require.True(t, longestExists, "longer active backoff must be preserved")
	})
}
