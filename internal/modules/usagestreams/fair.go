package usagestreams

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const (
	// fairDefaultPoolConns is the fallback PostgreSQL pool size used when no
	// pool configuration is available.
	fairDefaultPoolConns = 32
	// fairActiveWindow is how long another merchant counts as active after its
	// last sync activity so reserved capacity remains ready for it.
	fairActiveWindow = 5 * time.Second
	// fairWaitTimeout bounds how long a sync waits for a fair-share slot
	// before returning 503 service_unavailable.
	fairWaitTimeout = 2 * time.Second
)

// errFairGateBusy answers a sync that could not acquire a fair-share slot
// within fairWaitTimeout: it committed nothing and is retried by the gate.
var errFairGateBusy = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "usage sync capacity is busy; retry")

// FairGate provides work-conserving multi-tenant concurrency isolation for
// usage syncs. A single active merchant may use 100% of totalSlots; when
// another merchant is active within fairActiveWindow or waiting, any single
// merchant is capped at totalSlots - reservedSlots and waiting merchants with
// fewer in-flight syncs are woken first (FIFO tie-break).
type FairGate struct {
	totalSlots    int
	reservedSlots int
	activeWindow  time.Duration
	waitTimeout   time.Duration
	now           func() time.Time

	mu         sync.Mutex
	total      int
	inFlight   map[uuid.UUID]int
	lastActive map[uuid.UUID]time.Time
	lastPrune  time.Time
	waiters    []*fairWaiter
	nextSeq    uint64
}

type fairWaiter struct {
	merchant uuid.UUID
	seq      uint64
	granted  chan struct{}
	removed  bool
}

// NewFairGate sizes a FairGate from the PostgreSQL pool's max connections:
// totalSlots = max(P*3/4, 8) and reservedSlots = max(totalSlots/4, 2).
func NewFairGate(maxConns int) *FairGate {
	if maxConns <= 0 {
		maxConns = fairDefaultPoolConns
	}
	totalSlots := max(maxConns*3/4, 8)
	reservedSlots := max(totalSlots/4, 2)
	return &FairGate{
		totalSlots:    totalSlots,
		reservedSlots: reservedSlots,
		activeWindow:  fairActiveWindow,
		waitTimeout:   fairWaitTimeout,
		now:           time.Now, //openrails:clock tracks recent multi-tenant sync activity by wall time
		inFlight:      map[uuid.UUID]int{},
		lastActive:    map[uuid.UUID]time.Time{},
	}
}

// TotalSlots is the maximum concurrent syncs across all merchants.
func (g *FairGate) TotalSlots() int { return g.totalSlots }

// ReservedSlots is the capacity reserved from any single merchant while
// another merchant is active or waiting.
func (g *FairGate) ReservedSlots() int { return g.reservedSlots }

// Acquire takes one sync slot for merchantID, returning a release function
// that must be called once the sync finishes. A nil FairGate is a no-op.
func (g *FairGate) Acquire(ctx context.Context, merchantID uuid.UUID) (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := g.clockNow()
	g.mu.Lock()
	g.pruneLastActiveLocked(now)
	g.lastActive[merchantID] = now
	if g.total < g.totalSlots && len(g.waiters) > 0 {
		g.wakeLocked(now)
	}
	if g.canAcquireLocked(merchantID, now) && !g.hasHigherPriorityWaiterLocked(merchantID, now) {
		g.total++
		g.inFlight[merchantID]++
		g.mu.Unlock()
		return g.releaseOnce(merchantID), nil
	}
	g.nextSeq++
	w := &fairWaiter{merchant: merchantID, seq: g.nextSeq, granted: make(chan struct{})}
	g.waiters = append(g.waiters, w)
	if g.total < g.totalSlots {
		g.wakeLocked(now)
	}
	g.mu.Unlock()

	timer := time.NewTimer(g.waitTimeout)
	defer timer.Stop()

	select {
	case <-w.granted:
		if err := ctx.Err(); err != nil {
			g.release(merchantID)
			return nil, err
		}
		return g.releaseOnce(merchantID), nil
	case <-timer.C:
		g.mu.Lock()
		if w.removed {
			g.mu.Unlock()
			g.release(merchantID)
			return nil, errFairGateBusy
		}
		g.removeWaiterLocked(w)
		g.wakeLocked(g.clockNow())
		g.mu.Unlock()
		return nil, errFairGateBusy
	case <-ctx.Done():
		g.mu.Lock()
		if w.removed {
			g.mu.Unlock()
			g.release(merchantID)
			return nil, ctx.Err()
		}
		g.removeWaiterLocked(w)
		g.wakeLocked(g.clockNow())
		g.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (g *FairGate) clockNow() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now() //openrails:clock wall time fallback for fair-share activity window
}

func (g *FairGate) releaseOnce(merchantID uuid.UUID) func() {
	var once sync.Once
	return func() {
		once.Do(func() { g.release(merchantID) })
	}
}

func (g *FairGate) release(merchantID uuid.UUID) {
	g.mu.Lock()
	now := g.clockNow()
	g.pruneLastActiveLocked(now)
	g.total--
	if g.inFlight[merchantID]--; g.inFlight[merchantID] <= 0 {
		delete(g.inFlight, merchantID)
	}
	g.lastActive[merchantID] = now
	g.wakeLocked(now)
	g.mu.Unlock()
}

// pruneLastActiveLocked drops expired idle merchants from lastActive at most
// once per activeWindow so ephemeral merchants cannot grow the map unboundedly
// even when multiple merchants stay concurrently in flight. Callers hold g.mu.
func (g *FairGate) pruneLastActiveLocked(now time.Time) {
	if !g.lastPrune.IsZero() && now.Sub(g.lastPrune) < g.activeWindow {
		return
	}
	g.lastPrune = now
	for m, at := range g.lastActive {
		if g.inFlight[m] == 0 && now.Sub(at) > g.activeWindow {
			delete(g.lastActive, m)
		}
	}
}

// canAcquireLocked reports whether merchantID may take a slot right now.
// Callers hold g.mu.
func (g *FairGate) canAcquireLocked(merchantID uuid.UUID, now time.Time) bool {
	if g.total >= g.totalSlots {
		return false
	}
	if !g.otherContendingLocked(merchantID, now) {
		return true
	}
	return g.inFlight[merchantID] < g.totalSlots-g.reservedSlots
}

// otherContendingLocked reports whether any merchant other than merchantID is
// currently in flight, active within activeWindow, or waiting for a slot.
// Callers hold g.mu.
func (g *FairGate) otherContendingLocked(merchantID uuid.UUID, now time.Time) bool {
	for m, n := range g.inFlight {
		if m != merchantID && n > 0 {
			return true
		}
	}
	for _, w := range g.waiters {
		if w.merchant != merchantID {
			return true
		}
	}
	contending := false
	for m, at := range g.lastActive {
		if g.inFlight[m] == 0 && now.Sub(at) > g.activeWindow {
			delete(g.lastActive, m)
			continue
		}
		if m != merchantID && now.Sub(at) <= g.activeWindow {
			contending = true
		}
	}
	return contending
}

// hasHigherPriorityWaiterLocked reports whether an eligible waiter should be
// served before a newly arriving request for merchantID. Callers hold g.mu.
func (g *FairGate) hasHigherPriorityWaiterLocked(merchantID uuid.UUID, now time.Time) bool {
	mine := g.inFlight[merchantID]
	for _, w := range g.waiters {
		if g.canAcquireLocked(w.merchant, now) && g.inFlight[w.merchant] <= mine {
			return true
		}
	}
	return false
}

// wakeLocked grants available slots to eligible waiters, picking the merchant
// with the smallest inFlight count first and breaking ties by FIFO seq.
// Callers hold g.mu.
func (g *FairGate) wakeLocked(now time.Time) {
	for g.total < g.totalSlots && len(g.waiters) > 0 {
		bestIdx := -1
		for i, w := range g.waiters {
			if !g.canAcquireLocked(w.merchant, now) {
				continue
			}
			if bestIdx == -1 {
				bestIdx = i
				continue
			}
			best := g.waiters[bestIdx]
			wIn, bIn := g.inFlight[w.merchant], g.inFlight[best.merchant]
			if wIn < bIn || (wIn == bIn && w.seq < best.seq) {
				bestIdx = i
			}
		}
		if bestIdx == -1 {
			return
		}
		best := g.waiters[bestIdx]
		g.waiters = append(g.waiters[:bestIdx], g.waiters[bestIdx+1:]...)
		best.removed = true
		g.total++
		g.inFlight[best.merchant]++
		g.lastActive[best.merchant] = now
		close(best.granted)
	}
}

func (g *FairGate) removeWaiterLocked(target *fairWaiter) {
	for i, w := range g.waiters {
		if w == target {
			g.waiters = append(g.waiters[:i], g.waiters[i+1:]...)
			target.removed = true
			return
		}
	}
}
