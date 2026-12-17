// Package psphealth tracks per-PSP circuit breaker state and aggregates
// pre-dispatch PSP health signals (provider posture, credential holds, gateway
// rate-limit backoffs, and circuit breaker state) for cascading failover.
package psphealth

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
)

const (
	// DefaultWindow is the default sliding window duration for error-rate tracking.
	DefaultWindow = 60 * time.Second

	// DefaultMinSamples is the minimum number of samples in the window before
	// error-rate tripping is evaluated.
	DefaultMinSamples = 5

	// DefaultErrorRatePercent is the default failure percentage (0-100) at or
	// above which the breaker opens once MinSamples is met.
	DefaultErrorRatePercent = 50

	// DefaultCooldown is the initial open duration before a single half-open
	// probe is allowed.
	DefaultCooldown = 60 * time.Second

	// DefaultMaxCooldown caps exponential cooldown growth across consecutive
	// open cycles.
	DefaultMaxCooldown = 5 * time.Minute

	// DefaultPollInterval bounds how frequently a key polls the optional shared
	// store so steady-state traffic avoids per-request network round-trips.
	DefaultPollInterval = 500 * time.Millisecond

	// DefaultOpTimeout bounds each shared-store operation so a slow or degraded
	// backend never stalls live payment dispatch.
	DefaultOpTimeout = 250 * time.Millisecond

	// DefaultProbeTimeout releases a half-open probe slot if the caller that
	// acquired it never reports an outcome.
	DefaultProbeTimeout = 30 * time.Second

	windowBuckets     = 60
	maxBreakerEntries = 4096
)

// BreakerState is the lifecycle state of a per-PSP circuit breaker.
type BreakerState string

const (
	StateClosed   BreakerState = "closed"
	StateOpen     BreakerState = "open"
	StateHalfOpen BreakerState = "half_open"
)

// BreakerConfig configures circuit breaker thresholds and cooldowns.
// A zero-value BreakerConfig has Enabled=false and permits all traffic.
type BreakerConfig struct {
	Enabled          bool
	Window           time.Duration
	MinSamples       int
	ErrorRatePercent int
	Cooldown         time.Duration
	MaxCooldown      time.Duration
}

// DefaultBreakerConfig returns an enabled BreakerConfig populated with default
// thresholds and cooldowns.
func DefaultBreakerConfig() BreakerConfig {
	return BreakerConfig{
		Enabled:          true,
		Window:           DefaultWindow,
		MinSamples:       DefaultMinSamples,
		ErrorRatePercent: DefaultErrorRatePercent,
		Cooldown:         DefaultCooldown,
		MaxCooldown:      DefaultMaxCooldown,
	}
}

// Normalized returns a copy of c with zero or invalid duration/threshold fields
// replaced by package defaults while preserving Enabled.
func (c BreakerConfig) Normalized() BreakerConfig {
	if c.Window <= 0 {
		c.Window = DefaultWindow
	}
	if c.MinSamples <= 0 {
		c.MinSamples = DefaultMinSamples
	}
	if c.ErrorRatePercent <= 0 {
		c.ErrorRatePercent = DefaultErrorRatePercent
	} else if c.ErrorRatePercent > 100 {
		c.ErrorRatePercent = 100
	}
	if c.Cooldown <= 0 {
		c.Cooldown = DefaultCooldown
	}
	if c.MaxCooldown <= 0 {
		c.MaxCooldown = DefaultMaxCooldown
	}
	if c.MaxCooldown < c.Cooldown {
		c.MaxCooldown = c.Cooldown
	}
	return c
}

// SharedStore keeps breaker deadlines and exclusive recovery leases across
// replicas. *abusestate.Store implements it directly.
type SharedStore interface {
	OpenProbeCircuit(ctx context.Context, key string, until time.Time) bool
	CompleteProbe(ctx context.Context, key, token string, until time.Time) bool
	AcquireProbe(ctx context.Context, key, token string, ttl time.Duration) bool
	ReleaseProbe(ctx context.Context, key, token string)
	ProbeBusy(ctx context.Context, key string) bool
	ProbeDeadline(ctx context.Context, key string) (time.Time, error)
}

// BreakerSnapshot is a point-in-time view of one (merchant, PSP) circuit
// breaker for observability and API inspection.
type BreakerSnapshot struct {
	MerchantID       uuid.UUID    `json:"merchant_id"`
	PSPID            uuid.UUID    `json:"psp_id"`
	State            BreakerState `json:"state"`
	OpenUntil        time.Time    `json:"open_until,omitempty"`
	ConsecutiveOpens int          `json:"consecutive_opens"`
	ProbeInFlight    bool         `json:"probe_in_flight"`
	WindowSuccesses  int          `json:"window_successes"`
	WindowFailures   int          `json:"window_failures"`
	ErrorRatePercent float64      `json:"error_rate_percent"`
	LastOpenedAt     time.Time    `json:"last_opened_at,omitempty"`
	LastClosedAt     time.Time    `json:"last_closed_at,omitempty"`
	LastTransitionAt time.Time    `json:"last_transition_at,omitempty"`
}

// BreakerOption customizes a Breaker.
type BreakerOption func(*Breaker)

// WithClock installs an injectable clock (defaults to clockwork.NewRealClock).
func WithClock(clock clockwork.Clock) BreakerOption {
	return func(b *Breaker) {
		if clock != nil {
			b.clock = clock
		}
	}
}

// WithSharedStore installs an optional shared store (such as *abusestate.Store)
// to converge open-breaker windows across replicas.
func WithSharedStore(store SharedStore) BreakerOption {
	return func(b *Breaker) {
		b.shared = store
	}
}

// WithPollInterval overrides the minimum interval between shared-store reads
// for the same key.
func WithPollInterval(d time.Duration) BreakerOption {
	return func(b *Breaker) {
		if d > 0 {
			b.pollInterval = d
		}
	}
}

// WithOpTimeout overrides the per-operation timeout on shared-store calls.
func WithOpTimeout(d time.Duration) BreakerOption {
	return func(b *Breaker) {
		if d > 0 {
			b.opTimeout = d
		}
	}
}

// WithProbeTimeout overrides how long an uncompleted half-open probe holds the
// single probe slot before timing out.
func WithProbeTimeout(d time.Duration) BreakerOption {
	return func(b *Breaker) {
		if d > 0 {
			b.probeTimeout = d
		}
	}
}

type pspKey struct {
	merchantID uuid.UUID
	pspID      uuid.UUID
}

func (k pspKey) storeKey() string {
	return fmt.Sprintf("psphealth:breaker:{%s:%s}", k.merchantID, k.pspID)
}

type windowBucket struct {
	epoch     int64
	successes int
	failures  int
}

type pspEntry struct {
	state            BreakerState
	openUntil        time.Time
	sharedUntil      time.Time
	consecutiveOpens int
	probeInFlight    bool
	probeToken       uint64
	probeStartedAt   time.Time
	lastOpenedAt     time.Time
	lastClosedAt     time.Time
	lastTransitionAt time.Time
	lastCheckedAt    time.Time
	lastTouchedAt    time.Time

	window      time.Duration
	bucketNanos int64
	buckets     [windowBuckets]windowBucket
}

func (e *pspEntry) ensureWindow(window time.Duration) {
	if window <= 0 {
		window = DefaultWindow
	}
	if e.window == window && e.bucketNanos > 0 {
		return
	}
	bn := int64(window) / windowBuckets
	if bn <= 0 {
		bn = int64(time.Millisecond)
	}
	e.window = window
	e.bucketNanos = bn
	clear(e.buckets[:])
}

func (e *pspEntry) addSample(now time.Time, window time.Duration, failure bool) {
	e.ensureWindow(window)
	epoch := now.UnixNano() / e.bucketNanos
	idx := int(((epoch % windowBuckets) + windowBuckets) % windowBuckets)
	b := &e.buckets[idx]
	if b.epoch != epoch {
		b.epoch = epoch
		b.successes = 0
		b.failures = 0
	}
	if failure {
		b.failures++
	} else {
		b.successes++
	}
}

func (e *pspEntry) windowCounts(now time.Time) (successes, failures int) {
	if e.bucketNanos <= 0 {
		return 0, 0
	}
	curEpoch := now.UnixNano() / e.bucketNanos
	minEpoch := curEpoch - windowBuckets
	for i := range e.buckets {
		b := &e.buckets[i]
		if b.epoch > minEpoch && b.epoch <= curEpoch {
			successes += b.successes
			failures += b.failures
		}
	}
	return successes, failures
}

// Breaker manages per-(merchant, PSP) sliding-window circuit breakers with
// single-probe recovery and optional shared-store coordination.
type Breaker struct {
	clock        clockwork.Clock
	shared       SharedStore
	pollInterval time.Duration
	opTimeout    time.Duration
	probeTimeout time.Duration

	nextToken atomic.Uint64
	instance  string

	mu      sync.Mutex
	entries map[pspKey]*pspEntry
}

// NewBreaker constructs a Breaker with real clock and local-only storage unless
// overridden via options.
func NewBreaker(opts ...BreakerOption) *Breaker {
	b := &Breaker{
		clock:        clockwork.NewRealClock(),
		pollInterval: DefaultPollInterval,
		opTimeout:    DefaultOpTimeout,
		probeTimeout: DefaultProbeTimeout,
		instance:     uuid.NewString(),
		entries:      make(map[pspKey]*pspEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// AllowDispatch takes the recovery lease for the selected PSP immediately before
// submission. An all-open selection may probe before the cooldown elapses.
func (b *Breaker) AllowDispatch(ctx context.Context, merchantID, pspID uuid.UUID, cfg BreakerConfig, allOpen bool) (allowed bool, state BreakerState, probeToken uint64) {
	if b == nil || !cfg.Enabled {
		return true, StateClosed, 0
	}
	cfg = cfg.Normalized()
	now := b.clock.Now()
	key := pspKey{merchantID: merchantID, pspID: pspID}

	if !b.syncSharedIfDue(ctx, key, now, cfg.Window, true) {
		return false, StateOpen, 0
	}

	b.mu.Lock()
	e := b.getOrCreateLocked(key, now, cfg.Window)
	e.lastTouchedAt = now

	if e.state == StateClosed || e.state == "" {
		e.state = StateClosed
		b.mu.Unlock()
		if b.sharedProbeBusy(ctx, key) {
			return false, StateHalfOpen, 0
		}
		return true, StateClosed, 0
	}

	if now.Before(e.openUntil) && !allOpen {
		b.mu.Unlock()
		return false, StateOpen, 0
	}
	if e.probeInFlight && now.Sub(e.probeStartedAt) < b.probeTimeout {
		b.mu.Unlock()
		return false, StateHalfOpen, 0
	}
	tok := b.nextToken.Add(1)
	if e.state != StateHalfOpen {
		e.lastTransitionAt = now
	}
	e.state, e.probeInFlight, e.probeToken, e.probeStartedAt = StateHalfOpen, true, tok, now
	b.mu.Unlock()
	if b.shared != nil {
		probeCtx, cancel := context.WithTimeout(ctx, b.opTimeout)
		leased := b.shared.AcquireProbe(probeCtx, key.storeKey()+":probe", b.sharedProbeToken(tok), b.probeTimeout)
		cancel()

		b.mu.Lock()
		active := e.probeToken == tok && b.clock.Now().Sub(now) < b.probeTimeout
		b.mu.Unlock()
		if !leased || !active {
			b.ReleaseProbe(merchantID, pspID, tok)
			return false, StateHalfOpen, 0
		}
	}
	return true, StateHalfOpen, tok
}

func (b *Breaker) sharedProbeBusy(ctx context.Context, key pspKey) bool {
	if b.shared == nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, b.opTimeout)
	defer cancel()
	return b.shared.ProbeBusy(probeCtx, key.storeKey()+":probe")
}

func (b *Breaker) sharedProbeToken(token uint64) string {
	return fmt.Sprintf("%s:%d", b.instance, token)
}

// RecordSuccess records a healthy provider outcome. When probeToken matches the
// active HalfOpen probe, the breaker closes and resets exponential open backoff.
func (b *Breaker) RecordSuccess(ctx context.Context, merchantID, pspID uuid.UUID, probeToken uint64) {
	if b == nil {
		return
	}
	now := b.clock.Now()
	key := pspKey{merchantID: merchantID, pspID: pspID}
	reopenShared := false

	b.mu.Lock()
	e := b.getOrCreateLocked(key, now, DefaultWindow)
	e.lastTouchedAt = now
	if probeToken != 0 && (probeToken != e.probeToken || now.Sub(e.probeStartedAt) >= b.probeTimeout) {
		b.mu.Unlock()
		return
	}
	if e.state == StateHalfOpen && probeToken != 0 {
		e.state = StateClosed
		e.openUntil = time.Time{}
		e.sharedUntil = time.Time{}
		e.consecutiveOpens = 0
		e.probeInFlight = false
		e.probeToken = 0
		e.probeStartedAt = time.Time{}
		e.lastClosedAt = now
		e.lastTransitionAt = now
		clear(e.buckets[:])
		reopenShared = true
	}
	e.addSample(now, e.window, false)
	b.mu.Unlock()

	if reopenShared && b.shared != nil {
		b.completeSharedProbe(ctx, key, probeToken, time.Time{})
	}
}

// RecordFailure records a PSP health failure. The breaker opens immediately if
// immediateOpen is true, if the active HalfOpen probe failed, or if the sliding
// window reaches MinSamples and ErrorRatePercent. Consecutive opens apply
// exponential cooldown capped at MaxCooldown.
func (b *Breaker) RecordFailure(ctx context.Context, merchantID, pspID uuid.UUID, cfg BreakerConfig, probeToken uint64, immediateOpen bool) {
	if b == nil || !cfg.Enabled {
		return
	}
	cfg = cfg.Normalized()
	now := b.clock.Now()
	key := pspKey{merchantID: merchantID, pspID: pspID}
	var publishUntil time.Time

	b.mu.Lock()
	e := b.getOrCreateLocked(key, now, cfg.Window)
	e.lastTouchedAt = now
	if probeToken != 0 && (probeToken != e.probeToken || now.Sub(e.probeStartedAt) >= b.probeTimeout) {
		b.mu.Unlock()
		return
	}
	e.addSample(now, cfg.Window, true)

	shouldOpen := false
	switch e.state {
	case "", StateClosed:
		e.state = StateClosed
		if immediateOpen {
			shouldOpen = true
		} else {
			succ, fail := e.windowCounts(now)
			total := succ + fail
			if total >= cfg.MinSamples && fail*100 >= total*cfg.ErrorRatePercent {
				shouldOpen = true
			}
		}

	case StateHalfOpen:
		shouldOpen = probeToken != 0

	case StateOpen:
		if immediateOpen && !now.Before(e.openUntil) {
			shouldOpen = true
		}
	}

	if shouldOpen {
		e.consecutiveOpens++
		cooldown := computeCooldown(cfg.Cooldown, cfg.MaxCooldown, e.consecutiveOpens)
		e.state = StateOpen
		until := now.Add(cooldown)
		if b.shared != nil {
			ms := until.Truncate(time.Millisecond)
			if ms.Before(until) {
				ms = ms.Add(time.Millisecond)
			}
			until = ms
		}
		if until.After(e.openUntil) {
			e.openUntil = until
		}
		e.probeInFlight = false
		e.probeToken = 0
		e.probeStartedAt = time.Time{}
		e.lastOpenedAt = now
		e.lastTransitionAt = now
		clear(e.buckets[:])
		publishUntil = e.openUntil
	}
	b.mu.Unlock()

	if publishUntil.IsZero() || b.shared == nil {
		return
	}
	var published bool
	if probeToken != 0 {
		published = b.completeSharedProbe(ctx, key, probeToken, publishUntil)
	} else {
		published = b.deferShared(ctx, key.storeKey(), publishUntil)
	}
	if published {
		b.mu.Lock()
		if e.openUntil.Equal(publishUntil) && e.sharedUntil.Before(publishUntil) {
			e.sharedUntil = publishUntil
		}
		b.mu.Unlock()
	}
}

// ReleaseProbe releases an unused HalfOpen probe token without counting a
// success or failure (for example when an earlier candidate handled the request).
func (b *Breaker) ReleaseProbe(merchantID, pspID uuid.UUID, probeToken uint64) {
	if b == nil || probeToken == 0 {
		return
	}
	key := pspKey{merchantID: merchantID, pspID: pspID}
	b.mu.Lock()
	if e := b.entries[key]; e != nil && e.probeToken == probeToken {
		e.probeInFlight, e.probeToken, e.probeStartedAt = false, 0, time.Time{}
		if b.clock.Now().Before(e.openUntil) {
			e.state = StateOpen
		}
	}
	b.mu.Unlock()
	if b.shared != nil {
		b.releaseSharedProbe(key, probeToken)
	}
}

func (b *Breaker) releaseSharedProbe(key pspKey, token uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), b.opTimeout)
	defer cancel()
	b.shared.ReleaseProbe(ctx, key.storeKey()+":probe", b.sharedProbeToken(token))
}

// Status returns an observability snapshot of (merchantID, pspID)'s breaker
// without mutating state or acquiring a probe token.
func (b *Breaker) Status(ctx context.Context, merchantID, pspID uuid.UUID) BreakerSnapshot {
	snap := BreakerSnapshot{
		MerchantID: merchantID,
		PSPID:      pspID,
		State:      StateClosed,
	}
	if b == nil {
		return snap
	}
	now := b.clock.Now()
	key := pspKey{merchantID: merchantID, pspID: pspID}

	b.mu.Lock()
	_, exists := b.entries[key]
	b.mu.Unlock()

	if !exists {
		if b.shared != nil && (ctx == nil || ctx.Err() == nil) {
			if remoteUntil, err := b.readShared(ctx, key.storeKey()); err == nil && !remoteUntil.IsZero() {
				snap.State = StateOpen
				if !remoteUntil.After(now) {
					snap.State = StateHalfOpen
				}
				snap.OpenUntil = remoteUntil
			}
		}
		return snap
	}

	b.syncSharedIfDue(ctx, key, now, DefaultWindow, false)

	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.entries[key]
	if !ok {
		return snap
	}

	state := e.state
	if state == "" {
		state = StateClosed
	}
	probeInFlight := e.probeInFlight && now.Sub(e.probeStartedAt) < b.probeTimeout
	if state != StateClosed && !probeInFlight {
		state = StateOpen
		if !now.Before(e.openUntil) {
			state = StateHalfOpen
		}
	}
	succ, fail := e.windowCounts(now)
	var errRate float64
	if total := succ + fail; total > 0 {
		errRate = float64(fail) * 100 / float64(total)
	}

	snap.State = state
	snap.OpenUntil = e.openUntil
	snap.ConsecutiveOpens = e.consecutiveOpens
	snap.ProbeInFlight = probeInFlight
	snap.WindowSuccesses = succ
	snap.WindowFailures = fail
	snap.ErrorRatePercent = errRate
	snap.LastOpenedAt = e.lastOpenedAt
	snap.LastClosedAt = e.lastClosedAt
	snap.LastTransitionAt = e.lastTransitionAt
	return snap
}

func (b *Breaker) syncSharedIfDue(ctx context.Context, key pspKey, now time.Time, window time.Duration, dispatch bool) bool {
	if b.shared == nil {
		return true
	}
	if ctx != nil && ctx.Err() != nil {
		return !dispatch
	}

	b.mu.Lock()
	e := b.getOrCreateLocked(key, now, window)
	cooldownJustElapsed := e.state == StateOpen && !now.Before(e.openUntil) && e.lastCheckedAt.Before(e.openUntil)
	due := dispatch || e.lastCheckedAt.IsZero() || now.Sub(e.lastCheckedAt) >= b.pollInterval || cooldownJustElapsed
	if !due {
		b.mu.Unlock()
		return true
	}
	e.lastCheckedAt = now
	openUntil, sharedUntil := e.openUntil, e.sharedUntil
	b.mu.Unlock()

	remoteUntil, err := b.readShared(ctx, key.storeKey())
	if err != nil {
		return !dispatch
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	e = b.getOrCreateLocked(key, now, window)
	if !e.openUntil.Equal(openUntil) || !e.sharedUntil.Equal(sharedUntil) {
		return true
	}
	probeInFlight := e.probeInFlight && now.Sub(e.probeStartedAt) < b.probeTimeout
	if remoteUntil.IsZero() {
		// A successful read without a deadline means another replica
		// recovered a circuit we had previously observed as shared.
		if !e.sharedUntil.IsZero() && e.openUntil.Equal(e.sharedUntil) && !probeInFlight {
			e.state, e.openUntil, e.sharedUntil, e.consecutiveOpens = StateClosed, time.Time{}, time.Time{}, 0
			e.lastClosedAt, e.lastTransitionAt = now, now
			e.probeInFlight, e.probeToken, e.probeStartedAt = false, 0, time.Time{}
			clear(e.buckets[:])
		}
		return true
	}
	if remoteUntil.After(e.openUntil) {
		e.openUntil = remoteUntil
		if !probeInFlight {
			e.state = StateOpen
		}
		if e.consecutiveOpens == 0 {
			e.consecutiveOpens = 1
		}
		e.lastOpenedAt = now
		e.lastTransitionAt = now
	}
	e.sharedUntil = remoteUntil
	return true
}

func (b *Breaker) readShared(ctx context.Context, storeKey string) (time.Time, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rctx, cancel := context.WithTimeout(ctx, b.opTimeout)
	defer cancel()
	return b.shared.ProbeDeadline(rctx, storeKey)
}

func (b *Breaker) deferShared(ctx context.Context, storeKey string, until time.Time) bool {
	base := context.Background()
	if ctx != nil {
		base = context.WithoutCancel(ctx)
	}
	rctx, cancel := context.WithTimeout(base, b.opTimeout)
	defer cancel()
	return b.shared.OpenProbeCircuit(rctx, storeKey, until)
}

func (b *Breaker) completeSharedProbe(ctx context.Context, key pspKey, token uint64, until time.Time) bool {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), b.opTimeout)
	defer cancel()
	return b.shared.CompleteProbe(rctx, key.storeKey(), b.sharedProbeToken(token), until)
}

// ProbeDispatchDeadline leaves time to publish the result before the lease expires.
// Compute it before acquiring the lease so arming and fencing count against it.
func (b *Breaker) ProbeDispatchDeadline() time.Time {
	return time.Now().Add(b.probeTimeout - min(b.probeTimeout/2, time.Second))
}

func (b *Breaker) getOrCreateLocked(key pspKey, now time.Time, window time.Duration) *pspEntry {
	if e, ok := b.entries[key]; ok {
		return e
	}
	if len(b.entries) >= maxBreakerEntries {
		b.evictLocked(now)
	}
	e := &pspEntry{
		state:         StateClosed,
		lastTouchedAt: now,
	}
	e.ensureWindow(window)
	b.entries[key] = e
	return e
}

func (b *Breaker) evictLocked(now time.Time) {
	var (
		hasClosed        bool
		oldestClosedKey  pspKey
		oldestClosedTime time.Time
		hasAny           bool
		oldestAnyKey     pspKey
		oldestAnyTime    time.Time
	)
	for k, e := range b.entries {
		isClosed := e.state == "" || e.state == StateClosed
		if isClosed && (!hasClosed || e.lastTouchedAt.Before(oldestClosedTime)) {
			hasClosed = true
			oldestClosedKey = k
			oldestClosedTime = e.lastTouchedAt
		}
		if !hasAny || e.lastTouchedAt.Before(oldestAnyTime) {
			hasAny = true
			oldestAnyKey = k
			oldestAnyTime = e.lastTouchedAt
		}
	}
	if hasClosed {
		delete(b.entries, oldestClosedKey)
		return
	}
	if hasAny {
		delete(b.entries, oldestAnyKey)
	}
}

func computeCooldown(base, maxCooldown time.Duration, consecutiveOpens int) time.Duration {
	d := base
	for i := 1; i < consecutiveOpens && d < maxCooldown; i++ {
		if d > maxCooldown/2 {
			return maxCooldown
		}
		d *= 2
	}
	if d > maxCooldown {
		return maxCooldown
	}
	return d
}
