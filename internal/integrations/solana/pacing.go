package solana

import (
	"context"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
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

// bulkPacer paces bulk RPC calls for one rpcChain independently of live
// endpoint health.
type bulkPacer struct {
	slots                chan struct{}
	mu                   sync.Mutex
	next                 time.Time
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
	return &bulkPacer{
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
		p.mu.Lock()
		now := time.Now()
		waitUntil := p.next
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
	p.mu.Lock()
	defer p.mu.Unlock()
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
	if until.After(p.next) {
		p.next = until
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
