// Package usagestreams takes usage events in: a gate's stream syncs and the
// endpoint's batches. Each is one transaction that takes its events and has
// the event store take them, its last step before it commits. A sync also
// locks its stream (its gate's session), and once it committed replaces the
// stream's usage holds in the admission store and answers views of the
// customers it serves.
//
// Intake shares the merchant's catalog fence; it locks a customer only to
// open a window or charge a failure. Every event it takes, refused ones too,
// goes to the event store's usage_events, identified by (merchant, source,
// id), one event of one customer: a copy sent again, by either path, counts
// once per customer in the store's rollups.
// A resent sync and every endpoint call look the batch's ids up first and
// answer an event an earlier copy stored as that copy says. Views are read
// in batches from a snapshot (views.go).
package usagestreams

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/fx"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Bookkeeping constants. None is a setting: only speed depends on them.
const (
	// streamIDSkew is how far a stream id's time may run ahead of the server
	// clock: an id with no stream older than the replay horizon less it names
	// a stream that may already be forgotten.
	streamIDSkew = retention.Day
	// commitMargin is how far inside allowances.SyncTimeout a sync must reach its
	// commit; one that ran longer is refused and retried.
	commitMargin = time.Second
	// workBudget is how far into its transaction a sync still starts a view:
	// one it has no time for is answered null and asked again.
	workBudget = 2500 * time.Millisecond
	// lockBudget is how long a sync's statement may wait for a lock: a
	// posting holding a customer's queue row or an operation locking the customer.
	lockBudget = workBudget - 500*time.Millisecond
	// clockSkew is how far the clocks that date a stream's stores
	// (PostgreSQL's) and its events (the gate's, within intake's skew) may
	// differ from ClickHouse's, which stamps what it stores.
	clockSkew = 10 * time.Minute
	// expiryMargin is how much sooner than the store drops raw events a
	// stream's resent events are refused as expired.
	expiryMargin = retention.Day
)

// FailpointKind names a usage sync at failpoint.AfterStore, between the
// event store taking its events and its commit, and at failpoint.Committed,
// between its commit and its views. EventsFailpointKind names an endpoint
// call at the same points, its operation zero.
const (
	FailpointKind       = "usage-sync"
	EventsFailpointKind = "usage-events"
)

// Syncer takes the context's merchant's usage events: syncs of its streams
// (Sync) and the endpoint's batches (Create).
type Syncer struct {
	DB     *db.DB
	Ledger *ledger.Service
	FX     *fx.Rates
	Fair   *FairGate
	// Allows is the credential's customer scope.
	Allows func(billing.CustomerID) bool
	Now    func() time.Time
}

func invalid(param, format string, args ...any) error {
	return apperr.Invalidf(format, args...).WithParam(param)
}

var unitPattern = regexp.MustCompile(`^([a-z][a-z0-9_]{0,63}|[A-Z0-9]{3,12})$`)

// validate refuses a sync whose shape is wrong before anything is read. A
// view request or event is refused alone, never the sync.
func validateAndParseHolds(reg currency.Registry, p billing.SyncUsageParams) ([]admissionstate.Hold, error) {
	switch {
	case p.SessionID.IsZero():
		return nil, invalid("session_id", "session_id is required")
	case p.SessionID.UUID().Version() != 7:
		return nil, invalid("session_id", "session_id must be a UUIDv7")
	case len(p.Events) > billing.MaxUsageEvents:
		return nil, invalid("events", "a sync carries at most %d events", billing.MaxUsageEvents)
	case len(p.Holds) > billing.MaxSyncHolds:
		return nil, invalid("holds", "a sync carries at most %d usage holds", billing.MaxSyncHolds)
	case len(p.Views) > billing.MaxSyncViews:
		return nil, invalid("views", "a sync asks for at most %d views", billing.MaxSyncViews)
	}
	holds := make([]admissionstate.Hold, 0, len(p.Holds))
	for i, h := range p.Holds {
		if h.CustomerID.IsZero() {
			return nil, invalid(fmt.Sprintf("holds[%d].customer_id", i), "customer_id is required")
		}
		kind, _, err := syntax.ParseHoldAllowance(h.Allowance)
		if err != nil {
			return nil, invalid(fmt.Sprintf("holds[%d].allowance", i), "allowance must be an allowance key, limit:<key>, or balance")
		}
		switch {
		case kind == syntax.HoldAllowanceBalance && (moneyutil.ValidateBalanceCurrency(h.Unit) != nil || moneyutil.NormalizeCurrency(h.Unit) != h.Unit):
			return nil, invalid(fmt.Sprintf("holds[%d].unit", i), "a balance hold's unit is its currency code")
		case !unitPattern.MatchString(h.Unit):
			return nil, invalid(fmt.Sprintf("holds[%d].unit", i), "unit must be a unit or currency code")
		case !h.Amount.Valid():
			return nil, invalid(fmt.Sprintf("holds[%d].amount", i), "amount must be a valid decimal")
		case h.Amount.Sign() < 0:
			return nil, invalid(fmt.Sprintf("holds[%d].amount", i), "amount must be nonnegative")
		}
		amt, err := moneyutil.ParseLineWire(reg, h.Unit, h.Amount)
		if err != nil {
			if strings.Contains(err.Error(), "overflows") {
				amt = admissionstate.MaxAmount
			} else {
				return nil, invalid(fmt.Sprintf("holds[%d].amount", i), "amount: %v", err)
			}
		}
		amt = min(amt, admissionstate.MaxAmount)
		if amt > 0 {
			holds = append(holds, admissionstate.Hold{Customer: h.CustomerID.UUID(), Allowance: h.Allowance, Unit: h.Unit, Amount: amt})
		}
	}
	return holds, nil
}

// Sync is one sync of a stream.
func (s Syncer) Sync(ctx context.Context, p billing.SyncUsageParams) (*billing.SyncUsageResult, error) {
	reg, err := merchantconfig.NewStore(s.DB).Registry(ctx)
	if err != nil {
		return nil, err
	}
	parsedHolds, err := validateAndParseHolds(reg, p)
	if err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	release, err := s.Fair.Acquire(ctx, mid.UUID())
	if err != nil {
		return nil, err
	}
	defer release()
	b, err := s.prepare(ctx, mid.UUID(), p.SessionID.UUID(), p.Events)
	if err != nil {
		return nil, err
	}
	var out *billing.SyncUsageResult
	var run *syncRun
	began := time.Now() //openrails:clock a sync's lock budget is elapsed real time, never the business clock
	txCtx, cancel := context.WithTimeoutCause(ctx, allowances.SyncTimeout-commitMargin, errIntakeTimeout)
	defer cancel()
	err = s.DB.MerchantTx(txCtx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "transaction_timeout", Value: strconv.Itoa(int(allowances.SyncTimeout / time.Millisecond)), IsLocal: true}); err != nil {
			return err
		}
		if err := setLockTimeout(ctx, q, lockBudget); err != nil {
			return err
		}
		now := s.Now()
		run = &syncRun{intake: s.newIntake(ctx, q, tx, mid.UUID(), now, b, p.SessionID.UUID(), FailpointKind), p: p, parsedHolds: parsedHolds, reg: reg, began: began}
		var err error
		if out, err = run.sync(); err != nil {
			return err
		}
		return run.withinTimeout()
	})
	if err != nil {
		return nil, intakeTxError(txCtx, err)
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.Committed, Kind: FailpointKind, Operation: run.stream.ID}); err != nil {
		return nil, err
	}
	run.replaceHolds(ctx)
	// A failure here leaves the sync committed: its answer is lost, and the
	// gate's resend finds its events stored, with fresh views.
	if err := run.views(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// errLockBudget answers a sync that could not take its locks within
// lockBudget: it committed nothing and is sent again.
var errLockBudget = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "the sync could not take its locks in time; retry it")

var errIntakeTimeout = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "the call ran too long to commit; retry it")

func intakeTxError(ctx context.Context, err error) error {
	if lockTimedOut(err) {
		return errLockBudget
	}
	var pg *pgconn.PgError
	if context.Cause(ctx) == errIntakeTimeout || errors.As(err, &pg) && pg.Code == "25P04" {
		return errIntakeTimeout
	}
	return err
}

// lockTimedOut reports a statement that waited out lock_timeout, or was
// chosen to break a deadlock: chunks of two syncs may take the same
// customers' rows in different orders.
func lockTimedOut(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (pg.Code == "55P03" || pg.Code == "40P01")
}

func setLockTimeout(ctx context.Context, q *gen.Queries, d time.Duration) error {
	_, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "lock_timeout", Value: strconv.FormatInt(max(d.Milliseconds(), 1), 10), IsLocal: true})
	return err
}

// syncRun is one sync's transaction: its intake, and its stream.
type syncRun struct {
	*intake
	p           billing.SyncUsageParams
	parsedHolds []admissionstate.Hold
	reg         currency.Registry
	// began is the sync's start by the real clock.
	began time.Time

	stream gen.BillingUsageStream
	result *billing.SyncUsageResult
	// viewable are the currencies and units the views may be asked in.
	viewable map[string]bool
	// closed is a sync of a closed stream, which holds nothing.
	closed bool
}

func (r *syncRun) sync() (*billing.SyncUsageResult, error) {
	if err := r.lockStream(); err != nil {
		return nil, err
	}
	if _, err := r.q.ReadMerchantSettingsLock(r.ctx, r.merchant); err != nil {
		return nil, err
	}
	r.result = &billing.SyncUsageResult{Views: []billing.View{}, AllowanceSets: make([]*billing.AllowanceSet, len(r.p.Views)), RefusedViews: []billing.ViewRefusal{}, Pricing: []billing.ViewPricing{}}
	// Events are taken first, always.
	expired, err := r.expired()
	if err != nil {
		return nil, err
	}
	if err := r.settle(r.p.Resend, r.attemptedSince(time.Time{}), expired); err != nil {
		return nil, err
	}
	r.result.Refused = r.refused
	closedAt := r.stream.ClosedAt
	r.closed = r.p.Close || closedAt != nil
	if r.p.Close && closedAt == nil {
		if err := r.q.CloseUsageStream(r.ctx, gen.CloseUsageStreamParams{ClosedAt: r.now, MerchantID: r.merchant, ID: r.stream.ID}); err != nil {
			return nil, err
		}
		closedAt = &r.now
		if r.now.Before(r.stream.CreatedAt) {
			closedAt = &r.stream.CreatedAt
		}
	}
	// A first send's events were never sent before: every event a later
	// sync carries was first sent after it.
	if !r.p.Resend && len(r.settled.Events()) > 0 {
		if err := r.q.MarkUsageStreamStored(r.ctx, gen.MarkUsageStreamStoredParams{MerchantID: r.merchant, ID: r.stream.ID}); err != nil {
			return nil, err
		}
	}
	lastSync := r.stream.LastSyncAt
	if closedAt == nil && r.now.After(lastSync) {
		lastSync = r.now
	}
	expires := lastSync.Add(allowances.StreamLifetime)
	if closedAt != nil && closedAt.Before(expires) {
		expires = *closedAt
	}
	live, err := r.q.CountLiveUsageStreams(r.ctx, gen.CountLiveUsageStreamsParams{MerchantID: r.merchant, LiveSince: allowances.StreamLiveSince(r.now)})
	if err != nil {
		return nil, err
	}
	r.result.Session = billing.GateSession{ID: r.p.SessionID, ExpiresAt: expires}
	r.result.Gates = int(max(live, 1))
	if err := r.store(); err != nil {
		return nil, err
	}
	return r.result, nil
}

// mintedAt is when a stream id was minted: its UUIDv7 time.
func mintedAt(id uuid.UUID) time.Time {
	sec, nsec := id.Time().UnixTime()
	return time.Unix(sec, nsec).UTC()
}

// mayBeForgotten reports a stream id older than the replay horizon: with no
// stream row it names one that may already be forgotten.
func mayBeForgotten(id uuid.UUID, now time.Time) bool {
	return mintedAt(id).Before(now.Add(-(retention.UsageStreams - streamIDSkew)))
}

// lockStream locks the stream, creating it on its first sync, and renews it
// unless it was closed. An id older than the replay horizon with no stream
// names one that may already be forgotten: its events are not taken.
func (r *syncRun) lockStream() error {
	id := r.p.SessionID.UUID()
	row, err := r.q.LockUsageStream(r.ctx, gen.LockUsageStreamParams{MerchantID: r.merchant, ID: id})
	switch {
	case err == nil:
	case errors.Is(err, pgx.ErrNoRows):
		if mayBeForgotten(id, r.now) {
			return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "the gate session is older than the replay horizon and no longer kept").WithParam("session_id")
		}
		row, err = r.q.InsertUsageStream(r.ctx, gen.InsertUsageStreamParams{MerchantID: r.merchant, ID: id, Now: r.now, MintedAt: mintedAt(id)})
		if errors.Is(err, pgx.ErrNoRows) {
			row, err = r.q.LockUsageStream(r.ctx, gen.LockUsageStreamParams{MerchantID: r.merchant, ID: id})
		}
		if err != nil {
			return err
		}
	default:
		return err
	}
	r.stream = row
	if r.p.Close || row.ClosedAt != nil {
		return nil
	}
	return r.q.RenewUsageStream(r.ctx, gen.RenewUsageStreamParams{Now: r.now, MerchantID: r.merchant, ID: id})
}

// replaceHolds makes the sync's usage holds its stream's, on the balance and
// allowances alike, once its usage committed: until then that usage counts both
// settled and held, never neither. A closed stream holds nothing. With the
// admission store out of reach they stay as they were and lapse with their
// lease.
func (r *syncRun) replaceHolds(ctx context.Context) {
	store := r.Ledger.Admission()
	if store == nil {
		return
	}
	var holds []admissionstate.Hold
	if !r.closed {
		for _, h := range r.parsedHolds {
			if h.Amount > 0 && (r.Allows == nil || r.Allows(billing.CustomerID(h.Customer))) {
				holds = append(holds, h)
			}
		}
	}
	if err := store.ReplaceHolds(ctx, r.merchant, r.stream.ID, r.now, holds); err != nil && r.DB.Log != nil {
		r.DB.Log.WarnContext(ctx, "usage sync: the stream's usage holds were not replaced", "stream_id", r.stream.ID, logx.Err(err))
	}
}

// expired refuses a resent sync's events when an earlier attempt of them
// could be older than the store keeps raw events, less expiryMargin: it may
// have been stored and dropped since, so storing them again could count
// them twice. It raises usage.batch_expired about them. A first send's
// events were never sent before.
func (r *syncRun) expired() (refusal, err error) {
	store := r.DB.EventStore()
	if !r.p.Resend || len(r.b.events) == 0 || store == nil {
		return nil, nil
	}
	now := time.Now() //openrails:clock the store keeps raw events by real time
	if !r.attemptedSince(now).Before(now.Add(-(store.EventsKept() - expiryMargin))) {
		return nil, nil
	}
	refusal = apperr.New(http.StatusUnprocessableEntity, billing.CodeUsageExpired,
		"the stream could first have sent the event longer ago than the event store keeps raw usage; it is not billed")
	return refusal, r.raiseExpired()
}

// attemptedSince is the earliest any attempt of the sync's events could have
// reached the store: after the stream's last first send stored and after the
// earliest of them occurred, less clockSkew. None counts as later than the
// real clock. An event that names no instant occurred at intake, each
// attempt: it counts as undated, now for its expiry, and zero, bounding
// nothing, for finding an earlier attempt's copy.
func (r *syncRun) attemptedSince(undated time.Time) time.Time {
	var earliest time.Time
	for _, u := range r.b.events {
		at := u.Timestamp
		if at.IsZero() {
			at = undated
		}
		if !at.IsZero() && (earliest.IsZero() || at.Before(earliest)) {
			earliest = at
		}
	}
	if now := time.Now(); earliest.After(now) { //openrails:clock compared with the store's stamps, which are real time
		earliest = now
	}
	since := r.stream.StoredAt
	if earliest.After(since) {
		since = earliest
	}
	return since.UTC().Add(-clockSkew)
}

// raiseExpired raises usage.batch_expired about the sync's events, refused
// as expired.
func (r *syncRun) raiseExpired() error {
	events := r.b.events
	from, to := events[0].ID, events[len(events)-1].ID
	stream := billing.GateSessionID(r.stream.ID).String()
	evidence, err := json.Marshal(map[string]any{"session_id": stream, "first_id": from, "last_id": to, "events": len(events),
		"stored_at": r.stream.StoredAt.UTC().Format(time.RFC3339Nano)})
	if err != nil {
		return err
	}
	_, err = incidents.Raise(r.ctx, r.q, incidents.Incident{Merchant: r.merchant, Type: incidents.UsageBatchExpired,
		Subject: fmt.Sprintf("%s:%s..%s", stream, from, to), Evidence: evidence,
		Action: fmt.Sprintf("Usage stream %s resent %d events (%s to %s) it could first have sent before %s, longer ago than the event store keeps raw usage: "+
			"an earlier copy of them may have been stored and dropped since, so they were refused as usage_expired and are not billed. "+
			"Check the host's gate for an outage of that length.", stream, len(events), from, to, r.stream.StoredAt.UTC().Format(time.RFC3339))})
	return err
}

// isolated reports an error that concerns one customer alone: not one of
// the transaction (a database error aborts it), of the event store (out of
// reach, the whole sync answers 503) or of the request's context.
func isolated(err error) bool {
	var pg *pgconn.PgError
	return !errors.As(err, &pg) && !errors.Is(err, eventstore.ErrUnavailable) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, pgx.ErrTxClosed)
}

// Details is an item or view refusal on the wire. A view is refused alone
// with a server status too, such as a tier awaiting its first evaluation.
func Details(err error) (int, billing.ErrorDetails) {
	coded, ok := asCoded(err)
	if !ok {
		ok = errors.As(err, &coded)
	}
	if ok {
		d := billing.ErrorDetails{Type: api.TypeForCode(coded.Status, coded.Code), Code: coded.Code, Message: coded.Message, Metadata: coded.Metadata}
		if coded.Message == "" {
			d.Message = err.Error()
		}
		if coded.Param != "" {
			param := coded.Param
			d.Param = &param
		}
		return coded.Status, d
	}
	return http.StatusInternalServerError, billing.ErrorDetails{Type: api.TypeForCode(500, billing.CodeInternalError), Code: billing.CodeInternalError, Message: "settlement failed"}
}

// asCoded is a refusal in the wire's terms.
func asCoded(err error) (*apperr.Error, bool) {
	var coded *apperr.Error
	if errors.As(err, &coded) && coded.Status < 500 {
		return coded, true
	}
	return nil, false
}

// prefixParam names a refused field under its item.
func prefixParam(err error, prefix string) error {
	coded, ok := asCoded(err)
	if !ok {
		return err
	}
	out := *coded
	if out.Param != "" {
		out.Param = prefix + "." + out.Param
	} else {
		out.Param = prefix
	}
	return &out
}

func compareUUID(a, b uuid.UUID) int { return strings.Compare(string(a[:]), string(b[:])) }

func deref[T any](v *T) T {
	var zero T
	if v == nil {
		return zero
	}
	return *v
}

func satAdd(a, b int64) int64 {
	switch {
	case b > 0 && a > maxInt64-b:
		return maxInt64
	case b < 0 && a < -maxInt64-1-b:
		return -maxInt64 - 1
	}
	return a + b
}

func subSat(a, b int64) int64 {
	if b == -maxInt64-1 {
		return satAdd(satAdd(a, maxInt64), 1)
	}
	return satAdd(a, -b)
}

const maxInt64 = int64(^uint64(0) >> 1)
