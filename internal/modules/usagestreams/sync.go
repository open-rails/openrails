// Package usagestreams syncs usage streams: in one transaction per sync it
// settles a stream's new usage in order and has the event store take it;
// once it committed it replaces the stream's usage holds in the admission
// store and answers views of the customers it serves.
//
// A sync locks its stream and shares the merchant's catalog fence; it locks
// a customer only to open a window or charge a failure. Every item it
// settles, refused ones too, goes to the event store's usage_events, the
// sync's last step before it commits; the stream's progress commits after.
// A sync whose commit failed after the store took its usage is sent again
// and finds the copies the store already holds, so each item is stored and
// counted once. Views are read in batches from a snapshot (views.go).
package usagestreams

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/customerkey"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/fx"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/admission"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/limits"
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
	// commitMargin is how far inside limits.SyncTimeout a sync must reach its
	// commit; one that ran longer is refused and retried.
	commitMargin = time.Second
	// workBudget is how far into its transaction a sync still starts a view:
	// one it has no time for is answered null and asked again.
	workBudget = 2500 * time.Millisecond
	// lockBudget is how long a sync's statement may wait for a lock: a
	// posting holding a customer's queue row or an operation locking the customer.
	lockBudget = workBudget - 500*time.Millisecond
	// clockSkew is how far the clocks that date a stream's progress
	// (PostgreSQL's) and its items (the gate's, within intake's skew) may
	// differ from ClickHouse's, which stamps what it stores.
	clockSkew = 10 * time.Minute
	// expiryMargin is how much sooner than the store drops raw events a
	// stream's unsettled usage is refused as expired.
	expiryMargin = retention.Day
)

// FailpointKind names a usage sync at failpoint.AfterStore, between the
// event store taking its usage and its commit, and at failpoint.Committed,
// between its commit and its views.
const FailpointKind = "usage-sync"

// Syncer syncs streams of the context's merchant.
type Syncer struct {
	DB       *db.DB
	Ledger   *ledger.Service
	Admitter *admission.Admitter
	FX       *fx.Rates
	// FailedWindows are the windows a failed report counts toward; read
	// before the sync's transaction.
	FailedWindows func(ctx context.Context, customer billing.CustomerID, invokerType billing.InvokerType, currency string) ([]ledger.FailedUsageWindow, error)
	// Allows is the credential's customer scope.
	Allows func(billing.CustomerID) bool
	Now    func() time.Time
}

func invalid(param, format string, args ...any) error {
	return apperr.Invalidf(format, args...).WithParam(param)
}

var (
	limitKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	unitPattern     = regexp.MustCompile(`^([a-z][a-z0-9_]{0,63}|[A-Z0-9]{3,12})$`)
)

// validate refuses a sync whose shape is wrong before anything is read. A
// view request or usage item is refused alone, never the sync.
func validate(p billing.SyncUsageParams) error {
	switch {
	case p.StreamID.IsZero():
		return invalid("stream_id", "stream_id is required")
	case p.StreamID.UUID().Version() != 7:
		return invalid("stream_id", "stream_id must be a UUIDv7")
	case len(p.Usage) > billing.MaxSyncUsageItems:
		return invalid("usage", "a sync carries at most %d usage items", billing.MaxSyncUsageItems)
	case len(p.Holds) > billing.MaxSyncHolds:
		return invalid("holds", "a sync carries at most %d usage holds", billing.MaxSyncHolds)
	case len(p.Views) > billing.MaxSyncViews:
		return invalid("views", "a sync asks for at most %d views", billing.MaxSyncViews)
	}
	for i, h := range p.Holds {
		switch {
		case h.CustomerID.IsZero():
			return invalid(fmt.Sprintf("holds[%d].customer_id", i), "customer_id is required")
		case h.Limit == catalog.BalanceLimit && (moneyutil.ValidateBalanceCurrency(h.Unit) != nil || moneyutil.NormalizeCurrency(h.Unit) != h.Unit):
			return invalid(fmt.Sprintf("holds[%d].unit", i), "a balance hold's unit is its currency code")
		case !limitKeyPattern.MatchString(h.Limit):
			return invalid(fmt.Sprintf("holds[%d].limit", i), "limit must be a limit key or a spend window")
		case !unitPattern.MatchString(h.Unit):
			return invalid(fmt.Sprintf("holds[%d].unit", i), "unit must be a unit or currency code")
		case h.Amount < 0:
			return invalid(fmt.Sprintf("holds[%d].amount", i), "amount must be nonnegative")
		}
	}
	for i, u := range p.Usage {
		if u.N <= 0 {
			return invalid(fmt.Sprintf("usage[%d].n", i), "n must be positive")
		}
		if i > 0 && u.N <= p.Usage[i-1].N {
			return invalid(fmt.Sprintf("usage[%d].n", i), "usage items are sent in order of n")
		}
	}
	return nil
}

// Sync is one sync of a stream.
func (s Syncer) Sync(ctx context.Context, p billing.SyncUsageParams) (*billing.SyncUsageResult, error) {
	if err := validate(p); err != nil {
		return nil, err
	}
	p.Holds = clampHolds(p.Holds)
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	usage, refusedKeys, err := s.customers(ctx, mid.UUID(), p.Usage)
	if err != nil {
		return nil, err
	}
	p.Usage = usage
	// A failed report's windows come from the merchant's policies.
	type windowKey struct {
		customer    billing.CustomerID
		invokerType billing.InvokerType
		currency    string
	}
	failed := map[windowKey][]ledger.FailedUsageWindow{}
	for _, u := range p.Usage {
		if u.Outcome != billing.UsageFailed || u.CustomerID.IsZero() || moneyutil.ValidateCurrency(ledger.NormalizeCurrency(string(u.Currency))) != nil {
			continue
		}
		k := windowKey{u.CustomerID, cmp.Or(u.InvokerType, billing.InvokerTypeCustomer), ledger.NormalizeCurrency(string(u.Currency))}
		if _, ok := failed[k]; ok || s.FailedWindows == nil {
			continue
		}
		if failed[k], err = s.FailedWindows(ctx, billing.CustomerID(u.CustomerID), k.invokerType, k.currency); err != nil {
			return nil, err
		}
	}
	if err := s.openAccounts(ctx, mid.UUID(), p); lockTimedOut(err) {
		return nil, errLockBudget
	} else if err != nil {
		return nil, err
	}
	var out *billing.SyncUsageResult
	var run *syncRun
	began := time.Now() //openrails:clock a sync's lock budget is elapsed real time, never the business clock
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "transaction_timeout", Value: strconv.Itoa(int(limits.SyncTimeout / time.Millisecond)), IsLocal: true}); err != nil {
			return err
		}
		if err := setLockTimeout(ctx, q, lockBudget); err != nil {
			return err
		}
		now := s.Now()
		d := s.DB.NewWithPgxTx(tx)
		run = &syncRun{Syncer: s, ctx: ctx, q: q, merchant: mid.UUID(), now: now, p: p, refusedKeys: refusedKeys, began: began, settled: ledger.NewUsageSettlement(s.DB.EventStore()),
			ledger: s.Ledger.WithDatabase(d), failed: func(u billing.UsageItem) []ledger.FailedUsageWindow {
				return failed[windowKey{u.CustomerID, cmp.Or(u.InvokerType, billing.InvokerTypeCustomer), ledger.NormalizeCurrency(string(u.Currency))}]
			}}
		var err error
		if out, err = run.sync(); err != nil {
			return err
		}
		return run.withinTimeout()
	})
	if lockTimedOut(err) {
		return nil, errLockBudget
	}
	if err != nil {
		return nil, err
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.Committed, Kind: FailpointKind, Operation: run.stream.ID}); err != nil {
		return nil, err
	}
	run.replaceHolds(ctx)
	// A failure here leaves the sync committed: its answer is lost, and the
	// gate's resend answers that its usage settled, with fresh views.
	if err := run.views(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// customers names each item's customer by id: an item naming it by key takes
// the id of the merchant's customer holding the key, every key resolved in
// one read before the sync's transactions. An item naming both, a key no key
// can be or one no customer holds is refused alone, naming no customer:
// refused holds its error by index. The usage is copied, never changed in
// place.
func (s Syncer) customers(ctx context.Context, merchant uuid.UUID, usage []billing.UsageItem) ([]billing.UsageItem, map[int]error, error) {
	refused := map[int]error{}
	var keys []string
	for i, u := range usage {
		switch {
		case u.CustomerKey == "":
		case !u.CustomerID.IsZero():
			refused[i] = invalid("customer_key", "name the customer by customer_id or customer_key, not both")
		default:
			if err := customerkey.Check(u.CustomerKey); err != nil {
				refused[i] = invalid("customer_key", "%s", err)
				continue
			}
			keys = append(keys, u.CustomerKey)
		}
	}
	if len(keys) == 0 && len(refused) == 0 {
		return usage, refused, nil
	}
	found, err := customerkey.Resolve(ctx, s.DB.Gen(ctx), merchant, keys)
	if err != nil {
		return nil, nil, err
	}
	usage = slices.Clone(usage)
	for i, u := range usage {
		if u.CustomerKey == "" {
			continue
		}
		id, ok := found[u.CustomerKey]
		if !ok && refused[i] == nil {
			refused[i] = apperr.New(http.StatusNotFound, billing.CodeCustomerNotFound, "no customer of the merchant holds the key").WithParam("customer_key")
		}
		if refused[i] != nil {
			id = billing.CustomerID{}
		}
		usage[i].CustomerID = id
	}
	return usage, refused, nil
}

// errLockBudget answers a sync that could not take its locks within
// lockBudget: it committed nothing and is sent again.
var errLockBudget = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "the sync could not take its locks in time; retry it")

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

// withinTimeout is a sync's last statement: one that ran past its timeout
// less the margin rolls back.
func (r *syncRun) withinTimeout() error {
	elapsed, err := r.q.SyncElapsed(r.ctx)
	if err != nil {
		return err
	}
	if time.Duration(elapsed)*time.Microsecond > limits.SyncTimeout-commitMargin {
		return apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "the sync ran too long to commit; retry it")
	}
	return nil
}

// syncRun is one sync's transaction.
type syncRun struct {
	Syncer
	ctx      context.Context
	q        *gen.Queries
	merchant uuid.UUID
	now      time.Time
	p        billing.SyncUsageParams
	ledger   *ledger.Service
	failed   func(billing.UsageItem) []ledger.FailedUsageWindow
	// refusedKeys are the items refused for how they name their customer, by
	// index (Syncer.customers).
	refusedKeys map[int]error
	// began is the sync's start by the real clock.
	began time.Time

	stream gen.BillingUsageStream
	result *billing.SyncUsageResult
	prefix prefix
	// settled is the usage it settled, which the store takes before it
	// commits.
	settled *ledger.UsageSettlement
	// storedQueued are the items an earlier attempt stored whose postings
	// the sync queues.
	storedQueued []eventstore.UsageEvent
	// viewable are the currencies and units the views may be asked in.
	viewable map[string]bool
	// closed is a sync of a closed stream, which holds nothing.
	closed bool
}

// prefix is the run of new usage items a sync may settle: from first, the
// items whose numbers follow on (end exclusive). gap is an item at end that
// skips a number.
type prefix struct {
	first, end int
	gap        bool
}

// usagePrefix finds the sync's prefix of new usage: items at or below the
// stream's settled number are resends.
func (r *syncRun) usagePrefix() prefix {
	through := r.stream.SettledThroughN
	var p prefix
	for p.first < len(r.p.Usage) && r.p.Usage[p.first].N <= through {
		p.first++
	}
	last := through
	p.end = p.first
	for i := p.first; i < len(r.p.Usage); i++ {
		u := r.p.Usage[i]
		if u.N != last+1 {
			p.gap = true
			break
		}
		last = u.N
		p.end = i + 1
	}
	return p
}

func (r *syncRun) sync() (*billing.SyncUsageResult, error) {
	if err := r.lockStream(); err != nil {
		return nil, err
	}
	if _, err := r.q.ReadMerchantSettingsLock(r.ctx, r.merchant); err != nil {
		return nil, err
	}
	r.prefix = r.usagePrefix()
	r.result = &billing.SyncUsageResult{Views: []billing.View{}, LimitSets: make([]*billing.LimitSet, len(r.p.Views)), RefusedViews: []billing.ViewRefusal{}, Pricing: []billing.ViewPricing{},
		Usage: billing.UsageItemsResult{Refused: []billing.UsageItemRefusal{}}}
	// Usage settles first, always.
	through, err := r.settle()
	if err != nil {
		return nil, err
	}
	if err := r.ledger.FinishUsageActions(r.ctx, r.q, r.settled.Changed()); err != nil {
		return nil, err
	}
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
	if err := r.q.SettleUsageStream(r.ctx, gen.SettleUsageStreamParams{SettledThroughN: through, MerchantID: r.merchant, ID: r.stream.ID}); err != nil {
		return nil, err
	}
	lastSync := r.stream.LastSyncAt
	if closedAt == nil && r.now.After(lastSync) {
		lastSync = r.now
	}
	expires := lastSync.Add(limits.StreamLifetime)
	if closedAt != nil && closedAt.Before(expires) {
		expires = *closedAt
	}
	live, err := r.q.CountLiveUsageStreams(r.ctx, gen.CountLiveUsageStreamsParams{MerchantID: r.merchant, LiveSince: limits.StreamLiveSince(r.now)})
	if err != nil {
		return nil, err
	}
	r.result.Stream = billing.UsageStream{ID: r.p.StreamID, ExpiresAt: expires}
	r.result.Usage.ThroughN = through
	r.result.Gates = int(max(live, 1))
	if err := r.store(); err != nil {
		return nil, err
	}
	return r.result, nil
}

// openAccounts opens a new customer's accounts, and queues their postings,
// in a short transaction of its own ahead of the sync's: syncs that carry its
// first usage wait on each other only for that, never for each other's whole
// sync. Only items the sync will take count: those its checks pass and the
// ingest window holds, in the run after the stream's settled number, on a
// stream that is kept, while the event store answers. Accounts the replica
// queued, not yet due for posting, write nothing.
func (s Syncer) openAccounts(ctx context.Context, merchantID uuid.UUID, p billing.SyncUsageParams) error {
	if store := s.DB.EventStore(); store == nil || store.Availability() != nil {
		return nil
	}
	now := s.Now()
	from, to := now.Add(-retention.UsageIngestWindow), now.Add(retention.UsageClockSkew)
	check := &syncRun{Syncer: s}
	takes := func(u billing.UsageItem) bool {
		return check.checkItem(u) == nil && (u.OccurredAt.IsZero() || !u.OccurredAt.Before(from) && !u.OccurredAt.After(to))
	}
	var usable []billing.UsageItem
	for _, u := range p.Usage {
		if takes(u) {
			usable = append(usable, u)
		}
	}
	if len(s.Ledger.NewUsageAccounts(ctx, merchantID, usable, now)) == 0 {
		return nil
	}
	return s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "transaction_timeout", Value: strconv.Itoa(int(limits.SyncTimeout / time.Millisecond)), IsLocal: true}); err != nil {
			return err
		}
		if err := setLockTimeout(ctx, q, lockBudget); err != nil {
			return err
		}
		id := p.StreamID.UUID()
		settled, err := q.GetUsageStreamSettled(ctx, gen.GetUsageStreamSettledParams{MerchantID: merchantID, ID: id})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			sec, nsec := id.Time().UnixTime()
			if time.Unix(sec, nsec).Before(now.Add(-(retention.UsageStreams - streamIDSkew))) {
				return nil // the sync answers usage_stream_not_found
			}
			if len(p.Usage) > 0 {
				settled = p.Usage[0].N - 1
			}
		case err != nil:
			return err
		}
		var taken []billing.UsageItem
		for next, i := settled+1, 0; i < len(p.Usage); i++ {
			u := p.Usage[i]
			if u.N < next {
				continue
			}
			if u.N > next {
				break // past a gap: refused usage_out_of_order
			}
			next++
			if takes(u) {
				taken = append(taken, u)
			}
		}
		return s.Ledger.WithDatabase(s.DB.NewWithPgxTx(tx)).OpenUsageAccounts(ctx, q, merchantID, s.Ledger.NewUsageAccounts(ctx, merchantID, taken, now))
	})
}

// lockStream locks the stream, creating it on its first sync, and renews it
// unless it was closed. An id older than the replay horizon with no stream
// names one that may already be forgotten: its usage must not post again.
func (r *syncRun) lockStream() error {
	id := r.p.StreamID.UUID()
	row, err := r.q.LockUsageStream(r.ctx, gen.LockUsageStreamParams{MerchantID: r.merchant, ID: id})
	switch {
	case err == nil:
	case errors.Is(err, pgx.ErrNoRows):
		sec, nsec := id.Time().UnixTime()
		if time.Unix(sec, nsec).Before(r.now.Add(-(retention.UsageStreams - streamIDSkew))) {
			return apperr.New(http.StatusNotFound, billing.CodeUsageStreamNotFound, "the stream is older than the replay horizon and no longer kept").WithParam("stream_id")
		}
		// A batch job numbers its items from its own cursor: a new stream
		// starts just before its first item.
		base := int64(0)
		if len(r.p.Usage) > 0 {
			base = r.p.Usage[0].N - 1
		}
		row, err = r.q.InsertUsageStream(r.ctx, gen.InsertUsageStreamParams{MerchantID: r.merchant, ID: id, Now: r.now, SettledThroughN: base,
			MintedAt: time.Unix(sec, nsec).UTC()})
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
// limits alike, once its usage committed: until then that usage counts both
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
		for _, h := range r.p.Holds {
			if h.Amount > 0 && (r.Allows == nil || r.Allows(h.CustomerID)) {
				holds = append(holds, admissionstate.Hold{Customer: h.CustomerID.UUID(), Limit: h.Limit, Unit: h.Unit, Amount: h.Amount})
			}
		}
	}
	if err := store.ReplaceHolds(ctx, r.merchant, r.stream.ID, r.now, holds); err != nil && r.DB.Log != nil {
		r.DB.Log.WarnContext(ctx, "usage sync: the stream's usage holds were not replaced", "stream_id", r.stream.ID, logx.Err(err))
	}
}

// settle settles the sync's new usage, the run that follows the stream's
// settled number, in order, all of it or none: through_n covers what
// settled. Items at or below the settled number settled before and answer
// nothing; items past a gap are refused usage_out_of_order and not settled.
// New items whose earliest attempt could be older than the store keeps raw
// events (less expiryMargin) are refused as usage_expired: an earlier attempt
// of them may have been stored and dropped since, so storing them again could
// count them twice (attemptedSince).
func (r *syncRun) settle() (int64, error) {
	through := r.stream.SettledThroughN
	first, end := r.prefix.first, r.prefix.end
	if r.prefix.gap {
		next := through + 1
		if end > first {
			next = r.p.Usage[end-1].N + 1
		}
		for j := end; j < len(r.p.Usage); j++ {
			r.refuseWire(r.p.Usage[j].N, apperr.New(http.StatusConflict, billing.CodeUsageOutOfOrder,
				fmt.Sprintf("usage item %d skips %d, which the stream has not settled", r.p.Usage[j].N, next)).WithParam(fmt.Sprintf("usage[%d].n", j)))
		}
	}
	if end == first {
		r.sortRefused()
		return through, nil
	}
	if store := r.DB.EventStore(); store != nil && r.attemptedSince(first, end, time.Now()).Before(time.Now().Add(-(store.EventsKept() - expiryMargin))) { //openrails:clock the store keeps raw events by real time
		err := apperr.New(http.StatusUnprocessableEntity, billing.CodeUsageExpired,
			"the stream has not settled for longer than the event store keeps raw usage; its unsettled usage is not billed")
		for i := first; i < end; i++ {
			r.refuse(i, err)
		}
		if err := r.raiseExpired(first, end); err != nil {
			return 0, err
		}
		r.sortRefused()
		return r.p.Usage[end-1].N, nil
	}
	// A resend's earlier attempt may have reached the store before its
	// commit failed. The first copy wins: an item it stored is settled as
	// stored (answered, charged and queued as its copy says) and not stored
	// again, whatever intake would decide now; what it took of metered
	// entitlements rolled back with that attempt, and intake takes it again.
	// A first send has no copies: it reads nothing.
	if store := r.DB.EventStore(); store != nil && r.p.Resend {
		probe := make([]eventstore.UsageEvent, 0, end-first)
		for i := first; i < end; i++ {
			u := r.p.Usage[i]
			probe = append(probe, eventstore.UsageEvent{EventID: eventstore.StreamEventID(billing.MerchantID(r.merchant), r.stream.ID, u.N), CustomerID: u.CustomerID})
		}
		stored, err := store.StoredSince(r.ctx, r.attemptedSince(first, end, time.Time{}), probe)
		if err != nil {
			return 0, err
		}
		r.settled.SetStored(stored)
	}
	stored := r.settled.Stored()
	var copies []eventstore.UsageEvent
	var items []ledger.UsageItem
	var index []int
	for i := first; i < end; i++ {
		u := r.p.Usage[i]
		if copy, ok := stored[eventstore.StreamEventID(billing.MerchantID(r.merchant), r.stream.ID, u.N)]; ok {
			if copy.Outcome == eventstore.UsageRefused {
				r.refuseWire(u.N, storedRefusal(copy.Refusal, i))
			} else {
				copies = append(copies, copy)
			}
			continue
		}
		if err := r.refusedKeys[i]; err != nil {
			r.refuse(i, prefixParam(err, fmt.Sprintf("usage[%d]", i)))
			continue
		}
		item, err := r.usageItem(u)
		if err != nil {
			if _, coded := asCoded(err); !coded {
				return 0, err
			}
			r.refuse(i, prefixParam(err, fmt.Sprintf("usage[%d]", i)))
			continue
		}
		r.identify(&item, u)
		items = append(items, item)
		index = append(index, i)
	}
	if len(copies) > 0 {
		queued, err := r.ledger.StoredUsage(r.ctx, r.q, r.settled, r.merchant, copies)
		if err != nil {
			return 0, err
		}
		r.storedQueued = queued
	}
	if len(items) > 0 || len(copies) > 0 {
		results, err := r.intake(items, copies)
		if err != nil {
			return 0, err
		}
		for j, res := range results {
			if res.Err == nil {
				continue
			}
			if _, coded := asCoded(res.Err); !coded {
				return 0, res.Err
			}
			r.refuse(index[j], prefixParam(res.Err, fmt.Sprintf("usage[%d]", index[j])))
		}
	}
	r.sortRefused()
	return r.p.Usage[end-1].N, nil
}

// attemptedSince is the earliest any attempt of the new items first to end
// could have reached the store: after the stream last settled further and
// after the earliest of them occurred, less clockSkew. None counts as later
// than the real clock. An item that names no instant occurred at intake,
// each attempt: it counts as undated, now for its expiry, and zero, bounding
// nothing, for finding an earlier attempt's copy.
func (r *syncRun) attemptedSince(first, end int, undated time.Time) time.Time {
	var earliest time.Time
	for i := first; i < end; i++ {
		at := r.p.Usage[i].OccurredAt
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
	since := r.stream.SettledAt
	if earliest.After(since) {
		since = earliest
	}
	return since.UTC().Add(-clockSkew)
}

// storedRefusal answers an item whose stored copy was refused with code.
func storedRefusal(code billing.ErrorCode, i int) error {
	status, meaning := http.StatusUnprocessableEntity, "the usage item was refused when an earlier attempt stored it"
	if info, ok := billing.LookupErrorCode(code); ok {
		status = info.Status
		if info.Meaning != "" {
			meaning = info.Meaning
		}
	}
	return apperr.New(status, code, meaning).WithParam(fmt.Sprintf("usage[%d]", i))
}

// refuseWire answers an item refused without settling it.
func (r *syncRun) refuseWire(n int64, err error) {
	status, details := Details(err)
	r.result.Usage.Refused = append(r.result.Usage.Refused, billing.UsageItemRefusal{N: n, Status: status, Error: &details})
}

// refuse answers a new item refused as it settled, and has the store keep it
// with its code.
func (r *syncRun) refuse(i int, err error) {
	u := r.p.Usage[i]
	r.refuseWire(u.N, err)
	_, details := Details(err)
	// An item that names no instant is kept at its stream's: the same on
	// every attempt, so its copies collapse.
	occurred := u.OccurredAt.UTC()
	if u.OccurredAt.IsZero() {
		sec, nsec := r.stream.ID.Time().UnixTime()
		occurred = time.Unix(sec, nsec).UTC()
	}
	admitted := occurred
	if u.AdmittedAt != nil {
		admitted = u.AdmittedAt.UTC()
	}
	r.settled.Refuse(eventstore.UsageEvent{EventID: eventstore.StreamEventID(billing.MerchantID(r.merchant), r.stream.ID, u.N),
		CustomerID: u.CustomerID, Currency: ledger.NormalizeCurrency(string(u.Currency)), EventType: u.EventType, Invoker: u.Invoker,
		InvokerType: string(u.InvokerType), Refusal: details.Code, Source: u.Source, SourceID: u.SourceID, StreamID: r.stream.ID, N: uint64(max(u.N, 0)),
		OccurredAt: occurred, AdmittedAt: admitted})
}

func (r *syncRun) sortRefused() {
	slices.SortFunc(r.result.Usage.Refused, func(a, b billing.UsageItemRefusal) int { return cmp.Compare(a.N, b.N) })
}

// raiseExpired raises usage.batch_expired about the stream's items first to
// end, refused as expired.
func (r *syncRun) raiseExpired(first, end int) error {
	from, to := r.p.Usage[first].N, r.p.Usage[end-1].N
	stream := billing.UsageStreamID(r.stream.ID).String()
	evidence, err := json.Marshal(map[string]any{"stream_id": stream, "first_n": from, "last_n": to, "items": end - first,
		"settled_at": r.stream.SettledAt.UTC().Format(time.RFC3339Nano)})
	if err != nil {
		return err
	}
	_, err = incidents.Raise(r.ctx, r.q, incidents.Incident{Merchant: r.merchant, Type: incidents.UsageBatchExpired,
		Subject: fmt.Sprintf("%s:%d-%d", stream, from, to), Evidence: evidence,
		Action: fmt.Sprintf("Usage stream %s sent items %d-%d after not settling since %s, longer than the event store keeps raw usage: "+
			"an earlier attempt of them may have been stored and dropped since, so they were refused as usage_expired and are not billed. "+
			"Check the host's gate for an outage of that length.", stream, from, to, r.stream.SettledAt.UTC().Format(time.RFC3339))})
	return err
}

// store has the event store take the sync's events, its last step before
// it commits. A resend's earlier attempt may have reached the store before
// its commit failed: the events it holds (read in settle, from when that
// attempt could have been: attemptedSince) are not taken again. Every
// settled event's posting is queued, those too.
func (r *syncRun) store() error {
	events := r.settled.Events()
	if len(events) == 0 && len(r.storedQueued) == 0 {
		return nil
	}
	store := r.DB.EventStore()
	if store == nil {
		return eventstore.Required("usage")
	}
	held := r.settled.Stored()
	queued := slices.Clone(r.storedQueued)
	var fresh []eventstore.UsageEvent
	for _, e := range events {
		if e.Outcome != eventstore.UsageRefused {
			queued = append(queued, e)
		}
		if _, ok := held[e.EventID]; !ok {
			fresh = append(fresh, e)
		}
	}
	if err := r.ledger.QueueUsage(r.ctx, r.q, r.merchant, queued); err != nil {
		return err
	}
	if err := store.InsertUsage(r.ctx, fresh); err != nil {
		return err
	}
	return failpoint.Hit(r.ctx, failpoint.Site{Point: failpoint.AfterStore, Kind: FailpointKind, Operation: r.stream.ID})
}

// checkItem refuses an item no settlement takes.
func (r *syncRun) checkItem(u billing.UsageItem) error {
	switch {
	case u.CustomerID.IsZero():
		return invalid("customer_id", "customer_id or customer_key is required")
	case r.Allows != nil && !r.Allows(u.CustomerID):
		return apperr.New(http.StatusForbidden, billing.CodeServiceCredentialCustomerScopeDenied, "the credential's customer scope does not include the customer").WithParam("customer_id")
	case len(u.SourceID) > 255 || len(u.Source) > 255:
		return invalid("source_id", "source and source_id must be at most 255 bytes")
	case u.Outcome != "" && u.Outcome != billing.UsageSucceeded && u.Outcome != billing.UsageFailed:
		return invalid("outcome", `outcome must be "succeeded" or "failed"`)
	case u.InvokerType != "" && u.InvokerType != billing.InvokerTypeCustomer && u.InvokerType != billing.InvokerTypeDelegated:
		return invalid("invoker_type", `invoker_type must be "customer" or "delegated"`)
	}
	return nil
}

// usageItem is a stream's usage report as intake takes it, priced by the
// cards in force and counted by its meters.
func (r *syncRun) usageItem(u billing.UsageItem) (ledger.UsageItem, error) {
	if err := r.checkItem(u); err != nil {
		return ledger.UsageItem{}, err
	}
	item := ledger.UsageItem{Customer: billing.CustomerID(u.CustomerID), Invoker: u.Invoker, Delegated: u.InvokerType == billing.InvokerTypeDelegated,
		Currency: string(u.Currency), EventType: u.EventType, Dimensions: u.Dimensions, Metadata: u.Metadata, Amount: u.Amount,
		Failed: u.Outcome == billing.UsageFailed, OccurredAt: u.OccurredAt, AdmittedAt: u.AdmittedAt, Source: u.Source, SourceID: u.SourceID}
	if item.Failed {
		item.FailedWindows = r.failed(u)
	}
	return item, nil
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

// clampHolds caps each usage hold, on the balance too, at limits.MaxUnits. A
// hold is short, each sync replaces it and it only makes limits stricter, so
// an absurd one (open tickets of absurd estimates) holds the most rather than
// failing the sync, which would leave the gate's every customer unsettled.
func clampHolds(holds []billing.UsageHold) []billing.UsageHold {
	out := slices.Clone(holds)
	for i := range out {
		out[i].Amount = min(out[i].Amount, limits.MaxUnits)
	}
	return out
}
