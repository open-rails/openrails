// Package usagestreams syncs usage streams: in one transaction per sync it
// settles a stream's usage in order, as far as its time allows, and replaces
// its usage holds; once it committed it inserts the usage into the event
// store and answers views of the customers it serves.
//
// A sync locks its stream, shares the merchant's catalog fence, and locks
// customers in ID order before settling new usage. Stream progress, balance
// alerts, and the usage delivery envelope commit in the same transaction.
// Delivery runs after commit, and views are read in batches from a snapshot
// (views.go).
package usagestreams

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/open-rails/openrails/internal/api"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/integrations/fx"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/admission"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/modules/money"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/usagedelivery"
)

// Bookkeeping constants. None is a setting: only speed depends on them.
const (
	// maxReceipts and maxReceiptBytes bound the receipts a stream keeps: a
	// gate resends only what its lost replies left unacknowledged.
	maxReceipts     = 64
	maxReceiptBytes = 128 << 10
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
	// probeBudget bounds the event store's ping before the commit.
	probeBudget = time.Second
	// The committed usage's insert: at most insertAttempts tries, insertRetry
	// apart and doubling, within insertBudget.
	insertAttempts = 3
	insertRetry    = 100 * time.Millisecond
	insertBudget   = limits.SyncTimeout
)

// A sync settles its new usage in chunks of at most UsageChunkItems items
// naming at most UsageChunkCustomers customers, each one intake, and starts
// no chunk after the first once UsageBudget of it has passed: the rest is
// left for the next sync. A chunk takes well under commitMargin.
const (
	UsageBudget         = 2 * time.Second
	UsageChunkItems     = 250
	UsageChunkCustomers = 100
)

// FailpointKind names a usage sync at failpoint.AfterChunk and, between its
// commit and its insert, failpoint.Committed.
const FailpointKind = "usage-sync"

// Syncer syncs streams of the context's merchant.
type Syncer struct {
	DB       *db.DB
	Money    *money.MoneyService
	Admitter *admission.Admitter
	FX       *fx.Rates
	// FailedWindows are the windows a failed report counts toward; read
	// before the sync's transaction.
	FailedWindows func(ctx context.Context, customer identity.CustomerID, invokerType billing.InvokerType, currency string) ([]money.FailedUsageWindow, error)
	// Allows is the credential's customer scope.
	Allows func(billing.CustomerID) bool
	Now    func() time.Time
}

// receipt is what one settlement of a stream answered. A refused item keeps
// only its number and code.
type receipt struct {
	FromN    int64          `json:"from_n"`
	ThroughN int64          `json:"through_n"`
	Digests  []string       `json:"digests"`
	Refused  []refusedEntry `json:"refused"`
}

// digest is the digest the receipt keeps for item n; false when it keeps
// none, as a receipt written before per-item digests.
func (rc receipt) digest(n int64) (string, bool) {
	i := n - rc.FromN
	if int64(len(rc.Digests)) != rc.ThroughN-rc.FromN+1 || i < 0 || i >= int64(len(rc.Digests)) {
		return "", false
	}
	return rc.Digests[i], true
}

type refusedEntry struct {
	N    int64             `json:"n"`
	Code billing.ErrorCode `json:"code"`
}

// answer is a refused item's answer rebuilt from its receipt.
func (e refusedEntry) answer() billing.UsageItemRefusal {
	status, typ, meaning := http.StatusUnprocessableEntity, billing.ErrorType(""), "the usage item was refused when it settled"
	if info, ok := billing.LookupErrorCode(e.Code); ok {
		status, typ = info.Status, info.Type
		if info.Meaning != "" {
			meaning = info.Meaning
		}
	}
	if typ == "" {
		typ = api.TypeForCode(status, e.Code)
	}
	return billing.UsageItemRefusal{N: e.N, Status: status, Error: &billing.ErrorDetails{Type: typ, Code: e.Code,
		Message: fmt.Sprintf("usage item %d was refused when it settled: %s", e.N, meaning)}}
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
	// A failed report's windows come from the merchant's policies.
	type windowKey struct {
		customer    billing.CustomerID
		invokerType billing.InvokerType
		currency    string
	}
	failed := map[windowKey][]money.FailedUsageWindow{}
	for _, u := range p.Usage {
		if u.Outcome != billing.UsageFailed || u.CustomerID.IsZero() || moneyutil.ValidateCurrency(money.NormalizeCurrency(string(u.Currency))) != nil {
			continue
		}
		k := windowKey{u.CustomerID, cmp.Or(u.InvokerType, billing.InvokerTypeCustomer), money.NormalizeCurrency(string(u.Currency))}
		if _, ok := failed[k]; ok || s.FailedWindows == nil {
			continue
		}
		if failed[k], err = s.FailedWindows(ctx, identity.CustomerID(u.CustomerID), k.invokerType, k.currency); err != nil {
			return nil, err
		}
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
		now := s.Now().UTC().Truncate(time.Microsecond)
		d := s.DB.NewWithPgxTx(tx)
		run = &syncRun{Syncer: s, ctx: ctx, q: q, merchant: mid.UUID(), now: now, p: p, began: began, settled: money.NewUsageSettlement(s.DB.EventStore()),
			money: s.Money.WithDatabase(d), failed: func(u billing.UsageItem) []money.FailedUsageWindow {
				return failed[windowKey{u.CustomerID, cmp.Or(u.InvokerType, billing.InvokerTypeCustomer), money.NormalizeCurrency(string(u.Currency))}]
			}}
		var err error
		if out, err = run.sync(); err != nil {
			return err
		}
		if err := run.settled.Enqueue(ctx, q, mid.UUID(), run.stream.ID); err != nil {
			return err
		}
		if err := run.probe(); err != nil {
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
	run.insert(ctx)
	// A failure here leaves the sync committed: its answer is lost, and the
	// gate's resend answers the receipts and fresh views.
	if err := run.views(ctx); err != nil {
		return nil, err
	}
	return out, nil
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

// probe refuses settlement when the event store is out of reach.
func (r *syncRun) probe() error {
	ctx, cancel := context.WithTimeout(r.ctx, probeBudget)
	defer cancel()
	return r.settled.Ping(ctx)
}

// insert tries pending deliveries for this stream after commit, including
// receipts a client resent. The worker takes anything the request leaves.
func (r *syncRun) insert(ctx context.Context) {
	if len(r.p.Usage) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), insertBudget)
	defer cancel()
	ids, err := r.DB.Gen(ctx).ListStreamUsageDeliveries(ctx, gen.ListStreamUsageDeliveriesParams{
		MerchantID: r.merchant, StreamID: r.stream.ID, RowLimit: insertAttempts,
	})
	for _, id := range ids {
		args := usagedelivery.Args{MerchantID: r.merchant, DeliveryID: id}
		err = usagedelivery.Deliver(ctx, r.DB, args)
		for attempt, wait := 1, insertRetry; err != nil && attempt < insertAttempts && pause(ctx, wait); attempt, wait = attempt+1, 2*wait {
			err = usagedelivery.Deliver(ctx, r.DB, args)
		}
		if err != nil {
			break
		}
	}
	if err != nil && r.DB.Log != nil {
		r.DB.Log.WarnContext(ctx, "usage sync: committed usage is awaiting delivery", "stream_id", r.stream.ID, logx.Err(err))
	}
}

// pause waits d, or reports false once ctx is done.
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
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
	money    *money.MoneyService
	failed   func(billing.UsageItem) []money.FailedUsageWindow
	// began is the sync's start by the real clock.
	began time.Time

	stream gen.BillingUsageStream
	result *billing.SyncUsageResult
	prefix prefix
	// settled is the usage it settled, inserted once it committed.
	settled *money.UsageSettlement
	// viewable are the currencies and units the views may be asked in.
	viewable map[string]bool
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
	if r.prefix.first < r.prefix.end {
		customers := make([]uuid.UUID, 0, r.prefix.end-r.prefix.first)
		for _, item := range r.p.Usage[r.prefix.first:r.prefix.end] {
			if item.CustomerID.IsZero() || r.Allows != nil && !r.Allows(item.CustomerID) {
				continue
			}
			customers = append(customers, item.CustomerID.UUID())
		}
		if err := r.q.LockBalanceCustomers(r.ctx, gen.LockBalanceCustomersParams{
			MerchantID: r.merchant, CustomerIds: customers,
		}); err != nil {
			return nil, err
		}
	}
	r.result = &billing.SyncUsageResult{Views: []billing.View{}, LimitSets: make([]*billing.LimitSet, len(r.p.Views)), RefusedViews: []billing.ViewRefusal{}, Pricing: []billing.ViewPricing{},
		Usage: billing.UsageItemsResult{Refused: []billing.UsageItemRefusal{}}}
	// Usage settles first, always.
	through, receipts, err := r.settle()
	if err != nil {
		return nil, err
	}
	if err := r.money.FinishUsageActions(r.ctx, r.q, r.settled.Changed()); err != nil {
		return nil, err
	}
	closedAt := r.stream.ClosedAt
	if r.p.Close || closedAt != nil {
		if err := r.q.ClearUsageHolds(r.ctx, gen.ClearUsageHoldsParams{MerchantID: r.merchant, StreamID: r.stream.ID}); err != nil {
			return nil, err
		}
	} else if err := r.replaceHolds(); err != nil {
		return nil, err
	}
	if r.p.Close && closedAt == nil {
		if err := r.q.CloseUsageStream(r.ctx, gen.CloseUsageStreamParams{ClosedAt: r.now, MerchantID: r.merchant, ID: r.stream.ID}); err != nil {
			return nil, err
		}
		closedAt = &r.now
		if r.now.Before(r.stream.CreatedAt) {
			closedAt = &r.stream.CreatedAt
		}
	}
	encoded, err := encodeReceipts(receipts)
	if err != nil {
		return nil, err
	}
	if err := r.q.UpdateUsageStreamSettlement(r.ctx, gen.UpdateUsageStreamSettlementParams{SettledThroughN: through, Receipts: encoded, MerchantID: r.merchant, ID: r.stream.ID}); err != nil {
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
	return r.result, nil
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
		row, err = r.q.InsertUsageStream(r.ctx, gen.InsertUsageStreamParams{MerchantID: r.merchant, ID: id, Now: r.now, SettledThroughN: base})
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

// replaceHolds replaces the stream's usage holds, on the balance and limits
// alike, writing only the ones that changed: its own rows, never the
// customer's. In the transaction that settles usage, the usage takes its
// hold's place at once.
func (r *syncRun) replaceHolds() error {
	type line struct {
		customer    uuid.UUID
		limit, unit string
	}
	want := map[line]int64{}
	for _, h := range r.p.Holds {
		if h.Amount == 0 || (r.Allows != nil && !r.Allows(h.CustomerID)) {
			continue
		}
		k := line{h.CustomerID.UUID(), h.Limit, h.Unit}
		want[k] = satAdd(want[k], h.Amount)
	}
	rows, err := r.q.ListUsageHolds(r.ctx, gen.ListUsageHoldsParams{MerchantID: r.merchant, StreamID: r.stream.ID})
	if err != nil {
		return err
	}
	have := map[line]int64{}
	for _, row := range rows {
		k := line{row.CustomerID, row.LimitKey, row.Unit}
		have[k] = row.Amount
		if _, kept := want[k]; !kept {
			if err := r.q.DeleteUsageHold(r.ctx, gen.DeleteUsageHoldParams{MerchantID: r.merchant, StreamID: r.stream.ID,
				CustomerID: k.customer, LimitKey: k.limit, Unit: k.unit}); err != nil {
				return err
			}
		}
	}
	keys := slices.Collect(func(yield func(line) bool) {
		for k := range want {
			if !yield(k) {
				return
			}
		}
	})
	slices.SortFunc(keys, func(a, b line) int {
		return cmp.Or(compareUUID(a.customer, b.customer), strings.Compare(a.limit, b.limit), strings.Compare(a.unit, b.unit))
	})
	for _, k := range keys {
		if have[k] == want[k] {
			continue
		}
		if err := r.q.UpsertUsageHold(r.ctx, gen.UpsertUsageHoldParams{MerchantID: r.merchant, StreamID: r.stream.ID, CustomerID: k.customer,
			LimitKey: k.limit, Unit: k.unit, Amount: want[k], Now: r.now}); err != nil {
			return err
		}
	}
	return nil
}

// settle settles the sync's usage prefix in order and answers what it
// resent: through_n covers what settled, and items past it are neither
// settled nor refused.
func (r *syncRun) settle() (int64, []receipt, error) {
	var receipts []receipt
	if err := json.Unmarshal(r.stream.Receipts, &receipts); err != nil {
		return 0, nil, fmt.Errorf("decode stream receipts: %w", err)
	}
	through := r.stream.SettledThroughN
	refuse := func(n int64, err error) {
		status, details := Details(err)
		r.result.Usage.Refused = append(r.result.Usage.Refused, billing.UsageItemRefusal{N: n, Status: status, Error: &details})
	}
	// Resent items answer their settlements' receipts.
	digests := make([]string, len(r.p.Usage))
	for i, u := range r.p.Usage {
		digests[i] = itemDigest(u)[:16]
	}
	first := r.prefix.first
	for _, rc := range receipts {
		for i := 0; i < first; i++ {
			n := r.p.Usage[i].N
			if n < rc.FromN || n > rc.ThroughN {
				continue
			}
			want, ok := rc.digest(n)
			if !ok {
				refuse(n, apperr.New(http.StatusConflict, billing.CodeResourceConflict,
					fmt.Sprintf("usage item %d was settled under a receipt that cannot check it", n)).WithParam(fmt.Sprintf("usage[%d]", i)))
				continue
			}
			if digests[i] != want {
				refuse(n, apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused,
					fmt.Sprintf("usage item %d was settled with other terms", n)).WithParam(fmt.Sprintf("usage[%d]", i)))
				continue
			}
			for _, ref := range rc.Refused {
				if n == ref.N {
					r.result.Usage.Refused = append(r.result.Usage.Refused, ref.answer())
				}
			}
		}
	}
	// New items settle in order, chunk by chunk while the sync has time; a
	// gap stops them once every item before it settled.
	var refusals []billing.UsageItemRefusal
	refuseNew := func(i int, err error) {
		status, details := Details(err)
		refusals = append(refusals, billing.UsageItemRefusal{N: r.p.Usage[i].N, Status: status, Error: &details})
	}
	end := first
	for end < r.prefix.end {
		if end > first {
			if err := failpoint.Hit(r.ctx, failpoint.Site{Point: failpoint.AfterChunk, Kind: FailpointKind, Operation: r.stream.ID}); err != nil {
				return 0, nil, err
			}
			if time.Since(r.began) > UsageBudget {
				break
			}
		}
		stop := r.chunkEnd(end)
		var items []money.UsageItem
		var index []int
		for i := end; i < stop; i++ {
			u := r.p.Usage[i]
			item, err := r.usageItem(u)
			if err != nil {
				if _, coded := asCoded(err); !coded {
					return 0, nil, err
				}
				refuseNew(i, prefixParam(err, fmt.Sprintf("usage[%d]", i)))
				continue
			}
			r.identify(&item, u)
			items = append(items, item)
			index = append(index, i)
		}
		if len(items) > 0 {
			results, err := r.intake(items)
			if err != nil {
				return 0, nil, err
			}
			for j, res := range results {
				i := index[j]
				if res.Err != nil {
					if _, coded := asCoded(res.Err); !coded {
						return 0, nil, res.Err
					}
					refuseNew(i, prefixParam(res.Err, fmt.Sprintf("usage[%d]", i)))
				}
			}
		}
		end = stop
	}
	if r.prefix.gap && end == r.prefix.end {
		next := through + 1
		if end > first {
			next = r.p.Usage[end-1].N + 1
		}
		for j := end; j < len(r.p.Usage); j++ {
			refuse(r.p.Usage[j].N, apperr.New(http.StatusConflict, billing.CodeUsageOutOfOrder,
				fmt.Sprintf("usage item %d skips %d, which the stream has not settled", r.p.Usage[j].N, next)).WithParam(fmt.Sprintf("usage[%d].n", j)))
		}
	}
	if end == first {
		slices.SortFunc(r.result.Usage.Refused, func(a, b billing.UsageItemRefusal) int { return cmp.Compare(a.N, b.N) })
		return through, receipts, nil
	}
	last := r.p.Usage[end-1].N
	slices.SortFunc(refusals, func(a, b billing.UsageItemRefusal) int { return cmp.Compare(a.N, b.N) })
	r.result.Usage.Refused = append(r.result.Usage.Refused, refusals...)
	slices.SortFunc(r.result.Usage.Refused, func(a, b billing.UsageItemRefusal) int { return cmp.Compare(a.N, b.N) })
	rc := receipt{FromN: through + 1, ThroughN: last, Digests: digests[first:end], Refused: make([]refusedEntry, 0, len(refusals))}
	for _, ref := range refusals {
		code := billing.CodeInternalError
		if ref.Error != nil {
			code = ref.Error.Code
		}
		rc.Refused = append(rc.Refused, refusedEntry{N: ref.N, Code: code})
	}
	receipts = append(receipts, rc)
	return last, receipts, nil
}

// encodeReceipts keeps the newest receipts within maxReceipts and
// maxReceiptBytes; the newest one always stays.
func encodeReceipts(receipts []receipt) ([]byte, error) {
	if len(receipts) > maxReceipts {
		receipts = receipts[len(receipts)-maxReceipts:]
	}
	for {
		if len(receipts) == 0 {
			return []byte("[]"), nil
		}
		encoded, err := json.Marshal(receipts)
		if err != nil || len(encoded) <= maxReceiptBytes || len(receipts) == 1 {
			return encoded, err
		}
		receipts = receipts[1:]
	}
}

// checkItem refuses an item no settlement takes.
func (r *syncRun) checkItem(u billing.UsageItem) error {
	switch {
	case u.CustomerID.IsZero():
		return invalid("customer_id", "customer_id required")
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

// chunkEnd is where the chunk of the prefix from start ends: at most
// UsageChunkItems items naming at most UsageChunkCustomers customers.
func (r *syncRun) chunkEnd(start int) int {
	seen := map[billing.CustomerID]bool{}
	i := start
	for ; i < r.prefix.end && i-start < UsageChunkItems; i++ {
		if c := r.p.Usage[i].CustomerID; !seen[c] {
			if len(seen) == UsageChunkCustomers {
				break
			}
			seen[c] = true
		}
	}
	return i
}

// usageItem is a stream's usage report as intake takes it, priced by the
// cards in force and counted by its meters.
func (r *syncRun) usageItem(u billing.UsageItem) (money.UsageItem, error) {
	if err := r.checkItem(u); err != nil {
		return money.UsageItem{}, err
	}
	item := money.UsageItem{Customer: identity.CustomerID(u.CustomerID), Invoker: u.Invoker, Delegated: u.InvokerType == billing.InvokerTypeDelegated,
		Currency: string(u.Currency), EventType: u.EventType, Dimensions: u.Dimensions, Metadata: u.Metadata, Amount: u.Amount,
		Failed: u.Outcome == billing.UsageFailed, OccurredAt: u.OccurredAt, AdmittedAt: u.AdmittedAt, Source: u.Source, SourceID: u.SourceID}
	if item.Failed {
		item.FailedWindows = r.failed(u)
		if strings.TrimSpace(u.EventType) != "" {
			key, err := money.NewIdempotencyKey(money.UsageOperation(u.EventType), r.p.StreamID.String(), strconv.FormatInt(u.N, 10))
			if err != nil {
				return money.UsageItem{}, invalid("event_type", "%s", err.Error())
			}
			item.FailedKey = key
		}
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

// asCoded is a refusal in the wire's terms: an apperr, or a changed
// payload's idempotency conflict.
func asCoded(err error) (*apperr.Error, bool) {
	var coded *apperr.Error
	if errors.As(err, &coded) && coded.Status < 500 {
		return coded, true
	}
	if errors.Is(err, money.ErrIdempotencyKeyReused) {
		return apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, err.Error()), true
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

// itemDigest names an item's terms: a resend under its number must repeat
// them.
func itemDigest(u billing.UsageItem) string {
	u.OccurredAt = u.OccurredAt.UTC().Truncate(time.Microsecond)
	if u.AdmittedAt != nil {
		at := u.AdmittedAt.UTC().Truncate(time.Microsecond)
		u.AdmittedAt = &at
	}
	u.Currency = catalog.Currency(money.NormalizeCurrency(string(u.Currency)))
	raw, _ := json.Marshal(u)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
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
