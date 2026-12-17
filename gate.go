package openrails

import (
	"context"
	"errors"
	"fmt"

	"github.com/open-rails/openrails/billing"
	internalgate "github.com/open-rails/openrails/internal/gate"
)

// Gate admits requests against a merchant's usage allowances in the host's
// process. Each sync answers views: where each customer the gate serves
// stands on its allowances, which reserve nothing. Every decision takes the
// request's cost from the view, less what the gate itself holds (open
// tickets and unsettled usage), with no I/O; nothing is decided on the
// server. What a gate holds across a sync, on the balance and every allowance
// alike, reaches other gates' views as its usage holds, so a long job's
// estimate is off what they may admit while it runs. Overshoot is bounded by
// what other gates admit within about four syncs, plus one request per gate
// and usage above its estimate. While OpenRails is unreachable the
// gate keeps deciding on its views, spending at most its share of each. The
// gate syncs while it is active, carrying the usage its tickets captured,
// which the server prices exactly. It works over the remote Client and the
// embedded engine's alike. Use one gate per merchant handle and process.
type Gate struct {
	inner *internalgate.Gate
}

// GateDeps is what a Gate keeps beyond its process. Nothing tunes timing,
// sizes or tolerance: those follow from traffic.
type GateDeps struct {
	// Outbox keeps captured usage durably until OpenRails settles it, so a
	// restarted process resends it; without it a crash loses unsent usage,
	// which is never billed.
	Outbox UsageOutbox
}

// UsageOutbox stores a gate's captured usage events until OpenRails has
// taken them. It must be safe for concurrent use.
//
// Each item's event has its id before Put, so a resend sends the same id.
// Put stores all of its items or none: an error means it stored nothing. A
// Capture or Record whose Put fails fails, and its usage is never billed; an
// outbox that stored an item and still returned an error resends it under
// the same id, counted once. Pending is read when a gate starts and resent
// on the original streams. Ack follows the sync that took them.
type UsageOutbox interface {
	Put(ctx context.Context, items []billing.OutboxItem) error
	Pending(ctx context.Context) ([]billing.OutboxItem, error)
	Ack(ctx context.Context, events []billing.UsageEventRef) error
}

// ErrUnavailable is a decision the gate could not make because OpenRails
// could not be reached and no view (or the gate's share of it) covered it.
// It is also billing.ErrUnreachable.
var ErrUnavailable = fmt.Errorf("openrails: gate: OpenRails is unavailable: %w", billing.ErrUnreachable)

type unavailableErr struct{ err error }

func (e unavailableErr) Error() string   { return e.err.Error() }
func (e unavailableErr) Unwrap() []error { return []error{ErrUnavailable, e.err} }

func wrapGateErr(err error) error {
	if errors.Is(err, internalgate.ErrUnavailable) && !errors.Is(err, ErrUnavailable) {
		return unavailableErr{err: err}
	}
	return err
}

type gateBackend struct{ c *Client }

func (b gateBackend) SyncUsage(ctx context.Context, params billing.SyncUsageParams) (*billing.SyncUsageResult, error) {
	return b.c.syncUsage(ctx, params)
}

func (b gateBackend) CustomerAllowances(ctx context.Context, customer billing.CustomerID) (billing.ListPage[billing.CustomerAllowance], error) {
	return b.c.customerAllowances(ctx, customer)
}

func (b gateBackend) CreateReservation(ctx context.Context, params billing.AdmitParams) (*billing.Reservation, error) {
	return b.c.consume(ctx, params)
}

func (b gateBackend) ReverseReservation(ctx context.Context, id billing.ReservationID) (*billing.Reservation, error) {
	return b.c.reverseConsumption(ctx, id)
}

// NewGate starts a gate over c, a remote or embedded merchant handle acting
// as itself: a gate serves every request, so a handle made with ActingFor is
// refused. Its stream is created on the first sync. Without the event store
// (Deps.ClickHouse) the first sync's event_store_required fails every Admit
// but a Strict one.
func NewGate(c *Client, deps GateDeps) (*Gate, error) {
	switch {
	case c == nil:
		return nil, fmt.Errorf("openrails: NewGate needs a merchant handle")
	case c.transport != nil && c.transport.HasInvoker():
		return nil, fmt.Errorf("openrails: NewGate needs the merchant's own handle, not one made with ActingFor")
	case c.transport != nil && c.transport.InTx():
		return nil, fmt.Errorf("openrails: NewGate needs the merchant's own handle, not one made with WithTx")
	}
	return &Gate{inner: internalgate.New(gateBackend{c: c}, deps.Outbox)}, nil
}

// Admit decides one request: on the gate's view with no I/O, or with
// p.Strict on OpenRails, exactly (billing.AdmitParams.Strict). A refusal is a
// verdict (Ticket.Refusal), not an error: allowance_exhausted names the allowance and
// when it resets, and money refusals keep their deny codes. The error is for
// bad input, ctx, usage_not_priced (no rate card prices the request's
// usage), meter_priced (a Strict request's), or ErrUnavailable. A ticket
// lives while the gate does.
func (g *Gate) Admit(ctx context.Context, p billing.AdmitParams) (*Ticket, error) {
	t := new(Ticket)
	if err := g.inner.AdmitInto(ctx, p, &t.inner); err != nil {
		return nil, wrapGateErr(err)
	}
	return t, nil
}

// Record reports a usage event no ticket admitted, sent on the next sync. It
// counts toward the customer's allowances and is billed as the server prices
// it. An event with no id is given a UUIDv7 and one with no timestamp is
// dated now, before it is queued, so every resend of it is the same event.
// Every Record that returns nil posts once; one that returns an error stored
// nothing, and a retry under the same id posts once.
func (g *Gate) Record(ctx context.Context, e billing.UsageEvent) error {
	return wrapGateErr(g.inner.Record(ctx, e))
}

// Allowances is where the customer stands on each allowance, for display: its
// views' lines with what the gate holds added, or a read when the gate has
// no view of it. It never adds spendable capacity.
func (g *Gate) Allowances(ctx context.Context, customer billing.CustomerID) ([]billing.CustomerAllowance, error) {
	lines, err := g.inner.Allowances(ctx, customer)
	return lines, wrapGateErr(err)
}

// Flush syncs now and returns once every usage event captured before the
// call is taken (and acked in the Outbox), or with ErrUnavailable, the sync's
// refusal or ctx's error; under a ctx with no deadline it gives up after a
// bound with ErrUnavailable. It returns the errors of events OpenRails
// refused since the last Flush; those posted nothing.
func (g *Gate) Flush(ctx context.Context) error {
	return wrapGateErr(g.inner.Flush(ctx))
}

// Close sends pending usage and ends the gate's stream
// (SyncUsageParams.Close), which clears its usage holds, then stops syncing, within ctx (or a bound when ctx has
// no deadline). A sync that cannot reach OpenRails is retried until then;
// usage still unsent at the end is named in the error, and without an Outbox
// it is lost when the process exits. Close after the gate's tickets are
// captured or released: a ticket captured after Close is refused.
func (g *Gate) Close(ctx context.Context) error {
	return wrapGateErr(g.inner.Close(ctx))
}

// Ticket is one decision of a gate. An allowed ticket is captured with the
// request's usage or released; one that is neither stays open while the gate
// lives.
type Ticket struct {
	inner internalgate.Ticket
}

// Allowed reports whether the request was admitted.
func (t *Ticket) Allowed() bool {
	if t == nil {
		return false
	}
	return t.inner.Allowed()
}

// Refusal is why the request was refused, nil when it was admitted.
func (t *Ticket) Refusal() *billing.Refusal {
	if t == nil {
		return nil
	}
	return t.inner.Refusal()
}

// Allowances is the customer's post-consume standing on the allowances a Strict
// admission checked, including remaining units and reset time; nil for
// non-Strict tickets.
func (t *Ticket) Allowances() []billing.CustomerAllowance {
	if t == nil {
		return nil
	}
	return t.inner.Allowances()
}

// Capture reports the request's usage event, sent on the next sync (with an
// Outbox, stored before Capture returns); nil captures the usage it was
// admitted with. Its event type is the admitted one, its source defaults to
// "admit" and its id to the request id, so a capture sent again, by any path,
// counts once. A dynamic card charges the request's stated amount. A Strict ticket already took its units: Capture
// confirms it. A capture that fails leaves the ticket open, to capture again
// or release.
func (t *Ticket) Capture(ctx context.Context, usage *billing.CaptureUsage) error {
	if t == nil {
		return wrapGateErr((*internalgate.Ticket)(nil).Capture(ctx, usage))
	}
	return wrapGateErr(t.inner.Capture(ctx, usage))
}

// Release gives the request's take back when its work failed: a Strict
// ticket's consumption is reversed on OpenRails. It is a no-op once captured
// or released.
func (t *Ticket) Release(ctx context.Context) error {
	if t == nil {
		return nil
	}
	return wrapGateErr(t.inner.Release(ctx))
}
