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

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/gateview"
	"github.com/open-rails/openrails/internal/modules/limits"
)

// maxColdRounds bounds the syncs one request waits through for its view.
const maxColdRounds = 20

// gateState is a gate in process memory: one stream for its life, the views
// of the customers it serves, and its usage queue.
type gateState struct {
	c      *Client
	outbox UsageOutbox
	stream billing.UsageStreamID
	// shared is the view the app's replicas share; nil without one.
	shared *gateview.Store

	// vmu guards views, sets and prices. Lock order: mu, vmu, a customer.
	vmu    sync.RWMutex
	views  map[billing.CustomerID]*customerViews
	sets   map[string]*billing.LimitSet
	prices map[[2]string]*pricing

	mu sync.Mutex
	// builds counts the syncs built; gates is the last answer's live streams.
	builds int64
	gates  int
	// wanted are the views the next sync asks for, by attributes key, and
	// waiters the waits their answers close.
	wanted  map[string]billing.ViewParams
	waiters map[string]*viewWait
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

	// The outbox writer numbers and stores captured usage in batches, so
	// numbers never skip: a batch whose Put fails gives its numbers back.
	// wclosed is a writer that stopped: it takes no more.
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
}

func newGateState(c *Client, outbox UsageOutbox) *gateState {
	return &gateState{c: c, outbox: outbox, stream: newStreamID(),
		views: map[billing.CustomerID]*customerViews{}, sets: map[string]*billing.LimitSet{}, prices: map[[2]string]*pricing{},
		wanted: map[string]billing.ViewParams{}, waiters: map[string]*viewWait{}, tickets: map[*Ticket]struct{}{},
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
		if g.shared != nil {
			go g.shared.Run(g.stop)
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

// lookup is the limit set, view and pricing of a request's attributes.
func (g *gateState) lookup(attrs string, p billing.AdmitParams) (*billing.LimitSet, *custView, *pricing) {
	g.vmu.RLock()
	defer g.vmu.RUnlock()
	return g.lookupLocked(attrs, p)
}

func (g *gateState) lookupLocked(attrs string, p billing.AdmitParams) (*billing.LimitSet, *custView, *pricing) {
	set := g.sets[attrs]
	if set == nil {
		return nil, nil, nil
	}
	group := g.views[p.CustomerID]
	if group == nil {
		return nil, nil, nil
	}
	return set, group.currencies[string(p.Currency)], g.prices[[2]string{string(p.Currency), eventTypeOf(p)}]
}

// lines are a view's lines a set claims, nil when one is missing.
func (v *custView) claimed(set *billing.LimitSet) []*lineState {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]*lineState, len(set.Limits))
	for i, key := range set.Limits {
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
		w = &viewWait{done: make(chan struct{})}
		g.waiters[attrs] = w
	}
	return w
}

// tryAdmit looks up and decides an admission while holding g.vmu.RLock so
// evict cannot drop the view before v.decide records its open hold.
func (g *gateState) tryAdmit(ctx context.Context, attrs string, p billing.AdmitParams, r request, now time.Time, down outage) (*billing.LimitSet, *custView, decision, error) {
	// While OpenRails is out of reach a gate spends its own share. A request
	// whose context ended is not decided: the shared view could not be asked.
	var sh *sharedDecide
	if g.shared != nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, decision{}, err
		}
		sh = &sharedDecide{sv: g.shared, customer: p.CustomerID, claim: !down.on() && g.shared.Up(ctx)}
		if err := ctx.Err(); err != nil {
			return nil, nil, decision{}, err
		}
	}
	g.vmu.RLock()
	defer g.vmu.RUnlock()
	set, v, pr := g.lookupLocked(attrs, p)
	if set != nil && set.Refusal != nil {
		return set, nil, decision{}, nil
	}
	if set == nil || v == nil {
		return nil, nil, decision{}, nil
	}
	lines := v.claimed(set)
	if lines != nil && pr.free(r) {
		set, lines = unmetered(set, lines)
	}
	if lines == nil {
		return nil, nil, decision{}, nil
	}
	costs, err := pr.costs(lines, r, string(p.Currency), set.SpendRates)
	if err != nil {
		return nil, nil, decision{}, err
	}
	return set, v, v.decide(*set, costs, now, down, sh), nil
}

// decideShared asks the shared view for a decision's shared lines. A line
// that does not fit refuses the request; with Redis out of reach the
// request is decided again on the gate's own view, and a request whose
// context ended is admitted by neither.
func (g *gateState) decideShared(ctx context.Context, set *billing.LimitSet, v *custView, d decision, attrs string, p billing.AdmitParams, r request, now time.Time, down outage) (decision, error) {
	if len(d.shared) == 0 || d.verdict != verdictLocal {
		return d, nil
	}
	claims := make([]gateview.Claim, len(d.shared))
	for i, c := range d.shared {
		claims[i] = c.Claim
	}
	refused, err := g.shared.Admit(ctx, claims)
	if err == nil && refused < 0 {
		return d, nil
	}
	v.untake(d.takes)
	if err == nil {
		c := d.shared[refused]
		v.mu.Lock()
		refusal := refusalOf(*set, c.line, c.span, now)
		v.mu.Unlock()
		return decision{verdict: verdictRefuse, refusal: refusal}, nil
	}
	if ctx.Err() != nil {
		return decision{}, ctx.Err()
	}
	_, _, d, err = g.tryAdmit(ctx, attrs, p, r, now, down)
	if err == nil && d.verdict == verdictLocal && len(d.shared) > 0 {
		// Nothing is admitted that no view decided.
		v.untake(d.takes)
		return decision{}, unavailable(gateview.ErrDown)
	}
	return d, err
}

// untake gives back what a decision took of the view.
func (v *custView) untake(takes []take) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, t := range takes {
		t.span.open = satAdd(t.span.open, -t.cost)
	}
}

func (g *gateState) admit(ctx context.Context, gate *Gate, p billing.AdmitParams) (*Ticket, error) {
	g.ensureStarted()
	attrs := attrsKey(p)
	r := admitRequest(p)
	// The wait is registered with the ask: a sync that answers before the
	// request waits answers it.
	w := g.serve(attrs, p)
	for round := 0; ; round++ {
		now := time.Now()
		down := g.offline()
		set, v, d, err := g.tryAdmit(ctx, attrs, p, r, now, down)
		if err == nil && v != nil {
			d, err = g.decideShared(ctx, set, v, d, attrs, p, r, now, down)
		}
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
	if g.failure != nil && g.unreachable && now.Sub(g.failedAt) < limits.SyncInterval {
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
	item := captureItem(t, u, time.Now())
	_, _, pr := g.lookup(attrsKey(t.params), t.params)
	lines := make([]*lineState, len(t.takes))
	for i, tk := range t.takes {
		lines[i] = tk.line
	}
	costs, err := pr.costs(lines, usageRequest(item), string(item.Currency), t.spendRates)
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
	for i, tk := range t.takes {
		g.moveShared(tk.key, costs[i]-tk.cost)
	}
	return nil
}

// moveShared changes the gate's hold on a shared line.
func (g *gateState) moveShared(key string, delta int64) {
	if g.shared != nil {
		g.shared.Move(key, delta)
	}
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
		for _, tk := range t.takes {
			g.moveShared(tk.key, -tk.cost)
		}
	}
	g.poke()
}

// record queues usage no admission held, counted in the view of its
// attributes when the gate has one.
func (g *gateState) record(ctx context.Context, item billing.UsageItem) error {
	g.ensureStarted()
	p := billing.AdmitParams{CustomerID: item.CustomerID, Invoker: item.Invoker, InvokerType: item.InvokerType, Currency: item.Currency,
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
	for _, t := range takes {
		g.moveShared(t.key, t.cost)
	}
	return nil
}

func (g *gateState) holdRecord(attrs string, p billing.AdmitParams, item billing.UsageItem) (*custView, []take) {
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
	costs, err := pr.costs(lines, usageRequest(item), string(item.Currency), set.SpendRates)
	if err != nil {
		return v, nil
	}
	now := time.Now()
	var takes []take
	v.mu.Lock()
	for i, l := range lines {
		if s, ok := l.spanAt(now); ok {
			t := takeOf(l, s, costs[i])
			if g.shared != nil && s == l.cur {
				t.key = sharedKey(g.shared, item.CustomerID, l, s)
			}
			takes = append(takes, t)
			s.unsent = satAdd(s.unsent, costs[i])
		}
	}
	v.mu.Unlock()
	return v, takes
}

// usageQueue is a stream's unsettled usage, in order; next is the highest
// number issued on it.
type usageQueue struct {
	next  int64
	items []*queued
}

// queued is one usage item, what it costs in its view, the view the sync
// carrying it asks for, the sync count when it was captured, how many syncs
// carried it, and whether its ticket was reported as a usage hold.
type queued struct {
	item billing.UsageItem
	// size is the item's JSON length: a sync carries at most
	// billing.MaxSyncUsageBytes of them.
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

// enqueue numbers an item on the stream and queues it for the next sync;
// with an outbox it is stored first, in the writer's next batch. A ticket's
// capture leaves the open tickets once its item is queued.
func (g *gateState) enqueue(ctx context.Context, item billing.UsageItem, v *custView, takes []take, t *Ticket) error {
	g.ensureStarted()
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		return errGateClosed
	}
	e := &queued{item: item, view: v, takes: takes, build: g.builds}
	if t != nil && v != nil {
		e.attrs, e.ask = attrsKey(t.params), viewParams(t.params)
	}
	// A ticket the last sync reported as a usage hold stays one until its
	// usage settles.
	e.held = t != nil && t.build < g.builds-1
	if g.outbox == nil {
		q := g.queueLocked(g.stream)
		q.next++
		e.item.N = q.next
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

// writer stores queued usage in the outbox in batches and numbers it on the
// stream; a batch whose Put fails gives its numbers back, so the stream never
// skips one.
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
		q := g.queueLocked(g.stream)
		items := make([]billing.OutboxItem, len(batch))
		for i, w := range batch {
			q.next++
			w.q.item.N = q.next
			items[i] = billing.OutboxItem{StreamID: g.stream, Usage: w.q.item}
		}
		g.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
		err := g.outbox.Put(ctx, items)
		cancel()
		g.mu.Lock()
		if err != nil {
			q.next -= int64(len(batch))
		} else {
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
	ticker := time.NewTicker(limits.SyncInterval)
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

// recover queues the outbox's pending usage once, against its streams.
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
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].StreamID != items[j].StreamID {
			return items[i].StreamID.String() < items[j].StreamID.String()
		}
		return items[i].Usage.N < items[j].Usage.N
	})
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, it := range items {
		if it.StreamID == g.stream || it.StreamID.IsZero() {
			continue
		}
		q := g.queueLocked(it.StreamID)
		if n := len(q.items); n > 0 && q.items[n-1].item.N >= it.Usage.N {
			continue
		}
		q.items = append(q.items, &queued{item: it.Usage})
		q.next = it.Usage.N
	}
	g.recovered = true
}

// headLocked is a queue's first items, up to limit and, but for the first,
// up to billing.MaxSyncUsageBytes. The queue changes only by settling its
// head and adding at its tail, so a sync carries every item an earlier,
// unsettled one did: the server finds an earlier attempt's copies by that.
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
		if n > 0 && bytes+e.size > billing.MaxSyncUsageBytes {
			break
		}
		bytes += e.size
		n++
	}
	return q.items[:n]
}

// itemSize is an item's length as JSON.
func itemSize(item billing.UsageItem) int {
	raw, err := json.Marshal(item)
	if err != nil {
		return billing.MaxSyncUsageBytes
	}
	return len(raw)
}

// holdsLocked is the gate's usage holds: the takes of tickets open since
// before the previous sync (number prev) was built, and the costs of usage
// captured before it that no sync has settled, by customer and limit, the
// balance (in its currency) included. Other gates' views count them, so a
// long job's estimate is off their balance and limits while it runs.
// carried is this sync's usage: an item it carries is never also held, first
// send or resend, so no view counts it twice. What the server had no time to
// settle is carried again by the next sync, at once.
func (g *gateState) holdsLocked(carried map[*queued]bool, prev int64) []billing.UsageHold {
	type key struct {
		customer    billing.CustomerID
		limit, unit string
	}
	sum := map[key]int64{}
	var order []key
	add := func(v *custView, takes []take) {
		if v == nil {
			return
		}
		for _, t := range takes {
			k := key{v.key.customer, t.limit, t.unit}
			if _, ok := sum[k]; !ok {
				order = append(order, k)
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
			out = append(out, billing.UsageHold{CustomerID: k.customer, Limit: k.limit, Unit: k.unit, Amount: sum[k]})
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
	head := headLocked(g.queues[g.stream], billing.MaxSyncUsageItems)
	coldOnly := !closing && !g.deferred && len(head) < billing.MaxSyncUsageItems && g.coldLocked()
	g.deferred = coldOnly
	if coldOnly {
		head = nil
	}
	carried := map[*queued]bool{}
	usage := make([]billing.UsageItem, len(head))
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
	// An item sent before and not settled may be in the store: the server
	// looks for its copy only when told.
	resend := false
	for _, e := range head {
		resend = resend || e.sends > 0
		e.sends++
	}
	var keys []string
	var views []billing.ViewParams
	for k, vp := range g.wanted {
		if len(views) == billing.MaxSyncViews {
			break
		}
		keys, views = append(keys, k), append(views, vp)
		delete(g.wanted, k)
	}
	g.active = false
	g.mu.Unlock()

	params := billing.SyncUsageParams{StreamID: g.stream, Usage: usage, Holds: holds, Views: views, Close: closing, Resend: resend}
	if g.shared != nil {
		// The app's other gates count their holds in the shared view.
		for _, p := range g.shared.Peers() {
			if id, err := uuid.Parse(p); err == nil && len(params.Peers) < billing.MaxSyncPeers {
				params.Peers = append(params.Peers, billing.UsageStreamID(id))
			}
		}
	}
	sent := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	res, err := g.c.syncUsage(ctx, params)
	cancel()
	acks := g.apply(params, keys, res, err, build, sent)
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
	more := fresh && err == nil || len(headLocked(g.queues[g.stream], 1)) > 0 && (coldOnly || len(usage) == billing.MaxSyncUsageItems || partial(usage, res, err))
	g.mu.Unlock()
	if more {
		g.poke()
	}
}

// coldLocked reports a request waiting for a view, or asking for one the
// gate has no limit set for, which it is about to wait for.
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

// partial reports a sync that settled some of its usage and not the rest,
// which the server left for the next sync.
func partial(usage []billing.UsageItem, res *billing.SyncUsageResult, err error) bool {
	return err == nil && len(usage) > 0 && res.Usage.ThroughN >= usage[0].N && res.Usage.ThroughN < usage[len(usage)-1].N
}

// apply takes in the answer of sync number build, or its failure: settled
// usage leaves the views it was counted in at the moment the same views are
// replaced, and the requests waiting for a view are answered.
//
// With a shared view it publishes the sync there.
func (g *gateState) apply(params billing.SyncUsageParams, keys []string, res *billing.SyncUsageResult, err error, build int64, sent time.Time) []billing.UsageItemRef {
	if err == nil && len(res.LimitSets) != len(params.Views) {
		err = fmt.Errorf("%w: a sync answered %d limit sets for %d views", billing.ErrUnreachable, len(res.LimitSets), len(params.Views))
	}
	g.mu.Lock()
	if err != nil {
		down := unreachable(err)
		if down {
			// Asked again once OpenRails answers; a refusal is not.
			for i, k := range keys {
				if _, ok := g.wanted[k]; !ok {
					g.wanted[k] = params.Views[i]
				}
			}
			err = unavailable(err)
		}
		g.failLocked(err, down, sent)
		g.answerWaitersLocked(keys, nil, nil, g.failure)
		g.applied = build
		g.writing++
		g.mu.Unlock()
		if g.shared != nil {
			g.shared.Publish(context.Background(), nil, nil)
		}
		return nil
	}
	g.failure, g.unreachable, g.failedAt, g.downSince = nil, false, time.Time{}, time.Time{}
	g.gates, g.holding = res.Gates, len(params.Holds) > 0
	g.streamClosed = g.streamClosed || params.Close
	acks, settled := g.settleLocked(g.stream, res.Usage)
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
	answered, moved := map[string]gateview.Answer{}, map[string]int64{}
	for c, u := range updates {
		c.mu.Lock()
		for _, item := range u.settled {
			for _, t := range item.takes {
				t.span.unsent = satAdd(t.span.unsent, -t.cost)
				t.span.remaining = satAdd(t.span.remaining, -t.cost)
				if t.key != "" {
					moved[t.key] = satAdd(moved[t.key], t.cost)
				}
			}
		}
		for _, a := range u.answers {
			a.view.apply(a.data, sent)
			if g.shared == nil {
				continue
			}
			for _, nl := range a.data.Limits {
				if l := a.view.lines[nl.Limit]; l != nil && l.cur != nil {
					answered[sharedKey(g.shared, a.data.CustomerID, l, l.cur)] = sharedAnswer(l, l.cur.remaining)
				}
			}
		}
		c.mu.Unlock()
	}
	for _, p := range res.Pricing {
		g.prices[[2]string{normalizeCurrency(string(p.Currency)), p.EventType}] = newPricing(p)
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
	for i, ls := range res.LimitSets {
		if ls == nil {
			continue
		}
		if len(g.sets) >= maxGateSets {
			g.sets = map[string]*billing.LimitSet{}
		}
		g.sets[keys[i]] = ls
	}
	g.vmu.Unlock()
	g.evict()
	if g.shared != nil {
		g.shared.Publish(context.Background(), answered, moved)
	}

	g.mu.Lock()
	var setKeys, deferred []string
	for i, ls := range res.LimitSets {
		switch k := keys[i]; {
		case ls != nil:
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
	drop := func(v *custView) {
		delete(v.currencies, v.key.currency)
		if len(v.currencies) == 0 {
			delete(g.views, v.key.customer)
		}
	}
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

// settledItem is a settled item's view and costs.
type settledItem struct {
	takes []take
}

// settleLocked takes a stream's settled usage off its queue: the outbox refs
// to acknowledge and each view's settled costs. A refused item posted
// nothing; it leaves its view the same way.
func (g *gateState) settleLocked(stream billing.UsageStreamID, r billing.UsageItemsResult) ([]billing.UsageItemRef, map[*custView][]settledItem) {
	q := g.queues[stream]
	if q == nil {
		return nil, nil
	}
	refused := map[int64]billing.UsageItemRefusal{}
	for _, f := range r.Refused {
		if f.N <= r.ThroughN {
			refused[f.N] = f
		}
	}
	var acks []billing.UsageItemRef
	settled := map[*custView][]settledItem{}
	for len(q.items) > 0 && q.items[0].item.N <= r.ThroughN {
		e := q.items[0]
		q.items = q.items[1:]
		acks = append(acks, billing.UsageItemRef{StreamID: stream, N: e.item.N})
		if f, ok := refused[e.item.N]; ok {
			cause := error(fmt.Errorf("%w: status %d", billing.ErrUnreachable, f.Status))
			if f.Error != nil {
				cause = &billing.StatusError{Status: f.Status, ErrorDetails: *f.Error}
			}
			if len(g.refused) < maxRefusedErrors {
				g.refused = append(g.refused, fmt.Errorf("openrails: gate: usage %d (%s %s) refused: %w", e.item.N, e.item.Source, e.item.SourceID, cause))
			}
		}
		if e.view != nil {
			settled[e.view] = append(settled[e.view], settledItem{takes: e.takes})
		}
	}
	if len(q.items) == 0 && stream != g.stream {
		delete(g.queues, stream)
	}
	return acks, settled
}

const maxRefusedErrors = 100

// write acknowledges a settlement in the outbox, then wakes the flushes
// waiting for it.
func (g *gateState) write(acks []billing.UsageItemRef) {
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

// resendEarlier sends the usage of earlier streams, read from the outbox at
// start, in usage-only syncs that close them (their processes are gone),
// each stream until its queue is empty or a sync settles nothing. Items an
// earlier stream cannot settle (a forgotten stream, or past a gap its outbox
// lost) are stored again on the current stream: their old refs are acked
// first, so a crash loses them rather than bill them twice.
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

// resendOnce is one usage-only sync of an earlier stream: whether it settled
// or moved anything, and false when OpenRails could not be reached.
func (g *gateState) resendOnce(stream billing.UsageStreamID) (progress, ok bool) {
	g.mu.Lock()
	head := headLocked(g.queues[stream], billing.MaxSyncUsageItems)
	usage := make([]billing.UsageItem, len(head))
	for i, e := range head {
		usage[i] = e.item
	}
	g.mu.Unlock()
	if len(usage) == 0 {
		return false, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	// An earlier process may have sent it: always a resend.
	res, err := g.c.syncUsage(ctx, billing.SyncUsageParams{StreamID: stream, Usage: usage, Close: true, Resend: true})
	cancel()
	if err != nil && unreachable(err) {
		return false, false
	}
	var moved []*queued
	var acks []billing.UsageItemRef
	g.mu.Lock()
	g.writing++
	switch {
	case err != nil:
		if code, ok := billing.ErrorCodeFrom(err); ok && code == billing.CodeUsageStreamNotFound {
			moved = g.takeLocked(stream, 0)
		}
	default:
		acks, _ = g.settleLocked(stream, res.Usage)
		for _, f := range res.Usage.Refused {
			if f.N > res.Usage.ThroughN && f.Error != nil && f.Error.Code == billing.CodeUsageOutOfOrder {
				moved = g.takeLocked(stream, f.N)
				break
			}
		}
	}
	g.mu.Unlock()
	for _, e := range moved {
		acks = append(acks, billing.UsageItemRef{StreamID: stream, N: e.item.N})
	}
	g.write(acks)
	for _, e := range moved {
		e.item.N = 0
		_ = g.enqueue(context.Background(), e.item, nil, nil, nil)
	}
	return len(acks) > 0, true
}

// takeLocked takes a stream's queued items from number n on.
func (g *gateState) takeLocked(stream billing.UsageStreamID, n int64) []*queued {
	q := g.queues[stream]
	if q == nil {
		return nil
	}
	i := slices.IndexFunc(q.items, func(e *queued) bool { return e.item.N >= n })
	if i < 0 {
		return nil
	}
	out := slices.Clone(q.items[i:])
	q.items = q.items[:i]
	if len(q.items) == 0 {
		delete(g.queues, stream)
	}
	return out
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
		// captured usage is never dropped for a transient failure.
		if attempted && failure != nil && (!closing || !down) {
			return failure
		}
		if time.Since(kicked) >= limits.SyncInterval {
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
	if g.shared != nil && g.shared.Up(ctx) {
		// The stream leaves the shared view.
		_ = g.shared.Rewrite(ctx, true)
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
		held = append(held, fmt.Sprintf("stream %s items %d to %d", stream, q.items[0].item.N, q.items[len(q.items)-1].item.N))
	}
	g.mu.Unlock()
	if n == 0 {
		return cause
	}
	if cause == nil {
		cause = ErrUnavailable
	}
	slices.Sort(held)
	return fmt.Errorf("openrails: gate: closed with %d usage items unsent (%s): %w", n, strings.Join(held, "; "), cause)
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
		case tried && failure != nil && !down:
			return failure
		}
		if wait := limits.SyncInterval - time.Since(kicked); wait > 0 {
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

// limits is the customer's lines from the gate's views, or a read when it
// has none.
func (g *gateState) limits(ctx context.Context, customer billing.CustomerID) ([]billing.CustomerLimit, error) {
	g.vmu.RLock()
	var views []*custView
	if c := g.views[customer]; c != nil {
		for _, v := range c.currencies {
			views = append(views, v)
		}
	}
	g.vmu.RUnlock()
	if len(views) == 0 {
		page, err := g.c.customerLimits(ctx, customer)
		if errors.Is(err, billing.ErrUnreachable) {
			return nil, unavailable(err)
		}
		if err != nil {
			return nil, err
		}
		return page.Items, nil
	}
	var out []billing.CustomerLimit
	seen := map[[2]string]bool{}
	for _, v := range views {
		for _, line := range v.display() {
			key := [2]string{line.Limit, line.Unit}
			if !seen[key] {
				seen[key] = true
				out = append(out, line)
			}
		}
	}
	slices.SortFunc(out, func(a, b billing.CustomerLimit) int {
		if a.Limit != b.Limit {
			if a.Limit < b.Limit {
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
