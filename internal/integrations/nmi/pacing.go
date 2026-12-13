package nmi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-rails/openrails/internal/gatewaybackoff"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/retry"
)

// NMI rate-limits without publishing its limits: a Payment API answer of
// response 3, code 301, or HTTP 429 anywhere (also for too many connections
// from one IP), and an immediate retry lengthens the wait. Every request is
// paced per account: at most maxInFlight in flight in this process, reads
// at most maxReads of them, and sends spaced on one schedule per account,
// shared by every instance when the runtime shares one (SharePacing). A
// write reserves the account's next instant; a read takes the schedule only
// when it is idle, so reads yield to writes. A bulk read (Bulk: a one-time
// bootstrap's) takes it only while no other request of the account waits in
// this process, so live reads never queue behind a bootstrap: up to
// bulkInFlight at once at bulkSpacing until the account's rate-limit refusal,
// then one at a time at readSpacing for throttleCooldown after the backoff
// ends before probing the faster bulk pace again. The account may be shared
// with another system, so the steady limits are conservative.
const (
	maxInFlight = 4
	maxReads    = 2
	// writeSpacing and readSpacing keep the account at most 5 requests a
	// second, reads at most 3.
	writeSpacing = time.Second / 5
	readSpacing  = time.Second / 3
	// bulkSpacing and bulkInFlight pace bulk reads while unthrottled: at most
	// 10 a second, 4 at once.
	bulkSpacing  = time.Second / 10
	bulkInFlight = 4
	// throttleCooldown is how long bulk reads stay at the steady read pace
	// after a rate-limit backoff ends before returning to the bulk pace.
	throttleCooldown = 15 * time.Minute
	// writeWait and readWait are the longest a request waits for its
	// instant; beyond it, it is not sent.
	writeWait = 10 * time.Second
	readWait  = 30 * time.Second
	// A rate-limited account waits Retry-After, at most maxRetryAfter, or
	// backoffBase doubling to backoffMax, jittered.
	backoffBase   = 2 * time.Second
	backoffMax    = 2 * time.Minute
	maxRetryAfter = 10 * time.Minute
	// readAttempts bounds the sends of one read NMI rate-limits.
	readAttempts = 3
)

// ErrRateLimited marks a request NMI refused for its rate limit, or that its
// account's backoff kept from being sent: unprocessed, never a decline, and
// safe to send again later.
var ErrRateLimited = fmt.Errorf("nmi: rate limit: %w", retry.ErrUnavailable)

// Backoff is a request the account's pacing kept from being sent, unsent: it
// may be sent at Until (wall clock). It is ErrRateLimited. A job meeting it
// sleeps until Until rather than waiting in process.
type Backoff struct {
	Until time.Time
	Cause string
}

func (b *Backoff) Error() string { return "nmi: rate limit: " + b.Cause }

// Unwrap makes a backoff ErrRateLimited, which is transient.
func (b *Backoff) Unwrap() error { return ErrRateLimited }

// BackoffUntil is when the request may be sent.
func (b *Backoff) BackoffUntil() time.Time { return b.Until }

// Schedule keeps each account's next send instant, shared by every process
// that reaches the account (abusestate.Store).
type Schedule interface {
	// Reserve takes the first open instant at or after now when it is at most
	// ahead of now, holding the schedule spacing past it; otherwise it
	// answers that instant and reserves nothing.
	Reserve(ctx context.Context, key string, now time.Time, spacing, ahead time.Duration) (time.Time, bool)
	// Defer keeps the schedule shut until until.
	Defer(ctx context.Context, key string, now, until time.Time)
}

type sharedSchedule struct{ Schedule }

var (
	pacers             sync.Map // pace key -> *pacer
	processes          = &memorySchedule{next: map[string]time.Time{}}
	shared             atomic.Pointer[sharedSchedule]
	sharedBackoffStore gatewaybackoff.Binding
)

// SharePacing keeps every NMI account's schedule in s, shared by every
// instance, until restore; without it the schedule is this process's.
func SharePacing(s Schedule) (restore func()) {
	held := &sharedSchedule{s}
	prev := shared.Swap(held)
	return func() { shared.CompareAndSwap(held, prev) }
}

// ShareBackoff shares NMI account 429/301 backoff windows (and bulk throttle
// cooldowns) across replicas through s until restore is called.
func ShareBackoff(s gatewaybackoff.Store) (restore func()) {
	return sharedBackoffStore.Share(s)
}

func schedule() Schedule {
	if s := shared.Load(); s != nil {
		return s.Schedule
	}
	return processes
}

func backoffStore() gatewaybackoff.Store {
	return sharedBackoffStore.Load()
}

// pacer is one account's pacing in this process.
type pacer struct {
	key        string
	backoffKey string
	sched      Schedule             // optional per-pacer override (tests)
	store      gatewaybackoff.Store // optional per-pacer override (tests)
	reads      chan struct{}
	all        chan struct{}
	// bulk holds the bulk reads in flight, bulkOne the one a throttled
	// account allows; waiting counts the other requests waiting for their
	// instant, which a bulk read yields to.
	bulk    chan struct{}
	bulkOne chan struct{}
	waiting atomic.Int32
	streak  atomic.Int32
	// throttledUntil is the UnixNano timestamp until which bulk reads stay at
	// the steady read pace after a rate-limit refusal (0 when unthrottled).
	throttledUntil atomic.Int64
	// syncedBackoff is the highest whole-millisecond (rounded up, matching
	// abusestate.Store's slot precision) backoff deadline already applied to
	// activeSchedule() so repeated syncSharedBackoff calls do not spam Defer
	// when SharePacing is active.
	syncedBackoff atomic.Int64
	// clock overrides time.Now in tests; nil uses wall clock.
	clock atomic.Pointer[func() time.Time]
}

func newAccountPacer(key, backoffKey string) *pacer {
	return &pacer{
		key:        key,
		backoffKey: backoffKey,
		reads:      make(chan struct{}, maxReads),
		all:        make(chan struct{}, maxInFlight),
		bulk:       make(chan struct{}, bulkInFlight),
		bulkOne:    make(chan struct{}, 1),
	}
}

func (p *pacer) activeSchedule() Schedule {
	if p.sched != nil {
		return p.sched
	}
	return schedule()
}

func (p *pacer) sharedStore() gatewaybackoff.Store {
	if p.store != nil {
		return p.store
	}
	return backoffStore()
}

func ceilMilli(t time.Time) int64 {
	ms := t.UnixMilli()
	if t.After(time.UnixMilli(ms)) {
		ms++
	}
	return ms
}

func (p *pacer) advanceSyncedBackoff(until time.Time) bool {
	target := ceilMilli(until)
	for {
		cur := p.syncedBackoff.Load()
		if cur >= target {
			return false
		}
		if p.syncedBackoff.CompareAndSwap(cur, target) {
			return true
		}
	}
}

// syncSharedBackoff pulls any active peer 429/301 backoff for this account
// from the shared store without ever shortening a longer local backoff or
// re-deferring a deadline already applied to the active schedule.
func (p *pacer) syncSharedBackoff(ctx context.Context) {
	store := p.sharedStore()
	if store == nil || p.backoffKey == "" {
		return
	}
	remoteUntil, ok := store.Read(ctx, p.backoffKey)
	if !ok {
		return
	}
	if !p.advanceSyncedBackoff(remoteUntil) {
		return
	}
	p.activeSchedule().Defer(ctx, p.key, p.now(), remoteUntil)
	p.setThrottledUntil(remoteUntil.Add(throttleCooldown))
}

func (p *pacer) now() time.Time {
	if fn := p.clock.Load(); fn != nil && *fn != nil {
		return (*fn)()
	}
	return time.Now()
}

func (p *pacer) setThrottledUntil(until time.Time) {
	target := until.UnixNano()
	for {
		cur := p.throttledUntil.Load()
		if cur >= target {
			return
		}
		if p.throttledUntil.CompareAndSwap(cur, target) {
			return
		}
	}
}

func (p *pacer) isThrottled() bool {
	until := p.throttledUntil.Load()
	return until > 0 && p.now().UnixNano() < until
}

type bulkKey struct{}

// Bulk marks ctx's reads as bulk: a one-time bootstrap's, which yield to
// every other request of the account and wait longer for their turn.
func Bulk(ctx context.Context) context.Context { return context.WithValue(ctx, bulkKey{}, true) }

// IsBulk reports whether ctx carries the bulk pacing marker.
func IsBulk(ctx context.Context) bool { return isBulk(ctx) }

func isBulk(ctx context.Context) bool { b, _ := ctx.Value(bulkKey{}).(bool); return b }

// pacer is the client's account pacing: merchant, gateway and account, so a
// live and a test PSP of one account share it.
func (c *NMIClient) pacer() *pacer {
	host := c.v5BaseURL()
	if u, err := url.Parse(host); err == nil && u.Host != "" {
		host = u.Host
	}
	suffix := c.accountMerchantID.String() + ":" + strings.ToLower(host) + ":" + c.providerName
	key := "nmi:pace:" + suffix
	backoffKey := "nmi:backoff:" + suffix
	if p, ok := pacers.Load(key); ok {
		return p.(*pacer)
	}
	p, _ := pacers.LoadOrStore(key, newAccountPacer(key, backoffKey))
	return p.(*pacer)
}

// admit holds a send slot and waits for the request's instant. The error,
// ErrRateLimited, means nothing was sent and no slot is held; release frees
// each slot taken, once.
func (p *pacer) admit(ctx context.Context, write bool) (func(), error) {
	bulk := !write && isBulk(ctx)
	if !bulk {
		p.waiting.Add(1)
		defer p.waiting.Add(-1)
	}
	now := p.now()
	limit := now.Add(readWait)
	if write {
		limit = now.Add(writeWait)
	}
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(limit) {
		limit = deadline
	}
	for {
		p.syncSharedBackoff(ctx)
		fast := bulk && !p.isThrottled()
		release, err := take(ctx, p.slots(write, bulk, fast))
		if err != nil {
			return nil, err
		}
		err = p.wait(ctx, write, bulk, fast, limit)
		if err == nil {
			return release, nil
		}
		release()
		if !errors.Is(err, errYield) {
			return nil, err
		}
		// Another request waits: the bulk read lets it go first, holding no
		// slot meanwhile.
		jitter := time.Duration(rand.Int64N(int64(25 * time.Millisecond))) // #nosec G404 -- jitter, not a secret
		if err := p.sleepUntil(ctx, p.now().Add(readSpacing/2+jitter)); err != nil {
			return nil, errors.Join(ErrRateLimited, err)
		}
	}
}

// slots are the send slots a request holds.
func (p *pacer) slots(write, bulk, fast bool) []chan struct{} {
	switch {
	case fast:
		return []chan struct{}{p.bulk, p.all}
	case bulk:
		return []chan struct{}{p.bulkOne, p.reads, p.all}
	case write:
		return []chan struct{}{p.all}
	}
	return []chan struct{}{p.reads, p.all}
}

// take holds each slot in turn; release frees them.
func take(ctx context.Context, slots []chan struct{}) (func(), error) {
	held := 0
	release := func() {
		for i := held - 1; i >= 0; i-- {
			<-slots[i]
		}
	}
	for _, slot := range slots {
		select {
		case slot <- struct{}{}:
			held++
		case <-ctx.Done():
			release()
			return nil, errors.Join(ErrRateLimited, ctx.Err())
		}
	}
	return release, nil
}

// errYield is a bulk read giving way to the account's other waiting requests.
var errYield = errors.New("nmi: a bulk read yields")

func (p *pacer) wait(ctx context.Context, write, bulk, fast bool, limit time.Time) error {
	for {
		p.syncSharedBackoff(ctx)
		now := p.now()
		if bulk && p.waiting.Load() > 0 {
			if now.After(limit) {
				return &Backoff{Until: now.Add(readWait), Cause: "the account's other requests kept a bulk read waiting"}
			}
			return errYield
		}
		spacing, ahead := readSpacing, time.Duration(0)
		switch {
		case write:
			spacing, ahead = writeSpacing, max(limit.Sub(now), 0)
		case fast:
			spacing = bulkSpacing
		}
		at, ok := p.activeSchedule().Reserve(ctx, p.key, now, spacing, ahead)
		if !ok && (write || at.After(limit)) {
			// The account backs off, or is busy, past what a request waits
			// in process: the caller may send it at Until.
			return &Backoff{Until: at, Cause: "the account's next request is at " + at.UTC().Format(time.RFC3339Nano)}
		}
		if !ok {
			// Readers wake a little apart so one does not lose every race.
			at = at.Add(time.Duration(rand.Int64N(int64(25 * time.Millisecond)))) // #nosec G404 -- jitter, not a secret
		}
		if err := p.sleepUntil(ctx, at); err != nil {
			return errors.Join(ErrRateLimited, err)
		}
		if ok {
			return nil
		}
	}
}

func (p *pacer) sleepUntil(ctx context.Context, at time.Time) error {
	d := at.Sub(p.now())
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

// limited shuts the account's schedule after NMI's rate-limit answer: for
// Retry-After when it names a wait, else a jittered exponential backoff. Bulk
// reads stay at the steady read pace for throttleCooldown past the backoff's
// end before recovering.
func (p *pacer) limited(ctx context.Context, header http.Header) time.Duration {
	n := p.streak.Add(1)
	now := p.now()
	wait := retryAfter(header, now)
	if wait <= 0 {
		d := min(backoffBase<<min(n-1, 10), backoffMax)
		wait = d/2 + time.Duration(rand.Int64N(int64(d/2)+1)) // #nosec G404 -- jitter, not a secret
	}
	wait = min(wait, maxRetryAfter)
	until := now.Add(wait)
	p.advanceSyncedBackoff(until)
	p.setThrottledUntil(until.Add(throttleCooldown))
	p.activeSchedule().Defer(context.WithoutCancel(ctx), p.key, now, until)
	if store := p.sharedStore(); store != nil && p.backoffKey != "" {
		store.Record(ctx, p.backoffKey, until)
	}
	return wait
}

// answered ends a rate-limit streak.
func (p *pacer) answered() {
	p.streak.Store(0)
	backoffNoted.Clear(p.key)
}

// backoffNoted holds the accounts in a rate-limit backoff: an account's first
// rate-limit answer warns, the rest until one is answered are debug.
var backoffNoted logx.States

// noteBackoff logs a rate-limit answer, once per backoff of the account.
func (c *NMIClient) noteBackoff(ctx context.Context, pace *pacer, args ...any) {
	level := slog.LevelDebug
	if backoffNoted.Changed(pace.key, "backing off") {
		level = slog.LevelWarn
	}
	c.Log.Log(ctx, level, "NMI rate limit: the account backs off", append([]any{"provider", c.providerName}, args...)...)
}

// retryAfter is the wait a Retry-After header names, in seconds or as a date;
// zero when absent or past.
func retryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(v); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}

// PaceForward paces one write another transport carries to this client's
// account (a custodian proxy). done takes the parsed answer's error: an
// ErrRateLimited one backs the account off.
func (c *NMIClient) PaceForward(ctx context.Context) (done func(error), err error) {
	pace := c.pacer()
	release, err := pace.admit(ctx, true)
	if err != nil {
		return nil, errors.Join(ErrNotDispatched, err)
	}
	return func(answer error) {
		defer release()
		switch {
		case errors.Is(answer, ErrRateLimited):
			wait := pace.limited(ctx, nil)
			c.noteBackoff(ctx, pace, "api", "forwarded", "backoff", wait)
		case answer == nil:
			pace.answered()
		}
	}, nil
}

// rateLimitedAnswer is the Payment API's rate-limit answer: response 3,
// response_code 301.
func rateLimitedAnswer(output url.Values) bool {
	return strings.TrimSpace(output.Get("response")) == "3" && strings.TrimSpace(output.Get("response_code")) == "301"
}

// memorySchedule is the schedule of a process no runtime shares one with.
type memorySchedule struct {
	mu   sync.Mutex
	next map[string]time.Time
}

func (m *memorySchedule) Reserve(_ context.Context, key string, now time.Time, spacing, ahead time.Duration) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	at := now
	if held := m.next[key]; held.After(at) {
		at = held
	}
	if at.Sub(now) > ahead {
		return at, false
	}
	m.next[key] = at.Add(spacing)
	return at, true
}

func (m *memorySchedule) Defer(_ context.Context, key string, _, until time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if until.After(m.next[key]) {
		m.next[key] = until
	}
}
