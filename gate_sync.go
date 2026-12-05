package openrails

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/allowances"
)

// maxColdRounds bounds the syncs one request waits through for its view.
const maxColdRounds = 20

// gateState is a gate in process memory: one stream for its life, the views
// of the customers it serves, and its usage queue.
type gateState struct {
	c      *Client
	outbox UsageOutbox
	stream billing.UsageStreamID

	// vmu guards views, sets, prices and unitScales. Lock order: mu, vmu, a customer.
	vmu        sync.RWMutex
	views      map[billing.CustomerID]*customerViews
	sets       map[string]*parsedAllowanceSet
	prices     map[priceKey]*pricing
	unitScales map[string]int

	mu sync.Mutex
	// builds counts the syncs built; gates is the last answer's live streams.
	builds int64
	gates  int
	// wanted are the views the next sync asks for, by attributes key, and
	// waiters the waits their answers close.
	wanted  map[string]billing.ViewParams
	waiters map[string]*viewWait
	// viewLimit and eventLimit bound what a sync asks for and carries:
	// halved after an answer too long to read, they hold while syncs fill
	// them, and one answered that did not lifts its own.
	viewLimit, eventLimit int
	// active is anything done since the last sync; holding is a last sync
	// that reported usage holds; deferred a last sync that left its usage to
	// the next to answer waiting requests sooner.
	active   bool
	holding  bool
	deferred bool
	tickets  map[*Ticket]struct{}
	queues   map[billing.UsageStreamID]*usageQueue
	refused  []error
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

// viewWait is a sync's answer to one view, registered as the view is asked
// for: whether a request waits on it, and how many syncs deferred it once
// one did. An answer no request waits on is dropped with it.
type viewWait struct {
	done     chan struct{}
	err      error
	waited   bool
	deferred int
	since    time.Time
}

func newGateState(c *Client, outbox UsageOutbox) *gateState {
	return &gateState{c: c, outbox: outbox, stream: newStreamID(),
		views: map[billing.CustomerID]*customerViews{}, sets: map[string]*parsedAllowanceSet{}, prices: map[priceKey]*pricing{}, unitScales: map[string]int{},
		wanted: map[string]billing.ViewParams{}, waiters: map[string]*viewWait{}, viewLimit: billing.MaxSyncViews, eventLimit: billing.MaxUsageEvents, tickets: map[*Ticket]struct{}{},
		queues: map[billing.UsageStreamID]*usageQueue{}, synced: make(chan struct{}), recovered: outbox == nil,
		kick: make(chan struct{}, 1), wkick: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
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

// offline is the outage a gate is in: since its first attempt that could
// not reach OpenRails, until one succeeds.
func (g *gateState) offline() outage {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failure == nil || !g.unreachable {
		return outage{gates: g.gates}
	}
	return outage{since: g.downSince, gates: g.gates}
}

// lookup is the allowance set, view and pricing of a request's attributes,
// and its currency's scale, which an unknown currency has none of.
func (g *gateState) lookup(attrs string, p billing.AdmitParams) (*parsedAllowanceSet, *custView, *pricing, int, bool) {
	g.vmu.RLock()
	defer g.vmu.RUnlock()
	set, v, pr := g.lookupLocked(attrs, p)
	scale, known := gateUnitScale(g.unitScales, string(p.Currency))
	return set, v, pr, scale, known
}

func (g *gateState) lookupLocked(attrs string, p billing.AdmitParams) (*parsedAllowanceSet, *custView, *pricing) {
	set := g.sets[attrs]
	if set == nil {
		return nil, nil, nil
	}
	group := g.views[p.CustomerID]
	if group == nil {
		return nil, nil, nil
	}
	return set, group.currencies[string(p.Currency)], g.prices[priceKey{p.CustomerID, string(p.Currency), eventTypeOf(p)}]
}

// priceKey names a customer's pricing of one event type in one currency: its
// plans decide its metered prices.
type priceKey struct {
	customer            billing.CustomerID
	currency, eventType string
}

// unreadable is why the view's last answer could not be read; nil when it
// was.
func (v *custView) unreadable() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.malformed
}

// lines are a view's lines a set claims, nil when one is missing.
func (v *custView) claimed(set *parsedAllowanceSet) []*lineState {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]*lineState, len(set.Allowances))
	for i, key := range set.Allowances {
		if out[i] = v.lines[key]; out[i] == nil {
			return nil
		}
	}
	return out
}

// serve marks a request's view wanted by the next sync and returns the wait
// that sync's answer closes: nil when the next sync's views are full or the
// gate is closing.
func (g *gateState) serve(attrs string, p billing.AdmitParams) *viewWait {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active = true
	if _, ok := g.wanted[attrs]; !ok {
		if len(g.wanted) >= billing.MaxSyncViews {
			return nil
		}
		g.wanted[attrs] = viewParams(p)
	}
	if g.closing {
		return nil
	}
	return g.waitLocked(attrs)
}

// waitLocked is the wait for a view's answer, shared by its requests.
func (g *gateState) waitLocked(attrs string) *viewWait {
	w := g.waiters[attrs]
	if w == nil {
		w = &viewWait{done: make(chan struct{}), since: time.Now()}
		g.waiters[attrs] = w
	}
	return w
}

// tryAdmit looks up and decides an admission while holding g.vmu.RLock so
// evict cannot drop the view before v.decide records its open hold.
func (g *gateState) tryAdmit(attrs string, p billing.AdmitParams, now time.Time, down outage) (*parsedAllowanceSet, *custView, decision, error) {
	g.vmu.RLock()
	defer g.vmu.RUnlock()
	set, v, pr := g.lookupLocked(attrs, p)
	if set != nil && set.Refusal != nil {
		return set, nil, decision{}, nil
	}
	if set == nil || v == nil {
		return nil, nil, decision{}, nil
	}
	if err := v.unreadable(); err != nil {
		return nil, nil, decision{}, err
	}
	scale, known := gateUnitScale(g.unitScales, string(p.Currency))
	if !known {
		return nil, nil, decision{}, fmt.Errorf("openrails: gate: no scale for currency %q", p.Currency)
	}
	r, err := admitRequest(p, scale)
	if err != nil {
		return nil, nil, decision{}, err
	}
	lines := v.claimed(set)
	if lines != nil && pr.free(r) {
		set, lines = unmetered(set, lines)
	}
	if lines == nil {
		return nil, nil, decision{}, nil
	}
	d := v.decide(*set, func(included free) ([]int64, error) {
		return pr.costs(lines, r, string(p.Currency), set.SpendRates, included)
	}, now, down)
	if d.err != nil {
		return nil, nil, decision{}, d.err
	}
	return set, v, d, nil
}

func (g *gateState) admit(ctx context.Context, gate *Gate, p billing.AdmitParams) (*Ticket, error) {
	g.ensureStarted()
	attrs := attrsKey(p)
	// The wait is registered with the ask: a sync that answers before the
	// request waits answers it.
	w := g.serve(attrs, p)
	for round := 0; ; round++ {
		now := time.Now()
		down := g.offline()
		set, v, d, err := g.tryAdmit(attrs, p, now, down)
		if err != nil {
			return nil, err
		}
		if set != nil && set.Refusal != nil {
			return refusedTicket(gate, p, set.Refusal), nil
		}
		if set != nil && v != nil {
			switch d.verdict {
			case verdictLocal:
				return g.open(gate, p, v, d.takes, set.SpendRates, now), nil
			case verdictRefuse:
				return refusedTicket(gate, p, d.refusal), nil
			case verdictShort:
				return nil, unavailable(g.lastFailure())
			}
		}
		if round >= maxColdRounds {
			return nil, unavailable(errors.New("no view answered the request"))
		}
		if failure := g.recentFailure(now); failure != nil {
			return nil, unavailable(failure)
		}
		if err := g.await(ctx, attrs, p, w); err != nil {
			return nil, err
		}
		w = nil
	}
}

// open is a locally admitted ticket.
func (g *gateState) open(gate *Gate, p billing.AdmitParams, v *custView, takes []take, spendRates map[string]float64, now time.Time) *Ticket {
	g.mu.Lock()
	defer g.mu.Unlock()
	t := &Ticket{gate: gate, params: p, view: v, takes: takes, spendRates: spendRates, admittedAt: now, build: g.builds}
	g.tickets[t] = struct{}{}
	return t
}

// recentFailure is the last sync's failure to reach OpenRails while it is
// fresh: a request with no view answers at once instead of waiting.
func (g *gateState) recentFailure(now time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failure != nil && g.unreachable && now.Sub(g.failedAt) < allowances.SyncInterval {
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
}

// await waits for a sync to answer the request's view on w, the wait serve
// returned, or, nil, on a wait for the view it asks the next sync for. An
// answer that came first returns at once; a view a sync carries now is not
// asked again.
func (g *gateState) await(ctx context.Context, attrs string, p billing.AdmitParams, w *viewWait) error {
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return errGateClosed
	}
	if w == nil {
		w = g.waitLocked(attrs)
		g.wanted[attrs] = viewParams(p)
	}
	select {
	case <-w.done:
		g.mu.Unlock()
		return w.err
	default:
	}
	w.waited = true
	g.active = true
	_, asked := g.wanted[attrs]
	g.mu.Unlock()
	if asked {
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
	item := captureEvent(t, u, time.Now())
	_, _, pr, scale, known := g.lookup(attrsKey(t.params), t.params)
	lines := make([]*lineState, len(t.takes))
	for i, tk := range t.takes {
		lines[i] = tk.line
	}
	ur, err := usageRequest(item, scale)
	if !known {
		err = fmt.Errorf("openrails: gate: no scale for currency %q", t.params.Currency)
	}
	var costs []int64
	if err == nil {
		costs, err = pr.costs(lines, ur, string(item.Currency), t.spendRates, t.view.freeOf(lines, time.Now(), t.takes))
	}
	if err != nil {
		costs = make([]int64, len(t.takes))
		for i, tk := range t.takes {
			costs[i] = tk.cost
		}
	}
	actual := make([]take, len(t.takes))
	t.view.mu.Lock()
	for i, tk := range t.takes {
		actual[i] = tk
		actual[i].cost = costs[i]
		tk.span.open = satAdd(tk.span.open, -tk.cost)
		tk.span.unsent = satAdd(tk.span.unsent, costs[i])
	}
	t.view.mu.Unlock()
	if err := g.enqueue(ctx, item, t.view, actual, t); err != nil {
		t.view.mu.Lock()
		for i, tk := range t.takes {
			tk.span.open = satAdd(tk.span.open, tk.cost)
			tk.span.unsent = satAdd(tk.span.unsent, -costs[i])
		}
		t.view.mu.Unlock()
		return err
	}
	return nil
}

func (g *gateState) release(t *Ticket) {
	g.mu.Lock()
	delete(g.tickets, t)
	g.active = true
	g.mu.Unlock()
	if t.view != nil {
		t.view.mu.Lock()
		for _, tk := range t.takes {
			tk.span.open = satAdd(tk.span.open, -tk.cost)
		}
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
	g.vmu.RLock()
	defer g.vmu.RUnlock()
	set, v, pr := g.lookupLocked(attrs, p)
	if set == nil || v == nil {
		return nil, nil
	}
	lines := v.claimed(set)
	if lines == nil {
		return v, nil
	}
	scale, known := gateUnitScale(g.unitScales, string(item.Currency))
	if !known {
		return v, nil
	}
	ur, err := usageRequest(item, scale)
	if err != nil {
		return v, nil
	}
	costs, err := pr.costs(lines, ur, string(item.Currency), set.SpendRates, v.freeOf(lines, time.Now(), nil))
	if err != nil {
		return v, nil
	}
	now := time.Now()
	var takes []take
	v.mu.Lock()
	for i, l := range lines {
		if s, ok := l.spanAt(now); ok {
			takes = append(takes, takeOf(l, s, costs[i]))
			s.unsent = satAdd(s.unsent, costs[i])
		}
	}
	v.mu.Unlock()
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
	// size is the event's JSON length: a sync carries at most
	// billing.MaxUsageEventBytes of them.
	size  int
	view  *custView
	takes []take
	attrs string
	ask   billing.ViewParams
	build int64
	sends int
	held  bool
}

// write is one item for the outbox writer.
type write struct {
	q    *queued
	done chan error
}

func (g *gateState) queueLocked(stream billing.UsageStreamID) *usageQueue {
	q := g.queues[stream]
	if q == nil {
		q = &usageQueue{}
		g.queues[stream] = q
	}
	return q
}

// enqueue queues an event on the stream for the next sync; with an outbox
// it is stored first, in the writer's next batch. A ticket's capture leaves
// the open tickets once its event is queued.
func (g *gateState) enqueue(ctx context.Context, item billing.UsageEvent, v *custView, takes []take, t *Ticket) error {
	return g.enqueueSent(ctx, item, v, takes, t, 0)
}

// enqueueSent is enqueue for an event sends syncs already carried.
func (g *gateState) enqueueSent(ctx context.Context, item billing.UsageEvent, v *custView, takes []take, t *Ticket, sends int) error {
	g.ensureStarted()
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		return errGateClosed
	}
	e := &queued{item: item, view: v, takes: takes, build: g.builds, sends: sends}
	if t != nil && v != nil {
		e.attrs, e.ask = attrsKey(t.params), viewParams(t.params)
	}
	// A ticket the last sync reported as a usage hold stays one until its
	// usage settles.
	e.held = t != nil && t.build < g.builds-1
	if g.outbox == nil {
		q := g.queueLocked(g.stream)
		q.items = append(q.items, e)
		if t != nil {
			delete(g.tickets, t)
		}
		g.active = true
		g.mu.Unlock()
		g.poke()
		return nil
	}
	g.mu.Unlock()
	w := &write{q: e, done: make(chan error, 1)}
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
	if t != nil {
		g.mu.Lock()
		delete(g.tickets, t)
		g.mu.Unlock()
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
		items := make([]billing.OutboxItem, len(batch))
		for i, w := range batch {
			items[i] = billing.OutboxItem{StreamID: g.stream, Event: w.q.item}
		}
		g.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
		err := g.outbox.Put(ctx, items)
		cancel()
		g.mu.Lock()
		if err == nil {
			q := g.queueLocked(g.stream)
			for _, w := range batch {
				q.items = append(q.items, w.q)
			}
			g.active = true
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
	ticker := time.NewTicker(allowances.SyncInterval)
	defer ticker.Stop()
	kicked := true
	for {
		g.recover()
		if kicked || !g.idle() {
			// An earlier process's usage settles first, so the views this
			// sync answers include it.
			g.resendEarlier()
			g.syncOnce()
		}
		select {
		case <-g.stop:
			return
		case <-ticker.C:
			kicked = false
		case <-g.kick:
			kicked = true
		}
	}
}

// idle reports a gate with nothing to sync: no open ticket, no queued usage
// or release, no view asked for, nothing done since the last sync and no
// usage hold reported. It stops syncing and lets its stream lapse.
func (g *gateState) idle() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active || g.holding || g.closing || len(g.tickets) > 0 || len(g.wanted) > 0 || len(g.waiters) > 0 {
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
	sort.SliceStable(items, func(i, j int) bool { return items[i].StreamID.String() < items[j].StreamID.String() })
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, it := range items {
		if it.StreamID == g.stream || it.StreamID.IsZero() {
			continue
		}
		q := g.queueLocked(it.StreamID)
		q.items = append(q.items, &queued{item: it.Event, sends: 1})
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
		if e.size == 0 {
			e.size = itemSize(e.item)
		}
		if n > 0 && bytes+e.size > billing.MaxUsageEventBytes {
			break
		}
		bytes += e.size
		n++
	}
	return q.items[:n]
}

// itemSize is an event's length as JSON.
func itemSize(item billing.UsageEvent) int {
	raw, err := json.Marshal(item)
	if err != nil {
		return billing.MaxUsageEventBytes
	}
	return len(raw)
}

// holdsLocked is the gate's usage holds: the takes of tickets open since
// before the previous sync (number prev) was built, and the costs of usage
// captured before it that no sync has settled, by customer and allowance, the
// balance (in its currency) included. Other gates' views count them, so a
// long job's estimate is off their balance and allowances while it runs.
// carried is this sync's usage: an item it carries is never also held, first
// send or resend, so no view counts it twice. What the server had no time to
// settle is carried again by the next sync, at once.
func (g *gateState) holdsLocked(carried map[*queued]bool, prev int64) []billing.UsageHold {
	type key struct {
		customer        billing.CustomerID
		allowance, unit string
	}
	sum := map[key]int64{}
	scales := map[key]int{}
	var order []key
	add := func(v *custView, takes []take) {
		if v == nil {
			return
		}
		for _, t := range takes {
			k := key{v.key.customer, t.allowance, t.unit}
			if _, ok := sum[k]; !ok {
				order = append(order, k)
				scales[k] = t.scale
			}
			sum[k] = satAdd(sum[k], t.cost)
		}
	}
	for t := range g.tickets {
		if t.build < prev {
			add(t.view, t.takes)
		}
	}
	for _, e := range g.queues[g.stream].itemsOrNil() {
		if !carried[e] && (e.held || e.build < prev) {
			add(e.view, e.takes)
		}
	}
	out := make([]billing.UsageHold, 0, len(order))
	for _, k := range order {
		if sum[k] > 0 && len(out) < billing.MaxSyncHolds {
			out = append(out, billing.UsageHold{CustomerID: k.customer, Allowance: k.allowance, Unit: k.unit, Amount: catalog.FormatDecimal(sum[k], scales[k])})
		}
	}
	return out
}

func (q *usageQueue) itemsOrNil() []*queued {
	if q == nil {
		return nil
	}
	return q.items
}

// syncOnce is one sync of the stream, then the usage of earlier streams. A
// closing gate's sync closes its stream.
func (g *gateState) syncOnce() {
	g.mu.Lock()
	closing := g.closing
	g.builds++
	build := g.builds
	// A sync carrying usage waits for its insert, which a request waiting
	// for its first view need not: such a sync leaves the usage to the next,
	// which carries it, so every other sync at worst does. A full batch is
	// carried anyway: behind a backlog, settling comes first. What a sync
	// leaves is neither sent nor settled, never lost or counted twice.
	head := headLocked(g.queues[g.stream], g.eventLimit)
	coldOnly := !closing && !g.deferred && len(head) < g.eventLimit && g.coldLocked()
	g.deferred = coldOnly
	if coldOnly {
		head = nil
	}
	carried := map[*queued]bool{}
	usage := make([]billing.UsageEvent, len(head))
	for i, e := range head {
		carried[e] = true
		usage[i] = e.item
		// The view of usage this sync settles comes back with it.
		if e.attrs != "" && len(g.wanted) < billing.MaxSyncViews {
			if _, ok := g.wanted[e.attrs]; !ok {
				g.wanted[e.attrs] = e.ask
			}
		}
	}
	holds := g.holdsLocked(carried, build-1)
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
	g.active = false
	g.mu.Unlock()

	params := billing.SyncUsageParams{StreamID: g.stream, Events: usage, Holds: holds, Views: views, Close: closing, Resend: resend}
	sent := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	res, err := g.c.syncUsage(ctx, params)
	cancel()
	acks := g.apply(params, head, keys, res, err, build, sent)
	g.write(acks)
	g.mu.Lock()
	// A view this sync asked for and the server deferred is asked again at
	// the next interval, not at once: back-to-back syncs would only meet the
	// same budget.
	fresh := false
	for k := range g.wanted {
		if !slices.Contains(keys, k) {
			fresh = true
			break
		}
	}
	// An answer too long to read is asked again at once, smaller.
	smaller := limits != [2]int{g.viewLimit, g.eventLimit} && errors.Is(err, billing.ErrResponseTooLarge)
	more := fresh && err == nil || smaller || len(headLocked(g.queues[g.stream], 1)) > 0 && (coldOnly || full)
	g.mu.Unlock()
	if more {
		g.poke()
	}
}

// coldLocked reports a request waiting for a view, or asking for one the
// gate has no allowance set for, which it is about to wait for.
func (g *gateState) coldLocked() bool {
	g.vmu.RLock()
	defer g.vmu.RUnlock()
	for k, w := range g.waiters {
		if w.waited || g.sets[k] == nil {
			return true
		}
	}
	return false
}

// askLocked takes the views a sync asks for off wanted, at most viewLimit:
// first those requests wait on, longest waiting first, then the rest.
func (g *gateState) askLocked() ([]string, []billing.ViewParams) {
	var waited, rest []string
	for k := range g.wanted {
		if w := g.waiters[k]; w != nil && w.waited {
			waited = append(waited, k)
		} else {
			rest = append(rest, k)
		}
	}
	slices.SortFunc(waited, func(a, b string) int { return g.waiters[a].since.Compare(g.waiters[b].since) })
	keys := slices.Concat(waited, rest)
	keys = keys[:min(len(keys), g.viewLimit, billing.MaxSyncViews)]
	views := make([]billing.ViewParams, len(keys))
	for i, k := range keys {
		views[i] = g.wanted[k]
		delete(g.wanted, k)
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
		if _, ok := g.wanted[k]; !ok {
			g.wanted[k] = views[i]
		}
	}
}

// apply takes in the answer of sync number build, or its failure: the events
// it carried (head) leave the views they were counted in at the moment the
// same views are replaced, and the requests waiting for a view are answered.
func (g *gateState) apply(params billing.SyncUsageParams, head []*queued, keys []string, res *billing.SyncUsageResult, err error, build int64, sent time.Time) []billing.UsageEventRef {
	if err == nil && len(res.AllowanceSets) != len(params.Views) {
		err = fmt.Errorf("%w: a sync answered %d allowance sets for %d views", billing.ErrUnreachable, len(res.AllowanceSets), len(params.Views))
	}
	g.mu.Lock()
	if err != nil {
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
		g.applied = build
		g.writing++
		g.mu.Unlock()
		return nil
	}
	g.failure, g.unreachable, g.failedAt, g.downSince = nil, false, time.Time{}, time.Time{}
	g.liftLocked(len(params.Views), len(head))
	g.gates, g.holding = res.Gates, len(params.Holds) > 0
	g.streamClosed = g.streamClosed || params.Close
	acks, settled := g.settleLocked(g.stream, head, res.Refused)
	g.applied = build
	g.writing++
	g.mu.Unlock()

	// A quota may be shared by a view that settled usage and another
	// currency's answer. Remove the takes before applying any answers so
	// an answer always replaces the local settlement estimate.
	type answer struct {
		view *custView
		data billing.View
	}
	type update struct {
		settled []settledItem
		answers []answer
	}
	g.vmu.Lock()
	updates := map[*customerViews]*update{}
	customerUpdate := func(c *customerViews) *update {
		if updates[c] == nil {
			updates[c] = &update{}
		}
		return updates[c]
	}
	for v, items := range settled {
		u := customerUpdate(v.customerViews)
		u.settled = append(u.settled, items...)
	}
	for _, data := range res.Views {
		if g.views[data.CustomerID] == nil {
			g.views[data.CustomerID] = newCustomerViews()
		}
		c := g.views[data.CustomerID]
		v := c.view(viewKey{data.CustomerID, normalizeCurrency(string(data.Currency))})
		u := customerUpdate(c)
		u.answers = append(u.answers, answer{view: v, data: data})
	}
	for code, scale := range res.UnitScales {
		g.unitScales[normalizeCurrency(code)] = scale
	}
	for c, u := range updates {
		c.mu.Lock()
		for _, item := range u.settled {
			for _, t := range item.takes {
				t.span.unsent = satAdd(t.span.unsent, -t.cost)
				t.span.remaining = satAdd(t.span.remaining, -t.cost)
			}
		}
		for _, a := range u.answers {
			a.view.apply(a.data, sent, g.unitScales)
		}
		c.mu.Unlock()
	}
	for _, p := range res.Pricing {
		g.prices[priceKey{p.CustomerID, normalizeCurrency(string(p.Currency)), p.EventType}] = newPricing(p, g.unitScales)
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
		delete(g.sets, keys[f.Index])
	}
	for i, ls := range res.AllowanceSets {
		if ls == nil {
			continue
		}
		if len(g.sets) >= maxGateSets {
			g.sets = map[string]*parsedAllowanceSet{}
		}
		parsed, err := parseAllowanceSet(*ls, g.unitScales)
		if err != nil {
			// An answer it cannot read decides nothing: the request is refused.
			refused[keys[i]] = err
			delete(g.sets, keys[i])
			continue
		}
		g.sets[keys[i]] = &parsed
	}
	g.vmu.Unlock()
	g.evict()

	g.mu.Lock()
	var setKeys, deferred []string
	for i, ls := range res.AllowanceSets {
		switch k := keys[i]; {
		case ls != nil && refused[k] == nil:
			setKeys = append(setKeys, k)
		case refused[k] == nil:
			// Out of time: asked again.
			deferred = append(deferred, k)
			if _, ok := g.wanted[k]; !ok {
				g.wanted[k] = params.Views[i]
			}
		}
	}
	g.answerWaitersLocked(setKeys, refused, deferred, nil)
	g.mu.Unlock()
	return acks
}

// answerWaitersLocked closes the waits of the answered views, with their
// refusal for refused ones, or every wait with err when the sync failed.
// Ones whose view the sync deferred stay open, up to maxColdRounds
// deferrals while a request waits.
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
		if w := g.waiters[k]; w != nil && w.waited {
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
// them.
func (g *gateState) evict() {
	g.vmu.Lock()
	defer g.vmu.Unlock()
	now := time.Now()
	type used struct {
		view *custView
		at   time.Time
	}
	dropped := map[viewKey]bool{}
	drop := func(v *custView) {
		delete(v.currencies, v.key.currency)
		if len(v.currencies) == 0 {
			delete(g.views, v.key.customer)
		}
		dropped[v.key] = true
	}
	// A dropped view's pricing goes with it.
	defer func() {
		if len(dropped) == 0 {
			return
		}
		for k := range g.prices {
			if dropped[viewKey{k.customer, k.currency}] {
				delete(g.prices, k)
			}
		}
	}()
	var all []used
	for _, c := range g.views {
		c.mu.Lock()
		for _, v := range c.currencies {
			if v.busyLocked() {
				continue
			}
			if !v.used.IsZero() && now.Sub(v.used) > viewKeep {
				drop(v)
				continue
			}
			all = append(all, used{v, v.used})
		}
		c.mu.Unlock()
	}
	if over := len(all) - maxGateViews; over > 0 {
		sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
		for _, u := range all[:over] {
			u.view.mu.Lock()
			if !u.view.busyLocked() {
				drop(u.view)
			}
			u.view.mu.Unlock()
		}
	}
}

// busyLocked reports a view holding something in a window it decides in.
func (v *custView) busyLocked() bool {
	for _, l := range v.lines {
		for _, s := range []*span{l.cur, l.next} {
			if s != nil && (s.open != 0 || s.unsent != 0) {
				return true
			}
		}
	}
	return false
}

// settledItem is a taken event's view and costs.
type settledItem struct {
	takes []take
}

// settleLocked takes a sync's events (head, the queue's head when it was
// sent) off the stream's queue: the outbox refs to acknowledge and each
// view's settled costs. A refused event posted nothing; it leaves its view
// the same way.
func (g *gateState) settleLocked(stream billing.UsageStreamID, head []*queued, refusals []billing.UsageEventRefusal) ([]billing.UsageEventRef, map[*custView][]settledItem) {
	q := g.queues[stream]
	if q == nil || len(head) == 0 {
		return nil, nil
	}
	refused := map[int]billing.UsageEventRefusal{}
	for _, f := range refusals {
		refused[f.Index] = f
	}
	taken := make(map[*queued]bool, len(head))
	var acks []billing.UsageEventRef
	settled := map[*custView][]settledItem{}
	for i, e := range head {
		taken[e] = true
		acks = append(acks, billing.UsageEventRef{StreamID: stream, Source: e.item.Source, ID: e.item.ID})
		if f, ok := refused[i]; ok {
			cause := error(fmt.Errorf("%w: status %d", billing.ErrUnreachable, f.Status))
			if f.Error != nil {
				cause = &billing.StatusError{Status: f.Status, ErrorDetails: *f.Error}
			}
			if len(g.refused) < maxRefusedErrors {
				g.refused = append(g.refused, fmt.Errorf("openrails: gate: usage event %q (source %q) refused: %w", e.item.ID, e.item.Source, cause))
			}
		}
		if e.view != nil {
			settled[e.view] = append(settled[e.view], settledItem{takes: e.takes})
		}
	}
	q.items = slices.DeleteFunc(q.items, func(e *queued) bool { return taken[e] })
	if len(q.items) == 0 && stream != g.stream {
		delete(g.queues, stream)
	}
	return acks, settled
}

const maxRefusedErrors = 100

// write acknowledges a settlement in the outbox, then wakes the flushes
// waiting for it.
func (g *gateState) write(acks []billing.UsageEventRef) {
	if g.outbox != nil && len(acks) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
		_ = g.outbox.Ack(ctx, acks)
		cancel()
	}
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
	var streams []billing.UsageStreamID
	for id, q := range g.queues {
		if id != g.stream && len(q.items) > 0 {
			streams = append(streams, id)
		}
	}
	g.mu.Unlock()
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
func (g *gateState) resendOnce(stream billing.UsageStreamID) (progress, ok bool) {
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
	res, err := g.c.syncUsage(ctx, billing.SyncUsageParams{StreamID: stream, Events: usage, Close: true, Resend: true})
	cancel()
	if err != nil && unreachable(err) {
		return false, false
	}
	var moved []*queued
	var acks []billing.UsageEventRef
	g.mu.Lock()
	g.writing++
	switch {
	case errors.Is(err, billing.ErrResponseTooLarge):
		g.shrinkLocked(0, len(head))
	case err != nil:
		if code, ok := billing.ErrorCodeFrom(err); ok && code == billing.CodeUsageStreamNotFound {
			moved = g.takeLocked(stream)
		}
	default:
		g.liftLocked(g.viewLimit, len(head))
		acks, _ = g.settleLocked(stream, head, res.Refused)
	}
	g.mu.Unlock()
	for _, e := range moved {
		if g.enqueueSent(context.Background(), e.item, nil, nil, nil, 1) == nil {
			acks = append(acks, billing.UsageEventRef{StreamID: stream, Source: e.item.Source, ID: e.item.ID})
		}
	}
	g.write(acks)
	return len(acks) > 0, true
}

// takeLocked takes a stream's queued events.
func (g *gateState) takeLocked(stream billing.UsageStreamID) []*queued {
	q := g.queues[stream]
	if q == nil {
		return nil
	}
	delete(g.queues, stream)
	return q.items
}

// flush waits until the usage queued before the call has settled, or a
// sync built after the call fails, or ctx (bounded when it has no deadline)
// ends. A sync built before may fail after OpenRails is back: not its
// failure.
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
	start := g.builds
	g.mu.Unlock()
	var kicked time.Time
	for {
		g.mu.Lock()
		done := g.writing == 0
		for _, q := range g.queues {
			for _, e := range q.items {
				done = done && !targets[e]
			}
		}
		failure, down, attempted, ch := g.failure, g.unreachable, g.applied > start, g.synced
		var refused []error
		if done {
			refused, g.refused = g.refused, nil
		}
		g.mu.Unlock()
		if done {
			return errors.Join(refused...)
		}
		// Closing rides out OpenRails being unreachable until its bound:
		// captured usage is never dropped for a transient failure. An
		// answer too long to read is asked again smaller at once.
		if attempted && failure != nil && !errors.Is(failure, billing.ErrResponseTooLarge) && (!closing || !down) {
			return failure
		}
		if time.Since(kicked) >= allowances.SyncInterval {
			g.poke()
			kicked = time.Now()
		}
		select {
		case <-ctx.Done():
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

// unsent names the usage a closed gate still holds, wrapping why it was not
// sent: the next process resends it from an outbox; without one it is lost.
func (g *gateState) unsent(cause error) error {
	g.mu.Lock()
	if g.failure != nil && !errors.Is(cause, g.failure) {
		// Why the last sync failed, beside why Close stopped waiting.
		cause = errors.Join(g.failure, cause)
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
	g.mu.Unlock()
	if n == 0 {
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
	g.mu.Lock()
	start := g.builds
	g.mu.Unlock()
	var kicked time.Time
	for {
		g.mu.Lock()
		closed, failure, down, tried, ch := g.streamClosed, g.failure, g.unreachable, g.applied > start, g.synced
		g.mu.Unlock()
		switch {
		case closed:
			return nil
		case tried && failure != nil && !down && !errors.Is(failure, billing.ErrResponseTooLarge):
			return failure
		}
		if wait := allowances.SyncInterval - time.Since(kicked); wait > 0 {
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
	g.vmu.RLock()
	var views []*custView
	if c := g.views[customer]; c != nil {
		for _, v := range c.currencies {
			views = append(views, v)
		}
	}
	g.vmu.RUnlock()
	if len(views) == 0 {
		page, err := g.c.customerAllowances(ctx, customer)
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
