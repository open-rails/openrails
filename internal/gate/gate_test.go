package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/metering"
)

type GateDeps struct {
	Outbox Outbox
}

// fakeViews speaks the view protocol: limits count the event's "units"
// property; with money, balance costs 1000 micros a unit. An event counts
// once by its source and id, and each sync replaces its stream's usage holds.
type fakeViews struct {
	mu         sync.Mutex
	merchant   billing.MerchantID
	limits     map[string]fakeAllowance
	money      bool
	balance    int64
	settled    map[fakeKey]int64
	usageHolds map[billing.GateSessionID]map[fakeKey]int64
	streams    map[billing.GateSessionID]*fakeStream
	events     map[string]bool
	down       bool
	drop       int
	syncs      []billing.SyncUsageParams
	// broken customers' views are refused (as a policy that fails to
	// resolve), deferred ones answered null; slow delays answers.
	broken   map[billing.CustomerID]bool
	deferred map[billing.CustomerID]bool
	// garbled customers' views carry an amount past its currency's scale.
	garbled map[billing.CustomerID]bool
	slow    time.Duration
	// busyUntil answers every sync before it 503, as a server that could
	// not take its locks in time.
	busyUntil time.Time
	// refuse answers the next sync with that status.
	refuse int
	// maxViews, when set, answers a sync asking for more views past
	// billing.MaxSyncResponseBytes, as a server that answered them all.
	maxViews int
	// refuseResource attaches a policy refusal to AllowanceSets matching that resource.
	refuseResource map[string]*billing.Refusal
	// hold keeps the next request in flight until it closes; held closes
	// once it is held (holdNext).
	hold, held chan struct{}
}

type fakeAllowance struct {
	capacity int64
	window   time.Duration
	overrun  catalog.Overrun
}

type fakeKey struct {
	customer billing.CustomerID
	limit    string
	window   int64
}

type fakeStream struct {
	last   time.Time
	closed bool
}

func newFakeViews(limits map[string]fakeAllowance) *fakeViews {
	return &fakeViews{merchant: billing.MerchantID(uuid.New()), limits: limits, settled: map[fakeKey]int64{},
		usageHolds: map[billing.GateSessionID]map[fakeKey]int64{}, streams: map[billing.GateSessionID]*fakeStream{}, events: map[string]bool{}}
}

func (f *fakeViews) pool(*testing.T, int) {}

func (f *fakeViews) SyncUsage(ctx context.Context, raw billing.SyncUsageParams) (*billing.SyncUsageResult, error) {
	f.mu.Lock()
	down, slow, hold, held := f.down, f.slow, f.hold, f.held
	f.hold, f.held = nil, nil
	f.mu.Unlock()
	if hold != nil {
		close(held)
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", billing.ErrUnreachable, ctx.Err())
		}
	}
	if down {
		return nil, fmt.Errorf("%w: fake: connection refused", billing.ErrUnreachable)
	}
	if slow == 0 {
		return f.sync(raw)
	}
	type syncOut struct {
		res *billing.SyncUsageResult
		err error
	}
	done := make(chan syncOut, 1)
	go func() {
		time.Sleep(slow)
		res, err := f.sync(raw)
		done <- syncOut{res: res, err: err}
	}()
	select {
	case out := <-done:
		return out.res, out.err
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", billing.ErrUnreachable, ctx.Err())
	}
}

func (f *fakeViews) CustomerAllowances(context.Context, billing.CustomerID) (billing.ListPage[billing.CustomerAllowance], error) {
	return billing.ListPage[billing.CustomerAllowance]{}, &billing.StatusError{Status: http.StatusNotFound, ErrorDetails: billing.ErrorDetails{Type: billing.ErrorTypeAPI, Code: billing.CodeRouteNotFound}}
}

func (f *fakeViews) CreateReservation(context.Context, billing.AdmitParams) (*billing.Reservation, error) {
	return nil, &billing.StatusError{Status: http.StatusNotFound, ErrorDetails: billing.ErrorDetails{Type: billing.ErrorTypeAPI, Code: billing.CodeRouteNotFound}}
}

func (f *fakeViews) ReverseReservation(context.Context, billing.ReservationID) (*billing.Reservation, error) {
	return nil, &billing.StatusError{Status: http.StatusNotFound, ErrorDetails: billing.ErrorDetails{Type: billing.ErrorTypeAPI, Code: billing.CodeRouteNotFound}}
}

func (f *fakeViews) keys() []string {
	keys := []string{}
	if f.money {
		keys = append(keys, catalog.BalanceAllowance)
	}
	for k := range f.limits {
		keys = append(keys, k)
	}
	slices.Sort(keys[min(len(keys), boolInt(f.money)):])
	return keys
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// cost is what units cost on a limit: money at 1,000 a unit on balance,
// micro-units on a named limit.
func (f *fakeViews) cost(limit string, units int64) int64 {
	if limit == catalog.BalanceAllowance {
		return units * 1000
	}
	return units * catalog.Unit
}

func (f *fakeViews) window(limit string, at time.Time) (int64, *time.Time, *time.Time) {
	w := f.limits[limit].window
	if w == 0 {
		return 0, nil, nil
	}
	start := at.UTC().Truncate(w)
	end := start.Add(w)
	return start.UnixMicro(), &start, &end
}

// usedLocked is what is settled and held of an allowance's current window, other
// than except's usage holds.
func (f *fakeViews) usedLocked(customer billing.CustomerID, limit string, now time.Time, except billing.GateSessionID) (settled, held int64) {
	win, _, _ := f.window(limit, now)
	settled = f.settled[fakeKey{customer, limit, win}]
	for stream, lines := range f.usageHolds {
		if stream != except && f.live(stream, now) {
			held += lines[fakeKey{customer, limit, 0}]
		}
	}
	return settled, held
}

func (f *fakeViews) live(stream billing.GateSessionID, now time.Time) bool {
	l := f.streams[stream]
	return l != nil && !l.closed && now.Sub(l.last) < 10*time.Second
}

func (f *fakeViews) capacity(limit string) int64 {
	if limit == catalog.BalanceAllowance {
		return f.balance
	}
	return f.limits[limit].capacity * catalog.Unit
}

func fakeStatusError(status int, code billing.ErrorCode, msg string) error {
	return &billing.StatusError{Status: status, ErrorDetails: billing.ErrorDetails{Type: billing.ErrorTypeAPI, Code: code, Message: msg}}
}

func (f *fakeViews) sync(raw billing.SyncUsageParams) (*billing.SyncUsageResult, error) {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fakeStatusError(400, billing.CodeInvalidParam, err.Error())
	}
	var p billing.SyncUsageParams
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(&p); err != nil {
		return nil, fakeStatusError(400, billing.CodeInvalidParam, err.Error())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	if now.Before(f.busyUntil) {
		return nil, fakeStatusError(503, billing.CodeServiceUnavailable, "the sync could not take its locks in time; retry it")
	}
	if status := f.refuse; status != 0 {
		f.refuse = 0
		return nil, fakeStatusError(status, billing.CodeInvalidParam, "refused")
	}
	f.syncs = append(f.syncs, p)
	stream := f.streams[p.SessionID]
	if stream == nil {
		stream = &fakeStream{}
		f.streams[p.SessionID] = stream
	}
	if !p.Close && !stream.closed {
		stream.last = now
	}
	res := billing.SyncUsageResult{Session: billing.GateSession{ID: p.SessionID, ExpiresAt: now.Add(10 * time.Second).UTC()},
		Refused: []billing.UsageEventRefusal{}, Views: []billing.View{}, AllowanceSets: []*billing.AllowanceSet{}, Pricing: []billing.ViewPricing{}}
	for _, u := range p.Events {
		if key := u.Source + "\x00" + u.ID; f.events[key] {
			continue
		} else {
			f.events[key] = true
		}
		at := now
		if u.AdmittedAt != nil {
			at = *u.AdmittedAt
		}
		for _, k := range f.keys() {
			win, _, _ := f.window(k, at)
			c := f.cost(k, unitsOf(u.Properties))
			f.settled[fakeKey{u.CustomerID, k, win}] += c
		}
	}
	if p.Close || stream.closed {
		stream.closed = true
		delete(f.usageHolds, p.SessionID)
	} else {
		lines := map[fakeKey]int64{}
		for _, h := range p.Holds {
			scale, _ := gateUnitScale(nil, h.Unit)
			n, _ := h.Amount.ParseInt64(scale)
			lines[fakeKey{h.CustomerID, h.Allowance, 0}] += n
		}
		f.usageHolds[p.SessionID] = lines
	}
	viewed := map[billing.CustomerID]bool{}
	priced := map[[2]string]bool{}
	for i, vp := range p.Views {
		switch {
		case f.broken[vp.CustomerID]:
			res.AllowanceSets = append(res.AllowanceSets, nil)
			res.RefusedViews = append(res.RefusedViews, billing.ViewRefusal{Index: i, Status: 500, Error: &billing.ErrorDetails{Type: billing.ErrorTypeAPI, Code: billing.CodeInternalError}})
			continue
		case f.deferred[vp.CustomerID]:
			res.AllowanceSets = append(res.AllowanceSets, nil)
			continue
		}
		set := &billing.AllowanceSet{CustomerID: vp.CustomerID, Currency: vp.Currency, Allowances: f.keys(), BalanceDenyCode: billing.DenyInsufficientBalance}
		if vp.Resource != nil && f.refuseResource[*vp.Resource] != nil {
			r := *f.refuseResource[*vp.Resource]
			set.Refusal = &r
		}
		res.AllowanceSets = append(res.AllowanceSets, set)
		if !viewed[vp.CustomerID] {
			viewed[vp.CustomerID] = true
			view := f.view(vp.CustomerID, now, p.SessionID)
			if f.garbled[vp.CustomerID] {
				for i := range view.Allowances {
					view.Allowances[i].Remaining = "1.0000001"
				}
			}
			res.Views = append(res.Views, view)
		}
		if vp.EventType != nil && !priced[[2]string{vp.CustomerID.String(), *vp.EventType}] {
			priced[[2]string{vp.CustomerID.String(), *vp.EventType}] = true
			res.Pricing = append(res.Pricing, f.pricing(vp.CustomerID, *vp.EventType))
		}
	}
	for id, l := range f.streams {
		if f.live(id, now) || id == p.SessionID && !l.closed {
			res.Gates++
		}
	}
	if f.drop > 0 {
		f.drop--
		return nil, fakeStatusError(503, "unavailable", "reply lost")
	}
	if f.maxViews > 0 && len(p.Views) > f.maxViews {
		return nil, fmt.Errorf("%w: sync response exceeded limit", billing.ErrResponseTooLarge)
	}
	return &res, nil
}

func (f *fakeViews) view(customer billing.CustomerID, now time.Time, except billing.GateSessionID) billing.View {
	v := billing.View{CustomerID: customer, Currency: "USD", AsOf: now.UTC(), Allowances: []billing.ViewAllowance{}}
	for _, k := range f.keys() {
		settled, held := f.usedLocked(customer, k, now, except)
		unit := "units"
		if k == catalog.BalanceAllowance {
			unit = "USD"
		}
		scale, _ := gateUnitScale(nil, unit)
		line := billing.ViewAllowance{Allowance: k, Unit: unit, Overrun: catalog.OverrunRequireEstimate, Capacity: catalog.FormatDecimal(f.capacity(k), scale), Used: catalog.FormatDecimal(settled, scale), Held: catalog.FormatDecimal(held, scale),
			Remaining: catalog.FormatDecimal(f.capacity(k)-settled-held, scale)}
		if def, ok := f.limits[k]; ok {
			line.Meter = "work"
			if def.overrun != "" {
				line.Overrun = def.overrun
			}
			if def.window > 0 {
				line.UsagePeriod = &catalog.UsagePeriod{Interval: fmt.Sprintf("%d minutes", int(def.window/time.Minute)), Kind: catalog.PeriodFixed}
				_, start, end := f.window(k, now)
				nextEnd := end.Add(def.window)
				line.WindowStartsAt, line.WindowEndsAt = start, end
				line.Next = &billing.ViewWindow{StartsAt: end, EndsAt: &nextEnd, Remaining: catalog.FormatDecimal(def.capacity*catalog.Unit, scale)}
			}
		}
		v.Allowances = append(v.Allowances, line)
	}
	return v
}

// pricing prices "work" (with money); "elsewhere" is priced in another
// currency; every other event type is unpriced.
func (f *fakeViews) pricing(customer billing.CustomerID, eventType string) billing.ViewPricing {
	p := billing.ViewPricing{CustomerID: customer, Currency: "USD", EventType: eventType, Counts: []billing.ViewCount{}, MeteredPrices: []billing.ViewMeteredPrice{}, PriceBounds: []billing.PriceBound{}}
	switch eventType {
	case "work":
		p.Unpriced = !f.money
	case "elsewhere":
		return p
	default:
		p.Unpriced = true
		return p
	}
	for k := range f.limits {
		p.Counts = append(p.Counts, billing.ViewCount{Allowance: k, Meter: "work", EventType: "work", ValueProperty: "units", Aggregation: catalog.AggregationSum})
	}
	if f.money {
		p.MeteredPrices = append(p.MeteredPrices, billing.ViewMeteredPrice{Currency: "USD", Meter: "work", EventType: "work", ValueProperty: "units", Aggregation: catalog.AggregationSum,
			Price: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: catalog.FormatDecimal(1000, 6), DivideBy: 1}}})
		p.PriceBounds = append(p.PriceBounds, billing.PriceBound{Meter: "work", UnitAmount: catalog.FormatDecimal(1000, 6), DivideBy: catalog.FormatQuantity(catalog.Unit), PackageSize: catalog.FormatQuantity(1)})
	}
	return p
}

func (f *fakeViews) set(fn func(f *fakeViews)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// holdNext keeps the next request in flight until release closes: it fails
// as unreachable if OpenRails was when it was sent. The returned channel
// closes once it is held.
func (f *fakeViews) holdNext(release chan struct{}) <-chan struct{} {
	held := make(chan struct{})
	f.set(func(f *fakeViews) { f.hold, f.held = release, held })
	return held
}

func (f *fakeViews) settledOf(customer billing.CustomerID, limit string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var total int64
	for k, v := range f.settled {
		if k.customer == customer && k.limit == limit {
			total += v
		}
	}
	return total
}

func work(customer billing.CustomerID, id string, units int64) billing.AdmitParams {
	return billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), Currency: "USD",
		Usage: &billing.UsageEstimate{EventType: "work", Properties: billing.UsageProperties{"units": units}}}
}

func capture(units int64) billing.CaptureUsage {
	return billing.CaptureUsage{Properties: billing.UsageProperties{"units": units}}
}

// unitsOf is an event's "units" property, as Go or as decoded JSON.
func unitsOf(p billing.UsageProperties) int64 {
	switch v := p["units"].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	}
	return 0
}

func newTestGate(t *testing.T, f *fakeViews, deps GateDeps) *Gate {
	t.Helper()
	return New(f, deps.Outbox)
}

func closeGate(t *testing.T, g *Gate) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = g.Close(ctx)
}

func mustAdmit(t *testing.T, g *Gate, p billing.AdmitParams) *Ticket {
	t.Helper()
	ticket, err := g.Admit(t.Context(), p)
	if err != nil {
		t.Fatalf("admit %s: %v", p.RequestID, err)
	}
	if !ticket.Allowed() {
		t.Fatalf("admit %s refused: %+v", p.RequestID, ticket.Refusal())
	}
	return ticket
}

func flush(t *testing.T, g *Gate) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := g.Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
}

// warm admits and captures one unit so the gate holds the customer's view.
func warm(t *testing.T, g *Gate, customer billing.CustomerID) {
	t.Helper()
	tk := mustAdmit(t, g, work(customer, "warm-"+uuid.NewString(), 1))
	if err := tk.Capture(t.Context(), new(capture(1))); err != nil {
		t.Fatal(err)
	}
	flush(t, g)
}

func TestGateRacesOnOneViewNeverTakePastEitherAllowance(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"hourly": {capacity: 100}, "daily": {capacity: 60}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		var mu sync.Mutex
		admitted := int64(0)
		var wg sync.WaitGroup
		for i := range 80 {
			wg.Go(func() {
				tk, err := g.Admit(t.Context(), work(customer, fmt.Sprintf("r-%d", i), 1))
				if err != nil || !tk.Allowed() {
					return
				}
				mu.Lock()
				admitted++
				mu.Unlock()
			})
		}
		wg.Wait()
		// daily has 59 left, and one gate decides against its view less what
		// it has open: the allowance is never passed.
		if admitted != 59 {
			t.Fatalf("admitted %d past daily's 59", admitted)
		}
	})
}

func TestGateCapturesInPlaceOfItsTake(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		tk := mustAdmit(t, g, work(customer, "big", 40))
		lines, err := g.Allowances(t.Context(), customer)
		if err != nil {
			t.Fatal(err)
		}
		if lines[0].Remaining != "59" {
			t.Fatalf("remaining with 40 open = %q, want 59 units", lines[0].Remaining)
		}
		if err := tk.Capture(t.Context(), new(capture(30))); err != nil {
			t.Fatal(err)
		}
		lines, _ = g.Allowances(t.Context(), customer)
		if lines[0].Remaining != "69" {
			t.Fatalf("remaining after capturing 30 = %q, want 69 units", lines[0].Remaining)
		}
		flush(t, g)
		if got := f.settledOf(customer, "quota"); got != 31*catalog.Unit {
			t.Fatalf("settled %d, want 31", got)
		}
	})
}

func TestGateSettlesOnceAfterALostReply(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		tk := mustAdmit(t, g, work(customer, "a", 5))
		f.set(func(f *fakeViews) { f.drop = 1 })
		if err := tk.Capture(t.Context(), new(capture(5))); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		flush(t, g)
		if got := f.settledOf(customer, "quota"); got != 6*catalog.Unit {
			t.Fatalf("settled %d after a lost reply, want 6", got)
		}
		lines, _ := g.Allowances(t.Context(), customer)
		if lines[0].Remaining != "994" {
			t.Fatalf("remaining %q, want 994 units: settled usage counted once", lines[0].Remaining)
		}
	})
}

func TestGateHoldsOnlyTicketsOpenAcrossASync(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		short := mustAdmit(t, g, work(customer, "short", 3))
		long := mustAdmit(t, g, work(customer, "long", 7))
		if err := short.Capture(t.Context(), new(capture(3))); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3500 * time.Millisecond)
		f.mu.Lock()
		var held int64
		for _, l := range f.usageHolds[g.g.stream] {
			held += l
		}
		f.mu.Unlock()
		if held != 7*catalog.Unit {
			t.Fatalf("held %d, want the long ticket's 7 units only", held)
		}
		if err := long.Release(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2500 * time.Millisecond)
		f.mu.Lock()
		held = 0
		for _, l := range f.usageHolds[g.g.stream] {
			held += l
		}
		f.mu.Unlock()
		if held != 0 {
			t.Fatalf("held %d after release, want 0", held)
		}
	})
}

func TestGateSpendsItsShareWhileUnreachable(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
	f.pool(t, 2)
	synctest.Test(t, func(t *testing.T) {
		a, b := newTestGate(t, f, GateDeps{}), newTestGate(t, f, GateDeps{})
		defer closeGate(t, a)
		defer closeGate(t, b)
		customer := billing.CustomerID(uuid.New())
		warm(t, a, customer)
		warm(t, b, customer)
		// Both gates sync while the other is live, as active gates do.
		for _, g := range []*Gate{a, b} {
			mustAdmit(t, g, work(customer, fmt.Sprintf("live-%p", g), 1)).Release(t.Context())
		}
		time.Sleep(1500 * time.Millisecond)
		f.set(func(f *fakeViews) { f.down = true })
		// Each gate learns OpenRails is unreachable at its next sync.
		for _, g := range []*Gate{a, b} {
			if _, err := g.Admit(t.Context(), work(customer, fmt.Sprintf("first-%p", g), 1)); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(1500 * time.Millisecond)
		var total int64 = 2
		for _, g := range []*Gate{a, b} {
			for i := range 100 {
				tk, err := g.Admit(t.Context(), work(customer, fmt.Sprintf("off-%p-%d", g, i), 1))
				if err != nil {
					if !errors.Is(err, ErrUnavailable) {
						t.Fatal(err)
					}
					break
				}
				if tk.Allowed() {
					total++
				}
			}
		}
		if total > 98 {
			t.Fatalf("two gates spent %d offline of the 98 left", total)
		}
		if a.g.gates != 2 || b.g.gates != 2 {
			t.Fatalf("gates counted %d and %d, want 2", a.g.gates, b.g.gates)
		}
		if total < 40 {
			t.Fatalf("two gates spent only %d offline", total)
		}
	})
}

// An answer too long to read came from OpenRails: the gate stays online,
// asks again for the views its requests wait on, fewer at a time, and
// decides every request.
func TestGateAsksFewerViewsAfterAnAnswerTooLongToRead(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.maxViews = 40
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		const n = 150
		errs := make(chan error, n)
		admit := func(i int) {
			tk, err := g.Admit(t.Context(), work(billing.CustomerID(uuid.New()), fmt.Sprintf("cold-%d", i), 1))
			if err == nil && !tk.Allowed() {
				err = fmt.Errorf("refused: %+v", tk.Refusal())
			}
			errs <- err
		}
		// The first request's sync is held while the others ask for views.
		release := make(chan struct{})
		held := f.holdNext(release)
		go admit(0)
		<-held
		for i := 1; i < n; i++ {
			go admit(i)
		}
		synctest.Wait()
		close(release)
		for range n {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		if g.g.offline().on() {
			t.Fatal("an answer too long to read took the gate offline")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		asked := make([]int, len(f.syncs))
		for i, p := range f.syncs {
			asked[i] = len(p.Views)
		}
		if slices.Max(asked) <= f.maxViews || asked[len(asked)-1] > f.maxViews {
			t.Fatalf("syncs asked for %v views; want one past %d, then fewer", asked, f.maxViews)
		}
	})
}

func TestGateDecidesOneRequestOnAStaleView(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		time.Sleep(30 * time.Second)
		f.mu.Lock()
		quiet := len(f.syncs)
		f.mu.Unlock()
		time.Sleep(30 * time.Second)
		f.mu.Lock()
		idle := len(f.syncs) - quiet
		f.mu.Unlock()
		if idle != 0 {
			t.Fatalf("an idle gate synced %d times", idle)
		}
		// Answers take a second, so a sync the probe starts cannot land
		// before it is counted.
		f.set(func(f *fakeViews) { f.slow = time.Second })
		mustAdmit(t, g, work(customer, "probe", 1))
		f.mu.Lock()
		after := len(f.syncs)
		f.mu.Unlock()
		if after != quiet {
			t.Fatalf("the probe waited for a sync")
		}
		mustAdmit(t, g, work(customer, "next", 1))
		f.mu.Lock()
		waited := len(f.syncs) - after
		f.mu.Unlock()
		if waited == 0 {
			t.Fatalf("the second request on a stale view decided without a sync")
		}
	})
}

func TestGateMovesIntoTheNextWindowWithoutASync(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"minute": {capacity: 5, window: time.Minute}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute)))
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		time.Sleep(55 * time.Second)
		f.set(func(f *fakeViews) { f.down = true })
		time.Sleep(6 * time.Second)
		f.set(func(f *fakeViews) { f.down = false })
		tk, err := g.Admit(t.Context(), work(customer, "next-window", 1))
		if err != nil || !tk.Allowed() {
			t.Fatalf("the next window's first request: %v %+v", err, tk.Refusal())
		}
	})
}

type memOutbox struct {
	mu    sync.Mutex
	items map[string]billing.OutboxItem
	fail  int
}

func (o *memOutbox) Put(_ context.Context, items []billing.OutboxItem) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fail > 0 {
		o.fail--
		return errors.New("outbox down")
	}
	for _, it := range items {
		ref := it.Ref()
		o.items[fmt.Sprintf("%s/%s/%s", ref.SessionID, ref.Source, ref.ID)] = it
	}
	return nil
}

func (o *memOutbox) Pending(context.Context) ([]billing.OutboxItem, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := []billing.OutboxItem{}
	for _, it := range o.items {
		out = append(out, it)
	}
	return out, nil
}

func (o *memOutbox) Ack(_ context.Context, refs []billing.UsageEventRef) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, r := range refs {
		delete(o.items, fmt.Sprintf("%s/%s/%s", r.SessionID, r.Source, r.ID))
	}
	return nil
}

func TestGateOutboxResendsAfterRestart(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 2)
	synctest.Test(t, func(t *testing.T) {
		box := &memOutbox{items: map[string]billing.OutboxItem{}}
		g := newTestGate(t, f, GateDeps{Outbox: box})
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		box.mu.Lock()
		box.fail = 1
		box.mu.Unlock()
		failed := mustAdmit(t, g, work(customer, "failed-put", 2))
		if err := failed.Capture(t.Context(), new(capture(2))); err == nil {
			t.Fatal("a capture whose Put failed succeeded")
		}
		if err := failed.Capture(t.Context(), new(capture(2))); err != nil {
			t.Fatal(err)
		}
		f.set(func(f *fakeViews) { f.down = true })
		later := mustAdmit(t, g, work(customer, "unsent", 3))
		if err := later.Capture(t.Context(), new(capture(3))); err != nil {
			t.Fatal(err)
		}
		// The process dies with usage unsent; a new one resends it.
		g.g.mu.Lock()
		g.g.stopped = true
		g.g.mu.Unlock()
		close(g.g.stop)
		<-g.g.done
		f.set(func(f *fakeViews) { f.down = false })
		restarted := newTestGate(t, f, GateDeps{Outbox: box})
		defer closeGate(t, restarted)
		warm(t, restarted, customer)
		time.Sleep(3 * time.Second)
		flush(t, restarted)
		if got := f.settledOf(customer, "quota"); got != (1+2+3+1)*catalog.Unit {
			t.Fatalf("settled %d, want 7: each event once", got)
		}
		f.mu.Lock()
		closed := f.streams[g.g.stream].closed
		syncs := slices.Clone(f.syncs)
		f.mu.Unlock()
		if !closed {
			t.Fatal("the dead process's stream was not closed by its resend")
		}
		// A replay from the outbox may repeat an attempt: it is marked a
		// resend, and a first send is not.
		firsts := 0
		for _, p := range syncs {
			switch {
			case len(p.Events) == 0:
			case p.SessionID == g.g.stream && p.Close && !p.Resend:
				t.Fatal("the dead process's usage was replayed unmarked")
			case !p.Resend:
				firsts++
			}
		}
		if firsts == 0 {
			t.Fatal("no first send went unmarked")
		}
	})
}

func TestGateRefusesBadInput(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 10}})
	f.pool(t, 1)
	g := newTestGate(t, f, GateDeps{})
	defer closeGate(t, g)
	customer := billing.CustomerID(uuid.New())
	for name, p := range map[string]billing.AdmitParams{
		"no request id":  {CustomerID: customer, Currency: "USD"},
		"no customer":    {RequestID: "r", Currency: "USD"},
		"no currency":    {RequestID: "r", CustomerID: customer},
		"usage and cost": {RequestID: "r", CustomerID: customer, Currency: "USD", EstimatedAmount: "0.000001", Usage: &billing.UsageEstimate{EventType: "work"}},
	} {
		if _, err := g.Admit(t.Context(), p); err == nil {
			t.Errorf("%s: admitted", name)
		}
	}
}

func hasCode(err error, code billing.ErrorCode) bool {
	got, ok := billing.ErrorCodeFrom(err)
	return ok && got == code
}

func heldOf(f *fakeViews, stream billing.GateSessionID) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var total int64
	for _, l := range f.usageHolds[stream] {
		total += l
	}
	return total
}

func syncCount(f *fakeViews) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.syncs)
}

func TestGateRefusesARequestItCannotViewAlone(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		ok, broken := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		f.set(func(f *fakeViews) { f.broken = map[billing.CustomerID]bool{broken: true} })
		warm(t, g, ok)
		// No sync warming started is counted below.
		synctest.Wait()
		// What no server would take is refused before anything is sent.
		bad := work(ok, "btc", 1)
		bad.Currency = "BTC"
		if _, err := g.Admit(t.Context(), bad); !hasCode(err, billing.CodeCurrencyUnsupported) {
			t.Fatalf("an unsupported currency: %v", err)
		}
		// A view the server refuses answers its request alone, once.
		before := syncCount(f)
		if _, err := g.Admit(t.Context(), work(broken, "broken", 1)); !hasCode(err, billing.CodeInternalError) {
			t.Fatalf("a refused view: %v", err)
		}
		if n := syncCount(f) - before; n != 1 {
			t.Fatalf("a refused view took %d syncs, want 1", n)
		}
		// The rest of the gate goes on: usage settles and the gate goes idle.
		warm(t, g, ok)
		if got := f.settledOf(ok, "quota"); got != 2*catalog.Unit {
			t.Fatalf("settled %d, want 2", got)
		}
		time.Sleep(5 * time.Second)
		quiet := syncCount(f)
		time.Sleep(30 * time.Second)
		if n := syncCount(f) - quiet; n != 0 {
			t.Fatalf("the gate synced %d more times for a refused view", n)
		}
	})
}

// An answer the gate cannot read exactly decides nothing: its request is
// refused, never admitted on an amount read as 0.
func TestGateRefusesAnAmountItCannotRead(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		garbled := billing.CustomerID(uuid.New())
		f.set(func(f *fakeViews) { f.garbled = map[billing.CustomerID]bool{garbled: true} })
		ticket, err := g.Admit(t.Context(), work(garbled, "garbled", 1))
		if err == nil || !strings.Contains(err.Error(), "remaining") {
			t.Fatalf("a view past its scale: ticket %+v, error %v", ticket, err)
		}
	})
	if _, err := parseAllowanceSet(billing.AllowanceSet{Currency: "USD", CreditLine: "1.0000001"}, nil); err == nil {
		t.Fatal("a credit line past its scale read")
	}
	if _, err := parseAllowanceSet(billing.AllowanceSet{Currency: "GOLD", CreditLine: "1"}, nil); err == nil {
		t.Fatal("a credit line in a unit of no known scale read")
	}
	p := newPricing(billing.ViewPricing{Currency: "USD", PriceBounds: []billing.PriceBound{{Meter: "work", UnitAmount: "0.1234567", DivideBy: "1", PackageSize: "1"}}}, nil)
	if _, err := p.costs(nil, request{}, "USD", nil, nil); err == nil {
		t.Fatal("a price bound past its scale priced")
	}
}

// A sync can answer a view between its request looking for it and waiting
// for it: the answer, a refusal too, is the request's, with no further sync.
func TestGateKeepsAnAnswerThatComesBeforeItsRequestWaits(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		s := g.g
		busy, broken, cold := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		f.set(func(f *fakeViews) { f.broken = map[billing.CustomerID]bool{broken: true} })
		warm(t, g, busy)
		synctest.Wait()
		// Each request finds no view, and another request's decision has
		// asked for it.
		look := func(p billing.AdmitParams) (billing.AdmitParams, int64) {
			if err := normalizeGateAdmit(&p); err != nil {
				t.Fatal(err)
			}
			seen := s.answered.Load()
			s.decided(attrsKey(p), p, nil)
			return p, seen
		}
		pb, sb := look(work(broken, "broken", 1))
		pc, sc := look(work(cold, "cold", 1))
		// Queued usage starts the sync that answers both before either waits.
		if err := mustAdmit(t, g, work(busy, "queued", 1)).Capture(t.Context(), new(capture(1))); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		answered := syncCount(f)
		if err := s.await(t.Context(), attrsKey(pb), pb, sb); !hasCode(err, billing.CodeInternalError) {
			t.Fatalf("a view refused before its request waited: %v", err)
		}
		if err := s.await(t.Context(), attrsKey(pc), pc, sc); err != nil {
			t.Fatalf("a view answered before its request waited: %v", err)
		}
		mustAdmit(t, g, pc)
		synctest.Wait()
		if n := syncCount(f) - answered; n != 0 {
			t.Errorf("waiting for views a sync had answered took %d more syncs", n)
		}
		if got := f.settledOf(busy, "quota"); got != 2*catalog.Unit {
			t.Errorf("settled %d, want 2", got)
		}
		s.mu.Lock()
		left := len(s.waiters)
		s.mu.Unlock()
		if left != 0 {
			t.Errorf("%d waits left", left)
		}
	})
}

// A request waiting for its view is answered first: the sync asking for it
// leaves queued usage to the next.
func TestGateAnswersAWaitingRequestBeforeQueuedUsage(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		busy, fresh := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		warm(t, g, busy)
		synctest.Wait()
		// A sync carrying usage is held in flight; more usage queues behind
		// it, and a request for a new customer waits for its view.
		release := make(chan struct{})
		held := f.holdNext(release)
		if err := mustAdmit(t, g, work(busy, "in-flight", 1)).Capture(t.Context(), new(capture(1))); err != nil {
			t.Fatal(err)
		}
		<-held
		if err := mustAdmit(t, g, work(busy, "queued", 1)).Capture(t.Context(), new(capture(1))); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := g.Admit(t.Context(), work(fresh, "fresh", 1))
			done <- err
		}()
		synctest.Wait()
		mark := syncCount(f)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		flush(t, g)
		f.mu.Lock()
		syncs := slices.Clone(f.syncs[mark:])
		f.mu.Unlock()
		first := slices.IndexFunc(syncs, func(p billing.SyncUsageParams) bool {
			return slices.ContainsFunc(p.Views, func(v billing.ViewParams) bool { return v.CustomerID == fresh })
		})
		if first < 0 {
			t.Fatal("no sync asked for the waiting request's view")
		}
		if n := len(syncs[first].Events); n > 0 {
			t.Errorf("the sync answering a waiting request carried %d usage events", n)
		}
		if got := f.settledOf(busy, "quota"); got != 3*catalog.Unit {
			t.Errorf("settled %d, want 3", got)
		}
	})
}

// Decisions alone ask their views again at the next interval: one made while
// a sync is in flight does not start another at once.
func TestGateSyncsOnceAnIntervalForDecisionsAlone(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		f.set(func(f *fakeViews) { f.slow = 100 * time.Millisecond })
		synctest.Wait()
		before := syncCount(f)
		for i := range 300 {
			tk, err := g.Admit(t.Context(), work(customer, fmt.Sprintf("refused-%d", i), 1))
			if err != nil || tk.Allowed() {
				t.Fatalf("decision %d on an exhausted allowance: %v %+v", i, err, tk)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if n := syncCount(f) - before; n > 5 {
			t.Fatalf("three seconds of refused decisions took %d syncs", n)
		}
	})
}

func TestGateGivesUpOnAViewNoSyncAnswers(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		f.set(func(f *fakeViews) { f.deferred = map[billing.CustomerID]bool{customer: true} })
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_, err := g.Admit(ctx, work(customer, "deferred", 1))
		if !errors.Is(err, ErrUnavailable) || ctx.Err() != nil {
			t.Fatalf("a view every sync defers: %v (ctx %v)", err, ctx.Err())
		}
		// The deferred view is asked again each interval, not back to back.
		before := syncCount(f)
		time.Sleep(3 * time.Second)
		if n := syncCount(f) - before; n > 4 {
			t.Fatalf("the gate synced %d times in three intervals for a deferred view", n)
		}
	})
}

func TestGateKeepsAViewWhileItHoldsUsage(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 100}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		long := mustAdmit(t, g, work(customer, "long", 30))
		// Longer than an unused view is kept; the long ticket is still open.
		time.Sleep(viewKeep + time.Minute)
		var admitted int64
		for i := range 20 {
			tk, err := g.Admit(t.Context(), work(customer, fmt.Sprintf("after-%d", i), 10))
			if err != nil {
				t.Fatal(err)
			}
			if tk.Allowed() {
				admitted += 10
			}
		}
		if admitted > 69 {
			t.Fatalf("admitted %d beside the long ticket's 30, of 99 left", admitted)
		}
		if err := long.Release(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

// The sync that carries usage settles it, so no view counts it twice: a
// captured ticket the last sync held leaves the usage holds in the sync that
// carries its usage, and so does usage a lost reply makes the gate resend.
func TestGateNeverHoldsUsageItCarries(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		carriedNotHeld := func(id string) {
			t.Helper()
			f.mu.Lock()
			defer f.mu.Unlock()
			carried := 0
			for _, p := range f.syncs {
				for _, u := range p.Events {
					if u.ID != id {
						continue
					}
					carried++
					for _, h := range p.Holds {
						if h.Allowance == "quota" && h.Amount.Sign() > 0 {
							t.Fatalf("a sync carrying %s also held %q of quota", id, h.Amount)
						}
					}
				}
			}
			if carried == 0 {
				t.Fatalf("no sync carried %s", id)
			}
		}

		long := mustAdmit(t, g, work(customer, "long", 7))
		time.Sleep(3500 * time.Millisecond)
		if got := heldOf(f, g.g.stream); got != 7*catalog.Unit {
			t.Fatalf("held %d, want the open ticket's 7", got)
		}
		if err := long.Capture(t.Context(), new(capture(7))); err != nil {
			t.Fatal(err)
		}
		flush(t, g)
		carriedNotHeld("long")
		if got := heldOf(f, g.g.stream); got != 0 {
			t.Fatalf("held %d once carried, want 0", got)
		}

		// A lost reply: the resend carries the usage again, held nowhere.
		f.set(func(f *fakeViews) { f.drop = 1 })
		resent := mustAdmit(t, g, work(customer, "resent", 5))
		time.Sleep(3500 * time.Millisecond)
		if err := resent.Capture(t.Context(), new(capture(5))); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		flush(t, g)
		carriedNotHeld("resent")
		if got := f.settledOf(customer, "quota"); got != 13*catalog.Unit {
			t.Fatalf("settled %d, want 13: each item once", got)
		}
	})
}

func TestGateDecidesAndCapturesConcurrentlyWithSyncs(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1_000_000}})
	f.pool(t, 1)
	g := newTestGate(t, f, GateDeps{})
	defer closeGate(t, g)
	customer := billing.CustomerID(uuid.New())
	warm(t, g, customer)
	var wg sync.WaitGroup
	deadline := time.Now().Add(1500 * time.Millisecond)
	for w := range 8 {
		wg.Go(func() {
			for i := 0; time.Now().Before(deadline); i++ {
				tk, err := g.Admit(t.Context(), work(customer, fmt.Sprintf("c-%d-%d", w, i), 1))
				if err != nil || !tk.Allowed() {
					continue
				}
				_ = tk.Capture(t.Context(), new(capture(1)))
			}
		})
	}
	wg.Wait()
}

func TestGateCaptureRacingCloseAnswers(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		box := &memOutbox{items: map[string]billing.OutboxItem{}}
		g := newTestGate(t, f, GateDeps{Outbox: box})
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		tk := mustAdmit(t, g, work(customer, "late", 1))
		closeGate(t, g)
		// A capture that passed the closed check as Close stopped the writer.
		g.g.mu.Lock()
		g.g.stopped = false
		g.g.mu.Unlock()
		if err := g.g.capture(t.Context(), tk, capture(1)); !errors.Is(err, errGateClosed) {
			t.Fatalf("a capture racing Close: %v", err)
		}
	})
}

func TestGateCloseEndsItsLease(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 10)
	synctest.Test(t, func(t *testing.T) {
		customer := billing.CustomerID(uuid.New())
		for i := range 10 {
			f.set(func(f *fakeViews) { f.slow = 0 })
			g := newTestGate(t, f, GateDeps{})
			warm(t, g, customer)
			tk := mustAdmit(t, g, work(customer, fmt.Sprintf("open-%d", i), 1))
			// A sync built before Close is still in flight when it begins.
			f.set(func(f *fakeViews) { f.slow = 400 * time.Millisecond })
			time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 100*time.Millisecond)))
			_ = tk.Release(t.Context())
			closeGate(t, g)
			f.mu.Lock()
			closed := f.streams[g.g.stream].closed
			f.mu.Unlock()
			if !closed {
				t.Fatalf("round %d: Close returned with its stream open", i)
			}
		}
	})
}

// A transient failure never drops captured usage: Close retries within its
// bound and settles it. Usage still unsent when the bound ends is named in
// Close's error.
func TestGateCloseRidesOutTransientFailures(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 2)
	synctest.Test(t, func(t *testing.T) {
		customer := billing.CustomerID(uuid.New())
		use := func(g *Gate, prefix string, n int) {
			for i := range n {
				tk := mustAdmit(t, g, work(customer, fmt.Sprintf("%s-%d", prefix, i), 2))
				if err := tk.Capture(t.Context(), new(capture(2))); err != nil {
					t.Fatal(err)
				}
			}
		}
		g := newTestGate(t, f, GateDeps{})
		warm(t, g, customer)
		f.set(func(f *fakeViews) { f.busyUntil = time.Now().Add(3 * time.Second) })
		use(g, "brief", 5)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Fatalf("Close through a brief outage: %v", err)
		}
		if got := f.settledOf(customer, "quota"); got != 11*catalog.Unit {
			t.Fatalf("%d units settled, want 11: Close dropped captured usage", got)
		}

		g = newTestGate(t, f, GateDeps{})
		warm(t, g, customer)
		f.set(func(f *fakeViews) { f.busyUntil = time.Now().Add(time.Hour) })
		use(g, "long", 2)
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := g.Close(ctx)
		if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "2 usage events unsent") {
			t.Fatalf("Close past its bound: %v, want ErrUnavailable naming 2 unsent events", err)
		}
	})
}

// A sync sent while OpenRails was unreachable can fail after it is back and
// a Flush has begun: that failure is not the Flush's.
func TestGateFlushCountsOnlySyncsSentAfterItBegins(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		sent, next := make(chan struct{}), make(chan struct{})
		f.set(func(f *fakeViews) { f.down = true })
		held := f.holdNext(sent)
		tk := mustAdmit(t, g, work(customer, "outage", 2))
		if err := tk.Capture(t.Context(), new(capture(2))); err != nil {
			t.Fatal(err)
		}
		<-held
		f.set(func(f *fakeViews) { f.down = false })
		flushed := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			flushed <- g.Flush(ctx)
		}()
		synctest.Wait()
		// The held sync fails while the next is in flight.
		held = f.holdNext(next)
		close(sent)
		<-held
		synctest.Wait()
		close(next)
		if err := <-flushed; err != nil {
			t.Fatalf("Flush after OpenRails came back: %v", err)
		}
		if got := f.settledOf(customer, "quota"); got != 3*catalog.Unit {
			t.Fatalf("%d units settled, want 3", got)
		}
	})
}

// Close ends its stream past a refusal of a sync sent before it began.
func TestGateCloseCountsOnlySyncsSentAfterItBegins(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		sent, next := make(chan struct{}), make(chan struct{})
		f.set(func(f *fakeViews) { f.refuse = http.StatusBadRequest })
		held := f.holdNext(sent)
		if err := mustAdmit(t, g, work(customer, "open", 1)).Release(t.Context()); err != nil {
			t.Fatal(err)
		}
		<-held
		closed := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			closed <- g.Close(ctx)
		}()
		synctest.Wait()
		// The held sync is refused while the next is in flight.
		held = f.holdNext(next)
		close(sent)
		<-held
		synctest.Wait()
		close(next)
		if err := <-closed; err != nil {
			t.Fatalf("Close: %v", err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.streams[g.g.stream].closed {
			t.Fatal("Close returned with its stream open")
		}
	})
}

func TestGateAdmitsUnpricedEventsAtZero(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{})
	f.money, f.balance = true, -1000
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		// The balance is spent: a priced request is refused it, and one no
		// metered price prices costs nothing and spends no balance.
		priced, err := g.Admit(t.Context(), work(customer, "priced", 1))
		if err != nil || priced.Allowed() || priced.Refusal().DenyCode != billing.DenyInsufficientBalance {
			t.Fatalf("a priced request past the balance: %v %+v", err, priced)
		}
		p := work(customer, "unpriced", 1)
		p.Usage.EventType = "unpriced"
		for i := range 3 {
			p.RequestID = fmt.Sprintf("unpriced-%d", i)
			tk := mustAdmit(t, g, p)
			if err := tk.Capture(t.Context(), new(capture(1))); err != nil {
				t.Fatalf("capture %d: %v", i, err)
			}
		}
		flush(t, g)
		// One priced only in another currency is refused usage_not_priced.
		p = work(customer, "elsewhere", 1)
		p.Usage.EventType = "elsewhere"
		if _, err := g.Admit(t.Context(), p); !hasCode(err, billing.CodeUsageNotPriced) {
			t.Fatalf("an event type priced in another currency: %v", err)
		}
	})
}

func TestGateSettlesAnEarlierProcessBeforeItsViews(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 10_000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		customer := billing.CustomerID(uuid.New())
		earlier := newStreamID()
		box := &memOutbox{items: map[string]billing.OutboxItem{}}
		at := time.Now().UTC()
		for n := 1; n <= 1500; n++ {
			item := billing.UsageEvent{ID: fmt.Sprintf("earlier-%d", n), Source: "test", CustomerID: customer, Invoker: customer.String(),
				Currency: "USD", EventType: "work", Properties: billing.UsageProperties{"units": 1}, Timestamp: at}
			box.items[fmt.Sprintf("%s/test/earlier-%d", earlier, n)] = billing.OutboxItem{SessionID: earlier, Event: item}
		}
		g := newTestGate(t, f, GateDeps{Outbox: box})
		defer closeGate(t, g)
		mustAdmit(t, g, work(customer, "first", 1))
		lines, err := g.Allowances(t.Context(), customer)
		if err != nil {
			t.Fatal(err)
		}
		if lines[0].Remaining != "8499" {
			t.Fatalf("the first view shows %q remaining, want %d units: the earlier process's usage first", lines[0].Remaining, 10_000-1500-1)
		}
	})
}

func TestGateSharesNormalizedSpend(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	customer := billing.CustomerID(uuid.New())
	shared := newCustomerViews(customer)
	usd, eur := shared.view(viewKey{customer, "USD"}), shared.view(viewKey{customer, "EUR"})
	dec := func(n int64) catalog.Decimal { return catalog.FormatDecimal(n, 6) }
	quota := billing.ViewAllowance{Allowance: "daily", Meter: catalog.RatedSpendMeter, Unit: "USD", Capacity: dec(100), Remaining: dec(100)}
	for _, v := range []*custView{usd, eur} {
		v.apply(parseView(billing.View{CustomerID: customer, Currency: catalog.Currency(v.key.currency),
			Allowances: []billing.ViewAllowance{{Allowance: catalog.BalanceAllowance, Unit: v.key.currency, Remaining: dec(1000)}, quota}}, nil), now)
	}
	var price *pricing
	admit := func(v *custView, amount int64, rates map[string]float64) decision {
		t.Helper()
		set, err := parseAllowanceSet(billing.AllowanceSet{Currency: catalog.Currency(v.key.currency), Allowances: []string{catalog.BalanceAllowance, quota.Allowance}, SpendRates: rates}, nil)
		if err != nil {
			t.Fatal(err)
		}
		costs, err := price.costs(v.claimedLocked(&set), request{amount: amount}, v.key.currency, rates, nil)
		if err != nil {
			t.Fatal(err)
		}
		return v.decideLocked(set, fixedCosts(costs), now, outage{})
	}
	dollars := admit(usd, 50, nil)
	if dollars.verdict != verdictLocal {
		t.Fatalf("USD hold: %+v", dollars)
	}
	// A fresh sibling view excludes this gate's report as well. It must
	// account for the hold already made by the first currency view.
	eur.apply(parseView(billing.View{CustomerID: customer, Currency: "EUR", Allowances: []billing.ViewAllowance{
		{Allowance: catalog.BalanceAllowance, Unit: "EUR", Remaining: dec(1000)}, quota,
	}}, nil), now)
	rates := map[string]float64{"USD": 1.25}
	if d := admit(eur, 41, rates); d.verdict != verdictRefuse || d.refusal == nil || d.refusal.Allowance == nil || *d.refusal.Allowance != quota.Allowance {
		t.Fatalf("EUR hold exceeds the same USD quota after conversion: %+v", d)
	}
	euros := admit(eur, 40, rates)
	if euros.verdict != verdictLocal || euros.takes[1].cost != 50 || euros.takes[1].unit != "USD" {
		t.Fatalf("EUR hold should take the remaining 50 USD units: %+v", euros)
	}
	gate := newGateState(nil, nil)
	gate.shards[0].tickets[&Ticket{view: usd, takes: dollars.takes}] = struct{}{}
	gate.shards[1].tickets[&Ticket{view: eur, takes: euros.takes}] = struct{}{}
	// The quota is held once in its unit; each balance in its own currency.
	held := map[[2]string]int64{}
	for _, h := range gate.holdsLocked(nil, 1) {
		scale, _ := gateUnitScale(nil, h.Unit)
		n, err := h.Amount.ParseInt64(scale)
		if err != nil {
			t.Fatal(err)
		}
		held[[2]string{h.Allowance, h.Unit}] += n
	}
	want := map[[2]string]int64{{quota.Allowance, "USD"}: 100, {catalog.BalanceAllowance, "USD"}: 50, {catalog.BalanceAllowance, "EUR"}: 40}
	if !maps.Equal(held, want) {
		t.Fatalf("holds %v, want %v", held, want)
	}
}

func TestGateOfflineShare(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	customer := billing.CustomerID(uuid.New())
	dec := func(n int64) catalog.Decimal { return catalog.FormatDecimal(n, 6) }
	viewOf := func(lines ...billing.ViewAllowance) *custView {
		v := newCustomerViews(customer).view(viewKey{customer, "USD"})
		v.apply(parseView(billing.View{CustomerID: customer, Currency: "USD", AsOf: t0, Allowances: lines}, nil), t0)
		return v
	}
	balance := func(remaining, drain int64) billing.ViewAllowance {
		return billing.ViewAllowance{Allowance: catalog.BalanceAllowance, Unit: "USD", Overrun: catalog.OverrunRequireEstimate, Remaining: dec(remaining), DrainPerHour: dec(drain)}
	}
	down := func(gates int) outage { return outage{since: t0.Add(time.Second), gates: gates} }
	cases := []struct {
		name    string
		v       *custView
		set     billing.AllowanceSet
		at      time.Time
		gates   int
		fits    int64
		refused int64
	}{
		// Remaining −50 on a credit line of 100 leaves 50: 25 a gate.
		{"credit line below zero", viewOf(balance(-50, 0)), billing.AllowanceSet{Currency: "USD", Allowances: []string{catalog.BalanceAllowance}, CreditLine: dec(100)}, t0.Add(2 * time.Second), 2, 25, 26},
		// 40 left draining 10 an hour: after three hours 10 is left, 2 a gate.
		{"running charges", viewOf(balance(40, 10)), billing.AllowanceSet{Currency: "USD", Allowances: []string{catalog.BalanceAllowance}}, t0.Add(3 * time.Hour), 4, 2, 3},
		// The spend window leaves a quarter of 10 for each gate.
		{"a spend window's cap", viewOf(balance(1000, 0), billing.ViewAllowance{Allowance: "spend", Meter: catalog.RatedSpendMeter, Unit: "USD", Overrun: catalog.OverrunRequireEstimate, Capacity: dec(10), Remaining: dec(10)}),
			billing.AllowanceSet{Currency: "USD", Allowances: []string{catalog.BalanceAllowance, "spend"}}, t0.Add(2 * time.Second), 4, 2, 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			costs := func(n int64) []int64 { return slices.Repeat([]int64{n}, len(c.set.Allowances)) }
			parsed, err := parseAllowanceSet(c.set, nil)
			if err != nil {
				t.Fatal(err)
			}
			if d := c.v.decideLocked(parsed, fixedCosts(costs(c.refused)), c.at, down(c.gates)); d.verdict != verdictShort {
				t.Fatalf("%d past the share: verdict %d", c.refused, d.verdict)
			}
			if d := c.v.decideLocked(parsed, fixedCosts(costs(c.fits)), c.at, down(c.gates)); d.verdict != verdictLocal {
				t.Fatalf("%d within the share: verdict %d", c.fits, d.verdict)
			}
		})
	}
	t.Run("a view older than the outage", func(t *testing.T) {
		v := viewOf(balance(100, 0))
		set, err := parseAllowanceSet(billing.AllowanceSet{Currency: "USD", Allowances: []string{catalog.BalanceAllowance}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		late := outage{since: t0.Add(8 * time.Minute), gates: 1}
		if d := v.decideLocked(set, fixedCosts([]int64{1}), t0.Add(8*time.Minute+time.Second), late); d.verdict != verdictShort {
			t.Fatalf("an eight-minute-old view decided offline: verdict %d", d.verdict)
		}
	})
}

func TestGateAnswersAFirstViewInASyncWithoutUsage(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		warm(t, g, billing.CustomerID(uuid.New()))
		// Usage waits to be sent when a new customer's first request comes:
		// it is captured while a slow sync with nothing queued is out.
		busy := billing.CustomerID(uuid.New())
		warm(t, g, busy)
		queued := mustAdmit(t, g, work(busy, "queued", 3))
		f.set(func(f *fakeViews) { f.slow = time.Second })
		mustAdmit(t, g, work(busy, "probe", 1)).Release(t.Context())
		synctest.Wait()
		f.mu.Lock()
		before := len(f.syncs)
		f.mu.Unlock()
		if err := queued.Capture(t.Context(), new(capture(3))); err != nil {
			t.Fatal(err)
		}
		cold := billing.CustomerID(uuid.New())
		mustAdmit(t, g, work(cold, "first", 1)).Release(t.Context())
		flush(t, g)
		f.mu.Lock()
		syncs := slices.Clone(f.syncs[before:])
		f.mu.Unlock()
		answered, carried := -1, -1
		for i, p := range syncs {
			for _, v := range p.Views {
				if v.CustomerID == cold && answered < 0 {
					answered = i
					if len(p.Events) > 0 {
						t.Fatalf("the sync answering the first view carried %d usage events", len(p.Events))
					}
				}
			}
			for _, u := range p.Events {
				if u.ID == "queued" && carried < 0 {
					carried = i
				}
			}
		}
		if answered < 0 || carried < 0 {
			t.Fatalf("first view in sync %d, queued usage in sync %d", answered, carried)
		}
		if carried != answered+1 {
			t.Fatalf("the queued usage went in sync %d, want the one after the first view's (%d)", carried, answered+1)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		var units int64
		for k, v := range f.settled {
			if k.customer == busy {
				units += v
			}
		}
		if units != 4*catalog.Unit {
			t.Fatalf("settled %d micro-units of the busy customer, want 4 units once", units)
		}
	})
}

func TestGateCarriesAFullBatchInAFirstViewSync(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1_000_000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		busy := billing.CustomerID(uuid.New())
		warm(t, g, busy)
		// Answers take a second, so the backlog is still queued when a new
		// customer's first request comes.
		f.set(func(f *fakeViews) { f.slow = time.Second })
		for i := range 2 * billing.MaxUsageEvents {
			u := billing.UsageEvent{CustomerID: busy, Invoker: busy.String(), Currency: "USD", EventType: "work",
				Properties: billing.UsageProperties{"units": 1}, Source: "test", ID: fmt.Sprintf("backlog-%d", i)}
			if err := g.Record(t.Context(), u); err != nil {
				t.Fatal(err)
			}
		}
		f.mu.Lock()
		before := len(f.syncs)
		f.mu.Unlock()
		cold := billing.CustomerID(uuid.New())
		mustAdmit(t, g, work(cold, "first", 1)).Release(t.Context())
		f.mu.Lock()
		syncs := slices.Clone(f.syncs[before:])
		f.mu.Unlock()
		for _, p := range syncs {
			for _, v := range p.Views {
				if v.CustomerID == cold {
					if len(p.Events) != billing.MaxUsageEvents {
						t.Fatalf("the sync answering the first view carried %d events of a backlog, want %d", len(p.Events), billing.MaxUsageEvents)
					}
					return
				}
			}
		}
		t.Fatal("no sync answered the first view")
	})
}

func TestGateCaptureIsTheRequestsEvent(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	cust := billing.CustomerID(uuid.New())
	tk := &Ticket{params: billing.AdmitParams{CustomerID: cust, Invoker: cust.String(), Currency: "USD", RequestID: "r1",
		Usage: &billing.UsageEstimate{EventType: "work"}}, admittedAt: now}

	t.Run("by default the request id from admit", func(t *testing.T) {
		u := billing.CaptureUsage{Properties: billing.UsageProperties{"units": 2}}
		if err := tk.captureUsage(&u); err != nil {
			t.Fatal(err)
		}
		e := captureEvent(tk, u, now)
		if e.ID != "r1" || e.Source != "admit" || e.EventType != "work" || e.AdmittedAt == nil || !e.AdmittedAt.Equal(now) {
			t.Fatalf("captured %+v, want id r1 from admit, admitted at %s", e, now)
		}
	})

	t.Run("its own id and source when it names them", func(t *testing.T) {
		u := billing.CaptureUsage{ID: "call-7", Source: "worker"}
		if err := tk.captureUsage(&u); err != nil {
			t.Fatal(err)
		}
		if e := captureEvent(tk, u, now); e.ID != "call-7" || e.Source != "worker" {
			t.Fatalf("captured %+v, want call-7 from worker", e)
		}
	})
}

// An evicted view's pricing goes with it: a gate keeps no customer's
// pricing past its view.
func TestGateEvictDropsAViewsPricing(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 1)
	g := newTestGate(t, f, GateDeps{})
	defer closeGate(t, g)
	customer := billing.CustomerID(uuid.New())
	warm(t, g, customer)
	c := g.g.customer(customer)
	c.mu.Lock()
	priced := len(c.prices) > 0
	c.currencies["USD"].used = time.Now().Add(-(viewKeep + time.Hour))
	c.mu.Unlock()
	if !priced {
		t.Fatal("the customer's view was priced")
	}
	g.g.evict()
	if g.g.customer(customer) != nil {
		t.Fatal("the stale view was not evicted")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dropped || len(c.prices) > 0 || len(c.sets) > 0 {
		t.Fatal("an evicted view's pricing or allowance sets are kept")
	}
}

// A view an open ticket holds is kept, though the answer that moved its line
// into the next window left the ticket's takes in the last.
func TestGateKeepsAViewAnOpenTicketHoldsAcrossWindows(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	customer := billing.CustomerID(uuid.New())
	g := newGateState(nil, nil)
	g.amu.Lock()
	c := g.customerAmuLocked(customer)
	g.amu.Unlock()
	window := func(start time.Time) parsedView {
		end := start.Add(time.Hour)
		return parseView(billing.View{CustomerID: customer, Currency: "USD", Allowances: []billing.ViewAllowance{{Allowance: "hourly", Meter: "work", Unit: "units",
			Overrun: catalog.OverrunRequireEstimate, Capacity: catalog.FormatDecimal(100, catalog.UnitScale), Remaining: catalog.FormatDecimal(100, catalog.UnitScale),
			WindowStartsAt: &start, WindowEndsAt: &end}}}, nil)
	}
	set, err := parseAllowanceSet(billing.AllowanceSet{Currency: "USD", Allowances: []string{"hourly"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	v := c.view(viewKey{customer, "USD"})
	g.views.Add(1)
	v.apply(window(t0), t0)
	if d := v.decideLocked(set, fixedCosts([]int64{10}), t0.Add(time.Minute), outage{}); d.verdict != verdictLocal {
		c.mu.Unlock()
		t.Fatalf("verdict %d", d.verdict)
	}
	v.apply(window(t0.Add(time.Hour)), t0.Add(time.Hour))
	v.used = time.Now().Add(-(viewKeep + time.Hour))
	c.mu.Unlock()
	g.evict()
	if g.customer(customer) == nil {
		t.Fatal("a view an open ticket holds was evicted")
	}
}

func TestGateEvictNeverStrandsAdmittedHolds(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 1)
	g := newTestGate(t, f, GateDeps{})
	defer closeGate(t, g)

	customer := billing.CustomerID(uuid.New())
	warm(t, g, customer)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		stale := time.Now().Add(-(viewKeep + time.Hour))
		for {
			select {
			case <-stop:
				return
			default:
				if c := g.g.customer(customer); c != nil {
					c.mu.Lock()
					if v := c.currencies["USD"]; v != nil {
						v.used = stale
					}
					c.mu.Unlock()
				}
				g.g.evict()
				time.Sleep(time.Millisecond)
			}
		}
	}()

	for i := range 200 {
		tk, err := g.Admit(t.Context(), work(customer, fmt.Sprintf("race-%d", i), 10))
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("admit %d: %v", i, err)
		}
		if !tk.Allowed() {
			close(stop)
			wg.Wait()
			t.Fatalf("admit %d refused: %+v", i, tk.Refusal())
		}
		// While tk holds open usage, its view must not have been evicted out
		// from under it.
		var cur *custView
		if c := g.g.customer(customer); c != nil {
			c.mu.Lock()
			cur = c.currencies["USD"]
			c.mu.Unlock()
		}
		if cur != tk.view {
			_ = tk.Release(t.Context())
			close(stop)
			wg.Wait()
			t.Fatalf("admit %d: admitted ticket's view was evicted while holding open usage", i)
		}
		if err := tk.Release(t.Context()); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("release %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
}

func TestGateEstimateItemSizeMatchesOrExceedsJSON(t *testing.T) {
	now := time.Date(2026, 12, 5, 23, 59, 59, 999_999_999, time.FixedZone("UTC+5:30", 5*3600+30*60))
	admitted := now.Add(-123 * time.Millisecond)
	amt := catalog.Decimal("12345.678901")
	emptyAmt := catalog.Decimal("")
	cust := billing.CustomerID(uuid.New())

	manyProps := billing.UsageProperties{}
	for i := range 20 {
		manyProps[fmt.Sprintf("k%02d", i)] = fmt.Sprintf("val-%d", i)
	}

	cases := []struct {
		name string
		item billing.UsageEvent
	}{
		{
			name: "minimal",
			item: billing.UsageEvent{EventType: "work"},
		},
		{
			name: "typical capture",
			item: billing.UsageEvent{
				ID:         uuid.NewString(),
				Source:     "admit",
				CustomerID: cust,
				EventType:  "work",
				Timestamp:  now.UTC(),
				Properties: billing.UsageProperties{"units": int64(42), "model": "gpt-4o"},
				Currency:   "USD",
				Invoker:    cust.String(),
				AdmittedAt: &admitted,
			},
		},
		{
			name: "all fields and scalar property types",
			item: billing.UsageEvent{
				ID:          "req-1",
				Source:      "api",
				CustomerID:  cust,
				CustomerKey: "cust-key-1",
				EventType:   "tokens.used",
				Timestamp:   now,
				Currency:    "USD",
				Invoker:     "invoker-1",
				Amount:      &amt,
				AdmittedAt:  &admitted,
				Properties: billing.UsageProperties{
					"nil":   nil,
					"t":     true,
					"f":     false,
					"s":     "plain",
					"num":   json.Number("9007199254740992.123456"),
					"num0":  json.Number(""),
					"i64":   int64(math.MinInt64),
					"u64":   uint64(math.MaxUint64),
					"f64":   -1.7976931348623157e+308,
					"f64s":  -0.00012345678901234568,
					"f32":   float32(-3.4028235e+38),
					"i8":    int8(-128),
					"u16":   uint16(65535),
					"zero":  0,
					"small": math.SmallestNonzeroFloat64,
				},
			},
		},
		{
			name: "escaped html control and utf8 strings",
			item: billing.UsageEvent{
				ID:          "id<>&\"\\\x00\x1f\n\r\t",
				Source:      "src\u2028\u2029",
				CustomerKey: "日本語🚀\xff\xfe",
				EventType:   "<script>&\"\\</script>",
				Currency:    "USD",
				Invoker:     "inv\x01\x02\"\\",
				Amount:      &emptyAmt,
				Properties: billing.UsageProperties{
					"k<>&\"\\\x00": "v<>&\"\\\x00\x1f\u2028\u2029\xff",
				},
			},
		},
		{
			name: "more than 16 properties falls back to json.Marshal",
			item: billing.UsageEvent{
				ID:         "many-props",
				CustomerID: cust,
				EventType:  "work",
				Properties: manyProps,
			},
		},
		{
			name: "nested property falls back to json.Marshal",
			item: billing.UsageEvent{
				ID:         "nested-props",
				CustomerID: cust,
				EventType:  "work",
				Properties: billing.UsageProperties{
					"nested": map[string]any{"a": []int{1, 2, 3}, "b": "x"},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.item)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			got := estimateItemSize(tc.item)
			if got < len(raw) {
				t.Fatalf("estimateItemSize = %d < len(json.Marshal) = %d (json=%s)", got, len(raw), raw)
			}
		})
	}

	t.Run("nan and inf return max batch bytes", func(t *testing.T) {
		for _, v := range []any{math.NaN(), math.Inf(1), math.Inf(-1), float32(math.NaN()), float32(math.Inf(1))} {
			ev := billing.UsageEvent{EventType: "work", Properties: billing.UsageProperties{"x": v}}
			if got := estimateItemSize(ev); got != billing.MaxUsageEventBytes {
				t.Fatalf("estimateItemSize(%v) = %d, want %d", v, got, billing.MaxUsageEventBytes)
			}
		}
	})
}

func FuzzGateEstimateItemSize(f *testing.F) {
	f.Add("id-1", "admit", "work", "key", "val", int64(42), 1.5)
	f.Add("<>&\"\\\x00\x1f", "\u2028\u2029", "\xff\xfe", "\"k\"", "v<>&", int64(math.MinInt64), -0.00012345678901234568)
	f.Fuzz(func(t *testing.T, id, src, eventType, pk, pv string, iv int64, fv float64) {
		if math.IsNaN(fv) || math.IsInf(fv, 0) {
			return
		}
		now := time.Date(2026, 12, 5, 12, 0, 0, 123456789, time.UTC)
		ev := billing.UsageEvent{
			ID:         id,
			Source:     src,
			CustomerID: billing.CustomerID(uuid.Nil),
			EventType:  eventType,
			Timestamp:  now,
			Properties: billing.UsageProperties{pk: pv, "i": iv, "f": fv},
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			return
		}
		if got := estimateItemSize(ev); got < len(raw) {
			t.Fatalf("estimateItemSize = %d < len(json.Marshal) = %d", got, len(raw))
		}
	})
}

func TestGateWarmAsksThrottleAndRefreshWithinSyncInterval(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 10_000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())
		warm(t, g, customer)
		synctest.Wait()

		c := g.g.customer(customer)
		c.mu.Lock()
		initialRefresh := c.currencies["USD"].lastRefresh
		c.mu.Unlock()
		if initialRefresh.IsZero() {
			t.Fatal("lastRefresh was not set after warm")
		}

		// Decisions well inside warmRefreshInterval do not churn s.asks.
		for i := range 20 {
			time.Sleep(10 * time.Millisecond)
			mustAdmit(t, g, work(customer, fmt.Sprintf("fresh-%d", i), 1))
		}
		if asked := g.g.asked.Load(); asked != 0 {
			t.Fatalf("asked = %d within warmRefreshInterval, want 0", asked)
		}

		// Past warmRefreshInterval, a warm decision enqueues one refresh ask
		// and the next interval sync refreshes the view well before viewFresh.
		time.Sleep(warmRefreshInterval)
		mustAdmit(t, g, work(customer, "due-refresh", 1))
		if asked := g.g.asked.Load(); asked != 1 {
			t.Fatalf("asked = %d past warmRefreshInterval, want 1", asked)
		}
		time.Sleep(metering.SyncInterval)
		synctest.Wait()

		c.mu.Lock()
		refreshedAt := c.currencies["USD"].lastRefresh
		c.mu.Unlock()
		if !refreshedAt.After(initialRefresh) {
			t.Fatalf("view did not refresh within SyncInterval: initial=%v after=%v", initialRefresh, refreshedAt)
		}
		if age := time.Since(refreshedAt); age >= viewFresh {
			t.Fatalf("refreshed view age %v >= viewFresh %v", age, viewFresh)
		}
	})
}

func TestGateWarmWantedLeftoversArePaced(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 1000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)

		// Warm 1,200 customers (> MaxSyncViews=1,000), then let the gate settle.
		const n = billing.MaxSyncViews + 200
		ids := make([]billing.CustomerID, n)
		var wg sync.WaitGroup
		for i := range n {
			ids[i] = billing.CustomerID(uuid.New())
			wg.Go(func() {
				tk := mustAdmit(t, g, work(ids[i], fmt.Sprintf("w-%d", i), 1))
				_ = tk.Release(t.Context())
			})
		}
		wg.Wait()
		// Let all warmup syncs settle and advance past warmRefreshInterval.
		time.Sleep(2 * metering.SyncInterval)
		synctest.Wait()

		// Hold the next sync so we can verify leftover pacing deterministically.
		// Warm-admit all 1,200 customers (refused/open without capture/release poke).
		for i, id := range ids {
			mustAdmit(t, g, work(id, fmt.Sprintf("r-%d", i), 1))
		}
		before := syncCount(f)
		// Trigger one sync via the 1s interval ticker.
		time.Sleep(metering.SyncInterval)
		synctest.Wait()
		// Exactly 1 sync ran for the first 1,000 views; the 200 warm-only
		// leftovers must NOT immediately spin a 0ms follow-up sync.
		afterFirst := syncCount(f)
		if got := afterFirst - before; got != 1 {
			t.Fatalf("after first interval sync got %d syncs, want 1 (no 0ms warm spin)", got)
		}
		// After warmPaceInterval, the paced follow-up sync drains the 200 leftovers.
		time.Sleep(warmPaceInterval)
		synctest.Wait()
		if got := syncCount(f) - afterFirst; got < 1 {
			t.Fatalf("warm leftovers were not drained after warmPaceInterval (syncs=%d)", got)
		}
	})
}

func TestGateEvictHysteresisRateLimitAndOpenTicketProtection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGateState(nil, nil)
		now := time.Now()
		g.evicted = now.Add(-10 * time.Second)

		addViews := func(count, busyCount int, baseUsed time.Time) []billing.CustomerID {
			ids := make([]billing.CustomerID, count)
			g.amu.Lock()
			defer g.amu.Unlock()
			for i := range count {
				id := billing.CustomerID(uuid.New())
				ids[i] = id
				c := g.customerAmuLocked(id)
				c.mu.Lock()
				v := c.view(viewKey{id, "USD"})
				v.used = baseUsed.Add(time.Duration(i) * time.Microsecond)
				if i < busyCount {
					v.tickets = 1
				}
				c.mu.Unlock()
				g.views.Add(1)
			}
			return ids
		}

		emptySync := func() {
			g.swap(billing.SyncUsageParams{}, nil, &billing.SyncUsageResult{}, nil, time.Now())
		}

		// 1. Hysteresis band: 10,500 views (> maxGateViews, <= evictHighWater) must not evict.
		const openTickets = 500
		protected := addViews(maxGateViews+500, openTickets, now.Add(-time.Minute))[:openTickets]
		emptySync()
		if got := g.views.Load(); got != maxGateViews+500 {
			t.Fatalf("views in hysteresis band = %d, want %d (no eviction below evictHighWater)", got, maxGateViews+500)
		}

		// 2. Above evictHighWater (11,100) but inside evictMinInterval (2s < 5s): rate-limited.
		g.evicted = time.Now().Add(-2 * time.Second)
		addViews(600, 0, now.Add(-30*time.Second))
		emptySync()
		if got := g.views.Load(); got != maxGateViews+1100 {
			t.Fatalf("views inside evictMinInterval = %d, want %d (rate limited)", got, maxGateViews+1100)
		}

		// 3. Past evictMinInterval: evicts down to evictLowWater (9,000) and keeps all open tickets.
		time.Sleep(evictMinInterval)
		emptySync()
		if got := g.views.Load(); got != evictLowWater {
			t.Fatalf("views after overflow eviction = %d, want %d (evictLowWater)", got, evictLowWater)
		}
		for i, id := range protected {
			if g.customer(id) == nil {
				t.Fatalf("protected open-ticket customer %d was evicted", i)
			}
		}

		// 4. Hard cap bypasses evictMinInterval even 1s after previous eviction.
		time.Sleep(time.Second)
		addViews(evictHardCap-evictLowWater+100, 0, time.Now().Add(-10*time.Second))
		emptySync()
		if got := g.views.Load(); got != evictLowWater {
			t.Fatalf("views after hard-cap eviction = %d, want %d", got, evictLowWater)
		}
		for i, id := range protected {
			if g.customer(id) == nil {
				t.Fatalf("protected open-ticket customer %d was evicted on hard cap", i)
			}
		}
	})
}

func TestGateWarmLatencyUnderConcurrentLargeSwap(t *testing.T) {
	prevProcs := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prevProcs)

	const nCustomers = 1000
	g := newGateState(nil, nil)
	ids := make([]billing.CustomerID, nCustomers)
	params := billing.SyncUsageParams{Views: make([]billing.ViewParams, nCustomers)}
	keys := make([]string, nCustomers)
	res := &billing.SyncUsageResult{
		Views:         make([]billing.View, nCustomers),
		AllowanceSets: make([]*billing.AllowanceSet, nCustomers),
		Pricing:       make([]billing.ViewPricing, nCustomers),
	}
	big := catalog.FormatDecimal(1_000_000_000_000, 6)
	now := time.Now().UTC()
	for i := range nCustomers {
		id := billing.CustomerID(uuid.New())
		ids[i] = id
		p := work(id, "seed", 1)
		keys[i] = attrsKey(p)
		params.Views[i] = viewParams(p)
		res.AllowanceSets[i] = &billing.AllowanceSet{
			CustomerID:      id,
			Currency:        "USD",
			Allowances:      []string{catalog.BalanceAllowance},
			SpendRates:      map[string]float64{},
			CreditLine:      "0",
			BalanceDenyCode: billing.DenyInsufficientBalance,
		}
		res.Views[i] = billing.View{
			CustomerID: id,
			Currency:   "USD",
			AsOf:       now,
			Allowances: []billing.ViewAllowance{{
				Allowance: catalog.BalanceAllowance,
				Unit:      "USD",
				Overage:   catalog.OverageRefuse,
				Overrun:   catalog.OverrunRequireEstimate,
				Capacity:  big,
				Used:      "0",
				Held:      "0",
				Remaining: big,
			}},
		}
		res.Pricing[i] = billing.ViewPricing{
			CustomerID: id,
			Currency:   "USD",
			EventType:  "work",
			MeteredPrices: []billing.ViewMeteredPrice{{
				Currency:      "USD",
				Meter:         "work",
				EventType:     "work",
				ValueProperty: "units",
				Aggregation:   catalog.AggregationSum,
				Price:         catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: catalog.FormatDecimal(1000, 6), DivideBy: 1}},
			}},
			PriceBounds: []billing.PriceBound{{
				Meter:       "work",
				UnitAmount:  catalog.FormatDecimal(1000, 6),
				DivideBy:    catalog.FormatQuantity(catalog.Unit),
				PackageSize: catalog.FormatQuantity(1),
			}},
		}
	}
	// Seed all 1,000 views.
	g.swap(params, keys, res, nil, time.Now())

	// Concurrently apply repeated 1,000-view swaps while measuring warm decision latencies.
	stop := make(chan struct{})
	var swapWg sync.WaitGroup
	swapWg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				g.swap(params, keys, res, nil, time.Now())
			}
		}
	})

	const workers = 4
	const perWorker = 500
	lats := make([]time.Duration, workers*perWorker)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range perWorker {
				idx := (w*perWorker + i) % nCustomers
				p := work(ids[idx], fmt.Sprintf("r-%d-%d", w, i), 5)
				start := time.Now()
				set, v, d, ask, err := g.tryAdmit(keys[idx], p, start, outage{})
				if err != nil || set == nil || v == nil || d.verdict != verdictLocal {
					t.Errorf("warm tryAdmit failed: set=%v v=%v d=%+v err=%v", set != nil, v != nil, d, err)
					return
				}
				tk := g.recordDecision(keys[idx], p, &Ticket{params: p, view: v, takes: d.takes, spendRates: set.SpendRates, admittedAt: start}, ask)
				lats[w*perWorker+i] = time.Since(start)
				g.forget(tk)
				v.mu.Lock()
				for _, ttake := range tk.takes {
					ttake.span.open = satAdd(ttake.span.open, -ttake.cost)
				}
				v.tickets--
				v.mu.Unlock()
			}
		})
	}
	wg.Wait()
	close(stop)
	swapWg.Wait()

	slices.Sort(lats)
	p99 := lats[int(0.99*float64(len(lats)))]
	t.Logf("concurrent 1000-view swap warm decision p50=%v p99=%v max=%v", lats[len(lats)/2], p99, lats[len(lats)-1])
	if p99 > 25*time.Millisecond {
		t.Fatalf("warm decision p99=%v under concurrent 1000-view swap exceeds 25ms bound", p99)
	}
}

func TestGateSiblingAttrsRefreshNotStarvedBySharedView(t *testing.T) {
	f := newFakeViews(map[string]fakeAllowance{"quota": {capacity: 10_000}})
	f.pool(t, 1)
	synctest.Test(t, func(t *testing.T) {
		g := newTestGate(t, f, GateDeps{})
		defer closeGate(t, g)
		customer := billing.CustomerID(uuid.New())

		hotReq := func(id string) billing.AdmitParams {
			p := work(customer, id, 1)
			p.Resource = "hot"
			return p
		}
		coldReq := func(id string) billing.AdmitParams {
			p := work(customer, id, 1)
			p.Resource = "cold"
			return p
		}
		altReq := func(id string) billing.AdmitParams {
			p := work(customer, id, 1)
			p.Usage.EventType = "alt"
			return p
		}

		// Initially resource "cold" is refused by policy while "hot" and "alt" are allowed.
		f.set(func(f *fakeViews) {
			f.refuseResource = map[string]*billing.Refusal{
				"cold": {DenyCode: billing.DenyAllowanceNotGranted},
			}
		})

		tkHot := mustAdmit(t, g, hotReq("init-hot"))
		if err := tkHot.Capture(t.Context(), new(capture(1))); err != nil {
			t.Fatal(err)
		}
		tkCold, err := g.Admit(t.Context(), coldReq("init-cold"))
		if err != nil || tkCold.Allowed() {
			t.Fatalf("initial cold request: err=%v allowed=%v", err, tkCold.Allowed())
		}
		tkAlt := mustAdmit(t, g, altReq("init-alt"))
		if err := tkAlt.Release(t.Context()); err != nil {
			t.Fatal(err)
		}
		flush(t, g)
		synctest.Wait()

		// Flip server policy so "cold" is now allowed, and capture initial alt set refresh time.
		f.set(func(f *fakeViews) {
			delete(f.refuseResource, "cold")
		})
		c := g.g.customer(customer)
		c.mu.Lock()
		altInitialRefresh := c.sets[attrsKey(altReq("x"))].lastRefresh
		c.mu.Unlock()

		// Keep "hot" refreshing the shared (customer, USD) view every 100ms
		// (< warmRefreshInterval = 250ms) so v.lastRefresh is ALWAYS fresh.
		coldAdmitted := false
		for i := range 20 {
			time.Sleep(100 * time.Millisecond)
			tk := mustAdmit(t, g, hotReq(fmt.Sprintf("hot-%d", i)))
			if err := tk.Capture(t.Context(), new(capture(1))); err != nil {
				t.Fatal(err)
			}
			flush(t, g)

			// Probe sibling attrs ("cold" policy refusal and "alt" event type).
			tkC, err := g.Admit(t.Context(), coldReq(fmt.Sprintf("cold-%d", i)))
			if err != nil {
				t.Fatal(err)
			}
			if tkC.Allowed() {
				coldAdmitted = true
				_ = tkC.Release(t.Context())
			}
			tkA := mustAdmit(t, g, altReq(fmt.Sprintf("alt-%d", i)))
			_ = tkA.Release(t.Context())
		}
		flush(t, g)
		synctest.Wait()

		if !coldAdmitted {
			t.Fatal("sibling refused attrs2 never refreshed to observe server policy update while attrs1 kept v.lastRefresh fresh")
		}
		c.mu.Lock()
		altAfterRefresh := c.sets[attrsKey(altReq("x"))].lastRefresh
		altPricingRefresh := c.prices[priceKey{"USD", "alt"}].lastRefresh
		c.mu.Unlock()
		if !altAfterRefresh.After(altInitialRefresh) {
			t.Fatalf("sibling alt AllowanceSet was starved of refresh: initial=%v after=%v", altInitialRefresh, altAfterRefresh)
		}
		if !altPricingRefresh.After(altInitialRefresh) {
			t.Fatalf("sibling alt pricing was starved of refresh: initial=%v after=%v", altInitialRefresh, altPricingRefresh)
		}
	})
}

func TestGateHardCapEvictionBacksOffWhenViewsAreBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGateState(nil, nil)
		now := time.Now()
		g.evicted = now.Add(-10 * time.Second)

		total := evictHardCap + 200
		views := make([]*custView, 0, total)
		g.amu.Lock()
		for i := range total {
			id := billing.CustomerID(uuid.New())
			c := g.customerAmuLocked(id)
			c.mu.Lock()
			v := c.view(viewKey{id, "USD"})
			v.used = now.Add(-time.Minute + time.Duration(i)*time.Microsecond)
			v.tickets = 1
			views = append(views, v)
			c.mu.Unlock()
			g.views.Add(1)
		}
		g.amu.Unlock()

		emptySync := func() {
			g.swap(billing.SyncUsageParams{}, nil, &billing.SyncUsageResult{}, nil, time.Now())
		}

		// First swap hits evictHardCap and runs one sweep, dropping 0 views and arming backoff.
		emptySync()
		firstEvict := g.evicted
		if got := g.views.Load(); got != int64(total) {
			t.Fatalf("busy views dropped: got %d, want %d", got, total)
		}
		if g.hardCapBackoffUntil.IsZero() {
			t.Fatal("hardCapBackoffUntil was not armed after futile hard-cap sweep")
		}

		// Consecutive swaps within evictMinInterval must NOT re-run full hard-cap scans.
		for range 3 {
			time.Sleep(time.Second)
			emptySync()
			if !g.evicted.Equal(firstEvict) {
				t.Fatalf("hard-cap eviction re-ran during backoff: first=%v now=%v", firstEvict, g.evicted)
			}
		}

		// Once evictMinInterval passes, one sweep runs again.
		time.Sleep(evictMinInterval)
		emptySync()
		secondEvict := g.evicted
		if !secondEvict.After(firstEvict) {
			t.Fatalf("hard-cap eviction did not resume after backoff: first=%v second=%v", firstEvict, secondEvict)
		}

		// Release tickets; after backoff, sweep shrinks down to evictLowWater and clears backoff.
		for _, v := range views {
			v.mu.Lock()
			v.tickets = 0
			v.mu.Unlock()
		}
		time.Sleep(evictMinInterval)
		emptySync()
		if got := g.views.Load(); got != evictLowWater {
			t.Fatalf("views after releasing tickets = %d, want %d", got, evictLowWater)
		}
		if !g.hardCapBackoffUntil.IsZero() {
			t.Fatalf("hardCapBackoffUntil = %v, want zero once below evictHardCap", g.hardCapBackoffUntil)
		}
	})
}

type strictAllowanceBackend struct {
	fakeViews
	res *billing.Reservation
}

func (b *strictAllowanceBackend) CreateReservation(context.Context, billing.AdmitParams) (*billing.Reservation, error) {
	return b.res, nil
}

func TestStrictTicketAllowances(t *testing.T) {
	resetAt := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	backend := &strictAllowanceBackend{
		res: &billing.Reservation{
			ID: billing.ReservationID(uuid.Must(uuid.NewV7())),
			Allowances: []billing.CustomerAllowance{{
				Allowance: "weekly_votes",
				Remaining: catalog.Decimal("9"),
				ResetsAt:  &resetAt,
			}},
		},
	}
	g := New(backend, nil)
	t.Cleanup(func() { _ = g.Close(context.Background()) })

	ticket, err := g.Admit(context.Background(), billing.AdmitParams{
		CustomerID: billing.CustomerID(uuid.Must(uuid.NewV7())),
		RequestID:  "req-strict-allowances-1",
		Strict:     true,
		Usage:      &billing.UsageEstimate{EventType: "vote"},
	})
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	if !ticket.Allowed() {
		t.Fatalf("expected admitted ticket, got refusal %+v", ticket.Refusal())
	}
	got := ticket.Allowances()
	if len(got) != 1 || got[0].Allowance != "weekly_votes" || got[0].Remaining != "9" || got[0].ResetsAt == nil || !got[0].ResetsAt.Equal(resetAt) {
		t.Fatalf("unexpected ticket allowances: %+v", got)
	}
	// Mutating the returned slice must not mutate the ticket's stored copy.
	got[0].Allowance = "mutated"
	if again := ticket.Allowances(); again[0].Allowance != "weekly_votes" {
		t.Fatalf("ticket allowances were not cloned: %+v", again)
	}
}
