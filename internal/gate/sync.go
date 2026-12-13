package gate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/metering"
)

// maxColdRounds bounds the syncs one request waits through for its view.
const maxColdRounds = 20

// Lock spreads. A decision takes one customerShard's read lock, its
// customer's lock and one admitShard's lock, one after another; none is the
// gate's.
const (
	customerShards = 64
	admitShards    = 64
)

// Eviction and warm-refresh pacing bounds.
const (
	// evictEvery is how often evict sweeps for views no request used within
	// viewKeep.
	evictEvery = time.Minute
	// evictMinInterval rate-limits overflow evictions unless evictHardCap is
	// exceeded.
	evictMinInterval = 5 * time.Second
	// evictHighWater and evictLowWater add 10% hysteresis around maxGateViews
	// so overflow eviction does not run on every sync.
	evictHighWater = maxGateViews + maxGateViews/10
	evictLowWater  = maxGateViews - maxGateViews/10
	// evictHardCap bypasses evictMinInterval when views grow past 2x maxGateViews.
	evictHardCap = maxGateViews * 2
	// warmRefreshInterval is the minimum age of a view, allowance set, or
	// pricing entry before a warm decision asks to refresh it again, keeping
	// 3,000+ active views inside viewFresh (2s) while collapsing redundant asks.
	warmRefreshInterval = metering.SyncInterval / 4
	// warmPaceInterval paces follow-up syncs for warm-only wanted leftovers
	// when no request is waiting and no event backlog needs immediate draining.
	warmPaceInterval = 100 * time.Millisecond
)

// gateState is a gate in process memory: one stream for its life, the views
// of the customers it serves, and its usage queue.
//
// A decision reads its customer's views, allowance sets and pricing under
// that customer's lock alone, and leaves its ask and open ticket in one
// admitShard. A sync reads its answer before any lock, then swaps each
// customer's part in under that customer's lock: a decision never waits on
// another customer's answer or on the sync, and never sees part of one
// sync's answer for its customer. Lock order: amu, then a customer, then a
// customerShard; mu, then an admitShard. Neither mu nor amu is taken under
// the other.
type gateState struct {
	b      Backend
	outbox Outbox
	log    *slog.Logger
	stream billing.GateSessionID

	customers [customerShards]customerShard
	// views counts the customers' currency views; sets their allowance sets
	// (under amu).
	views atomic.Int64
	sets  int
	// shards keep what decisions leave the next sync: the views they ask
	// for (asked in all) and their open tickets (open in all).
	shards      [admitShards]admitShard
	asked, open atomic.Int64
	// active is anything done since the last sync.
	active atomic.Bool
	// builds counts the syncs built, moved under mu.
	builds atomic.Int64
	// answered counts the syncs whose answers were taken in, moved under mu
	// as their waits are answered: a request that missed its view waits only
	// when none was since it looked.
	answered atomic.Int64
	// down is the outage decisions read, published under mu.
	down atomic.Pointer[outage]

	// amu serializes what replaces or drops customers: a sync's answers and
	// evict; evicted is when evict last swept. scales are the unit scales
	// syncs answered, the sync loop's alone, replaced whole so each customer
	// keeps the map its answers were read at.
	amu                 sync.Mutex
	evicted             time.Time
	hardCapBackoffUntil time.Time
	scales              map[string]int

	mu sync.Mutex
	// gates is the last answer's live streams.
	gates int
	// wanted are the views the next sync asks for, by attributes key,
	// waiters the waits of requests for them, carried the views the sync in
	// flight asks for, and refusals the last answer's refused views.
	wanted    map[string]wantedView
	wantedSeq uint64
	waiters   map[string]*viewWait
	carried   map[string]bool
	refusals  map[string]error
	viewLimit int
	// eventLimit and viewLimit bound what a sync carries and asks for:
	// halved after an answer too long to read, they hold while syncs fill
	// them, and one answered that did not lifts its own.
	eventLimit int
	// holding is a last sync that reported usage holds; deferred a last sync
	// that left its usage to the next to answer waiting requests sooner.
	holding  bool
	deferred bool
	// queues holds unsent events by stream; pendingAcks holds settled or
	// migrated outbox refs whose Ack has not yet succeeded, retried with Ack
	// only and never resent to OpenRails.
	queues      map[billing.GateSessionID]*usageQueue
	pendingAcks []pendingAck
	ackErr      error
	ackAttempts int64
	rotations   int
	refused     []error
	// failure is the last sync attempt's failure, nil once one succeeds;
	// unreachable when OpenRails could not be reached, since when it has
	// not been. applied is that sync's build.
	failure     error
	unreachable bool
	failedAt    time.Time
	downSince   time.Time
	applied     int64
	synced      chan struct{}
	writing     int
	closing     bool
	// streamClosed is a sync that carried close answered.
	streamClosed bool
	stopped      bool
	recovered    bool

	// The outbox writer stores captured events in batches. wclosed is a
	// writer that stopped: it takes no more.
	wmu     sync.Mutex
	writes  []*write
	wclosed bool

	kick    chan struct{}
	wkick   chan struct{}
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
	started atomic.Bool
}

// customerShard is a slice of the gate's customers, by id.
type customerShard struct {
	mu sync.RWMutex
	m  map[billing.CustomerID]*customerViews
}

// admitShard is a slice of what decisions leave the next sync: the views
// they ask for again and their open tickets, by customer.
type admitShard struct {
	mu      sync.Mutex
	asks    map[string]billing.ViewParams
	tickets map[*Ticket]struct{}
}

// wantedView is one view queued for a future sync, ordered oldest-wanted first
// so warm customers in excess of viewLimit cannot starve past viewFresh under
// randomized map iteration.
type wantedView struct {
	params billing.ViewParams
	seq    uint64
}

// viewWait is a sync's answer to one view a request waits on, and how many
// syncs deferred it.
type viewWait struct {
	done     chan struct{}
	err      error
	deferred int
	since    time.Time
}

// pendingAck pairs an unacknowledged outbox ref with the queued item that
// originated it so Flush and Close track acks of target events accurately.
type pendingAck struct {
	ref  billing.UsageEventRef
	item *queued
}

func newGateState(b Backend, outbox Outbox) *gateState {
	g := &gateState{b: b, outbox: outbox, scales: map[string]int{},
		wanted: map[string]wantedView{}, waiters: map[string]*viewWait{}, carried: map[string]bool{}, viewLimit: billing.MaxSyncViews, eventLimit: billing.MaxUsageEvents,
		queues: map[billing.GateSessionID]*usageQueue{}, synced: make(chan struct{}), recovered: outbox == nil,
		kick: make(chan struct{}, 1), wkick: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	for i := range g.customers {
		g.customers[i].m = map[billing.CustomerID]*customerViews{}
	}
	for i := range g.shards {
		g.shards[i].asks, g.shards[i].tickets = map[string]billing.ViewParams{}, map[*Ticket]struct{}{}
	}
	g.down.Store(&outage{})
	return g
}

// ensureStreamLocked mints the gate's live session id lazily on first sync or
// event write so a dormant gate never starts with a stale UUIDv7.
func (g *gateState) ensureStreamLocked() billing.GateSessionID {
	if g.stream.IsZero() {
		g.stream = newStreamID()
	}
	return g.stream
}

// isForgottenSessionErr reports the server's 404 resource_not_found on
// session_id when a gate session is older than the replay horizon.
func isForgottenSessionErr(err error) bool {
	var status *billing.StatusError
	return errors.As(err, &status) && status.Code == billing.CodeResourceNotFound && status.Param != nil && *status.Param == "session_id"
}

func (g *gateState) ensureStarted() {
	g.once.Do(func() {
		g.started.Store(true)
		go g.run()
		if g.outbox != nil {
			go g.writer()
		}
	})
}

func (g *gateState) poke() {
	select {
	case g.kick <- struct{}{}:
	default:
	}
}

func (g *gateState) markActive() {
	if !g.active.Load() {
		g.active.Store(true)
	}
}

// offline is the outage a gate is in: since its first attempt that could
// not reach OpenRails, until one succeeds.
func (g *gateState) offline() outage { return *g.down.Load() }

// publishLocked publishes the outage decisions read.
func (g *gateState) publishLocked() {
	o := outage{gates: g.gates}
	if g.failure != nil && g.unreachable {
		o.since = g.downSince
	}
	g.down.Store(&o)
}

func (g *gateState) customerShard(id billing.CustomerID) *customerShard {
	return &g.customers[int(id[15])%customerShards]
}

// customer is the customer's views, nil when the gate holds none.
func (g *gateState) customer(id billing.CustomerID) *customerViews {
	s := g.customerShard(id)
	s.mu.RLock()
	c := s.m[id]
	s.mu.RUnlock()
	return c
}

// customerAmuLocked is the customer's views, made when the gate holds none.
func (g *gateState) customerAmuLocked(id billing.CustomerID) *customerViews {
	if c := g.customer(id); c != nil {
		return c
	}
	s := g.customerShard(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.m[id]
	if c == nil {
		c = newCustomerViews(id)
		s.m[id] = c
	}
	return c
}

// eachCustomer calls fn with each customer the gate holds.
func (g *gateState) eachCustomer(fn func(*customerViews)) {
	var cs []*customerViews
	for i := range g.customers {
		s := &g.customers[i]
		s.mu.RLock()
		for _, c := range s.m {
			cs = append(cs, c)
		}
		s.mu.RUnlock()
	}
	for _, c := range cs {
		fn(c)
	}
}

func (g *gateState) admitShard(id billing.CustomerID) *admitShard {
	return &g.shards[int(id[15])%admitShards]
}

// lookupLocked is the allowance set, view and pricing of a request's
// attributes; the customer's lock is held.
func (c *customerViews) lookupLocked(attrs string, p billing.AdmitParams) (*parsedAllowanceSet, *custView, *pricing) {
	set := c.sets[attrs]
	if set == nil || c.dropped {
		return nil, nil, nil
	}
	cur := string(p.Currency)
	return set, c.currencies[cur], c.prices[priceKey{cur, eventTypeOf(p)}]
}

// priceKey names a customer's pricing of one event type in one currency: its
// plans decide its metered prices.
type priceKey struct {
	currency, eventType string
}

// claimedLocked are a view's lines a set claims, nil when one is missing;
// the customer's lock is held.
func (v *custView) claimedLocked(set *parsedAllowanceSet) []*lineState {
	out := make([]*lineState, len(set.Allowances))
	for i, key := range set.Allowances {
		if out[i] = v.lines[key]; out[i] == nil {
			return nil
		}
	}
	return out
}

// tryAdmit decides a request on its customer's view under that customer's
// lock alone, so evict cannot drop the view before the decision holds its
// takes there and no sync's answer lands part way through it.
func (g *gateState) tryAdmit(attrs string, p billing.AdmitParams, now time.Time, down outage) (*parsedAllowanceSet, *custView, decision, bool, error) {
	c := g.customer(p.CustomerID)
	if c == nil {
		return nil, nil, decision{}, true, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	set, v, pr := c.lookupLocked(attrs, p)
	if set != nil && set.Refusal != nil {
		needsRefresh := now.Sub(set.lastRefresh) >= warmRefreshInterval
		return set, nil, decision{}, needsRefresh, nil
	}
	if set == nil || v == nil {
		return nil, nil, decision{}, true, nil
	}
	if v.malformed != nil {
		return nil, nil, decision{}, true, v.malformed
	}
	needsRefresh := now.Sub(v.lastRefresh) >= warmRefreshInterval ||
		now.Sub(set.lastRefresh) >= warmRefreshInterval ||
		(pr != nil && now.Sub(pr.lastRefresh) >= warmRefreshInterval)
	scale, known := gateUnitScale(c.scales, string(p.Currency))
	if !known {
		return nil, nil, decision{}, true, fmt.Errorf("openrails: gate: no scale for currency %q", p.Currency)
	}
	r, err := admitRequest(p, scale)
	if err != nil {
		return nil, nil, decision{}, true, err
	}
	lines := v.claimedLocked(set)
	if lines != nil && pr.free(r) {
		set, lines = unmetered(set, lines)
	}
	if lines == nil {
		return nil, nil, decision{}, true, nil
	}
	d := v.decideLocked(*set, func(included free) ([]int64, error) {
		return pr.costs(lines, r, string(p.Currency), set.SpendRates, included)
	}, now, down)
	if d.err != nil {
		return nil, nil, decision{}, true, d.err
	}
	return set, v, d, needsRefresh, nil
}

func (g *gateState) admitInto(ctx context.Context, gate *Gate, p billing.AdmitParams, dst *Ticket) error {
	g.ensureStarted()
	attrs := attrsKey(p)
	for round := 0; ; round++ {
		now := time.Now()
		seen := g.answered.Load()
		set, v, d, needsRefresh, err := g.tryAdmit(attrs, p, now, g.offline())
		if err != nil {
			g.recordDecision(attrs, p, nil, true)
			return err
		}
		if set != nil && set.Refusal != nil {
			initRefusedTicket(dst, gate, p, set.Refusal)
			g.recordDecision(attrs, p, dst, needsRefresh)
			return nil
		}
		if set != nil && v != nil {
			switch d.verdict {
			case verdictLocal:
				*dst = Ticket{gate: gate, params: p, view: v, takes: d.takes, spendRates: set.SpendRates, admittedAt: now}
				g.recordDecision(attrs, p, dst, needsRefresh)
				return nil
			case verdictRefuse:
				initRefusedTicket(dst, gate, p, d.refusal)
				g.recordDecision(attrs, p, dst, needsRefresh)
				return nil
			case verdictShort:
				g.recordDecision(attrs, p, nil, true)
				return unavailable(g.lastFailure())
			}
		}
		if round >= maxColdRounds {
			return unavailable(errors.New("no view answered the request"))
		}
		if failure := g.recentFailure(now); failure != nil {
			return unavailable(failure)
		}
		if err := g.await(ctx, attrs, p, seen); err != nil {
			return err
		}
	}
}

// decided leaves a decision for the next sync: the request's view is asked
// again, and an admitted ticket is held open, numbered with the syncs built
// when it was: it is reported as a usage hold once a sync built after it has
// passed.
func (g *gateState) decided(attrs string, p billing.AdmitParams, t *Ticket) *Ticket {
	return g.recordDecision(attrs, p, t, true)
}

func (g *gateState) recordDecision(attrs string, p billing.AdmitParams, t *Ticket, ask bool) *Ticket {
	g.markActive()
	keepTicket := t.Allowed() && t.view != nil
	if !ask && !keepTicket {
		return t
	}
	s := g.admitShard(p.CustomerID)
	s.mu.Lock()
	if ask {
		if _, ok := s.asks[attrs]; !ok && g.asked.Load() < maxGateViews {
			s.asks[attrs] = viewParams(p)
			g.asked.Add(1)
		}
	}
	if keepTicket {
		t.shard = s
		t.build = g.builds.Load()
		s.tickets[t] = struct{}{}
		g.open.Add(1)
	}
	s.mu.Unlock()
	return t
}

// forget lets an open ticket go.
func (g *gateState) forget(t *Ticket) {
	s := t.shard
	if s == nil {
		return
	}
	s.mu.Lock()
	if _, ok := s.tickets[t]; ok {
		delete(s.tickets, t)
		g.open.Add(-1)
	}
	s.mu.Unlock()
}

// recentFailure is the last sync's failure to reach OpenRails while it is
// fresh: a request with no view answers at once instead of waiting.
func (g *gateState) recentFailure(now time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failure != nil && g.unreachable && now.Sub(g.failedAt) < metering.SyncInterval {
		return g.failure
	}
	return nil
}

func (g *gateState) lastFailure() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.failure
}

// failLocked records a failed attempt made at at; the first unreachable
// one starts an outage.
func (g *gateState) failLocked(err error, unreachable bool, at time.Time) {
	if unreachable && (g.failure == nil || !g.unreachable) {
		g.downSince = at
	}
	g.failure, g.unreachable, g.failedAt = err, unreachable, time.Now()
	g.publishLocked()
}

// await waits for a sync to answer the request's view, which it asks for
// unless the sync in flight does. A sync answered since the request looked
// (seen) ends the wait at once: with the view's refusal, or nil to look
// again.
func (g *gateState) await(ctx context.Context, attrs string, p billing.AdmitParams, seen int64) error {
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return errGateClosed
	}
	if g.answered.Load() != seen {
		err := g.refusals[attrs]
		g.mu.Unlock()
		return err
	}
	w := g.waiters[attrs]
	if w == nil {
		w = &viewWait{done: make(chan struct{}), since: time.Now()}
		g.waiters[attrs] = w
	}
	ask := !g.carried[attrs]
	if ask {
		g.wantLocked(attrs, viewParams(p))
	}
	g.markActive()
	g.mu.Unlock()
	if ask {
		g.poke()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.done:
		return w.err
	}
}

func (g *gateState) capture(ctx context.Context, t *Ticket, u billing.CaptureUsage) error {
	now := time.Now()
	item := captureEvent(t, u, now)
	lines := make([]*lineState, len(t.takes))
	for i, tk := range t.takes {
		lines[i] = tk.line
	}
	actual := make([]take, len(t.takes))
	v := t.view
	v.mu.Lock()
	pr := v.prices[priceKey{string(t.params.Currency), eventTypeOf(t.params)}]
	scale, known := gateUnitScale(v.scales, string(t.params.Currency))
	ur, err := usageRequest(item, scale)
	if !known {
		err = fmt.Errorf("openrails: gate: no scale for currency %q", t.params.Currency)
	}
	var costs []int64
	if err == nil {
		costs, err = pr.costs(lines, ur, string(item.Currency), t.spendRates, v.freeOfLocked(lines, now, t.takes))
	}
	for i, tk := range t.takes {
		actual[i] = tk
		if err == nil {
			actual[i].cost = costs[i]
		}
		tk.span.open = satAdd(tk.span.open, -tk.cost)
		tk.span.unsent = satAdd(tk.span.unsent, actual[i].cost)
	}
	v.tickets--
	v.mu.Unlock()
	if err := g.enqueue(ctx, item, v, actual, t); err != nil {
		v.mu.Lock()
		for i, tk := range t.takes {
			tk.span.open = satAdd(tk.span.open, tk.cost)
			tk.span.unsent = satAdd(tk.span.unsent, -actual[i].cost)
		}
		v.tickets++
		v.mu.Unlock()
		return err
	}
	return nil
}

func (g *gateState) release(t *Ticket) {
	g.forget(t)
	g.markActive()
	if t.view != nil {
		t.view.mu.Lock()
		for _, tk := range t.takes {
			tk.span.open = satAdd(tk.span.open, -tk.cost)
		}
		t.view.tickets--
		t.view.mu.Unlock()
	}
	g.poke()
}

// record queues an event no admission held, counted in the view of its
// attributes when the gate has one.
func (g *gateState) record(ctx context.Context, item billing.UsageEvent) error {
	g.ensureStarted()
	p := billing.AdmitParams{CustomerID: item.CustomerID, Invoker: item.Invoker, Currency: item.Currency,
		Usage: &billing.UsageEstimate{EventType: item.EventType}}
	v, takes := g.holdRecord(attrsKey(p), p, item)
	if err := g.enqueue(ctx, item, v, takes, nil); err != nil {
		if v != nil {
			v.mu.Lock()
			for _, t := range takes {
				t.span.unsent = satAdd(t.span.unsent, -t.cost)
			}
			v.mu.Unlock()
		}
		return err
	}
	return nil
}

func (g *gateState) holdRecord(attrs string, p billing.AdmitParams, item billing.UsageEvent) (*custView, []take) {
	c := g.customer(p.CustomerID)
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	set, v, pr := c.lookupLocked(attrs, p)
	if set == nil || v == nil {
		return nil, nil
	}
	lines := v.claimedLocked(set)
	if lines == nil {
		return v, nil
	}
	scale, known := gateUnitScale(c.scales, string(item.Currency))
	if !known {
		return v, nil
	}
	ur, err := usageRequest(item, scale)
	if err != nil {
		return v, nil
	}
	now := time.Now()
	costs, err := pr.costs(lines, ur, string(item.Currency), set.SpendRates, v.freeOfLocked(lines, now, nil))
	if err != nil {
		return v, nil
	}
	var takes []take
	for i, l := range lines {
		if s, ok := l.spanAt(now); ok {
			takes = append(takes, takeOf(l, s, costs[i]))
			s.unsent = satAdd(s.unsent, costs[i])
		}
	}
	return v, takes
}

// usageQueue is a stream's events not yet taken, in order.
type usageQueue struct {
	items []*queued
}

// queued is one usage event, what it costs in its view, the view the sync
// carrying it asks for, the sync count when it was captured, how many syncs
// carried it, and whether its ticket was reported as a usage hold.
type queued struct {
	item billing.UsageEvent
	// size is the event's JSON length, measured as it is queued: a sync
	// carries at most billing.MaxUsageEventBytes of them.
	size  int
	view  *custView
	takes []take
	attrs string
	ask   billing.ViewParams
	build int64
	sends int
	held  bool
}

// write is one item for the outbox writer, and the ticket its capture lets
// go once it is queued.
type write struct {
	q    *queued
	t    *Ticket
	done chan error
}

func (g *gateState) queueLocked(stream billing.GateSessionID) *usageQueue {
	q := g.queues[stream]
	if q == nil {
		q = &usageQueue{}
		g.queues[stream] = q
	}
	return q
}

// enqueue queues an event on the stream for the next sync; with an outbox
// it is stored first, in the writer's next batch. A ticket's capture leaves
// the open tickets as its event is queued, under mu, so a sync's holds count
// one or the other.
func (g *gateState) enqueue(ctx context.Context, item billing.UsageEvent, v *custView, takes []take, t *Ticket) error {
	return g.enqueueSent(ctx, item, v, takes, t, 0)
}

// enqueueSent is enqueue for an event sends syncs already carried.
func (g *gateState) enqueueSent(ctx context.Context, item billing.UsageEvent, v *custView, takes []take, t *Ticket, sends int) error {
	g.ensureStarted()
	e := &queued{item: item, size: estimateItemSize(item), view: v, takes: takes, sends: sends}
	if t != nil && v != nil {
		e.attrs, e.ask = attrsKey(t.params), viewParams(t.params)
	}
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		return errGateClosed
	}
	e.build = g.builds.Load()
	// A ticket the last sync reported as a usage hold stays one until its
	// usage settles.
	e.held = t != nil && t.build < e.build-1
	if g.outbox == nil {
		stream := g.ensureStreamLocked()
		q := g.queueLocked(stream)
		q.items = append(q.items, e)
		if t != nil {
			g.forget(t)
		}
		g.markActive()
		g.mu.Unlock()
		g.poke()
		return nil
	}
	g.mu.Unlock()
	w := &write{q: e, t: t, done: make(chan error, 1)}
	g.wmu.Lock()
	if g.wclosed {
		g.wmu.Unlock()
		return errGateClosed
	}
	g.writes = append(g.writes, w)
	g.wmu.Unlock()
	select {
	case g.wkick <- struct{}{}:
	default:
	}
	// The writer answers whatever ctx does: an item it stored is queued.
	if err := <-w.done; err != nil {
		return err
	}
	g.poke()
	return nil
}

// writer stores queued events in the outbox in batches, on the stream.
func (g *gateState) writer() {
	for {
		select {
		case <-g.stop:
			g.failWrites(errGateClosed)
			return
		case <-g.wkick:
		}
		g.wmu.Lock()
		batch := g.writes
		g.writes = nil
		g.wmu.Unlock()
		if len(batch) == 0 {
			continue
		}
		g.mu.Lock()
		if g.stopped {
			g.mu.Unlock()
			for _, w := range batch {
				w.done <- errGateClosed
			}
			continue
		}
		stream := g.ensureStreamLocked()
		items := make([]billing.OutboxItem, len(batch))
		for i, w := range batch {
			items[i] = billing.OutboxItem{SessionID: stream, Event: w.q.item}
		}
		g.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
		err := g.outbox.Put(ctx, items)
		cancel()
		g.mu.Lock()
		if err == nil {
			q := g.queueLocked(stream)
			for _, w := range batch {
				q.items = append(q.items, w.q)
				if w.t != nil {
					g.forget(w.t)
				}
			}
			g.markActive()
		}
		g.mu.Unlock()
		if err != nil {
			err = fmt.Errorf("openrails: gate: the outbox did not store the usage: %w", err)
		}
		for _, w := range batch {
			w.done <- err
		}
	}
}

// failWrites answers the queued writes with err and takes no more.
func (g *gateState) failWrites(err error) {
	g.wmu.Lock()
	batch := g.writes
	g.writes, g.wclosed = nil, true
	g.wmu.Unlock()
	for _, w := range batch {
		w.done <- err
	}
}

func (g *gateState) run() {
	defer close(g.done)
	ticker := time.NewTicker(metering.SyncInterval)
	defer ticker.Stop()
	var paceTimer *time.Timer
	defer func() {
		if paceTimer != nil {
			paceTimer.Stop()
		}
	}()
	kicked := false
	for {
		g.recover()
		var pace time.Duration
		if kicked || !g.idle() {
			g.flushPendingAcks()
			// An earlier process's usage settles first, so the views this
			// sync answers include it.
			g.resendEarlier()
			if !g.liveIdle() {
				pace = g.syncOnce()
			}
		}
		var paceC <-chan time.Time
		if pace > 0 {
			if paceTimer == nil {
				paceTimer = time.NewTimer(pace)
			} else {
				paceTimer.Reset(pace)
			}
			paceC = paceTimer.C
		}
		select {
		case <-g.stop:
			return
		case <-ticker.C:
			kicked = false
		case <-paceC:
			kicked = true
		case <-g.kick:
			kicked = true
		}
		if paceTimer != nil {
			paceTimer.Stop()
		}
	}
}

// liveIdle reports whether the live stream has nothing to sync: no open
// ticket, no queued live usage or release, no view asked for, nothing done
// since the last sync, no usage hold reported, and no live stream awaiting
// close.
func (g *gateState) liveIdle() bool {
	if g.active.Load() || g.open.Load() > 0 || g.asked.Load() > 0 {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.holding || (g.closing && !g.streamClosed && !g.stream.IsZero()) || len(g.wanted) > 0 || len(g.waiters) > 0 {
		return false
	}
	if !g.stream.IsZero() && len(g.queues[g.stream].itemsOrNil()) > 0 {
		return false
	}
	return true
}

// idle reports a gate with nothing to sync, resend, or acknowledge. It stops
// syncing and lets its stream lapse.
func (g *gateState) idle() bool {
	if !g.liveIdle() {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.pendingAcks) > 0 {
		return false
	}
	for _, q := range g.queues {
		if len(q.items) > 0 {
			return false
		}
	}
	return true
}

// recover queues the outbox's pending events once, on their streams, each
// marked sent: an earlier process may have sent it.
func (g *gateState) recover() {
	g.mu.Lock()
	done := g.recovered
	g.mu.Unlock()
	if done {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	defer cancel()
	items, err := g.outbox.Pending(ctx)
	if err != nil {
		return
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].SessionID.String() < items[j].SessionID.String() })
	earlier := make([]*queued, len(items))
	for i, it := range items {
		earlier[i] = &queued{item: it.Event, size: estimateItemSize(it.Event), sends: 1}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, it := range items {
		if it.SessionID.IsZero() || (!g.stream.IsZero() && it.SessionID == g.stream) {
			continue
		}
		q := g.queueLocked(it.SessionID)
		q.items = append(q.items, earlier[i])
	}
	g.recovered = true
}

// headLocked is a queue's first events, up to limit and, but for the first,
// up to billing.MaxUsageEventBytes. The queue changes only by taking its head
// and adding at its tail, so a sync carries every event an earlier one whose
// answer it did not get did: a sync carrying one sent before is marked a
// resend, and the server finds the earlier copies by the events' ids.
func headLocked(q *usageQueue, limit int) []*queued {
	if q == nil {
		return nil
	}
	n, bytes := 0, 0
	for n < min(len(q.items), limit) {
		e := q.items[n]
		if n > 0 && bytes+e.size > billing.MaxUsageEventBytes {
			break
		}
		bytes += e.size
		n++
	}
	return q.items[:n]
}

// estimateItemSize returns a conservative upper bound on an event's JSON
// length without allocating on the common scalar-property path. It falls back
// to json.Marshal when Properties has more than 16 entries or nested/non-scalar
// values, guaranteeing estimateItemSize(item) >= len(json.Marshal(item)).
func estimateItemSize(item billing.UsageEvent) int {
	const maxFastProperties = 16
	// Fixed "{}" envelope plus always-present "event_type": field and comma.
	n := 2 + 14 + jsonStringBound(item.EventType)
	if item.ID != "" {
		n += 6 + jsonStringBound(item.ID)
	}
	if item.Source != "" {
		n += 10 + jsonStringBound(item.Source)
	}
	if !item.CustomerID.IsZero() {
		// ,"customer_id":"xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx"
		n += 15 + 38
	}
	if item.CustomerKey != "" {
		n += 16 + jsonStringBound(item.CustomerKey)
	}
	if !item.Timestamp.IsZero() {
		// ,"timestamp":"9999-12-31T23:59:59.999999999+23:59" (max 37 bytes)
		n += 13 + 38
	}
	if item.Currency != "" {
		n += 12 + jsonStringBound(string(item.Currency))
	}
	if item.Invoker != "" {
		n += 11 + jsonStringBound(item.Invoker)
	}
	if item.Amount != nil {
		n += 10 + jsonStringBound(string(*item.Amount))
	}
	if item.AdmittedAt != nil {
		// ,"admitted_at":"9999-12-31T23:59:59.999999999+23:59" (max 37 bytes)
		n += 15 + 38
	}
	if len(item.Properties) > 0 {
		if len(item.Properties) > maxFastProperties {
			return marshalItemSize(item)
		}
		// ,"properties":{}
		n += 16
		for k, v := range item.Properties {
			n += jsonStringBound(k) + 2 // key + ':' + ','
			switch val := v.(type) {
			case nil:
				n += 4 // null
			case bool:
				n += 5 // false
			case string:
				n += jsonStringBound(val)
			case json.Number:
				n += jsonStringBound(string(val))
			case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
				n += 20 // max 64-bit integer decimal length
			case float32:
				if math.IsNaN(float64(val)) || math.IsInf(float64(val), 0) {
					return billing.MaxUsageEventBytes
				}
				n += 25
			case float64:
				if math.IsNaN(val) || math.IsInf(val, 0) {
					return billing.MaxUsageEventBytes
				}
				n += 25
			default:
				return marshalItemSize(item)
			}
		}
	}
	return n
}

// jsonStringBound returns an upper bound on len(json.Marshal(s)) with zero
// allocations. Plain printable ASCII bytes outside JSON/HTML escape characters
// marshal 1:1; any byte that may expand (control chars, quotes, backslashes,
// HTML escapes, or non-ASCII bytes) adds at most 5 bytes (\u00xx).
func jsonStringBound(s string) int {
	n := len(s) + 2
	for i := range len(s) {
		c := s[i]
		if c < 0x20 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' || c >= 0x80 {
			n += 5
		}
	}
	return n
}

func marshalItemSize(item billing.UsageEvent) int {
	raw, err := json.Marshal(item)
	if err != nil {
		return billing.MaxUsageEventBytes
	}
	return len(raw)
}

// rawHold is an unformatted usage hold total aggregated under g.mu; decimals
// are formatted after g.mu is released.
type rawHold struct {
	customer        billing.CustomerID
	allowance, unit string
	amount          int64
	scale           int
}

// holdsLocked is the gate's usage holds: the takes of tickets open since
// before the previous sync (number prev) was built, and the costs of usage
// captured before it that no sync has settled, by customer and allowance, the
// balance (in its currency) included. Other gates' views count them, so a
// long job's estimate is off their balance and allowances while it runs.
// carried is this sync's usage: an item it carries is never also held, first
// send or resend, so no view counts it twice. What the server had no time to
// settle is carried again by the next sync, at once. A capture queues its
// event and lets its ticket go under mu, so one or the other is read here.
func (g *gateState) holdsLocked(carried map[*queued]bool, prev int64) []billing.UsageHold {
	raw, _ := g.rawHoldsLocked(g.stream, carried, prev)
	return formatHolds(raw)
}

func (g *gateState) rawHoldsLocked(stream billing.GateSessionID, carried map[*queued]bool, prev int64) ([]rawHold, int) {
	type key struct {
		customer        billing.CustomerID
		allowance, unit string
	}
	type ticketSnap struct {
		view  *custView
		takes []take
		build int64
	}
	var snaps []ticketSnap
	for i := range g.shards {
		s := &g.shards[i]
		s.mu.Lock()
		for t := range s.tickets {
			if t.build < prev && t.view != nil {
				snaps = append(snaps, ticketSnap{view: t.view, takes: t.takes, build: t.build})
			}
		}
		s.mu.Unlock()
	}
	type agg struct {
		amount      int64
		scale       int
		oldestBuild int64
	}
	var byKey map[key]agg
	add := func(v *custView, takes []take, build int64) {
		if v == nil {
			return
		}
		for _, t := range takes {
			if byKey == nil {
				byKey = map[key]agg{}
			}
			k := key{v.key.customer, t.allowance, t.unit}
			a, ok := byKey[k]
			if !ok {
				a = agg{scale: t.scale, oldestBuild: build}
			} else if build < a.oldestBuild {
				a.oldestBuild = build
			}
			a.amount = satAdd(a.amount, t.cost)
			byKey[k] = a
		}
	}
	for _, sn := range snaps {
		add(sn.view, sn.takes, sn.build)
	}
	for _, e := range g.queues[stream].itemsOrNil() {
		if !carried[e] && (e.held || e.build < prev) {
			add(e.view, e.takes, e.build)
		}
	}
	if len(byKey) == 0 {
		return nil, 0
	}
	type entry struct {
		hold        rawHold
		oldestBuild int64
	}
	all := make([]entry, 0, len(byKey))
	for k, a := range byKey {
		if a.amount > 0 {
			all = append(all, entry{
				hold:        rawHold{customer: k.customer, allowance: k.allowance, unit: k.unit, amount: a.amount, scale: a.scale},
				oldestBuild: a.oldestBuild,
			})
		}
	}
	if len(all) == 0 {
		return nil, 0
	}
	dropped := 0
	if len(all) > billing.MaxSyncHolds {
		slices.SortFunc(all, func(a, b entry) int {
			return cmp.Or(
				cmp.Compare(a.oldestBuild, b.oldestBuild),
				cmp.Compare(b.hold.amount, a.hold.amount),
				bytes.Compare(a.hold.customer[:], b.hold.customer[:]),
				cmp.Compare(a.hold.allowance, b.hold.allowance),
				cmp.Compare(a.hold.unit, b.hold.unit),
			)
		})
		dropped = len(all) - billing.MaxSyncHolds
		all = all[:billing.MaxSyncHolds]
	}
	out := make([]rawHold, len(all))
	for i, e := range all {
		out[i] = e.hold
	}
	return out, dropped
}

func formatHolds(raw []rawHold) []billing.UsageHold {
	out := make([]billing.UsageHold, 0, len(raw))
	for _, h := range raw {
		out = append(out, billing.UsageHold{
			CustomerID: h.customer,
			Allowance:  h.allowance,
			Unit:       h.unit,
			Amount:     catalog.FormatDecimal(h.amount, h.scale),
		})
	}
	return out
}

func (q *usageQueue) itemsOrNil() []*queued {
	if q == nil {
		return nil
	}
	return q.items
}

func (g *gateState) wantLocked(k string, vp billing.ViewParams) {
	if _, ok := g.wanted[k]; !ok {
		g.wantedSeq++
		g.wanted[k] = wantedView{params: vp, seq: g.wantedSeq}
	}
}

// asksLocked moves the views decisions asked for into wanted, while it holds
// fewer than the gate keeps.
func (g *gateState) asksLocked() {
	for i := range g.shards {
		s := &g.shards[i]
		s.mu.Lock()
		for k, vp := range s.asks {
			if _, ok := g.wanted[k]; !ok && len(g.wanted) < maxGateViews {
				g.wantLocked(k, vp)
			}
		}
		g.asked.Add(-int64(len(s.asks)))
		clear(s.asks)
		s.mu.Unlock()
	}
}

// syncOnce is one sync of the stream, then the usage of earlier streams. A
// closing gate's sync closes its stream. It returns a non-zero pacing delay
// when warm-only wanted leftovers remain so the loop drains them without
// tight-loop spinning.
func (g *gateState) syncOnce() time.Duration {
	g.mu.Lock()
	stream := g.ensureStreamLocked()
	closing := g.closing
	build := g.builds.Add(1)
	g.asksLocked()
	// A sync carrying usage waits for its insert, which a request waiting
	// for its first view need not: such a sync leaves the usage to the next,
	// which carries it, so every other sync at worst does. A full batch is
	// carried anyway: behind a backlog, settling comes first. What a sync
	// leaves is neither sent nor settled, never lost or counted twice.
	head := headLocked(g.queues[stream], g.eventLimit)
	coldOnly := !closing && !g.deferred && len(head) < g.eventLimit && len(g.waiters) > 0
	g.deferred = coldOnly
	if coldOnly {
		head = nil
	}
	carried := make(map[*queued]bool, len(head))
	usage := make([]billing.UsageEvent, len(head))
	for i, e := range head {
		carried[e] = true
		usage[i] = e.item
		// The view of usage this sync settles comes back with it.
		if e.attrs != "" && len(g.wanted) < maxGateViews {
			g.wantLocked(e.attrs, e.ask)
		}
	}
	rawHolds, droppedHolds := g.rawHoldsLocked(stream, carried, build-1)
	// An event sent before and not acknowledged may be in the store: the
	// server looks for its copy only when told.
	resend := false
	for _, e := range head {
		resend = resend || e.sends > 0
		e.sends++
	}
	keys, views := g.askLocked()
	full := len(usage) == g.eventLimit
	limits := [2]int{g.viewLimit, g.eventLimit}
	g.active.Store(false)
	g.mu.Unlock()

	if droppedHolds > 0 && g.log != nil {
		g.log.Warn("openrails: gate: usage holds truncated at sync limit",
			"session_id", stream, "kept", len(rawHolds), "dropped", droppedHolds, "limit", billing.MaxSyncHolds)
	}
	holds := formatHolds(rawHolds)
	params := billing.SyncUsageParams{SessionID: stream, Events: usage, Holds: holds, Views: views, Close: closing, Resend: resend}
	sent := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	res, err := g.b.SyncUsage(ctx, params)
	cancel()
	rotated := g.apply(params, head, keys, res, err, build, sent)
	g.write()
	g.mu.Lock()
	// A view this sync asked for, again or deferred, is asked at the next
	// interval, not at once: back-to-back syncs would only meet the same
	// budget.
	g.asksLocked()
	asked := make(map[string]bool, len(keys))
	for _, k := range keys {
		asked[k] = true
	}
	freshWaiter, freshWarm := false, false
	for k := range g.wanted {
		if asked[k] {
			continue
		}
		if g.waiters[k] != nil {
			freshWaiter = true
			break
		}
		freshWarm = true
	}
	// An answer too long to read is asked again at once, smaller.
	smaller := limits != [2]int{g.viewLimit, g.eventLimit} && errors.Is(err, billing.ErrResponseTooLarge)
	more := rotated || freshWaiter && err == nil || smaller || len(headLocked(g.queues[g.stream], 1)) > 0 && (coldOnly || full)
	warmMore := !more && freshWarm && err == nil
	g.mu.Unlock()
	if more {
		g.poke()
		return 0
	}
	if warmMore {
		return warmPaceInterval
	}
	return 0
}

// askLocked takes the views a sync asks for off wanted, at most viewLimit:
// first those requests wait on, longest waiting first, then the rest in
// oldest-wanted order. They are the sync's in flight until its answer.
func (g *gateState) askLocked() ([]string, []billing.ViewParams) {
	limit := min(g.viewLimit, billing.MaxSyncViews)
	var waited, rest []string
	for k := range g.wanted {
		if g.waiters[k] != nil {
			waited = append(waited, k)
		} else {
			rest = append(rest, k)
		}
	}
	slices.SortFunc(waited, func(a, b string) int { return g.waiters[a].since.Compare(g.waiters[b].since) })
	if len(waited) < limit && len(waited)+len(rest) > limit {
		slices.SortFunc(rest, func(a, b string) int { return cmp.Compare(g.wanted[a].seq, g.wanted[b].seq) })
	}
	keys := slices.Concat(waited, rest)
	keys = keys[:min(len(keys), limit)]
	views := make([]billing.ViewParams, len(keys))
	for i, k := range keys {
		views[i] = g.wanted[k].params
		delete(g.wanted, k)
		g.carried[k] = true
	}
	return keys, views
}

// shrinkLocked follows an answer too long to read: the next syncs ask for
// half the views this one did or, asking one or none, carry half its events.
func (g *gateState) shrinkLocked(views, events int) {
	if views > 1 {
		g.viewLimit = max(1, min(g.viewLimit, views)/2)
	} else if events > 0 {
		g.eventLimit = max(1, min(g.eventLimit, events)/2)
	}
}

// liftLocked follows an answered sync: a limit it did not fill is lifted,
// the events' only by a sync that carried some.
func (g *gateState) liftLocked(views, events int) {
	if views < g.viewLimit {
		g.viewLimit = billing.MaxSyncViews
	}
	if events > 0 && events < g.eventLimit {
		g.eventLimit = billing.MaxUsageEvents
	}
}

// requeueLocked asks a failed sync's views again.
func (g *gateState) requeueLocked(keys []string, views []billing.ViewParams) {
	for i, k := range keys {
		g.wantLocked(k, views[i])
	}
}

// apply takes in the answer of sync number build, or its failure: the events
// it carried (head) leave the views they were counted in at the moment the
// same customers' views are replaced, and the requests waiting for a view
// are answered. It reports whether a dormant session rotated on 404 session_id
// and should retry immediately on the fresh session.
func (g *gateState) apply(params billing.SyncUsageParams, head []*queued, keys []string, res *billing.SyncUsageResult, err error, build int64, sent time.Time) bool {
	if err == nil && len(res.AllowanceSets) != len(params.Views) {
		err = fmt.Errorf("%w: a sync answered %d allowance sets for %d views", billing.ErrUnreachable, len(res.AllowanceSets), len(params.Views))
	}
	if err != nil {
		if isForgottenSessionErr(err) {
			return g.rotateForgottenLive(params, keys, err, build, sent)
		}
		g.mu.Lock()
		g.rotations = 0
		clear(g.carried)
		switch down := unreachable(err); {
		case errors.Is(err, billing.ErrResponseTooLarge):
			// OpenRails answered, more than the client reads: nothing of it
			// is known, and OpenRails is not down. Its views are asked
			// again, fewer at a time, while their requests wait; its events
			// are resent.
			g.requeueLocked(keys, params.Views)
			g.shrinkLocked(len(params.Views), len(head))
			g.failLocked(err, false, sent)
			g.answerWaitersLocked(nil, nil, keys, nil)
		default:
			if down {
				// Asked again once OpenRails answers; a refusal is not.
				g.requeueLocked(keys, params.Views)
				err = unavailable(err)
			}
			g.failLocked(err, down, sent)
			g.answerWaitersLocked(keys, nil, nil, g.failure)
		}
		g.refusals = nil
		g.applied = build
		g.writing++
		g.answered.Add(1)
		g.mu.Unlock()
		return false
	}
	acks, settled, refusedEvents := settledOf(params.SessionID, head, res.Refused)
	g.mu.Lock()
	g.rotations = 0
	g.failure, g.unreachable, g.failedAt, g.downSince = nil, false, time.Time{}, time.Time{}
	g.liftLocked(len(params.Views), len(head))
	g.gates, g.holding = res.Gates, len(params.Holds) > 0
	g.publishLocked()
	g.streamClosed = g.streamClosed || params.Close
	if g.outbox != nil && len(acks) > 0 {
		for i, ref := range acks {
			g.pendingAcks = append(g.pendingAcks, pendingAck{ref: ref, item: head[i]})
		}
	}
	g.takeHeadLocked(params.SessionID, len(head), refusedEvents)
	g.applied = build
	g.writing++
	g.mu.Unlock()

	refused := g.swap(params, keys, res, settled, sent)

	g.mu.Lock()
	clear(g.carried)
	var setKeys, deferred []string
	for i, ls := range res.AllowanceSets {
		switch k := keys[i]; {
		case ls != nil && refused[k] == nil:
			setKeys = append(setKeys, k)
		case refused[k] == nil:
			// Out of time: asked again.
			deferred = append(deferred, k)
			g.wantLocked(k, params.Views[i])
		}
	}
	g.refusals = refused
	g.answerWaitersLocked(setKeys, refused, deferred, nil)
	g.answered.Add(1)
	g.mu.Unlock()
	return false
}

// rotateForgottenLive recovers the live queue from a 404 session_id when a
// dormant session aged past the server's replay horizon: it mints a fresh
// session id and migrates unsent items safely while preserving event identity
// and outbox durability.
func (g *gateState) rotateForgottenLive(params billing.SyncUsageParams, keys []string, err error, build int64, sent time.Time) bool {
	g.mu.Lock()
	clear(g.carried)
	oldStream := params.SessionID
	moved := slices.Clone(g.queues[oldStream].itemsOrNil())
	if params.Close && len(moved) == 0 {
		g.streamClosed = true
		g.rotations = 0
		g.failure, g.unreachable, g.failedAt, g.downSince = nil, false, time.Time{}, time.Time{}
		g.publishLocked()
		g.refusals = nil
		g.applied = build
		g.writing++
		g.answered.Add(1)
		g.mu.Unlock()
		return false
	}
	if g.rotations >= 2 {
		g.failLocked(err, false, sent)
		g.answerWaitersLocked(keys, nil, nil, g.failure)
		g.refusals = nil
		g.applied = build
		g.writing++
		g.answered.Add(1)
		g.mu.Unlock()
		return false
	}
	g.rotations++
	newStream := newStreamID()
	if g.stream == oldStream {
		g.stream = newStream
	} else {
		newStream = g.ensureStreamLocked()
	}
	g.requeueLocked(keys, params.Views)
	g.writing++
	g.mu.Unlock()

	if len(moved) > 0 && g.outbox != nil {
		putItems := make([]billing.OutboxItem, len(moved))
		for i, e := range moved {
			putItems[i] = billing.OutboxItem{SessionID: newStream, Event: e.item}
		}
		ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
		putErr := g.outbox.Put(ctx, putItems)
		cancel()
		if putErr != nil {
			putErr = fmt.Errorf("openrails: gate: the outbox did not store rotated usage: %w", putErr)
			g.mu.Lock()
			g.failLocked(putErr, false, sent)
			g.answerWaitersLocked(keys, nil, nil, g.failure)
			g.refusals = nil
			g.applied = build
			g.answered.Add(1)
			g.mu.Unlock()
			return false
		}
	}

	g.mu.Lock()
	if len(moved) > 0 {
		if q := g.queues[oldStream]; q != nil && len(q.items) >= len(moved) {
			q.items = slices.Delete(q.items, 0, len(moved))
			if len(q.items) == 0 && oldStream != g.stream {
				delete(g.queues, oldStream)
			}
		}
		dst := g.queueLocked(newStream)
		dst.items = append(moved, dst.items...)
		if g.outbox != nil {
			for _, e := range moved {
				g.pendingAcks = append(g.pendingAcks, pendingAck{
					ref:  billing.UsageEventRef{SessionID: oldStream, Source: e.item.Source, ID: e.item.ID},
					item: e,
				})
			}
		}
	}
	g.failure, g.unreachable, g.failedAt, g.downSince = nil, false, time.Time{}, time.Time{}
	g.publishLocked()
	g.answerWaitersLocked(nil, nil, keys, nil)
	g.refusals = nil
	g.applied = build
	g.answered.Add(1)
	g.mu.Unlock()
	return true
}

// customerAnswer is what one sync answered of one customer, read before its lock:
// the takes its settled usage leaves, and its views, allowance sets (nil
// drops one) and pricing.
type customerAnswer struct {
	settled []take
	views   map[string]parsedView
	sets    map[string]*parsedAllowanceSet
	prices  map[priceKey]*pricing
}

// stores reports an answer that gives its customer something to hold.
func (a *customerAnswer) stores() bool {
	if len(a.views) > 0 || len(a.prices) > 0 {
		return true
	}
	for _, s := range a.sets {
		if s != nil {
			return true
		}
	}
	return false
}

// swap takes in a sync's answer: every view, allowance set and pricing is
// read first; then each customer's settled usage leaves its view and its
// answers replace the last ones, under its lock alone, at once. It is the
// refused views' causes, a set it cannot read among them.
func (g *gateState) swap(params billing.SyncUsageParams, keys []string, res *billing.SyncUsageResult, settled map[*custView][]take, sent time.Time) map[string]error {
	// Only the sync loop reads or writes scales.
	scales := scalesWith(g.scales, res.UnitScales)
	g.scales = scales
	byID := map[billing.CustomerID]*customerAnswer{}
	of := func(id billing.CustomerID) *customerAnswer {
		a := byID[id]
		if a == nil {
			a = &customerAnswer{views: map[string]parsedView{}, sets: map[string]*parsedAllowanceSet{}, prices: map[priceKey]*pricing{}}
			byID[id] = a
		}
		return a
	}
	for i, data := range res.Views {
		if i > 0 && i&63 == 0 {
			runtime.Gosched()
		}
		of(data.CustomerID).views[normalizeCurrency(string(data.Currency))] = parseView(data, scales)
	}
	for i, p := range res.Pricing {
		if i > 0 && i&63 == 0 {
			runtime.Gosched()
		}
		pr := newPricing(p, scales)
		pr.lastRefresh = sent
		of(p.CustomerID).prices[priceKey{normalizeCurrency(string(p.Currency)), p.EventType}] = pr
	}
	// A refused request's attributes decide nothing locally until a view
	// answers them again.
	refused := map[string]error{}
	for _, f := range res.RefusedViews {
		if f.Index < 0 || f.Index >= len(keys) {
			continue
		}
		cause := error(fmt.Errorf("%w: status %d", billing.ErrUnreachable, f.Status))
		if f.Error != nil {
			cause = &billing.StatusError{Status: f.Status, ErrorDetails: *f.Error}
		}
		refused[keys[f.Index]] = cause
		of(params.Views[f.Index].CustomerID).sets[keys[f.Index]] = nil
	}
	added := 0
	for i, ls := range res.AllowanceSets {
		if i > 0 && i&63 == 0 {
			runtime.Gosched()
		}
		if ls == nil {
			continue
		}
		parsed, err := parseAllowanceSet(*ls, scales)
		if err != nil {
			// An answer it cannot read decides nothing: the request is refused.
			refused[keys[i]] = err
			of(params.Views[i].CustomerID).sets[keys[i]] = nil
			continue
		}
		parsed.lastRefresh = sent
		of(params.Views[i].CustomerID).sets[keys[i]] = &parsed
		added++
	}
	g.amu.Lock()
	defer g.amu.Unlock()
	if g.sets+added > maxGateSets {
		g.eachCustomer(func(c *customerViews) {
			c.mu.Lock()
			g.sets -= len(c.sets)
			clear(c.sets)
			c.mu.Unlock()
		})
	}
	// A customer that only drops a set it does not hold is left alone; one
	// with answers is made. Usage settles in the views it was counted in.
	updates := map[*customerViews]*customerAnswer{}
	for id, a := range byID {
		if a.stores() {
			updates[g.customerAmuLocked(id)] = a
		} else if c := g.customer(id); c != nil {
			updates[c] = a
		}
	}
	for v, takes := range settled {
		a := updates[v.customerViews]
		if a == nil {
			a = &customerAnswer{}
			updates[v.customerViews] = a
		}
		a.settled = append(a.settled, takes...)
	}
	applied := 0
	for c, a := range updates {
		if applied > 0 && applied&63 == 0 {
			runtime.Gosched()
		}
		applied++
		c.mu.Lock()
		for _, t := range a.settled {
			t.span.unsent = satAdd(t.span.unsent, -t.cost)
			t.span.remaining = satAdd(t.span.remaining, -t.cost)
		}
		for cur, p := range a.views {
			v := c.currencies[cur]
			if v == nil {
				v = c.view(viewKey{c.id, cur})
				g.views.Add(1)
			}
			v.apply(p, sent)
		}
		for k, s := range a.sets {
			_, held := c.sets[k]
			switch {
			case s == nil && held:
				delete(c.sets, k)
				g.sets--
			case s != nil:
				if !held {
					g.sets++
				}
				c.sets[k] = s
			}
		}
		maps.Copy(c.prices, a.prices)
		if len(a.views) > 0 || len(a.prices) > 0 || len(a.sets) > 0 {
			c.scales = scales
		}
		c.mu.Unlock()
	}
	views := g.views.Load()
	now := time.Now()
	sinceEvict := now.Sub(g.evicted)
	hardOverflow := views > evictHardCap && !now.Before(g.hardCapBackoffUntil)
	overflow := hardOverflow || (views > evictHighWater && sinceEvict >= evictMinInterval)
	if overflow || sinceEvict >= evictEvery {
		g.evictAmuLocked()
	}
	return refused
}

// scalesWith is scales with an answer's: scales itself when the answer adds
// nothing, else a new map, so a customer keeps the one it was read at.
func scalesWith(scales, answered map[string]int) map[string]int {
	changed := false
	for code, s := range answered {
		if old, ok := scales[normalizeCurrency(code)]; !ok || old != s {
			changed = true
			break
		}
	}
	if !changed {
		return scales
	}
	out := maps.Clone(scales)
	if out == nil {
		out = map[string]int{}
	}
	for code, s := range answered {
		out[normalizeCurrency(code)] = s
	}
	return out
}

// answerWaitersLocked closes the waits of the answered views, with their
// refusal for refused ones, or every wait with err when the sync failed.
// Ones whose view the sync deferred stay open, up to maxColdRounds
// deferrals.
func (g *gateState) answerWaitersLocked(answered []string, refused map[string]error, deferred []string, err error) {
	wake := func(k string, err error) {
		if w := g.waiters[k]; w != nil {
			w.err = err
			close(w.done)
			delete(g.waiters, k)
		}
	}
	for _, k := range answered {
		wake(k, err)
	}
	for k, cause := range refused {
		wake(k, cause)
	}
	for _, k := range deferred {
		if w := g.waiters[k]; w != nil {
			if w.deferred++; w.deferred >= maxColdRounds {
				wake(k, unavailable(errors.New("no sync answered the request's view")))
			}
		}
	}
	if err != nil {
		for k, w := range g.waiters {
			if !slices.Contains(deferred, k) {
				w.err = err
				close(w.done)
				delete(g.waiters, k)
			}
		}
	}
}

// evict drops the views no request used within viewKeep, and the least
// recently used past maxGateViews. A view holding anything stays: the
// server's views leave out this gate's own usage holds, so only it counts
// them. It holds one customer's lock at a time.
func (g *gateState) evict() {
	g.amu.Lock()
	defer g.amu.Unlock()
	g.evictAmuLocked()
}

func (g *gateState) evictAmuLocked() {
	now := time.Now()
	g.evicted = now
	type used struct {
		view *custView
		at   time.Time
	}
	var all []used
	scanned := 0
	g.eachCustomer(func(c *customerViews) {
		if scanned > 0 && scanned&255 == 0 {
			runtime.Gosched()
		}
		scanned++
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, v := range c.currencies {
			switch {
			case v.busyLocked():
			case !v.used.IsZero() && now.Sub(v.used) > viewKeep:
				g.dropLocked(v)
			default:
				all = append(all, used{v, v.used})
			}
		}
		if len(c.currencies) == 0 {
			g.dropCustomerLocked(c)
		}
	})
	if total := g.views.Load(); total > evictHighWater {
		over := int(total) - evictLowWater
		sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
		dropped := 0
		for i, u := range all {
			if dropped >= over {
				break
			}
			if i > 0 && i&255 == 0 {
				runtime.Gosched()
			}
			c := u.view.customerViews
			c.mu.Lock()
			if !u.view.busyLocked() {
				if g.dropLocked(u.view) {
					dropped++
				}
				if len(c.currencies) == 0 {
					g.dropCustomerLocked(c)
				}
			}
			c.mu.Unlock()
		}
	}
	if g.views.Load() > evictHardCap {
		g.hardCapBackoffUntil = now.Add(evictMinInterval)
	} else {
		g.hardCapBackoffUntil = time.Time{}
	}
}

// dropLocked drops a view with its pricing and allowance sets; amu and its
// customer's lock are held. It reports whether v was removed.
func (g *gateState) dropLocked(v *custView) bool {
	c := v.customerViews
	if c.currencies[v.key.currency] != v {
		return false
	}
	delete(c.currencies, v.key.currency)
	g.views.Add(-1)
	for k := range c.prices {
		if k.currency == v.key.currency {
			delete(c.prices, k)
		}
	}
	for k, s := range c.sets {
		if normalizeCurrency(string(s.Currency)) == v.key.currency {
			delete(c.sets, k)
			g.sets--
		}
	}
	return true
}

// dropCustomerLocked lets a customer with no view go: a decision holding it
// finds it dropped. amu and its lock are held.
func (g *gateState) dropCustomerLocked(c *customerViews) {
	if c.dropped {
		return
	}
	c.dropped = true
	g.sets -= len(c.sets)
	clear(c.sets)
	s := g.customerShard(c.id)
	s.mu.Lock()
	if s.m[c.id] == c {
		delete(s.m, c.id)
	}
	s.mu.Unlock()
}

// busyLocked reports a view an open ticket holds, or holding something in a
// window it decides in.
func (v *custView) busyLocked() bool {
	if v.tickets > 0 {
		return true
	}
	held := func(s *span) bool { return s != nil && (s.open != 0 || s.unsent != 0) }
	for _, l := range v.lines {
		if held(l.cur) || held(l.next) {
			return true
		}
	}
	return false
}

// settledOf is what an answer settles of a sync's events (head): the outbox
// refs to acknowledge, each view's takes, and the refused events' errors. A
// refused event posted nothing; it leaves its view the same way.
func settledOf(stream billing.GateSessionID, head []*queued, refusals []billing.UsageEventRefusal) ([]billing.UsageEventRef, map[*custView][]take, []error) {
	if len(head) == 0 {
		return nil, nil, nil
	}
	refused := map[int]billing.UsageEventRefusal{}
	for _, f := range refusals {
		refused[f.Index] = f
	}
	acks := make([]billing.UsageEventRef, len(head))
	settled := map[*custView][]take{}
	var errs []error
	for i, e := range head {
		acks[i] = billing.UsageEventRef{SessionID: stream, Source: e.item.Source, ID: e.item.ID}
		if f, ok := refused[i]; ok && len(errs) < maxRefusedErrors {
			cause := error(fmt.Errorf("%w: status %d", billing.ErrUnreachable, f.Status))
			if f.Error != nil {
				cause = &billing.StatusError{Status: f.Status, ErrorDetails: *f.Error}
			}
			errs = append(errs, fmt.Errorf("openrails: gate: usage event %q (source %q) refused: %w", e.item.ID, e.item.Source, cause))
		}
		if e.view != nil {
			settled[e.view] = append(settled[e.view], e.takes...)
		}
	}
	return acks, settled, errs
}

// takeHeadLocked takes a sync's n events off the head of its stream's queue,
// which only grew at its tail meanwhile, and keeps their refusals for Flush.
func (g *gateState) takeHeadLocked(stream billing.GateSessionID, n int, refused []error) {
	for _, err := range refused {
		if len(g.refused) < maxRefusedErrors {
			g.refused = append(g.refused, err)
		}
	}
	q := g.queues[stream]
	if q == nil || n == 0 {
		return
	}
	q.items = slices.Delete(q.items, 0, n)
	if len(q.items) == 0 && stream != g.stream {
		delete(g.queues, stream)
	}
}

const maxRefusedErrors = 100

// flushPendingAcks retries Outbox.Ack for settled or migrated events whose
// prior Ack failed, never resending already-settled events to OpenRails.
func (g *gateState) flushPendingAcks() bool {
	if g.outbox == nil {
		return false
	}
	g.mu.Lock()
	if len(g.pendingAcks) == 0 {
		g.mu.Unlock()
		return false
	}
	batch := slices.Clone(g.pendingAcks)
	g.mu.Unlock()

	refs := make([]billing.UsageEventRef, len(batch))
	for i, pa := range batch {
		refs[i] = pa.ref
	}
	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	err := g.outbox.Ack(ctx, refs)
	cancel()

	g.mu.Lock()
	g.ackAttempts++
	if err == nil {
		g.pendingAcks = slices.Delete(g.pendingAcks, 0, len(batch))
		g.ackErr = nil
	} else {
		g.ackErr = fmt.Errorf("openrails: gate: the outbox did not acknowledge settled usage: %w", err)
	}
	close(g.synced)
	g.synced = make(chan struct{})
	g.mu.Unlock()
	return true
}

// write acknowledges pending outbox settlements, then wakes the flushes
// waiting for it.
func (g *gateState) write() {
	g.flushPendingAcks()
	g.mu.Lock()
	g.writing--
	close(g.synced)
	g.synced = make(chan struct{})
	g.mu.Unlock()
}

// resendEarlier sends the events of earlier streams, read from the outbox
// at start, in event-only syncs marked as resends that close them (their
// processes are gone), each stream until its queue is empty or a sync takes
// nothing. The events of a stream the server has forgotten are stored again
// on the current stream, marked sent, then their old refs are acked: a crash
// between resends them twice under their own ids, counted once.
func (g *gateState) resendEarlier() {
	g.mu.Lock()
	var streams []billing.GateSessionID
	for id, q := range g.queues {
		if id != g.stream && len(q.items) > 0 {
			streams = append(streams, id)
		}
	}
	g.mu.Unlock()
	slices.SortFunc(streams, func(a, b billing.GateSessionID) int { return bytes.Compare(a[:], b[:]) })
	for _, stream := range streams {
		for {
			progress, ok := g.resendOnce(stream)
			if !ok {
				return
			}
			if !progress {
				break
			}
		}
	}
}

// resendOnce is one event-only sync of an earlier stream: whether it took
// or moved anything, and false when OpenRails could not be reached.
func (g *gateState) resendOnce(stream billing.GateSessionID) (progress, ok bool) {
	g.mu.Lock()
	head := headLocked(g.queues[stream], g.eventLimit)
	usage := make([]billing.UsageEvent, len(head))
	for i, e := range head {
		usage[i] = e.item
	}
	g.mu.Unlock()
	if len(usage) == 0 {
		return false, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	// An earlier process may have sent it: always a resend.
	res, err := g.b.SyncUsage(ctx, billing.SyncUsageParams{SessionID: stream, Events: usage, Close: true, Resend: true})
	cancel()
	if err != nil && unreachable(err) {
		return false, false
	}
	var moved []*queued
	var dstStream billing.GateSessionID
	var acks []billing.UsageEventRef
	var refusedEvents []error
	if err == nil {
		acks, _, refusedEvents = settledOf(stream, head, res.Refused)
	}
	g.mu.Lock()
	g.writing++
	switch {
	case errors.Is(err, billing.ErrResponseTooLarge):
		g.shrinkLocked(0, len(head))
	case err != nil:
		if isForgottenSessionErr(err) {
			moved = slices.Clone(g.queues[stream].itemsOrNil())
			if len(moved) > 0 {
				dstStream = g.ensureStreamLocked()
			}
		}
	default:
		g.liftLocked(g.viewLimit, len(head))
		if g.outbox != nil && len(acks) > 0 {
			for i, ref := range acks {
				g.pendingAcks = append(g.pendingAcks, pendingAck{ref: ref, item: head[i]})
			}
		}
		g.takeHeadLocked(stream, len(head), refusedEvents)
	}
	g.mu.Unlock()
	movedOK := false
	if len(moved) > 0 {
		var putErr error
		if g.outbox != nil {
			putItems := make([]billing.OutboxItem, len(moved))
			for i, e := range moved {
				putItems[i] = billing.OutboxItem{SessionID: dstStream, Event: e.item}
			}
			putCtx, putCancel := context.WithTimeout(context.Background(), syncTimeout)
			putErr = g.outbox.Put(putCtx, putItems)
			putCancel()
		}
		if putErr == nil {
			g.mu.Lock()
			if q := g.queues[stream]; q != nil && len(q.items) >= len(moved) {
				q.items = slices.Delete(q.items, 0, len(moved))
				if len(q.items) == 0 && stream != g.stream {
					delete(g.queues, stream)
				}
			}
			dst := g.queueLocked(dstStream)
			for _, e := range moved {
				e.sends = max(e.sends, 1)
				dst.items = append(dst.items, e)
				if g.outbox != nil {
					g.pendingAcks = append(g.pendingAcks, pendingAck{
						ref:  billing.UsageEventRef{SessionID: stream, Source: e.item.Source, ID: e.item.ID},
						item: e,
					})
				}
			}
			g.markActive()
			g.mu.Unlock()
			movedOK = true
		}
	}
	g.write()
	return len(acks) > 0 || movedOK, true
}

// flush waits until the usage queued before the call has settled (and its
// outbox acks succeeded), or a sync/ack attempt built after the call fails, or
// ctx (bounded when it has no deadline) ends. A sync built before may fail
// after OpenRails is back: not its failure.
func (g *gateState) flush(ctx context.Context, closing bool) error {
	if !g.started.Load() {
		return nil
	}
	ctx, cancel := boundContext(ctx)
	defer cancel()
	g.mu.Lock()
	targets := map[*queued]bool{}
	for _, q := range g.queues {
		for _, e := range q.items {
			targets[e] = true
		}
	}
	ackTargets := map[billing.UsageEventRef]bool{}
	for _, pa := range g.pendingAcks {
		ackTargets[pa.ref] = true
	}
	start := g.builds.Load()
	startAck := g.ackAttempts
	g.mu.Unlock()
	var kicked time.Time
	for {
		g.mu.Lock()
		done := g.writing == 0
		for _, q := range g.queues {
			for _, e := range q.items {
				if targets[e] {
					done = false
					break
				}
			}
		}
		pendingTargetAcks := false
		for _, pa := range g.pendingAcks {
			if ackTargets[pa.ref] || (pa.item != nil && targets[pa.item]) {
				done = false
				pendingTargetAcks = true
				break
			}
		}
		failure, down, attempted, ch := g.failure, g.unreachable, g.applied > start, g.synced
		ackErr, ackTried := g.ackErr, g.ackAttempts > startAck
		var refused []error
		if done {
			refused, g.refused = g.refused, nil
		}
		g.mu.Unlock()
		if done {
			return errors.Join(refused...)
		}
		// Closing rides out transient failures until its bound: captured
		// usage is never dropped or left silently unacked. An answer too long
		// to read is asked again smaller at once.
		if attempted && failure != nil && !errors.Is(failure, billing.ErrResponseTooLarge) && (!closing || !down) {
			return failure
		}
		if ackTried && ackErr != nil && pendingTargetAcks && !closing {
			return ackErr
		}
		if time.Since(kicked) >= metering.SyncInterval {
			g.poke()
			kicked = time.Now()
		}
		select {
		case <-ctx.Done():
			if pendingTargetAcks && ackErr != nil {
				return errors.Join(ackErr, waitErr(ctx))
			}
			return waitErr(ctx)
		case <-ch:
		}
	}
}

// close sends pending usage with syncs that close the stream, and stops the
// sync loop, within ctx.
func (g *gateState) close(ctx context.Context) error {
	if !g.started.Load() {
		return nil
	}
	g.mu.Lock()
	g.closing = true
	for k, w := range g.waiters {
		w.err = errGateClosed
		close(w.done)
		delete(g.waiters, k)
	}
	g.mu.Unlock()
	err := g.flush(ctx, true)
	if err == nil {
		err = g.closeStream(ctx)
	}
	g.mu.Lock()
	g.stopped = true
	g.mu.Unlock()
	close(g.stop)
	select {
	case <-g.done:
	case <-ctx.Done():
		err = errors.Join(err, waitErr(ctx))
	}
	return g.unsent(err)
}

// unsent names the usage a closed gate still holds (or failed to acknowledge
// in its outbox), wrapping why it was not sent: the next process resends it
// from an outbox; without one it is lost.
func (g *gateState) unsent(cause error) error {
	g.mu.Lock()
	if g.failure != nil && !errors.Is(cause, g.failure) {
		// Why the last sync failed, beside why Close stopped waiting.
		cause = errors.Join(g.failure, cause)
	}
	if g.ackErr != nil && len(g.pendingAcks) > 0 && !errors.Is(cause, g.ackErr) {
		cause = errors.Join(g.ackErr, cause)
	}
	n := 0
	var held []string
	for stream, q := range g.queues {
		if len(q.items) == 0 {
			continue
		}
		n += len(q.items)
		held = append(held, fmt.Sprintf("stream %s: %d events", stream, len(q.items)))
	}
	unacked := len(g.pendingAcks)
	g.mu.Unlock()
	if n == 0 {
		if unacked > 0 {
			if cause == nil {
				cause = ErrUnavailable
			}
			return fmt.Errorf("openrails: gate: closed with %d settled usage events unacknowledged in outbox: %w", unacked, cause)
		}
		return cause
	}
	if cause == nil {
		cause = ErrUnavailable
	}
	slices.Sort(held)
	return fmt.Errorf("openrails: gate: closed with %d usage events unsent (%s): %w", n, strings.Join(held, "; "), cause)
}

// closeStream waits for a sync that closes the stream; one built after it
// began and refused ends the wait with its failure, and one that could not
// reach OpenRails is retried, at most once a sync interval.
func (g *gateState) closeStream(ctx context.Context) error {
	start := g.builds.Load()
	var kicked time.Time
	for {
		g.mu.Lock()
		closed, failure, down, tried, ch := g.streamClosed || g.stream.IsZero(), g.failure, g.unreachable, g.applied > start, g.synced
		g.mu.Unlock()
		switch {
		case closed:
			return nil
		case tried && failure != nil && !down && !errors.Is(failure, billing.ErrResponseTooLarge):
			return failure
		}
		if wait := metering.SyncInterval - time.Since(kicked); wait > 0 {
			select {
			case <-ctx.Done():
				return waitErr(ctx)
			case <-time.After(wait):
			}
		}
		g.poke()
		kicked = time.Now()
		select {
		case <-ctx.Done():
			return waitErr(ctx)
		case <-ch:
		}
	}
}

// allowances is the customer's lines from the gate's views, or a read when it
// has none.
func (g *gateState) allowances(ctx context.Context, customer billing.CustomerID) ([]billing.CustomerAllowance, error) {
	var views []*custView
	if c := g.customer(customer); c != nil {
		c.mu.Lock()
		for _, v := range c.currencies {
			views = append(views, v)
		}
		c.mu.Unlock()
	}
	if len(views) == 0 {
		page, err := g.b.CustomerAllowances(ctx, customer)
		if errors.Is(err, billing.ErrUnreachable) {
			return nil, unavailable(err)
		}
		if err != nil {
			return nil, err
		}
		return page.Items, nil
	}
	var out []billing.CustomerAllowance
	seen := map[[2]string]bool{}
	for _, v := range views {
		for _, line := range v.display() {
			key := [2]string{line.Allowance, line.Unit}
			if !seen[key] {
				seen[key] = true
				out = append(out, line)
			}
		}
	}
	slices.SortFunc(out, func(a, b billing.CustomerAllowance) int {
		if a.Allowance != b.Allowance {
			if a.Allowance < b.Allowance {
				return -1
			}
			return 1
		}
		if a.Unit < b.Unit {
			return -1
		}
		if a.Unit > b.Unit {
			return 1
		}
		return 0
	})
	return out, nil
}
