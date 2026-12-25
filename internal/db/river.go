package db

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
)

// RiverJobInserter is the host's enqueue capability, without lifecycle ownership.
// InsertTx makes the financial admission and its wakeup one PostgreSQL commit;
// JobListTx and JobRetryTx wake jobs already queued in a caller's transaction.
type RiverJobInserter interface {
	InsertTx(context.Context, pgx.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error)
	InsertManyTx(context.Context, pgx.Tx, []river.InsertManyParams) ([]*rivertype.JobInsertResult, error)
	JobRetryTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error)
	JobListTx(context.Context, pgx.Tx, *river.JobListParams) (*river.JobListResult, error)
	JobDeleteTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error)
}

// runtimeBinding is what the runtime composer binds after the handle exists,
// shared by every handle derived from it: the River producer and the
// merchant configuration.
type runtimeBinding struct {
	mu           sync.RWMutex
	inserter     RiverJobInserter
	riverNow     func() time.Time
	config       MerchantConfig
	now          func() time.Time
	notices      NoticeDestinations
	events       *eventstore.Store
	usage        UsageLedger
	taxCalc      billing.TaxCalculator
	taxValuator  any
	shippingCalc billing.ShippingCalculator
}

// NoticeDestinations say whether a merchant's customers of an issuer have a
// publishing destination: a fact only such a destination takes queues its
// notice job only then. PublishesEndpoint reports whether a remote merchant
// document endpoint publishes for issuer (so OpenRails skips keeping local
// contacts for those customers).
type NoticeDestinations interface {
	Publishes(ctx context.Context, merchant billing.MerchantID, issuer string) (bool, error)
	PublishesEndpoint(ctx context.Context, merchant billing.MerchantID, issuer string) (bool, error)
}

// SetNoticeDestinations binds the merchants' notice destinations before
// serving. Every transaction-scoped DB inherits the binding.
func (d *DB) SetNoticeDestinations(destinations NoticeDestinations) {
	if d.river == nil {
		d.river = &runtimeBinding{}
	}
	d.river.mu.Lock()
	defer d.river.mu.Unlock()
	d.river.notices = destinations
}

// NoticeDestinationsOf is the notice destinations bound to the DB whose
// transaction q runs in; nil outside one, or when none is bound (an operator
// command).
func NoticeDestinationsOf(q *gen.Queries) NoticeDestinations {
	if q == nil {
		return nil
	}
	tx, ok := q.DBTX().(schemaTx)
	if !ok || tx.river == nil {
		return nil
	}
	tx.river.mu.RLock()
	defer tx.river.mu.RUnlock()
	return tx.river.notices
}

// SetBusinessClock makes the owning runtime's clock available to ledger writers.
func (d *DB) SetBusinessClock(now func() time.Time) {
	if d.river == nil {
		d.river = &runtimeBinding{}
	}
	d.river.mu.Lock()
	defer d.river.mu.Unlock()
	d.river.now = now
}

// SetRiverClock binds the clock River's scheduler uses for this runtime's
// clients. Nil leaves River on real time.
func (d *DB) SetRiverClock(now func() time.Time) {
	if d == nil {
		return
	}
	if d.river == nil {
		d.river = &runtimeBinding{}
	}
	d.river.mu.Lock()
	defer d.river.mu.Unlock()
	d.river.riverNow = now
}

// RiverNow returns River's current time: the bound test clock when one is
// injected on the runtime's River clients, else time.Now().
func (d *DB) RiverNow() time.Time {
	if d != nil && d.river != nil {
		d.river.mu.RLock()
		now := d.river.riverNow
		d.river.mu.RUnlock()
		if now != nil {
			return now()
		}
	}
	return time.Now()
}

// BusinessTimeOf returns the runtime's business time, with a known event time
// for direct writers whose transaction is not bound to a runtime.
func BusinessTimeOf(q *gen.Queries, fallback time.Time) time.Time {
	if tx, ok := q.DBTX().(schemaTx); ok && tx.river != nil {
		tx.river.mu.RLock()
		now := tx.river.now
		tx.river.mu.RUnlock()
		if now != nil {
			return now().UTC()
		}
	}
	return fallback.UTC()
}

// MerchantConfig is the merchants' configuration, which lives in a file or
// Vault, never in Postgres. The runtime binds the merchants service, which
// code holding only a database handle reads it through.
type MerchantConfig interface {
	MerchantSettings(ctx context.Context, id billing.MerchantID) (displayName string, settings billing.MerchantSettings, err error)
	// MerchantMessages is the messages document the merchant serves.
	MerchantMessages(ctx context.Context, id billing.MerchantID) (billing.MessageSettings, error)
	// StoredCurrencies are the units the merchant's document declares in its
	// file or Vault now, read past any cache: what another replica wrote.
	StoredCurrencies(ctx context.Context, id billing.MerchantID) ([]billing.PricingUnit, error)
	// MerchantNotifications is where the merchant document sends its
	// customers' notices; nil when it names nowhere.
	MerchantNotifications(ctx context.Context, id billing.MerchantID) (*billing.NotificationsConfig, error)
	// MerchantEventNotices is where the merchant document tells its host of
	// new events; nil when it names nowhere.
	MerchantEventNotices(ctx context.Context, id billing.MerchantID) (*billing.EventNoticesConfig, error)
	// LoadMerchantConfig loads the merchant's configuration unless it has
	// loaded, waiting within ctx.
	LoadMerchantConfig(ctx context.Context, id billing.MerchantID) error
}

// loadMerchantConfig loads merchant id's configuration as work of the
// merchant begins, before it holds anything. A first load writes in
// transactions of its own (the merchant's row, for its trust rules), so one
// first asked for inside a transaction holding that row would wait on the
// transaction waiting on it. Inside a transaction it is too late to wait. A
// failed load leaves its error to the reads that need the configuration.
func (b *runtimeBinding) loadMerchantConfig(ctx context.Context, id billing.MerchantID) {
	if b == nil || id.IsZero() || InCallerTransaction(ctx) {
		return
	}
	b.mu.RLock()
	config := b.config
	b.mu.RUnlock()
	if config != nil {
		_ = config.LoadMerchantConfig(ctx, id)
	}
}

// SetMerchantConfig binds the merchant configuration every handle derived
// from d reads through.
func (d *DB) SetMerchantConfig(config MerchantConfig) {
	if d == nil {
		return
	}
	if d.river == nil {
		d.river = &runtimeBinding{}
	}
	d.river.mu.Lock()
	defer d.river.mu.Unlock()
	d.river.config = config
}

// MerchantConfig is the bound merchant configuration; nil when none is bound.
func (d *DB) MerchantConfig() MerchantConfig {
	if d == nil || d.river == nil {
		return nil
	}
	d.river.mu.RLock()
	defer d.river.mu.RUnlock()
	return d.river.config
}

// SetTaxCalculator binds the host-supplied external TaxCalculator to d and
// every transaction handle derived from it.
func (d *DB) SetTaxCalculator(calc billing.TaxCalculator) {
	if d == nil {
		return
	}
	if d.river == nil {
		d.river = &runtimeBinding{}
	}
	d.river.mu.Lock()
	defer d.river.mu.Unlock()
	d.river.taxCalc = calc
}

// TaxCalculator returns the bound external TaxCalculator, or nil when none is wired.
func (d *DB) TaxCalculator() billing.TaxCalculator {
	if d == nil || d.river == nil {
		return nil
	}
	d.river.mu.RLock()
	defer d.river.mu.RUnlock()
	return d.river.taxCalc
}

// SetTaxValuator binds the sale-time asset valuator (e.g. SOL->USD Pyth bridge)
// to d and every transaction handle derived from it.
func (d *DB) SetTaxValuator(v any) {
	if d == nil {
		return
	}
	if d.river == nil {
		d.river = &runtimeBinding{}
	}
	d.river.mu.Lock()
	defer d.river.mu.Unlock()
	d.river.taxValuator = v
}

// TaxValuator returns the bound sale-time asset valuator, or nil when unset.
func (d *DB) TaxValuator() any {
	if d == nil || d.river == nil {
		return nil
	}
	d.river.mu.RLock()
	defer d.river.mu.RUnlock()
	return d.river.taxValuator
}

// SetShippingCalculator binds the host-supplied external ShippingCalculator to
// d and every transaction handle derived from it.
func (d *DB) SetShippingCalculator(calc billing.ShippingCalculator) {
	if d == nil {
		return
	}
	if d.river == nil {
		d.river = &runtimeBinding{}
	}
	d.river.mu.Lock()
	defer d.river.mu.Unlock()
	d.river.shippingCalc = calc
}

// ShippingCalculator returns the bound external ShippingCalculator, or nil when none is wired.
func (d *DB) ShippingCalculator() billing.ShippingCalculator {
	if d == nil || d.river == nil {
		return nil
	}
	d.river.mu.RLock()
	defer d.river.mu.RUnlock()
	return d.river.shippingCalc
}

// MerchantConfigOf is the merchant configuration bound to the DB q runs on,
// in a transaction or on its pool; nil when none is bound. It lives outside
// Postgres, so a read outside a transaction (a quote) reads it too.
func MerchantConfigOf(q *gen.Queries) MerchantConfig {
	if q == nil {
		return nil
	}
	h := q.DBTX()
	if s, ok := h.(schemaDBTX); ok {
		h = s.inner
	}
	var binding *runtimeBinding
	switch h := h.(type) {
	case schemaTx:
		binding = h.river
	case pooledDBTX:
		binding = h.river
	}
	if binding == nil {
		return nil
	}
	binding.mu.RLock()
	defer binding.mu.RUnlock()
	return binding.config
}

// ErrRiverTablesMissing reports a River schema that was never migrated.
var ErrRiverTablesMissing = errors.New("River's tables are missing")

// ErrNoRiverProducer is a job queued with its work where no River producer is
// bound: the work is refused with it.
var ErrNoRiverProducer = errors.New("a job queued with its work requires a bound River producer")

// ValidateRiverJobBinding must succeed before the runtime enables a producer.
// Validate during composition, before requests hold any transaction.
func (d *DB) ValidateRiverJobBinding(ctx context.Context, pool *pgxpool.Pool, schema string) error {
	if d == nil || ctx == nil {
		return fmt.Errorf("River binding requires the billing database and context")
	}
	if marked, _ := ctx.Value(transactionContextKey{}).(bool); marked || d.pgtx != nil {
		return fmt.Errorf("River binding must precede caller transactions: %w", ErrCallerTransaction)
	}
	if err := RequireSameDatabase(ctx, d.pool, pool); err != nil {
		return fmt.Errorf("River queue database: %w", err)
	}
	if schema == "" {
		return fmt.Errorf("River binding requires its actual schema")
	}
	exists, err := gen.New(pool).RiverQueueTableExists(ctx, pgx.Identifier{schema, "river_job"}.Sanitize())
	if err != nil {
		return fmt.Errorf("River queue table: %w", err)
	}
	if exists == nil || !*exists {
		return fmt.Errorf("%w from schema %q", ErrRiverTablesMissing, schema)
	}
	return nil
}

// BindInsertOnlyRiver binds an insert-only River client in schema unless a
// producer is bound: a one-off process's jobs wait there for the fleet.
func (d *DB) BindInsertOnlyRiver(ctx context.Context, schema string) error {
	if d.river != nil {
		d.river.mu.RLock()
		bound := d.river.inserter != nil
		d.river.mu.RUnlock()
		if bound {
			return nil
		}
	}
	producer, err := river.NewClient(riverpgxv5.New(d.Pool()), &river.Config{Schema: schema, SkipUnknownJobCheck: true, Logger: d.Log})
	if err != nil {
		return fmt.Errorf("River producer: %w", err)
	}
	if err := d.ValidateRiverJobBinding(ctx, d.Pool(), schema); err != nil {
		return fmt.Errorf("River producer: %w", err)
	}
	d.SetRiverJobInserter(producer)
	return nil
}

// SetRiverJobInserter is called by the runtime composer after binding validation,
// never by a producer. Nil invalidates a previously composed producer.
// Tx-scoped DBs retain this binding so composition/abort cannot leave a stale
// separately constructed producer behind.
func (d *DB) SetRiverJobInserter(inserter RiverJobInserter) {
	if d == nil {
		return
	}
	if d.river == nil {
		d.river = &runtimeBinding{}
	}
	d.river.mu.Lock()
	defer d.river.mu.Unlock()
	d.river.inserter = inserter
}

func (d *DB) InsertRiverJobTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	inserter, tx, err := d.riverTx(tx)
	if err != nil {
		return nil, err
	}
	return inserter.InsertTx(ctx, tx, args, opts)
}

// QueueRiverJobNowTx inserts args to run now, in tx. A unique job of the same
// args already waiting for later (scheduled, or retrying) is brought forward
// instead; a running one is left to finish.
func (d *DB) QueueRiverJobNowTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) error {
	result, err := d.InsertRiverJobTx(ctx, tx, args, opts)
	if err != nil || result == nil || !result.UniqueSkippedAsDuplicate || result.Job == nil {
		return err
	}
	switch result.Job.State {
	case rivertype.JobStateScheduled, rivertype.JobStateRetryable:
		return d.RetryRiverJobTx(ctx, tx, result.Job.ID)
	}
	return nil
}

// RetryRiverJobTx makes a scheduled job available now, in tx.
func (d *DB) RetryRiverJobTx(ctx context.Context, tx pgx.Tx, id int64) error {
	inserter, tx, err := d.riverTx(tx)
	if err != nil {
		return err
	}
	_, err = inserter.JobRetryTx(ctx, tx, id)
	return err
}

func (d *DB) riverTx(tx pgx.Tx) (RiverJobInserter, pgx.Tx, error) {
	if d == nil || tx == nil {
		return nil, nil, fmt.Errorf("a job queued with its work requires that work's transaction")
	}
	if d.river == nil {
		return nil, nil, ErrNoRiverProducer
	}
	d.river.mu.RLock()
	inserter := d.river.inserter
	d.river.mu.RUnlock()
	if inserter == nil {
		return nil, nil, ErrNoRiverProducer
	}
	return inserter, RiverTx(tx), nil
}

// RiverTx is tx as River takes it. River owns its SQL namespace: only our
// schema adapter is unwrapped, keeping the exact host transaction or
// savepoint and its connection.
func RiverTx(tx pgx.Tx) pgx.Tx {
	for {
		scoped, ok := tx.(schemaTx)
		if !ok {
			return tx
		}
		tx = scoped.Tx
	}
}

// InsertRiverJob enqueues args in d's own transaction, so the job commits or
// rolls back with the work that queued it.
func (d *DB) InsertRiverJob(ctx context.Context, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if d == nil || d.pgtx == nil {
		return nil, fmt.Errorf("a job queued with its work requires that work's transaction")
	}
	return d.InsertRiverJobTx(ctx, d.pgtx, args, opts)
}

// InsertRiverJobWith enqueues args in the transaction q runs in. It is
// ErrNoRiverProducer where q holds no transaction of a DB with a producer
// bound.
func InsertRiverJobWith(ctx context.Context, q *gen.Queries, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	inserter, tx, err := riverWith(q)
	if err != nil {
		return nil, err
	}
	return inserter.InsertTx(ctx, tx, args, opts)
}

// DeleteRiverJobWith deletes a job that is not running in the transaction q
// runs in: work already done another way.
func DeleteRiverJobWith(ctx context.Context, q *gen.Queries, id int64) error {
	inserter, tx, err := riverWith(q)
	if err != nil {
		return err
	}
	_, err = inserter.JobDeleteTx(ctx, tx, id)
	return err
}

// GetRiverJobWith loads one River job by id in the transaction q runs in.
func GetRiverJobWith(ctx context.Context, q *gen.Queries, id int64) (*rivertype.JobRow, error) {
	inserter, tx, err := riverWith(q)
	if err != nil {
		return nil, err
	}
	getter, ok := inserter.(interface {
		JobGetTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error)
	})
	if !ok {
		return nil, ErrNoRiverProducer
	}
	return getter.JobGetTx(ctx, tx, id)
}

// CancelRiverJobWith cancels a River job in the transaction q runs in.
func CancelRiverJobWith(ctx context.Context, q *gen.Queries, id int64) (*rivertype.JobRow, error) {
	inserter, tx, err := riverWith(q)
	if err != nil {
		return nil, err
	}
	canceler, ok := inserter.(interface {
		JobCancelTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error)
	})
	if ok {
		return canceler.JobCancelTx(ctx, tx, id)
	}
	row, err := inserter.JobDeleteTx(ctx, tx, id)
	if err != nil || row == nil {
		return row, err
	}
	deleted := *row
	deleted.State = rivertype.JobStateCancelled
	return &deleted, nil
}

// InsertManyRiverJobsWith enqueues params in one batch in the transaction q
// runs in; it is ErrNoRiverProducer as InsertRiverJobWith is.
func InsertManyRiverJobsWith(ctx context.Context, q *gen.Queries, params []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	if len(params) == 0 {
		return nil, nil
	}
	inserter, tx, err := riverWith(q)
	if err != nil {
		return nil, err
	}
	return inserter.InsertManyTx(ctx, tx, params)
}

// ListRiverJobsWith lists River's jobs in the transaction q runs in; it is
// ErrNoRiverProducer as InsertRiverJobWith is.
func ListRiverJobsWith(ctx context.Context, q *gen.Queries, params *river.JobListParams) (*river.JobListResult, error) {
	inserter, tx, err := riverWith(q)
	if err != nil {
		return nil, err
	}
	return inserter.JobListTx(ctx, tx, params)
}

// RetryRiverJobWith makes a job that is not running available now in the
// transaction q runs in, holding it until q commits, and returns it as it
// then stands.
func RetryRiverJobWith(ctx context.Context, q *gen.Queries, id int64) (*rivertype.JobRow, error) {
	inserter, tx, err := riverWith(q)
	if err != nil {
		return nil, err
	}
	return inserter.JobRetryTx(ctx, tx, id)
}

// wakePage is how many jobs WakeRiverJobsWith lists at a time.
const wakePage = 500

// WakeRiverJobsWith makes the jobs params lists available now, in the
// transaction q runs in, holding each until q commits. One running, or taken
// by a producer since the listing, is passed to again to be queued again
// beside it: its run may have read what changed. It is ErrNoRiverProducer as
// InsertRiverJobWith is.
func WakeRiverJobsWith(ctx context.Context, q *gen.Queries, params *river.JobListParams, again func(*rivertype.JobRow) error) error {
	params = params.First(wakePage)
	for {
		page, err := ListRiverJobsWith(ctx, q, params)
		if err != nil {
			return err
		}
		for _, job := range page.Jobs {
			if job.State != rivertype.JobStateRunning {
				retried, err := RetryRiverJobWith(ctx, q, job.ID)
				if errors.Is(err, rivertype.ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				if retried.State != rivertype.JobStateRunning {
					continue
				}
			}
			if err := again(job); err != nil {
				return fmt.Errorf("wake %d: %w", job.ID, err)
			}
		}
		if len(page.Jobs) < wakePage {
			return nil
		}
		params = params.After(page.LastCursor)
	}
}

// riverWith is the producer bound to the DB whose transaction q runs in, and
// that transaction as River takes it.
func riverWith(q *gen.Queries) (RiverJobInserter, pgx.Tx, error) {
	tx, ok := q.DBTX().(schemaTx)
	if !ok || tx.river == nil {
		return nil, nil, ErrNoRiverProducer
	}
	tx.river.mu.RLock()
	inserter := tx.river.inserter
	tx.river.mu.RUnlock()
	if inserter == nil {
		return nil, nil, ErrNoRiverProducer
	}
	return inserter, RiverTx(tx), nil
}

// RetryRiverJob is RetryRiverJobTx in d's own transaction.
func (d *DB) RetryRiverJob(ctx context.Context, id int64) error {
	if d == nil || d.pgtx == nil {
		return fmt.Errorf("a job retried with its work requires that work's transaction")
	}
	return d.RetryRiverJobTx(ctx, d.pgtx, id)
}

// Tx is d's own transaction; nil when d holds none.
func (d *DB) Tx() pgx.Tx {
	if d == nil {
		return nil
	}
	return d.pgtx
}

// RiverProducerBound reports whether a River producer is bound: a host tool
// without one queues no jobs.
func (d *DB) RiverProducerBound() bool {
	if d == nil || d.river == nil {
		return false
	}
	d.river.mu.RLock()
	defer d.river.mu.RUnlock()
	return d.river.inserter != nil
}
