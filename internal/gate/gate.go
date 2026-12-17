// Package gate implements local usage-allowance admission, view syncing,
// pricing bounds, and ticket accounting without server or database
// dependencies.
package gate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/metering"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Backend is the minimal merchant surface a Gate calls on OpenRails.
type Backend interface {
	SyncUsage(ctx context.Context, params billing.SyncUsageParams) (*billing.SyncUsageResult, error)
	CustomerAllowances(ctx context.Context, customer billing.CustomerID) (billing.ListPage[billing.CustomerAllowance], error)
	CreateReservation(ctx context.Context, params billing.AdmitParams) (*billing.Reservation, error)
	ReverseReservation(ctx context.Context, id billing.ReservationID) (*billing.Reservation, error)
}

// Outbox stores a gate's captured usage events until OpenRails has taken them.
type Outbox interface {
	Put(ctx context.Context, items []billing.OutboxItem) error
	Pending(ctx context.Context) ([]billing.OutboxItem, error)
	Ack(ctx context.Context, events []billing.UsageEventRef) error
}

// ErrUnavailable is a decision the gate could not make because OpenRails
// could not be reached and no view (or the gate's share of it) covered it.
// It is also billing.ErrUnreachable.
var ErrUnavailable = fmt.Errorf("openrails: gate: OpenRails is unavailable: %w", billing.ErrUnreachable)

// errGateClosed is a call on a closed gate.
var errGateClosed = errors.New("openrails: gate: closed")

// newStreamID is a gate's session id: a UUIDv7, as the server requires.
func newStreamID() billing.GateSessionID { return billing.GateSessionID(uuid.Must(uuid.NewV7())) }

// Gate admits requests against a merchant's usage allowances in the host's
// process.
type Gate struct {
	b Backend
	g *gateState

	closed atomic.Bool
	// noStore is the server's event_store_required: every later Admit fails
	// with it.
	noStore atomic.Pointer[error]
}

// New starts a gate over backend and optional outbox.
func New(backend Backend, outbox Outbox) *Gate {
	g := &Gate{b: backend, g: newGateState(backend, outbox)}
	if outbox != nil {
		// A restarted process resends its outbox at once.
		g.g.ensureStarted()
	}
	return g
}

// keepNoStore keeps err when it is event_store_required, and returns it.
func (g *Gate) keepNoStore(err error) error {
	if errors.Is(err, billing.ErrEventStoreRequired) {
		g.noStore.CompareAndSwap(nil, &err)
	}
	return err
}

// keptNoStore is the event_store_required a sync answered, or nil.
func (g *Gate) keptNoStore() error {
	if err := g.noStore.Load(); err != nil {
		return *err
	}
	return nil
}

func (g *Gate) isClosed() bool { return g.closed.Load() }

// Admit decides one request and returns a newly allocated Ticket.
func (g *Gate) Admit(ctx context.Context, p billing.AdmitParams) (*Ticket, error) {
	t := new(Ticket)
	if err := g.AdmitInto(ctx, p, t); err != nil {
		return nil, err
	}
	return t, nil
}

// AdmitInto decides one request and initializes dst in place so callers
// wrapping Ticket by value incur no extra heap allocation.
func (g *Gate) AdmitInto(ctx context.Context, p billing.AdmitParams, dst *Ticket) error {
	if g.isClosed() {
		return errGateClosed
	}
	if p.Strict {
		return g.admitStrictInto(ctx, p, dst)
	}
	if err := g.keptNoStore(); err != nil {
		return err
	}
	if err := normalizeGateAdmit(&p); err != nil {
		return err
	}
	return g.keepNoStore(g.g.admitInto(ctx, g, p, dst))
}

// admitStrictInto decides p on OpenRails in one round trip, replayed by its
// request id.
func (g *Gate) admitStrictInto(ctx context.Context, p billing.AdmitParams, dst *Ticket) error {
	p.RequestID = strings.TrimSpace(p.RequestID)
	if p.RequestID == "" || len(p.RequestID) > 255 {
		return invalidParam("request_id", "request_id must contain 1 to 255 bytes")
	}
	out, err := g.b.CreateReservation(ctx, p)
	if err != nil {
		return err
	}
	if out.ReversedAt != nil {
		return &billing.StatusError{Status: http.StatusConflict, ErrorDetails: billing.ErrorDetails{Type: billing.ErrorTypeInvalidRequest, Code: billing.CodeResourceConflict,
			Message: "this request's consumption was reversed: admit a retry under a new request id"}}
	}
	*dst = Ticket{gate: g, params: p, consumption: out.ID, allowances: slices.Clone(out.Allowances)}
	if out.Refusal != nil {
		refusal := *out.Refusal
		dst.refusal = &refusal
	}
	return nil
}

// Record reports a usage event no ticket admitted, sent on the next sync.
func (g *Gate) Record(ctx context.Context, e billing.UsageEvent) error {
	if g.isClosed() {
		return errGateClosed
	}
	event, err := recordEvent(e)
	if err != nil {
		return err
	}
	return g.g.record(ctx, event)
}

// Allowances is where the customer stands on each allowance, for display.
func (g *Gate) Allowances(ctx context.Context, customer billing.CustomerID) ([]billing.CustomerAllowance, error) {
	if customer.IsZero() {
		return nil, invalidParam("customer_id", "customer_id is required")
	}
	return g.g.allowances(ctx, customer)
}

// Flush syncs now and returns once every usage event captured before the call
// is taken (and acked in the Outbox).
func (g *Gate) Flush(ctx context.Context) error {
	return g.g.flush(ctx, false)
}

// Close sends pending usage and ends the gate's stream, then stops syncing.
func (g *Gate) Close(ctx context.Context) error {
	if !g.closed.CompareAndSwap(false, true) {
		return nil
	}
	ctx, cancel := boundContext(ctx)
	defer cancel()
	return g.g.close(ctx)
}

// boundContext bounds a ctx that has no deadline by gateFlushBound.
func boundContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeoutCause(ctx, gateFlushBound, unavailable(errors.New("usage did not settle within the gate's bound")))
}

// waitErr is why a wait under ctx ended: the bound's ErrUnavailable, or
// ctx's own error.
func waitErr(ctx context.Context) error {
	if cause := context.Cause(ctx); errors.Is(cause, ErrUnavailable) {
		return cause
	}
	return ctx.Err()
}

// Ticket is one decision of a gate. An allowed ticket is captured with the
// request's usage or released; one that is neither stays open while the gate
// lives.
type Ticket struct {
	gate    *Gate
	params  billing.AdmitParams
	refusal *billing.Refusal
	// consumption is what a Strict ticket took; zero when it took nothing.
	consumption billing.ReservationID
	// allowances is the post-consume standing returned by a Strict admission.
	allowances []billing.CustomerAllowance

	mu    sync.Mutex
	state ticketState

	// view and takes are what the decision took of the gate's view.
	view       *custView
	takes      []take
	spendRates map[string]float64
	admittedAt time.Time
	// build is the gate's sync count when the ticket was held open: it is
	// reported as a usage hold once a sync built after it has passed. shard
	// keeps it open.
	build int64
	shard *admitShard
}

type ticketState uint8

const (
	ticketOpen ticketState = iota
	ticketCaptured
	ticketReleased
)

// Allowed reports whether the request was admitted.
func (t *Ticket) Allowed() bool { return t != nil && t.refusal == nil }

// Refusal is why the request was refused, nil when it was admitted.
func (t *Ticket) Refusal() *billing.Refusal {
	if t == nil || t.refusal == nil {
		return nil
	}
	out := *t.refusal
	return &out
}

// Allowances is the customer's post-consume standing on the allowances a Strict
// admission checked, including remaining units and reset time; nil for
// non-Strict tickets.
func (t *Ticket) Allowances() []billing.CustomerAllowance {
	if t == nil || len(t.allowances) == 0 {
		return nil
	}
	return slices.Clone(t.allowances)
}

// Capture reports the request's usage event, sent on the next sync.
func (t *Ticket) Capture(ctx context.Context, usage *billing.CaptureUsage) error {
	if !t.Allowed() {
		return invalidParam("request_id", "a refused request has nothing to capture")
	}
	var u billing.CaptureUsage
	switch p := t.params; {
	case usage != nil:
		u = *usage
	case p.Usage == nil:
		return invalidParam("usage", "a request admitted without usage captures its own")
	default:
		u = billing.CaptureUsage{EventType: p.Usage.EventType, Properties: p.Usage.Properties, Source: p.Source, ID: p.RequestID}
	}
	if err := t.captureUsage(&u); err != nil {
		return err
	}
	t.mu.Lock()
	if t.state != ticketOpen {
		t.mu.Unlock()
		return &billing.StatusError{Status: http.StatusConflict, ErrorDetails: billing.ErrorDetails{Type: billing.ErrorTypeInvalidRequest, Code: billing.CodeResourceConflict, Message: "the ticket was already captured or released"}}
	}
	t.state = ticketCaptured
	t.mu.Unlock()
	if t.params.Strict {
		return nil
	}
	if err := t.gate.g.capture(ctx, t, u); err != nil {
		t.mu.Lock()
		t.state = ticketOpen
		t.mu.Unlock()
		return err
	}
	return nil
}

// Release gives the request's take back when its work failed.
func (t *Ticket) Release(ctx context.Context) error {
	if !t.Allowed() {
		return nil
	}
	t.mu.Lock()
	if t.state != ticketOpen {
		t.mu.Unlock()
		return nil
	}
	t.state = ticketReleased
	t.mu.Unlock()
	if !t.params.Strict {
		t.gate.g.release(t)
		return nil
	}
	if t.consumption.IsZero() {
		return nil
	}
	if _, err := t.gate.b.ReverseReservation(ctx, t.consumption); err != nil {
		t.mu.Lock()
		t.state = ticketOpen
		t.mu.Unlock()
		return err
	}
	return nil
}

// captureUsage fills a capture's defaults and checks it against the
// request.
func (t *Ticket) captureUsage(u *billing.CaptureUsage) error {
	u.EventType = strings.TrimSpace(u.EventType)
	admitted := ""
	if t.params.Usage != nil {
		admitted = strings.TrimSpace(t.params.Usage.EventType)
	}
	switch {
	case u.EventType == "" && admitted == "":
		return invalidParam("usage.event_type", "usage.event_type is required")
	case u.EventType == "":
		u.EventType = admitted
	case admitted != "" && u.EventType != admitted:
		return invalidParam("usage.event_type", fmt.Sprintf("the capture's event type must be the admitted %q", admitted))
	}
	if u.Source == "" {
		u.Source = "admit"
	}
	if u.ID == "" {
		u.ID = t.params.RequestID
	}
	if err := validateWireUsageEvent(captureEvent(t, *u, maxWireTimestamp), "usage.properties"); err != nil {
		return err
	}
	return nil
}

// maxWireTimestamp is the longest UTC RFC 3339 timestamp, used to bound wire
// size before Capture stamps the current instant.
var maxWireTimestamp = time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)

// validateWireUsageEvent checks synchronously that e can be marshaled to wire
// JSON (compact JSON properties, rejecting NaN, Inf, invalid json.Number, and
// unencodable types) and fits within billing.MaxUsageEventBytes.
func validateWireUsageEvent(e billing.UsageEvent, propParam string) error {
	fastProps := fastValidProperties(e.Properties)
	if len(e.Properties) > 0 && !fastProps {
		if _, err := json.Marshal(e.Properties); err != nil {
			return invalidParam(propParam, fmt.Sprintf("properties must be valid JSON: %v", err))
		}
	}
	if fastProps && yearValid(e.Timestamp) && (e.AdmittedAt == nil || yearValid(*e.AdmittedAt)) &&
		estimateItemSize(e) <= billing.MaxUsageEventBytes {
		return nil
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return invalidParam(propParam, fmt.Sprintf("usage event must be valid JSON: %v", err))
	}
	if len(raw) > billing.MaxUsageEventBytes {
		return invalidParam(propParam, fmt.Sprintf("serialized usage event must be at most %d bytes", billing.MaxUsageEventBytes))
	}
	return nil
}

func fastValidProperties(props billing.UsageProperties) bool {
	if len(props) == 0 {
		return true
	}
	if len(props) > 16 {
		return false
	}
	for _, v := range props {
		switch val := v.(type) {
		case nil, bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		case float32:
			if math.IsNaN(float64(val)) || math.IsInf(float64(val), 0) {
				return false
			}
		case float64:
			if math.IsNaN(val) || math.IsInf(val, 0) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func yearValid(t time.Time) bool {
	y := t.Year()
	return y >= 0 && y <= 9999
}

// statedAmount is what a dynamic card charges the request's usage.
func statedAmount(p billing.AdmitParams) *catalog.Decimal {
	switch {
	case p.Usage != nil && p.Usage.Amount != nil:
		v := *p.Usage.Amount
		return &v
	case p.Usage == nil && p.EstimatedAmount.Sign() > 0:
		v := p.EstimatedAmount
		return &v
	}
	return nil
}

// captureEvent is a ticket's usage event: the invoker attributes it was
// admitted with, and when.
func captureEvent(t *Ticket, u billing.CaptureUsage, now time.Time) billing.UsageEvent {
	p := t.params
	at := t.admittedAt.UTC()
	return billing.UsageEvent{ID: u.ID, Source: u.Source, CustomerID: p.CustomerID, Invoker: p.Invoker, Currency: p.Currency,
		EventType: u.EventType, Properties: u.Properties, Amount: statedAmount(p), Timestamp: now.UTC(), AdmittedAt: &at}
}

// recordEvent checks an event a gate records, and gives it the id and
// timestamp its resends keep.
func recordEvent(e billing.UsageEvent) (billing.UsageEvent, error) {
	e.Currency = catalog.Currency(normalizeCurrency(string(e.Currency)))
	e.EventType = strings.TrimSpace(e.EventType)
	switch {
	case e.CustomerID.IsZero() == (e.CustomerKey == ""):
		return billing.UsageEvent{}, invalidParam("customer_id", "name the customer by customer_id or customer_key, exactly one")
	case e.Currency != "" && moneyutil.ValidateBalanceCurrency(string(e.Currency)) != nil:
		return billing.UsageEvent{}, currencyUnsupported()
	case e.EventType == "":
		return billing.UsageEvent{}, invalidParam("event_type", "event_type is required")
	case len(e.ID) > 255 || len(e.Source) > 255:
		return billing.UsageEvent{}, invalidParam("id", "id and source must be at most 255 bytes")
	case e.Amount != nil && (!e.Amount.Valid() || e.Amount.Sign() < 0):
		return billing.UsageEvent{}, invalidParam("amount", "amount must be a nonnegative decimal")
	}
	if e.Amount != nil && e.Currency != "" {
		if u, ok := currency.Lookup(string(e.Currency)); ok {
			if _, err := e.Amount.ParseInt64(u.Decimals); err != nil {
				return billing.UsageEvent{}, invalidParam("amount", err.Error())
			}
		}
	}
	if e.ID == "" {
		e.ID = uuid.Must(uuid.NewV7()).String()
	}
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC()
	}
	e.Timestamp = e.Timestamp.UTC()
	if err := validateWireUsageEvent(e, "properties"); err != nil {
		return billing.UsageEvent{}, err
	}
	return e, nil
}

// normalizeGateAdmit checks what a gate decision needs of a request.
func normalizeGateAdmit(p *billing.AdmitParams) error {
	p.RequestID = strings.TrimSpace(p.RequestID)
	p.Currency = catalog.Currency(normalizeCurrency(string(p.Currency)))
	switch {
	case p.RequestID == "" || len(p.RequestID) > 255:
		return invalidParam("request_id", "request_id must contain 1 to 255 bytes")
	case p.CustomerID.IsZero():
		return invalidParam("customer_id", "customer_id is required")
	case p.Currency == "":
		return invalidParam("currency", "currency is required")
	case moneyutil.ValidateBalanceCurrency(string(p.Currency)) != nil:
		return currencyUnsupported()
	case p.EstimatedAmount != "" && (!p.EstimatedAmount.Valid() || p.EstimatedAmount.Sign() < 0):
		return invalidParam("estimated_amount", "estimated_amount must be a nonnegative decimal")
	case p.Usage != nil && p.EstimatedAmount != "" && !p.EstimatedAmount.IsZero():
		return invalidParam("usage", "state usage or estimated_amount, not both")
	}
	if u, ok := currency.Lookup(string(p.Currency)); ok && p.EstimatedAmount != "" {
		if _, err := p.EstimatedAmount.ParseInt64(u.Decimals); err != nil {
			return invalidParam("estimated_amount", err.Error())
		}
	}
	if p.Usage != nil {
		p.Usage.EventType = strings.TrimSpace(p.Usage.EventType)
		if p.Usage.EventType == "" {
			return invalidParam("usage.event_type", "usage.event_type is required")
		}
		if p.Usage.Amount != nil {
			if !p.Usage.Amount.Valid() || p.Usage.Amount.Sign() < 0 {
				return invalidParam("usage.amount", "usage.amount must be a nonnegative decimal")
			}
			if u, ok := currency.Lookup(string(p.Currency)); ok {
				if _, err := p.Usage.Amount.ParseInt64(u.Decimals); err != nil {
					return invalidParam("usage.amount", err.Error())
				}
			}
		}
	}
	p.Resource = strings.TrimSpace(p.Resource)
	return nil
}

func currencyUnsupported() error {
	param := "currency"
	return &billing.StatusError{Status: http.StatusBadRequest, ErrorDetails: billing.ErrorDetails{Type: billing.ErrorTypeInvalidRequest,
		Code: billing.CodeCurrencyUnsupported, Message: "currency is not supported", Param: &param}}
}

// attrsKey names what policy resolution reads of a request: requests with
// equal keys claim the same allowance set.
func attrsKey(p billing.AdmitParams) string {
	roles := make([]string, len(p.Roles))
	for i, r := range p.Roles {
		roles[i] = r.String()
	}
	slices.Sort(roles)
	return strings.Join([]string{p.CustomerID.String(), p.Invoker, strings.Join(roles, ","), p.Resource, string(p.Currency), eventTypeOf(p)}, "\x00")
}

func eventTypeOf(p billing.AdmitParams) string {
	if p.Usage == nil {
		return ""
	}
	return p.Usage.EventType
}

// viewParams asks for the view of a request's customer and attributes.
func viewParams(p billing.AdmitParams) billing.ViewParams {
	v := billing.ViewParams{CustomerID: p.CustomerID, Invoker: p.Invoker, Roles: p.Roles, Currency: p.Currency}
	if v.Roles == nil {
		v.Roles = []uuid.UUID{}
	}
	if p.Resource != "" {
		v.Resource = &p.Resource
	}
	if et := eventTypeOf(p); et != "" {
		v.EventType = &et
	}
	return v
}

// unreachable reports a call failure the gate takes as OpenRails
// unreachable: a transport failure, 5xx or 429. An answer too long to read
// came from OpenRails: it is not one.
func unreachable(err error) bool {
	var se *billing.StatusError
	return err != nil && !errors.Is(err, billing.ErrResponseTooLarge) && (!errors.As(err, &se) || overloaded(se.Status))
}

// overloaded reports a status the gate takes as OpenRails unreachable.
func overloaded(status int) bool {
	return status >= 500 || status == http.StatusTooManyRequests
}

// unavailable wraps a sync failure as ErrUnavailable.
func unavailable(cause error) error {
	switch {
	case cause == nil:
		return ErrUnavailable
	case errors.Is(cause, ErrUnavailable):
		return cause
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, cause)
}

func initRefusedTicket(dst *Ticket, g *Gate, p billing.AdmitParams, r *billing.Refusal) {
	out := *r
	*dst = Ticket{gate: g, params: p, refusal: &out}
}

// normalizeCurrency is the server's spelling of a currency or unit code, so
// the gate's lines match its own: a qualified unit keeps its exact spelling.
func normalizeCurrency(currency string) string {
	currency = strings.TrimSpace(currency)
	if strings.ContainsAny(currency, ":/") {
		return currency
	}
	return strings.ToUpper(currency)
}

// gateTimes are the gate's timing constants; none is a setting.
const (
	// syncTimeout bounds one SyncUsage call, well inside the stream's life.
	syncTimeout = metering.StreamLifetime / 2
	// gateFlushBound bounds Flush and Close under a context with no deadline.
	gateFlushBound = 3 * metering.StreamLifetime
)
