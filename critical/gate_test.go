//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/stretchr/testify/require"
)

// gatePlan counts work units toward a monthly and a weekly cap, plan's
// levels, each balance on a meter of its own (two never share one); usage is
// money at a host-stated price. A gateCustomer's windows outlast the
// scenario.
const gatePlan = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
  work-week: {event_type: work, value_property: units, aggregation: sum}
allowances:
  monthly: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 month"}}
  weekly: {meter: work-week, amount: "0", levels: [{entitlement: plan, amount: "60"}], usage_period: {interval: "1 week"}}
products:
  plan: {display_name: Plan, entitlements: [plan]}
  metered:
    display_name: Metered
    prices:
      work:
        kind: metered
        currency: USD
        metered:
          meter: work
          pricing: {model: dynamic}
`

// sessionPlan is tokenPlan with the customer's one-minute window, the
// shortest, a counter, which the server's clock passes within one test.
const sessionPlan = `schema_version: 1
meters:
  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
  week-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
allowances:
  session: {meter: input-tokens, amount: "0", levels: [{entitlement: pro, amount: "1000"}], usage_period: {interval: "1 minute"}, overrun: admit_while_positive}
  weekly: {meter: week-tokens, amount: "0", levels: [{entitlement: pro, amount: "1500"}], usage_period: {interval: "1 week"}, overrun: admit_while_positive}
products:
  pro: {display_name: Pro, entitlements: [pro]}
  chat:
    display_name: Chat
    prices:
      input-tokens:
        kind: metered
        currency: USD
        metered:
          meter: input-tokens
          pricing: {model: dynamic}
`

// tickPlan counts work units toward the customer's one-minute windows: a
// counter, whose view names the next window.
const tickPlan = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
allowances:
  tick: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "5"}], usage_period: {interval: "1 minute"}}
products:
  plan: {display_name: Plan, entitlements: [plan]}
  metered:
    display_name: Metered
    prices:
      work:
        kind: metered
        currency: USD
        metered:
          meter: work
          pricing: {model: dynamic}
`

// gateWire is a remote gate's transport to OpenRails: it counts stream
// syncs, can be cut, can lose a sync's reply after the server answered, and
// can watch each sync with its reply and the reply's length (watch answers
// whether to lose that sync's reply).
type gateWire struct {
	http.RoundTripper
	syncs     atomic.Int64
	down      atomic.Bool
	dropReply atomic.Int64
	watch     func(billing.SyncUsageParams, *billing.SyncUsageResult, int) bool
	hold      atomic.Pointer[syncHold]
}

// syncHold keeps one sync in flight: held closes once it is, and it goes on
// once released, unreachable if OpenRails was when it was held.
type syncHold struct {
	held, release chan struct{}
	once          sync.Once
}

// holdSync holds the wire's next sync until the hold is freed, at the latest
// as the test ends.
func (w *gateWire) holdSync(t *testing.T) *syncHold {
	h := &syncHold{held: make(chan struct{}), release: make(chan struct{})}
	w.hold.Store(h)
	t.Cleanup(h.free)
	return h
}

func (h *syncHold) free() { h.once.Do(func() { close(h.release) }) }

func (h *syncHold) wait(t *testing.T) {
	t.Helper()
	select {
	case <-h.held:
	case <-time.After(10 * time.Second):
		t.Fatal("no sync was sent")
	}
}

func (w *gateWire) RoundTrip(r *http.Request) (*http.Response, error) {
	var h *syncHold
	if r.URL.Path == "/v1/usage/sync" {
		h = w.hold.Swap(nil)
	}
	down := w.down.Load()
	if h != nil {
		close(h.held)
		select {
		case <-h.release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	if down {
		return nil, errors.New("critical fixture cannot reach OpenRails")
	}
	if r.URL.Path != "/v1/usage/sync" {
		return w.RoundTripper.RoundTrip(r)
	}
	w.syncs.Add(1)
	var params billing.SyncUsageParams
	if w.watch != nil {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		if err := json.Unmarshal(body, &params); err != nil {
			return nil, err
		}
	}
	resp, err := w.RoundTripper.RoundTrip(r)
	if err != nil {
		return resp, err
	}
	lose := false
	if w.watch != nil && resp.StatusCode == http.StatusOK {
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		var out billing.SyncUsageResult
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, err
		}
		lose = w.watch(params, &out, len(body))
	}
	if lose || w.dropReply.Load() > 0 {
		if !lose {
			w.dropReply.Add(-1)
		}
		_ = resp.Body.Close()
		return nil, errors.New("critical fixture lost the sync's reply")
	}
	return resp, err
}

func gateRemote(t *testing.T, a *authorityWorld) (*openrails.Client, *gateWire) {
	t.Helper()
	wire := &gateWire{RoundTripper: http.DefaultTransport}
	remote, err := openrails.NewRemote(a.server.URL, openrails.RemoteOptions{
		HTTPClient:  &http.Client{Transport: wire, Timeout: 10 * time.Second},
		Credentials: map[billing.MerchantID]openrails.RemoteCredential{a.alpha.MerchantID(): {APIKey: a.alphaKey.Secret}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, remote.Close(context.Background())) })
	client, err := remote.Merchant(a.alpha.MerchantID())
	require.NoError(t, err)
	return client, wire
}

func newGate(t *testing.T, client *openrails.Client, cfg openrails.GateDeps) *openrails.Gate {
	t.Helper()
	g, err := openrails.NewGate(client, cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = g.Close(ctx)
	})
	return g
}

func gateWork(customer billing.CustomerID, id string, units int64) billing.AdmitParams {
	return billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), Currency: "USD",
		Usage: &billing.UsageEstimate{EventType: "work", Properties: billing.UsageProperties{"units": units}, Amount: ptr(decUSD(0))}}
}

func workUsage(units int64) billing.CaptureUsage {
	return billing.CaptureUsage{Properties: billing.UsageProperties{"units": units}}
}

func gateAdmit(t *testing.T, g *openrails.Gate, p billing.AdmitParams) *openrails.Ticket {
	t.Helper()
	ticket, err := g.Admit(t.Context(), p)
	require.NoError(t, err)
	require.True(t, ticket.Allowed(), "%s refused: %+v", p.RequestID, ticket.Refusal())
	return ticket
}

func gateFlush(t *testing.T, g *openrails.Gate) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	require.NoError(t, g.Flush(ctx))
}

// gateCustomer is a customer holding plan whose gatePlan windows last an
// hour past the world's now.
func gateCustomer(t *testing.T, a *authorityWorld) billing.CustomerID {
	t.Helper()
	customer := clearCustomer(t, a.clock.Now(), time.Hour, "1 week", "1 month")
	grantAllowanceProduct(t, a.alpha, customer, "plan", 48)
	return customer
}

// clearCustomer is a new customer whose window of each interval holding at
// lasts at least room more, so a scenario shorter than room crosses none of
// its resets.
func clearCustomer(t testing.TB, at time.Time, room time.Duration, intervals ...string) billing.CustomerID {
	t.Helper()
	for {
		customer, clear := billing.CustomerID(uuid.New()), true
		for _, interval := range intervals {
			if _, end := customerWindow(t, customer, interval, at); end.Sub(at) < room {
				clear = false
			}
		}
		if clear {
			return customer
		}
	}
}

// memOutbox is the host's durable store, as a map that outlives its gates.
type memOutbox struct {
	mu    sync.Mutex
	items map[billing.UsageEventRef]billing.OutboxItem
}

func (o *memOutbox) Put(_ context.Context, items []billing.OutboxItem) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, it := range items {
		o.items[it.Ref()] = it
	}
	return nil
}

func (o *memOutbox) Pending(context.Context) ([]billing.OutboxItem, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]billing.OutboxItem, 0, len(o.items))
	for _, it := range o.items {
		out = append(out, it)
	}
	return out, nil
}

func (o *memOutbox) Ack(_ context.Context, refs []billing.UsageEventRef) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, r := range refs {
		delete(o.items, r)
	}
	return nil
}

func (o *memOutbox) len() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.items)
}

// computeWork is one compute request of units (usageMeter).
func computeWork(customer billing.CustomerID, id string, units int64) billing.AdmitParams {
	return billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), Currency: "USD",
		Usage: &billing.UsageEstimate{EventType: "compute", Properties: billing.UsageProperties{"units": units}}}
}

func TestGate(t *testing.T) {
	t.Run("OR-J23-S19/remote-and-embedded-gates-decide-warm-without-openrails", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, gatePlan)
		remoteClient, wire := gateRemote(t, a)
		for name, client := range map[string]*openrails.Client{"embedded": a.alpha, "remote": remoteClient} {
			customer := gateCustomer(t, a)
			g := newGate(t, client, openrails.GateDeps{})
			gateAdmit(t, g, gateWork(customer, name+"-cold", 2)).Release(t.Context())
			for i := range 5 {
				_, err := admitCaptured(t.Context(), g, gateWork(customer, fmt.Sprintf("%s-%d", name, i), 1))
				require.NoError(t, err)
			}
			gateFlush(t, g)
			require.EqualValues(t, 5*catalog.Unit, parseQty(t, customerAllowance(t, a.alpha, customer, "weekly").Used), "%s: each consumed unit settles once", name)
		}

		customer := gateCustomer(t, a)
		g := newGate(t, remoteClient, openrails.GateDeps{})
		gateAdmit(t, g, gateWork(customer, "warm-up", 1)).Release(t.Context())
		wire.down.Store(true)
		const warm = 200
		started := time.Now()
		for i := range warm {
			ticket, err := g.Admit(t.Context(), gateWork(customer, fmt.Sprintf("warm-%d", i), 1))
			require.NoError(t, err, "a warm decision needs no I/O")
			require.True(t, ticket.Allowed())
			require.NoError(t, ticket.Release(t.Context()))
		}
		t.Logf("%d warm decisions with OpenRails unreachable, mean %s", warm, time.Since(started)/warm)
		// Once its sync fails the gate decides on its view within its share.
		time.Sleep(1500 * time.Millisecond)
		ticket, err := g.Admit(t.Context(), gateWork(customer, "offline", 1))
		require.NoError(t, err)
		require.True(t, ticket.Allowed(), "a view keeps deciding while OpenRails is unreachable")
		_, err = g.Admit(t.Context(), gateWork(gateCustomer(t, a), "cold", 1))
		require.ErrorIs(t, err, openrails.ErrUnavailable, "a cold customer needs OpenRails")
		wire.down.Store(false)
	})

	t.Run("OR-J23-S20/racing-requests-on-two-allowances-never-take-more-than-either-allowance", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, gatePlan)
		customer := gateCustomer(t, a)
		g := newGate(t, a.alpha, openrails.GateDeps{})
		var mu sync.Mutex
		admitted := int64(0)
		var wg sync.WaitGroup
		for w := range 12 {
			wg.Go(func() {
				for i := range 8 {
					units := int64(1 + (w+i)%3)
					ticket, err := g.Admit(t.Context(), gateWork(customer, fmt.Sprintf("race-%d-%d", w, i), units))
					if err != nil {
						t.Errorf("admit: %v", err)
						return
					}
					if !ticket.Allowed() {
						if r := ticket.Refusal(); r.DenyCode != billing.DenyAllowanceExhausted || r.Allowance == nil || *r.Allowance != "weekly" {
							t.Errorf("refusal %+v, want weekly allowance_exhausted", r)
						}
						continue
					}
					mu.Lock()
					admitted += units
					mu.Unlock()
					if err := ticket.Capture(t.Context(), new(workUsage(units))); err != nil {
						t.Errorf("capture: %v", err)
					}
				}
			})
		}
		wg.Wait()
		gateFlush(t, g)
		weekly, monthly := customerAllowance(t, a.alpha, customer, "weekly"), customerAllowance(t, a.alpha, customer, "monthly")
		require.Equal(t, admitted*catalog.Unit, parseQty(t, weekly.Used))
		require.Equal(t, admitted*catalog.Unit, parseQty(t, monthly.Used))
		require.LessOrEqual(t, parseQty(t, weekly.Used), parseQty(t, weekly.Capacity), "one gate never admits past the weekly cap")

		// Eighty of a hundred taken and thirty captured leaves seventy.
		other := gateCustomer(t, a)
		setProductQuotaCapacity(t, a.alpha, "weekly", 100)
		eighty := gateAdmit(t, g, gateWork(other, "eighty", 80))
		require.NoError(t, eighty.Capture(t.Context(), new(workUsage(30))))
		gateFlush(t, g)
		gateAdmit(t, g, gateWork(other, "seventy", 70))
		refused, err := g.Admit(t.Context(), gateWork(other, "one-more", 1))
		require.NoError(t, err)
		require.False(t, refused.Allowed())
		require.Equal(t, billing.DenyAllowanceExhausted, refused.Refusal().DenyCode)
		gateFlush(t, g)
		require.EqualValues(t, 30*catalog.Unit, parseQty(t, customerAllowance(t, a.alpha, other, "weekly").Used))
	})

	t.Run("OR-J23-S21/restarts-and-lost-replies-converge-once", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, gatePlan)
		customer := gateCustomer(t, a)

		// A lost reply is resent under the same ids and counts once.
		// The usage waits out a sync that cannot reach OpenRails, so the
		// flush's own sync carries it and loses the reply.
		client, wire := gateRemote(t, a)
		g := newGate(t, client, openrails.GateDeps{})
		_, err := admitCaptured(t.Context(), g, gateWork(customer, "lost-0", 2))
		require.NoError(t, err)
		gateFlush(t, g)
		wire.down.Store(true)
		sent := wire.holdSync(t)
		for i := 1; i < 4; i++ {
			_, err := admitCaptured(t.Context(), g, gateWork(customer, fmt.Sprintf("lost-%d", i), 2))
			require.NoError(t, err)
		}
		sent.wait(t)
		wire.down.Store(false)
		wire.dropReply.Store(1)
		flushed := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			flushed <- g.Flush(ctx)
		}()
		time.Sleep(100 * time.Millisecond)
		sent.free()
		require.ErrorIs(t, <-flushed, openrails.ErrUnavailable)
		require.Zero(t, wire.dropReply.Load(), "the flush's sync lost its reply")
		gateFlush(t, g)
		require.EqualValues(t, 8*catalog.Unit, parseQty(t, customerAllowance(t, a.alpha, customer, "weekly").Used))

		// A process stops with unsent usage: with an outbox a new process
		// resends it against the old stream; without one it is never billed.
		outbox := &memOutbox{items: map[billing.UsageEventRef]billing.OutboxItem{}}
		durableClient, durableWire := gateRemote(t, a)
		durable := newGate(t, durableClient, openrails.GateDeps{Outbox: outbox})
		plainClient, plainWire := gateRemote(t, a)
		plain := newGate(t, plainClient, openrails.GateDeps{})
		gateAdmit(t, durable, gateWork(customer, "durable-warm", 3)).Release(t.Context())
		gateAdmit(t, plain, gateWork(customer, "plain-warm", 5)).Release(t.Context())
		gateFlush(t, durable)
		gateFlush(t, plain)
		durableWire.down.Store(true)
		plainWire.down.Store(true)
		_, err = admitCaptured(t.Context(), durable, gateWork(customer, "unsent-durable", 3))
		require.NoError(t, err)
		_, err = admitCaptured(t.Context(), plain, gateWork(customer, "unsent-plain", 5))
		require.NoError(t, err)
		for _, stopped := range []*openrails.Gate{durable, plain} {
			stop, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			require.ErrorIs(t, stopped.Close(stop), openrails.ErrUnavailable, "the stopping process cannot send its usage")
			cancel()
		}
		require.Equal(t, 1, outbox.len())
		restartedClient, _ := gateRemote(t, a)
		restarted := newGate(t, restartedClient, openrails.GateDeps{Outbox: outbox})
		eventually(t, func() bool { return outbox.len() == 0 }, 10*time.Second, 50*time.Millisecond, "the restarted process resends and acknowledges")
		require.EqualValues(t, 11*catalog.Unit, parseQty(t, customerAllowance(t, a.alpha, customer, "weekly").Used), "the outbox's 3 units settle once; the 5 without one never")

		// The stopped processes' streams lapse: nothing they had counts.
		a.clock.Advance(allowances.StreamLifetime + time.Second)
		_, err = admitCaptured(t.Context(), restarted, gateWork(customer, "after", 1))
		require.NoError(t, err)
		gateFlush(t, restarted)
		require.EqualValues(t, 12*catalog.Unit, parseQty(t, customerAllowance(t, a.alpha, customer, "weekly").Used))
		require.NoError(t, restarted.Close(t.Context()))
		require.Zero(t, parseQty(t, customerAllowance(t, a.alpha, customer, "weekly").Held), "no stopped stream holds anything")
	})

	t.Run("OR-J23-S22/a-ticket-lives-across-syncs-and-captures-in-the-minute-it-was-admitted-in-after-it-ends", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, sessionPlan)
		// The gate reads windows by its own clock: the world's starts at it.
		a.clock.Advance(time.Since(a.clock.Now()))
		// Most of its minute ahead, and its week past the scenario.
		customer := clearCustomer(t, a.clock.Now(), 45*time.Second, "1 minute")
		for nextReset(t, a.world, customer, "1 week").Sub(a.clock.Now()) < time.Hour {
			customer = clearCustomer(t, a.clock.Now(), 45*time.Second, "1 minute")
		}
		grantAllowanceProduct(t, a.alpha, customer, "pro", 24*30)
		g := newGate(t, a.alpha, openrails.GateDeps{})
		chat := func(id string, tokens int64) billing.AdmitParams {
			return billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), Currency: "USD",
				Usage: &billing.UsageEstimate{EventType: "chat", Properties: billing.UsageProperties{"input_tokens": tokens, "model": "large"}, Amount: ptr(decUSD(0))}}
		}
		capture := func(tokens int64) billing.CaptureUsage {
			return billing.CaptureUsage{Properties: billing.UsageProperties{"input_tokens": tokens, "model": "large"}}
		}

		long := gateAdmit(t, g, chat("long", 100))
		time.Sleep(2500 * time.Millisecond)
		require.NoError(t, long.Capture(t.Context(), new(capture(200))), "a ticket outlives many syncs with no deadline")
		gateFlush(t, g)
		require.EqualValues(t, 200*catalog.Unit, parseQty(t, customerAllowance(t, a.alpha, customer, "session").Used))

		// The customer's minute ends before the capture settles: it counts in
		// the minute it was admitted in, and the next starts empty.
		late := gateAdmit(t, g, chat("late", 100))
		admitted, _ := customerWindow(t, customer, "1 minute", a.clock.Now())
		a.clock.Advance(61 * time.Second)
		require.NoError(t, late.Capture(t.Context(), new(capture(100))))
		gateFlush(t, g)
		session := customerAllowance(t, a.alpha, customer, "session")
		require.True(t, session.WindowStartsAt.After(admitted), "the customer's next minute: %s", session.WindowStartsAt)
		require.Equal(t, catalog.Decimal("0"), session.Used, "the capture counts in the minute it was admitted in")
		require.EqualValues(t, 300*catalog.Unit, parseQty(t, customerAllowance(t, a.alpha, customer, "weekly").Used))
	})

	t.Run("OR-J23-S24/refusals-are-verdicts-and-openrails-down-is-unavailable", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, gatePlan)
		customer := gateCustomer(t, a)
		g := newGate(t, a.alpha, openrails.GateDeps{})
		_, err := admitCaptured(t.Context(), g, gateWork(customer, "most", 55))
		require.NoError(t, err)
		refused, err := g.Admit(t.Context(), gateWork(customer, "past", 10))
		require.NoError(t, err)
		r := refused.Refusal()
		require.NotNil(t, r)
		require.Equal(t, billing.DenyAllowanceExhausted, r.DenyCode)
		require.Equal(t, "weekly", *r.Allowance)
		require.NotNil(t, r.ResetsAt, "an exhausted limit says when it resets")
		// What still fits is decided on the gate's view.
		gateAdmit(t, g, gateWork(customer, "last", 5))

		// With OpenRails down a cold customer is ErrUnavailable.
		client, wire := gateRemote(t, a)
		down := newGate(t, client, openrails.GateDeps{})
		wire.down.Store(true)
		_, err = down.Admit(t.Context(), gateWork(gateCustomer(t, a), "down", 1))
		require.ErrorIs(t, err, openrails.ErrUnavailable)
		require.ErrorIs(t, err, billing.ErrUnreachable)
		wire.down.Store(false)
	})

	t.Run("OR-J23-S27/closing-a-gate-ends-its-usage-stream-and-releases-what-it-had", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, gatePlan)
		customer := gateCustomer(t, a)
		g := newGate(t, a.alpha, openrails.GateDeps{})
		_, err := admitCaptured(t.Context(), g, gateWork(customer, "one", 2))
		require.NoError(t, err)
		gateAdmit(t, g, gateWork(customer, "open", 3))
		gateAdmit(t, g, gateWork(customer, "near", 50))
		// The open ticket is a usage hold once a sync has passed it.
		time.Sleep(2500 * time.Millisecond)
		require.EqualValues(t, 53*catalog.Unit, parseQty(t, customerAllowance(t, a.alpha, customer, "weekly").Held), "the gate's open tickets are usage holds")
		require.NoError(t, g.Close(t.Context()))
		weekly := customerAllowance(t, a.alpha, customer, "weekly")
		require.EqualValues(t, 2*catalog.Unit, parseQty(t, weekly.Used))
		require.Zero(t, parseQty(t, weekly.Held), "a closed stream holds nothing, before it would have lapsed")
	})

	t.Run("OR-J23-S37/four-gates-racing-a-small-balance-overshoot-at-most-the-bound", func(t *testing.T) {
		a := newAuthorityWorld(t)
		walletMeter(t, a.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		fund(t, a.alpha, customer, "funded", 40_000)
		gates := make([]*openrails.Gate, 4)
		for i := range gates {
			gates[i] = newGate(t, a.alpha, openrails.GateDeps{})
		}
		// Steady traffic, ten requests a second on each gate, until the
		// balance runs out. Every request is decided on a gate's view: what
		// the others add it learns from the views, so near zero they may
		// take the balance past it by what they admit before the next views.
		var admitted atomic.Int64
		var wg sync.WaitGroup
		for i, g := range gates {
			wg.Go(func() {
				refusals := 0
				for n := 0; n < 200 && refusals < 3; n++ {
					time.Sleep(100 * time.Millisecond)
					ticket, err := admitCaptured(t.Context(), g, walletWork(customer, fmt.Sprintf("race-%d-%d", i, n), 1))
					if err != nil {
						t.Errorf("consume: %v", err)
						return
					}
					if !ticket.Allowed() {
						refusals++
						continue
					}
					admitted.Add(100)
				}
			})
		}
		wg.Wait()
		for _, g := range gates {
			gateFlush(t, g)
		}
		b, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Equal(t, admitted.Load(), 40_000-parseCredits(t, b.AvailableAmount), "every admitted request settled once")
		// The bound: what the other gates admit in four sync intervals, plus
		// one request a gate.
		bound := int64(len(gates)-1)*10*4*100 + int64(len(gates))*100
		require.GreaterOrEqual(t, parseCredits(t, b.AvailableAmount), -bound, "steady traffic overshoots at most the bound")
	})

	t.Run("OR-J23-S38/two-gates-and-an-unreachable-openrails-spend-at-most-the-remaining", func(t *testing.T) {
		a := newAuthorityWorld(t)
		walletMeter(t, a.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		fund(t, a.alpha, customer, "funded", 10_000)
		type process struct {
			gate *openrails.Gate
			wire *gateWire
		}
		var processes []process
		for range 2 {
			client, wire := gateRemote(t, a)
			processes = append(processes, process{newGate(t, client, openrails.GateDeps{}), wire})
		}
		// Each gate syncs while the other is live, as active gates do.
		for round := range 2 {
			for i, p := range processes {
				_, err := admitCaptured(t.Context(), p.gate, walletWork(customer, fmt.Sprintf("warm-%d-%d", round, i), 1))
				require.NoError(t, err)
				gateFlush(t, p.gate)
			}
		}
		for _, p := range processes {
			p.wire.down.Store(true)
		}
		// Each learns at its next sync that OpenRails is unreachable.
		for i, p := range processes {
			_, err := admitCaptured(t.Context(), p.gate, walletWork(customer, fmt.Sprintf("noticed-%d", i), 1))
			require.NoError(t, err)
		}
		time.Sleep(1500 * time.Millisecond)
		offline := int64(0)
		spent := make([]int64, len(processes))
		for i, p := range processes {
			for n := range 200 {
				ticket, err := admitCaptured(t.Context(), p.gate, walletWork(customer, fmt.Sprintf("offline-%d-%d", i, n), 1))
				if errors.Is(err, openrails.ErrUnavailable) {
					break
				}
				require.NoError(t, err)
				require.True(t, ticket.Allowed())
				offline++
				spent[i]++
			}
		}
		require.Positive(t, offline, "a view keeps deciding while OpenRails is unreachable")
		// A flush resends what the outage held back: it settles once, pending
		// in the balance as each flush returns. A sync sent in the outage is
		// still in flight as OpenRails comes back and the flush begins; it
		// fails while the next is in flight, and is not the flush's failure.
		for _, p := range processes {
			sent := p.wire.holdSync(t)
			sent.wait(t)
			p.wire.down.Store(false)
			flushed := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				flushed <- p.gate.Flush(ctx)
			}()
			time.Sleep(100 * time.Millisecond)
			next := p.wire.holdSync(t)
			sent.free()
			next.wait(t)
			time.Sleep(100 * time.Millisecond)
			next.free()
			require.NoError(t, <-flushed, "a flush begun after OpenRails came back")
			b, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: walletUnit})
			require.NoError(t, err)
			require.GreaterOrEqual(t, parseCredits(t, b.AvailableAmount), int64(0), "the two gates together spent at most what was left, each its share: %v units", spent)
		}
	})

	t.Run("OR-J23-S40/an-idle-gate-stops-syncing-and-decides-one-request-on-its-stale-view", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, gatePlan)
		customer := gateCustomer(t, a)
		client, wire := gateRemote(t, a)
		g := newGate(t, client, openrails.GateDeps{})
		_, err := admitCaptured(t.Context(), g, gateWork(customer, "one", 1))
		require.NoError(t, err)
		gateFlush(t, g)
		time.Sleep(2500 * time.Millisecond)
		quiet := wire.syncs.Load()
		time.Sleep(3 * time.Second)
		require.Equal(t, quiet, wire.syncs.Load(), "an idle gate stops syncing")
		// Its stream lapses: another stream's sync no longer counts it.
		a.clock.Advance(allowances.StreamLifetime + time.Second)
		out := syncUsage(t, a.alpha, billing.SyncUsageParams{SessionID: newStream()})
		require.Equal(t, 1, out.Gates)
		// Its stale view decides one request with no sync, and the next waits
		// for a sync to answer it.
		probe := gateAdmit(t, g, gateWork(customer, "probe", 1))
		require.Equal(t, quiet, wire.syncs.Load(), "the probe was decided on the stale view")
		next := gateAdmit(t, g, gateWork(customer, "next", 1))
		require.Greater(t, wire.syncs.Load(), quiet, "the next request waited for a sync")
		require.NoError(t, probe.Release(t.Context()))
		require.NoError(t, next.Release(t.Context()))
	})

	t.Run("OR-J23-S41/a-window-that-resets-between-syncs-is-decided-from-the-next-window", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, tickPlan)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, a.alpha, customer, "plan", 24)
		a.clock.Advance(time.Since(a.clock.Now()))
		// The window is filled before it ends: start early in one.
		if end := customerAllowance(t, a.alpha, customer, "tick").ResetsAt; end != nil && time.Until(*end) < 3*time.Second {
			time.Sleep(time.Until(*end) + 100*time.Millisecond)
			a.clock.Advance(time.Since(a.clock.Now()))
		}
		client, wire := gateRemote(t, a)
		g := newGate(t, client, openrails.GateDeps{})
		_, err := admitCaptured(t.Context(), g, gateWork(customer, "first", 1))
		require.NoError(t, err)
		gateFlush(t, g)
		ends := customerAllowance(t, a.alpha, customer, "tick").ResetsAt
		require.NotNil(t, ends)
		// Fill the window, then decide the first request of the next one
		// with no sync between.
		for i := range 4 {
			_, err := admitCaptured(t.Context(), g, gateWork(customer, fmt.Sprintf("fill-%d", i), 1))
			require.NoError(t, err)
		}
		gateFlush(t, g)
		time.Sleep(time.Until(*ends) + 200*time.Millisecond)
		before := wire.syncs.Load()
		next, err := g.Admit(t.Context(), gateWork(customer, "next-window", 1))
		require.NoError(t, err)
		require.True(t, next.Allowed(), "the view's next window has room: %+v", next.Refusal())
		require.Equal(t, before, wire.syncs.Load(), "decided on the view, with no sync")
		require.NoError(t, next.Capture(t.Context(), new(workUsage(1))))
		a.clock.Advance(time.Since(a.clock.Now()))
		gateFlush(t, g)
		require.EqualValues(t, catalog.Unit, parseQty(t, customerAllowance(t, a.alpha, customer, "tick").Used), "it settles in the window it was admitted in")
	})
}

// walletWork is computeWork in walletUnit.
func walletWork(customer billing.CustomerID, id string, units int64) billing.AdmitParams {
	p := computeWork(customer, id, units)
	p.Currency = walletUnit
	return p
}
