package solana

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-rails/openrails/internal/gatewaybackoff"
)

const (
	// defaultRPCCallTimeout bounds a single RPC call against one endpoint so a
	// hung socket never blocks a worker for rpcHTTPTimeout (5m).
	defaultRPCCallTimeout = 20 * time.Second

	// programAccountsRPCCallTimeout gives heavy getProgramAccounts scans extra
	// headroom so large subscription plans do not spuriously fail over onto the
	// public Solana endpoint.
	programAccountsRPCCallTimeout = 60 * time.Second

	// bulkMaxInFlight limits concurrent bulk RPC calls per chain so background
	// reconciliation never saturates the transport pool needed by live traffic.
	bulkMaxInFlight = 2

	// bulkSpacing is the steady minimum interval between bulk RPC sends before
	// any rate-limit refusal; bulkThrottledSpacing applies temporarily after a
	// 429 until either bulkThrottleDecay elapses or bulkThrottleSuccessReset
	// consecutive bulk calls succeed.
	bulkSpacing              = 25 * time.Millisecond
	bulkThrottledSpacing     = 200 * time.Millisecond
	bulkThrottleDecay        = 5 * time.Minute
	bulkThrottleSuccessReset = 20

	// bulkBackoffBase / bulkBackoffMax bound exponential backoff for bulk
	// requests that receive HTTP/RPC 429.
	bulkBackoffBase = 1 * time.Second
	bulkBackoffMax  = 30 * time.Second

	// bulkRateLimitAttempts bounds retries of one bulk call after 429 backoff.
	bulkRateLimitAttempts = 3

	// bulkYieldStep / bulkMaxYields let bulk reads briefly yield to in-flight
	// live requests without starving indefinitely under continuous live load.
	bulkYieldStep = 25 * time.Millisecond
	bulkMaxYields = 4
)

type bulkKey struct{}

// Bulk marks ctx's RPC reads as bulk (such as reconciliation scans). Bulk reads
// use dedicated pacing, yield briefly to in-flight live requests, and back off
// cleanly on HTTP 429 without triggering the process-wide endpoint cooldown
// that would demote live checkouts and renewals onto the public fallback node.
func Bulk(ctx context.Context) context.Context {
	return context.WithValue(ctx, bulkKey{}, true)
}

func isBulk(ctx context.Context) bool {
	b, _ := ctx.Value(bulkKey{}).(bool)
	return b
}

var sharedBackoffStore gatewaybackoff.Binding

// ShareBackoff shares Solana bulk RPC 429 backoff windows across replicas
// through s until restore is called. Without it (or when s is nil), backoff
// windows stay in this process's memory. Live RPC endpoint health is never
// affected by shared bulk backoffs.
func ShareBackoff(s gatewaybackoff.Store) (restore func()) {
	return sharedBackoffStore.Share(s)
}

func backoffStore() gatewaybackoff.Store {
	return sharedBackoffStore.Load()
}

// bulkBackoffKey returns a secret-free shared backoff key for key's RPC chain.
func bulkBackoffKey(key chainKey) string {
	h := sha256.New()
	_, _ = h.Write([]byte(key.network))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(key.url))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(key.public))
	return "solana:bulk_backoff:" + key.network + ":" + hex.EncodeToString(h.Sum(nil))
}

// bulkPacer paces bulk RPC calls for one rpcChain independently of live
// endpoint health.
type bulkPacer struct {
	backoffKey           string
	store                gatewaybackoff.Store // optional per-pacer override (tests)
	slots                chan struct{}
	mu                   sync.Mutex
	next                 time.Time
	backoffUntil         time.Time
	streak               int
	successStreak        int
	throttledUntil       time.Time
	spacing              time.Duration
	throttledSpacing     time.Duration
	throttleDecay        time.Duration
	throttleSuccessReset int
	backoffBase          time.Duration
	backoffMax           time.Duration
	yieldStep            time.Duration
}

func newBulkPacer() *bulkPacer {
	return newBulkPacerForKey("")
}

func newBulkPacerForKey(backoffKey string) *bulkPacer {
	return &bulkPacer{
		backoffKey:           backoffKey,
		slots:                make(chan struct{}, bulkMaxInFlight),
		spacing:              bulkSpacing,
		throttledSpacing:     bulkThrottledSpacing,
		throttleDecay:        bulkThrottleDecay,
		throttleSuccessReset: bulkThrottleSuccessReset,
		backoffBase:          bulkBackoffBase,
		backoffMax:           bulkBackoffMax,
		yieldStep:            bulkYieldStep,
	}
}

func (p *bulkPacer) sharedStore() gatewaybackoff.Store {
	if p.store != nil {
		return p.store
	}
	return backoffStore()
}

// syncSharedBackoff pulls any active peer bulk 429 backoff for this RPC chain
// from the shared store without ever shortening a longer local backoff or
// touching live endpoint health.
func (p *bulkPacer) syncSharedBackoff(ctx context.Context) {
	store := p.sharedStore()
	if store == nil || p.backoffKey == "" {
		return
	}
	remoteUntil, ok := store.Read(ctx, p.backoffKey)
	if !ok {
		return
	}
	p.mu.Lock()
	if remoteUntil.After(p.backoffUntil) {
		p.backoffUntil = remoteUntil
		if remoteUntil.After(p.next) {
			p.next = remoteUntil
		}
		throttled := remoteUntil.Add(p.throttleDecay)
		if throttled.After(p.throttledUntil) {
			p.throttledUntil = throttled
		}
		p.successStreak = 0
	}
	p.mu.Unlock()
}

// admit acquires a bulk concurrency slot and waits for the bulk schedule's next
// send instant (including any active 429 backoff). Callers must invoke the
// returned release function after the RPC attempt finishes.
func (p *bulkPacer) admit(ctx context.Context, liveActive *atomic.Int32) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Yield briefly if live traffic is currently in flight, without holding a
	// bulk slot so live bursts take priority cleanly.
	for yields := 0; liveActive != nil && liveActive.Load() > 0 && yields < bulkMaxYields; yields++ {
		if err := sleepContext(ctx, p.yieldStep); err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case p.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	for {
		if err := ctx.Err(); err != nil {
			<-p.slots
			return nil, err
		}
		p.syncSharedBackoff(ctx)
		p.mu.Lock()
		now := time.Now()
		waitUntil := p.next
		if p.backoffUntil.After(waitUntil) {
			waitUntil = p.backoffUntil
		}
		if !waitUntil.After(now) {
			space := p.spacing
			if now.Before(p.throttledUntil) {
				space = p.throttledSpacing
			}
			p.next = now.Add(space)
			p.mu.Unlock()
			return func() { <-p.slots }, nil
		}
		p.mu.Unlock()

		if err := sleepContext(ctx, time.Until(waitUntil)); err != nil {
			<-p.slots
			return nil, err
		}
	}
}

// onRateLimit records a 429 response for bulk traffic and returns the backoff
// duration applied to subsequent bulk sends.
func (p *bulkPacer) onRateLimit() time.Duration {
	return p.onRateLimitContext(context.Background())
}

// onRateLimitContext records a 429 response for bulk traffic, publishes the
// monotonic backoff deadline to the shared store when configured, and returns
// the backoff duration applied to subsequent bulk sends.
func (p *bulkPacer) onRateLimitContext(ctx context.Context) time.Duration {
	p.mu.Lock()
	now := time.Now()
	p.throttledUntil = now.Add(p.throttleDecay)
	p.successStreak = 0
	p.streak++
	shift := min(p.streak-1, 10)
	d := min(p.backoffBase<<shift, p.backoffMax)
	wait := d
	if half := d / 2; half > 0 {
		wait = half + time.Duration(rand.Int64N(int64(half)+1)) // #nosec G404 -- jitter, not a secret
	}
	until := now.Add(wait)
	if until.After(p.backoffUntil) {
		p.backoffUntil = until
	}
	if p.backoffUntil.After(p.next) {
		p.next = p.backoffUntil
	}
	published := p.backoffUntil
	p.mu.Unlock()

	if store := p.sharedStore(); store != nil && p.backoffKey != "" {
		store.Record(ctx, p.backoffKey, published)
	}
	return wait
}

// onSuccess clears the consecutive rate-limit streak and decays throttled
// spacing early once enough consecutive bulk calls succeed.
func (p *bulkPacer) onSuccess() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.streak = 0
	p.successStreak++
	if p.throttleSuccessReset > 0 && p.successStreak >= p.throttleSuccessReset {
		p.throttledUntil = time.Time{}
	}
}

// currentSpacing returns the active bulk spacing at now (for tests/diagnostics).
func (p *bulkPacer) currentSpacing(now time.Time) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if now.Before(p.throttledUntil) {
		return p.throttledSpacing
	}
	return p.spacing
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
