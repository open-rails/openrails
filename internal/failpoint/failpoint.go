// Package failpoint names the points of a charge where tests interleave
// replicas deterministically. With no hook set, Hit is one atomic load.
package failpoint

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
)

type Point string

const (
	AfterFence     Point = "after-fence"
	BeforeProvider Point = "before-provider"
	AfterProvider  Point = "after-provider"
	BeforeComplete Point = "before-complete"
	// ClaimLost fires when a lease heartbeat finds its claim gone.
	ClaimLost Point = "claim-lost"
	// Committed fires after an operation's transaction commits, before it
	// returns.
	Committed Point = "committed"
	// BeforeRepair fires after convergence detected a finding and before its
	// repair re-checks the premise under the row lock.
	BeforeRepair Point = "before-repair"
	// AfterAttempt fires after a provider's answer is recorded as a payment
	// attempt and before the lifecycle applies it.
	AfterAttempt Point = "after-attempt"
	// BeforeInline fires after a request's operation is accepted and before
	// the request executes it inline; River's worker may claim it meanwhile.
	BeforeInline Point = "before-inline"
	// BeforeLock fires inside an operation's transaction, before it locks the
	// row it changes.
	BeforeLock Point = "before-lock"
	// AfterStore fires after the event store took a usage sync's events,
	// before the sync commits.
	AfterStore Point = "after-store"
	// BeforePending fires after a card charge returned an unfinished intent and
	// before the payable's pending status is written.
	BeforePending Point = "before-pending"
)

// Site is one hit: the point, the operation and its subscription.
type Site struct {
	Point        Point
	Kind         string
	Operation    uuid.UUID
	Subscription uuid.UUID
}

// Hook runs at every hit. An error aborts the caller as a crash at that point
// would: work done so far stays, nothing after it happens.
type Hook func(context.Context, Site) error

var (
	armed atomic.Int64
	mu    sync.RWMutex
	next  int
	hooks = map[int]Hook{}
)

// Set installs a hook until the returned remove is called.
func Set(h Hook) (remove func()) {
	mu.Lock()
	next++
	id := next
	hooks[id] = h
	mu.Unlock()
	armed.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			mu.Lock()
			delete(hooks, id)
			mu.Unlock()
			armed.Add(-1)
		})
	}
}

// Hit runs every installed hook for site.
func Hit(ctx context.Context, site Site) error {
	if armed.Load() == 0 {
		return nil
	}
	mu.RLock()
	list := make([]Hook, 0, len(hooks))
	for _, h := range hooks {
		list = append(list, h)
	}
	mu.RUnlock()
	for _, h := range list {
		if err := h(ctx, site); err != nil {
			return err
		}
	}
	return nil
}
