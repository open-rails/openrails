package stripeapi

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-rails/openrails/internal/gatewaybackoff"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/shared/transient"
)

// Stripe rate-limits per account (typically 100 req/s live, 25 req/s test)
// with HTTP 429 and an optional Retry-After header. Every outbound Stripe call
// is paced per account with separate live and bulk budgets so background
// reconcile/import sweeps never starve live checkouts or targeted probes:
//   - Live traffic (writes and non-bulk reads) has its own concurrency budget
//     and bursty rate budget, and never waits behind queued bulk reads.
//   - Bulk reads (contexts marked with Bulk) run with a small concurrency cap
//     and steady spacing, yield whenever live requests are active or waiting,
//     and drop to single-flight conservative pacing for a cooldown window
//     after any 429 refusal on the account before recovering.
//   - Both budgets honor account-wide 429 / Retry-After backoff windows, and
//     reads automatically retry bounded 429s while honoring ctx cancellation
//     and client timeouts.
const (
	liveMaxInFlight = 25
	liveBurst       = 20
	liveSpacing     = 15 * time.Millisecond

	bulkMaxInFlight      = 4
	bulkSpacing          = 40 * time.Millisecond
	bulkThrottledSpacing = 250 * time.Millisecond

	writeWait             = 10 * time.Second
	readWait              = 30 * time.Second
	clientTimeoutHeadroom = 5 * time.Second

	backoffBase      = 1 * time.Second
	backoffMax       = 60 * time.Second
	maxRetryAfter    = 10 * time.Minute
	throttleCooldown = 10 * time.Minute

	readAttempts = 3

	maxAccountPacers = 1024
	pacerIdleEvict   = 15 * time.Minute
)

// ErrRateLimited marks a Stripe request refused for rate limiting or held back
// by the account's backoff window. It wraps transient.ErrUnavailable.
var ErrRateLimited = fmt.Errorf("stripe: rate limit: %w", transient.ErrUnavailable)

// Backoff is returned when an account's rate-limit backoff extends past the
// request's wait budget or context deadline, or when a read exhausts its 429
// retries, so callers can reschedule instead of blocking a worker in process.
type Backoff struct {
	Until time.Time
	Cause string
}

func (b *Backoff) Error() string { return "stripe: rate limit: " + b.Cause }

// Unwrap makes Backoff match ErrRateLimited and transient.ErrUnavailable.
func (b *Backoff) Unwrap() error { return ErrRateLimited }

// BackoffUntil reports when the account's backoff window expires.
func (b *Backoff) BackoffUntil() time.Time { return b.Until }

type bulkContextKey struct{}

// Bulk marks ctx's Stripe reads as bulk background work (reconcile pulls, PSP
// imports) so they use the bulk concurrency/rate budget and yield to live
// checkouts and targeted probes.
func Bulk(ctx context.Context) context.Context {
	return context.WithValue(ctx, bulkContextKey{}, true)
}

func isBulk(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	b, _ := ctx.Value(bulkContextKey{}).(bool)
	return b
}

var (
	accountPacersMu    sync.Mutex
	accountPacers      = map[string]*accountPacer{}
	sharedBackoffStore gatewaybackoff.Binding
)

// ShareBackoff shares Stripe account 429 backoff windows across replicas
// through s until restore is called. Without it (or when s is nil), backoff
// windows stay in this process's memory.
func ShareBackoff(s gatewaybackoff.Store) (restore func()) {
	return sharedBackoffStore.Share(s)
}

func backoffStore() gatewaybackoff.Store {
	return sharedBackoffStore.Load()
}

type accountPacer struct {
	key        string
	backoffKey string
	store      gatewaybackoff.Store // optional per-pacer override (tests)

	liveSlots chan struct{}
	bulkSlots chan struct{}
	bulkOne   chan struct{}

	liveActive atomic.Int32
	streak     atomic.Int32
	lastUsed   atomic.Int64 // unix nanos

	mu             sync.Mutex
	backoffUntil   time.Time
	throttledUntil time.Time
	nextBulk       time.Time
	liveTokens     float64
	liveUpdated    time.Time
}

func newAccountPacer(key, backoffKey string, now time.Time) *accountPacer {
	p := &accountPacer{
		key:         key,
		backoffKey:  backoffKey,
		liveSlots:   make(chan struct{}, liveMaxInFlight),
		bulkSlots:   make(chan struct{}, bulkMaxInFlight),
		bulkOne:     make(chan struct{}, 1),
		liveTokens:  liveBurst,
		liveUpdated: now,
	}
	p.lastUsed.Store(now.UnixNano())
	return p
}

func pacerForRequest(req *http.Request) *accountPacer {
	secret := requestSecret(req)
	acct := strings.TrimSpace(req.Header.Get("Stripe-Account"))
	host := ""
	if req.URL != nil {
		host = strings.ToLower(req.URL.Host)
	}
	fp := providerposture.Fingerprint(secret)
	suffix := hex.EncodeToString(fp[:]) + ":" + acct + ":" + host
	key := "stripe:pace:" + suffix
	backoffKey := "stripe:backoff:" + suffix
	now := time.Now()

	accountPacersMu.Lock()
	defer accountPacersMu.Unlock()
	if p, ok := accountPacers[key]; ok {
		p.lastUsed.Store(now.UnixNano())
		return p
	}
	if len(accountPacers) >= maxAccountPacers {
		evictIdlePacersLocked(now)
	}
	fresh := newAccountPacer(key, backoffKey, now)
	accountPacers[key] = fresh
	return fresh
}

func (p *accountPacer) sharedStore() gatewaybackoff.Store {
	if p.store != nil {
		return p.store
	}
	return backoffStore()
}

// syncSharedBackoff pulls any active peer 429 backoff for this account from
// the shared store without ever shortening a longer local backoff.
func (p *accountPacer) syncSharedBackoff(ctx context.Context) {
	store := p.sharedStore()
	if store == nil || p.backoffKey == "" {
		return
	}
	remoteUntil, ok := store.Read(ctx, p.backoffKey)
	if !ok {
		return
	}
	p.mergeBackoff(remoteUntil)
}

func (p *accountPacer) mergeBackoff(until time.Time) {
	cooldownUntil := until.Add(throttleCooldown)
	p.mu.Lock()
	if until.After(p.backoffUntil) {
		p.backoffUntil = until
		if until.After(p.nextBulk) {
			p.nextBulk = until
		}
		if cooldownUntil.After(p.throttledUntil) {
			p.throttledUntil = cooldownUntil
		}
	}
	p.mu.Unlock()
}

// evictIdlePacersLocked removes idle account pacers when the cache reaches
// maxAccountPacers. Active pacers or pacers with live backoff/throttle windows
// are preserved.
func evictIdlePacersLocked(now time.Time) {
	cutoff := now.Add(-pacerIdleEvict).UnixNano()
	var oldestKey string
	var oldestUsed int64
	for k, p := range accountPacers {
		if !p.idle(now) {
			continue
		}
		used := p.lastUsed.Load()
		if used < cutoff {
			delete(accountPacers, k)
			continue
		}
		if oldestKey == "" || used < oldestUsed {
			oldestKey = k
			oldestUsed = used
		}
	}
	if len(accountPacers) >= maxAccountPacers && oldestKey != "" {
		delete(accountPacers, oldestKey)
	}
}

func (p *accountPacer) idle(now time.Time) bool {
	if p.liveActive.Load() > 0 || len(p.liveSlots) > 0 || len(p.bulkSlots) > 0 || len(p.bulkOne) > 0 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.backoffUntil.After(now) && !p.throttledUntil.After(now)
}

var errBulkYield = errors.New("stripe: bulk read yields to live traffic")

func (p *accountPacer) waitLimit(ctx context.Context, mutating bool, clientTimeout time.Duration) time.Time {
	wait := readWait
	if mutating {
		wait = writeWait
	}
	if clientTimeout > 0 {
		capped := clientTimeout - clientTimeoutHeadroom
		if capped <= 0 {
			capped = clientTimeout / 2
		}
		if capped < wait {
			wait = capped
		}
	}
	limit := time.Now().Add(wait)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(limit) {
		limit = deadline
	}
	return limit
}

func (p *accountPacer) isThrottled(now time.Time) bool {
	p.mu.Lock()
	throttled := p.throttledUntil.After(now)
	p.mu.Unlock()
	return throttled
}

func (p *accountPacer) backoffPast(limit time.Time) (time.Time, bool) {
	p.mu.Lock()
	backoff := p.backoffUntil
	p.mu.Unlock()
	if backoff.After(limit) {
		return backoff, true
	}
	return time.Time{}, false
}

// admit acquires a concurrency slot and waits for the request's send instant.
// The returned release function frees the concurrency slot (and decrements
// liveActive for live traffic) and must be called once the attempt finishes.
func (p *accountPacer) admit(ctx context.Context, mutating, bulk bool, clientTimeout time.Duration) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(ErrRateLimited, err)
	}
	limit := p.waitLimit(ctx, mutating, clientTimeout)
	if !bulk {
		return p.admitLive(ctx, limit)
	}
	return p.admitBulk(ctx, limit)
}

func (p *accountPacer) admitLive(ctx context.Context, limit time.Time) (func(), error) {
	p.syncSharedBackoff(ctx)
	if backoff, ok := p.backoffPast(limit); ok {
		return nil, &Backoff{Until: backoff, Cause: "account backoff extends past live wait budget"}
	}
	p.liveActive.Add(1)
	if err := takeSlot(ctx, p.liveSlots, limit); err != nil {
		p.liveActive.Add(-1)
		return nil, err
	}
	if err := p.waitLive(ctx, limit); err != nil {
		<-p.liveSlots
		p.liveActive.Add(-1)
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-p.liveSlots
			p.liveActive.Add(-1)
		})
	}, nil
}

func (p *accountPacer) waitLive(ctx context.Context, limit time.Time) error {
	for {
		p.syncSharedBackoff(ctx)
		now := time.Now()
		p.mu.Lock()
		backoff := p.backoffUntil
		if backoff.After(now) {
			p.mu.Unlock()
			if backoff.After(limit) {
				return &Backoff{Until: backoff, Cause: "account backoff extends past live wait budget"}
			}
			if err := sleepUntil(ctx, backoff); err != nil {
				return errors.Join(ErrRateLimited, err)
			}
			continue
		}
		if elapsed := now.Sub(p.liveUpdated); elapsed > 0 {
			p.liveTokens = math.Min(liveBurst, p.liveTokens+float64(elapsed)/float64(liveSpacing))
			p.liveUpdated = now
		}
		if p.liveTokens >= 1 {
			p.liveTokens -= 1
			p.mu.Unlock()
			return nil
		}
		need := time.Duration(math.Ceil((1 - p.liveTokens) * float64(liveSpacing)))
		waitUntil := now.Add(need)
		p.mu.Unlock()
		if waitUntil.After(limit) {
			return &Backoff{Until: waitUntil, Cause: "live rate budget extends past wait limit"}
		}
		if err := sleepUntil(ctx, waitUntil); err != nil {
			return errors.Join(ErrRateLimited, err)
		}
	}
}

func (p *accountPacer) admitBulk(ctx context.Context, limit time.Time) (func(), error) {
	for {
		p.syncSharedBackoff(ctx)
		if backoff, ok := p.backoffPast(limit); ok {
			return nil, &Backoff{Until: backoff, Cause: "account backoff extends past bulk wait limit"}
		}
		if p.liveActive.Load() > 0 {
			if time.Now().After(limit) {
				return nil, &Backoff{Until: time.Now().Add(readWait), Cause: "live traffic kept bulk read waiting"}
			}
			jitter := time.Duration(rand.Int64N(int64(15 * time.Millisecond))) // #nosec G404 -- pacing jitter, not a secret
			if err := sleepUntil(ctx, time.Now().Add(20*time.Millisecond+jitter)); err != nil {
				return nil, errors.Join(ErrRateLimited, err)
			}
			continue
		}
		fast := !p.isThrottled(time.Now())
		slot := p.bulkSlots
		if !fast {
			slot = p.bulkOne
		}
		if err := takeSlot(ctx, slot, limit); err != nil {
			return nil, err
		}
		err := p.waitBulk(ctx, fast, limit)
		if err == nil {
			var once sync.Once
			return func() {
				once.Do(func() { <-slot })
			}, nil
		}
		<-slot
		if !errors.Is(err, errBulkYield) {
			return nil, err
		}
		jitter := time.Duration(rand.Int64N(int64(15 * time.Millisecond))) // #nosec G404 -- pacing jitter, not a secret
		if err := sleepUntil(ctx, time.Now().Add(20*time.Millisecond+jitter)); err != nil {
			return nil, errors.Join(ErrRateLimited, err)
		}
	}
}

func (p *accountPacer) waitBulk(ctx context.Context, fast bool, limit time.Time) error {
	for {
		p.syncSharedBackoff(ctx)
		now := time.Now()
		if backoff, ok := p.backoffPast(limit); ok {
			return &Backoff{Until: backoff, Cause: "account backoff extends past bulk wait limit"}
		}
		if p.liveActive.Load() > 0 {
			if now.After(limit) {
				return &Backoff{Until: now.Add(readWait), Cause: "live traffic kept bulk read waiting"}
			}
			return errBulkYield
		}
		p.mu.Lock()
		spacing := bulkThrottledSpacing
		if fast && !p.throttledUntil.After(now) {
			spacing = bulkSpacing
		}
		at := now
		if p.backoffUntil.After(at) {
			at = p.backoffUntil
		}
		if p.nextBulk.After(at) {
			at = p.nextBulk
		}
		if at.After(limit) {
			p.mu.Unlock()
			return &Backoff{Until: at, Cause: "account bulk schedule extends past wait limit"}
		}
		if at.After(now) {
			// Reserve only when ready so a yielding bulk read never holds a
			// future instant it did not use.
			p.mu.Unlock()
			if err := sleepUntil(ctx, at); err != nil {
				return errors.Join(ErrRateLimited, err)
			}
			continue
		}
		p.nextBulk = now.Add(spacing)
		p.mu.Unlock()
		return nil
	}
}

// limited records an HTTP 429 from Stripe, switches bulk traffic on this
// account to conservative single-flight pacing for throttleCooldown, defers
// the account's backoff window by Retry-After or jittered exponential backoff,
// and publishes the deadline to the shared backoff store when configured.
func (p *accountPacer) limited(ctx context.Context, header http.Header) (time.Time, time.Duration) {
	n := p.streak.Add(1)
	now := time.Now()
	wait := parseRetryAfter(header, now)
	if wait <= 0 {
		d := min(backoffBase<<min(n-1, 10), backoffMax)
		wait = d/2 + time.Duration(rand.Int64N(int64(d/2)+1)) // #nosec G404 -- backoff jitter, not a secret
	}
	wait = min(wait, maxRetryAfter)
	until := now.Add(wait)
	cooldownUntil := until.Add(throttleCooldown)
	p.mu.Lock()
	if until.After(p.backoffUntil) {
		p.backoffUntil = until
	}
	if until.After(p.nextBulk) {
		p.nextBulk = until
	}
	if cooldownUntil.After(p.throttledUntil) {
		p.throttledUntil = cooldownUntil
	}
	until = p.backoffUntil
	p.mu.Unlock()
	if store := p.sharedStore(); store != nil && p.backoffKey != "" {
		store.Record(ctx, p.backoffKey, until)
	}
	return until, wait
}

func (p *accountPacer) answered() {
	p.streak.Store(0)
}

func takeSlot(ctx context.Context, slot chan struct{}, limit time.Time) error {
	select {
	case slot <- struct{}{}:
		return nil
	default:
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(ErrRateLimited, err)
	}
	rem := time.Until(limit)
	if rem <= 0 {
		return &Backoff{Until: time.Now().Add(readWait), Cause: "concurrency slot wait exceeded wait limit"}
	}
	timer := time.NewTimer(rem)
	defer timer.Stop()
	select {
	case slot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return errors.Join(ErrRateLimited, ctx.Err())
	case <-timer.C:
		return &Backoff{Until: time.Now().Add(readWait), Cause: "concurrency slot wait exceeded wait limit"}
	}
}

func sleepUntil(ctx context.Context, at time.Time) error {
	d := time.Until(at)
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

// parseRetryAfter parses a Retry-After header (seconds or HTTP-date); zero when
// absent, invalid, or already in the past. Huge numeric values are clamped to
// maxRetryAfter before converting to time.Duration to prevent int64 overflow.
func parseRetryAfter(h http.Header, now time.Time) time.Duration {
	if h == nil {
		return 0
	}
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil && secs > 0 && !math.IsNaN(secs) && !math.IsInf(secs, 0) {
		if secs >= maxRetryAfter.Seconds() {
			return maxRetryAfter
		}
		return time.Duration(secs * float64(time.Second))
	}
	if at, err := http.ParseTime(v); err == nil {
		if d := at.Sub(now); d > 0 {
			return min(d, maxRetryAfter)
		}
	}
	return 0
}
