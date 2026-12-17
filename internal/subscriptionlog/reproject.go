package subscriptionlog

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/causalgraph"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

const reprojectPageSize = 500

// ErrReprojectNoTransaction refuses mutating reprojection outside a database
// transaction.
var ErrReprojectNoTransaction = errors.New("subscriptionlog: reproject writes require a transaction")

// ReprojectResult captures the outcome of projecting one subscription from
// primary-truth facts through the billing causal graph.
type ReprojectResult struct {
	SubscriptionID  uuid.UUID
	Changed         bool
	ChangedFields   []string
	Derived         subscriptionderive.DerivedSubscription
	Explanation     causalgraph.Explanation
	Actions         ReconcileActionsResult
	InvariantErr    error
	Row             gen.BillingSubscription
	PendingChangeID uuid.UUID
}

// ReprojectMerchantSummary summarizes a merchant-wide causal reprojection pass.
type ReprojectMerchantSummary struct {
	MerchantID        uuid.UUID      `json:"merchant_id"`
	CheckedAt         time.Time      `json:"checked_at"`
	DryRun            bool           `json:"dry_run"`
	Checked           int            `json:"checked"`
	Changed           int            `json:"changed"`
	ActionsEnqueued   int            `json:"actions_enqueued"`
	ActionsSuperseded int            `json:"actions_superseded"`
	InvariantErrors   int            `json:"invariant_errors"`
	FieldCounts       map[string]int `json:"field_counts,omitempty"`
}

type reprojectConfig struct {
	dryRun                   bool
	reconcileActions         bool
	skipVerification         bool
	preserveRestoredState    bool
	attribution              *Attribution
	merchantCtx              *subscriptionderive.MerchantContext
	continueOnInvariantError bool
	keepCanceledStart        *time.Time
	keepCanceledEnd          *time.Time
	ignorePSPStale           bool
}

// ReprojectOption configures Reproject, ReprojectInTx, and ReprojectMerchantInTx.
type ReprojectOption func(*reprojectConfig)

// WithDryRun evaluates causal derivation and computes shadow/action diffs
// without acquiring write locks or mutating any table.
func WithDryRun(dryRun bool) ReprojectOption {
	return func(c *reprojectConfig) { c.dryRun = dryRun }
}

// WithReconcileActions enables level-triggered action reconciliation against
// billing.actions (enabled by default).
func WithReconcileActions() ReprojectOption {
	return func(c *reprojectConfig) { c.reconcileActions = true }
}

// WithSkipActions disables level-triggered action reconciliation for the
// reprojection call.
func WithSkipActions() ReprojectOption {
	return func(c *reprojectConfig) { c.reconcileActions = false }
}

// WithSkipVerification disables queueing verification reads in
// billing.psp_reads (and UnverifiedChannel notifications) for the reprojection
// call.
func WithSkipVerification() ReprojectOption {
	return func(c *reprojectConfig) { c.skipVerification = true }
}

// WithPreserveRestoredState adapts reprojection for merchant archive restores
// where transient/analytics tables (payment_attempts, provider_schedules,
// psp_sync_state) are excluded and restored PSPs are freshly marked stale. It
// clears the synthetic PSPStale gate for pre-restore observations and prevents
// missing excluded-table evidence from reopening ended subscriptions or
// clearing active dunning / scheduled period-end cancellations.
func WithPreserveRestoredState() ReprojectOption {
	return func(c *reprojectConfig) { c.preserveRestoredState = true }
}

// WithAttribution overrides the change-log attribution used when a shadow row
// write runs.
func WithAttribution(by Attribution) ReprojectOption {
	return func(c *reprojectConfig) {
		copyBy := by
		c.attribution = &copyBy
	}
}

// WithMerchantContext supplies a preloaded MerchantContext to avoid reloading
// merchant controls, PSP freshness, and prices across batches.
func WithMerchantContext(mc *subscriptionderive.MerchantContext) ReprojectOption {
	return func(c *reprojectConfig) { c.merchantCtx = mc }
}

// WithKeepCanceledPeriod marks payment and invoice spans matching [start, end)
// as KeepCanceled during derivation so an in-flight engine charge settling
// after a non-revoking user or merchant cancel extends paid-through while
// preserving the cancellation.
func WithKeepCanceledPeriod(start, end time.Time) ReprojectOption {
	return func(c *reprojectConfig) {
		s := start.UTC()
		e := end.UTC()
		c.keepCanceledStart = &s
		c.keepCanceledEnd = &e
	}
}

// WithIgnorePSPStale treats the subscription's PSP as fresh during derivation
// (for example when projecting immediately after a confirmed provider stop).
func WithIgnorePSPStale() ReprojectOption {
	return func(c *reprojectConfig) { c.ignorePSPStale = true }
}

func withContinueOnInvariantError(v bool) ReprojectOption {
	return func(c *reprojectConfig) { c.continueOnInvariantError = v }
}

func resolveReprojectConfig(opts []ReprojectOption) reprojectConfig {
	cfg := reprojectConfig{
		reconcileActions: true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// Reproject opens a merchant-scoped transaction (read-only when WithDryRun is
// set) and projects the named subscriptions from immutable primary truth into
// billing.subscriptions and billing.actions.
func Reproject(
	ctx context.Context,
	d *db.DB,
	merchantID uuid.UUID,
	subIDs []uuid.UUID,
	now time.Time,
	opts ...ReprojectOption,
) ([]ReprojectResult, error) {
	if d == nil {
		return nil, errors.New("subscriptionlog: reproject requires a database handle")
	}
	if merchantID == uuid.Nil {
		return nil, errors.New("subscriptionlog: reproject requires merchant_id")
	}
	ids := sortedUnique(subIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	cfg := resolveReprojectConfig(opts)
	mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))

	var results []ReprojectResult
	run := func(txCtx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		var err error
		results, err = ReprojectInTx(txCtx, txdb, merchantID, ids, now, opts...)
		return err
	}

	var err error
	if cfg.dryRun {
		err = d.ReadMerchantTx(mctx, run)
	} else {
		err = d.MerchantTx(mctx, run)
	}
	if err != nil {
		return nil, err
	}
	return results, nil
}

// BookOnlyNMIEnd checks whether an NMI schedule's local end came only from an import.
func BookOnlyNMIEnd(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (bool, error) {
	if sub == nil || sub.CollectionPolicy != models.CollectionPolicyNMISchedule {
		return false, nil
	}
	res, err := BookOnlyNMIEnds(ctx, d, sub.MerchantID, []uuid.UUID{sub.ID}, now)
	if err != nil {
		return false, err
	}
	return res[sub.ID], nil
}

// BookOnlyNMIEnds checks in a single read-only transaction which of the named
// NMI-schedule subscriptions have a local end coming solely from an import book.
func BookOnlyNMIEnds(ctx context.Context, d *db.DB, merchantID uuid.UUID, subIDs []uuid.UUID, now time.Time) (map[uuid.UUID]bool, error) {
	if len(subIDs) == 0 {
		return nil, nil
	}
	results, err := Reproject(ctx, d, merchantID, subIDs, now, WithDryRun(true), WithSkipVerification())
	if err != nil {
		return nil, fmt.Errorf("check NMI stop provenance: %w", err)
	}
	out := make(map[uuid.UUID]bool, len(results))
	for _, r := range results {
		if r.Derived.BookOnlyEnd {
			out[r.SubscriptionID] = true
		}
	}
	return out, nil
}

// ReprojectInTx projects subIDs inside an existing merchant transaction held by
// txdb. It enforces canonical customers -> subscriptions lock order (sorted
// customer_id via LockCustomerForSpend before sorted sub_id via
// LockSubscriptionsForChange), validates every derived snapshot before writing,
// writes minimal diffs under withSkipFactDualEmit, queues verification when
// unverified, and optionally reconciles managed outbound actions.
func ReprojectInTx(
	ctx context.Context,
	txdb *db.DB,
	merchantID uuid.UUID,
	subIDs []uuid.UUID,
	now time.Time,
	opts ...ReprojectOption,
) ([]ReprojectResult, error) {
	if txdb == nil {
		return nil, errors.New("subscriptionlog: reproject requires a transaction db handle")
	}
	if merchantID == uuid.Nil {
		return nil, errors.New("subscriptionlog: reproject requires merchant_id")
	}
	ids := sortedUnique(subIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	cfg := resolveReprojectConfig(opts)
	q := txdb.Gen(ctx)
	if !cfg.dryRun {
		if _, ok := q.DBTX().(pgx.Tx); !ok {
			return nil, ErrReprojectNoTransaction
		}
	}

	// Discover current rows to determine distinct customers for canonical
	// customers -> subscriptions lock order.
	discovered, err := q.ListSubscriptionsByIDs(ctx, gen.ListSubscriptionsByIDsParams{
		MerchantID: merchantID,
		Ids:        ids,
	})
	if err != nil {
		return nil, fmt.Errorf("reproject: list subscriptions: %w", err)
	}
	if len(discovered) == 0 {
		return nil, nil
	}

	var subs []gen.BillingSubscription
	if cfg.dryRun {
		subs = make([]gen.BillingSubscription, 0, len(discovered))
		byID := make(map[uuid.UUID]gen.BillingSubscription, len(discovered))
		for i := range discovered {
			if discovered[i].DeletedAt != nil {
				continue
			}
			byID[discovered[i].ID] = discovered[i]
		}
		for _, id := range ids {
			if s, ok := byID[id]; ok {
				subs = append(subs, s)
			}
		}
	} else {
		custIDs := make([]uuid.UUID, 0, len(discovered))
		for i := range discovered {
			if discovered[i].CustomerID != uuid.Nil {
				custIDs = append(custIDs, discovered[i].CustomerID)
			}
		}
		for _, cid := range sortedUnique(custIDs) {
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
				ID:         cid,
				MerchantID: merchantID,
			}); err != nil {
				return nil, fmt.Errorf("reproject: lock customer %s: %w", cid, err)
			}
		}
		locked, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{
			MerchantID: merchantID,
			Ids:        ids,
		})
		if err != nil {
			return nil, fmt.Errorf("reproject: lock subscriptions: %w", err)
		}
		subs = make([]gen.BillingSubscription, 0, len(locked))
		for i := range locked {
			if locked[i].DeletedAt != nil {
				continue
			}
			subs = append(subs, locked[i])
		}
	}
	if len(subs) == 0 {
		return nil, nil
	}

	mc := cfg.merchantCtx
	if mc == nil {
		mc, err = subscriptionderive.LoadMerchantContext(ctx, q, merchantID, now)
		if err != nil {
			return nil, err
		}
		if shouldLoadDunningPolicy(cfg) {
			mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))
			mc.Policy = subscriptionderive.LoadDunningPolicy(mctx, txdb)
		}
	}

	inputs, err := subscriptionderive.LoadBatchInputs(ctx, q, merchantID, subs, now, mc)
	if err != nil {
		return nil, err
	}

	by := By(ctx, "reproject")
	if cfg.attribution != nil {
		by = *cfg.attribution
		if by.Decision == "" {
			by.Decision = "reproject"
		}
	}

	projCtx := withSkipFactDualEmit(ctx)
	var flushMRR func(context.Context, *gen.Queries, uuid.UUID) error
	if !cfg.dryRun && len(subs) > 1 {
		projCtx, flushMRR = mrrhistory.WithDeferredRebuild(projCtx)
	}

	results := make([]ReprojectResult, 0, len(subs))
	for i := range subs {
		cur := subs[i]
		normalizeReprojectInput(&inputs[i], cfg)
		derived := subscriptionderive.Derive(inputs[i])
		if cfg.preserveRestoredState {
			preserveRestoredLifecycle(cur, inputs[i], &derived)
		}

		res, err := applyDerivedRowInTx(projCtx, q, cur, derived, by, now, cfg)
		if err != nil {
			return nil, err
		}
		results = append(results, res)
	}

	if flushMRR != nil {
		if err := flushMRR(projCtx, q, merchantID); err != nil {
			return nil, fmt.Errorf("reproject: flush deferred mrr rebuild: %w", err)
		}
	}

	return results, nil
}

// ApplyDerivedInTx validates and writes a pre-derived DerivedSubscription onto
// an already-locked billing.subscriptions row inside the caller's transaction
// without re-locking, reloading derivation inputs, or running Derive a second time.
func ApplyDerivedInTx(
	ctx context.Context,
	txdb *db.DB,
	cur gen.BillingSubscription,
	derived subscriptionderive.DerivedSubscription,
	now time.Time,
	opts ...ReprojectOption,
) (ReprojectResult, error) {
	if txdb == nil {
		return ReprojectResult{}, errors.New("subscriptionlog: apply derived requires a transaction db handle")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	cfg := resolveReprojectConfig(opts)
	q := txdb.Gen(ctx)
	if !cfg.dryRun {
		if _, ok := q.DBTX().(pgx.Tx); !ok {
			return ReprojectResult{}, ErrReprojectNoTransaction
		}
	}
	by := By(ctx, "reproject")
	if cfg.attribution != nil {
		by = *cfg.attribution
		if by.Decision == "" {
			by.Decision = "reproject"
		}
	}
	return applyDerivedRowInTx(withSkipFactDualEmit(ctx), q, cur, derived, by, now, cfg)
}

func applyDerivedRowInTx(
	projCtx context.Context,
	q *gen.Queries,
	cur gen.BillingSubscription,
	derived subscriptionderive.DerivedSubscription,
	by Attribution,
	now time.Time,
	cfg reprojectConfig,
) (ReprojectResult, error) {
	if invErr := subscriptionderive.ValidateDerivedInvariants(derived); invErr != nil {
		if !cfg.continueOnInvariantError {
			return ReprojectResult{}, fmt.Errorf("reproject: subscription %s failed invariant validation: %w", cur.ID, invErr)
		}
		return ReprojectResult{
			SubscriptionID: cur.ID,
			Derived:        derived,
			InvariantErr:   invErr,
			Row:            cur,
		}, nil
	}

	diff := applyDerivedToModelWithAttribution(cur, derived, by, now)
	res := ReprojectResult{
		SubscriptionID: cur.ID,
		Changed:        diff.Changed(),
		ChangedFields:  diff.ChangedFields,
		Derived:        derived,
		Row:            cur,
	}

	if !cfg.dryRun && diff.Changed() {
		var (
			pendingChangeID uuid.UUID
			err             error
		)
		cur, pendingChangeID, err = writeDerivedDiff(projCtx, q, cur, diff, by, now)
		if err != nil {
			return ReprojectResult{}, err
		}
		res.Row = cur
		res.PendingChangeID = pendingChangeID
	}

	if !cfg.dryRun && !cfg.skipVerification && shouldQueueVerification(cur, derived) {
		if _, err := QueueVerification(projCtx, q, cur.MerchantID, cur.ID, cur.PspID, now); err != nil {
			return ReprojectResult{}, fmt.Errorf("reproject: queue verification for %s: %w", cur.ID, err)
		}
	}

	if cfg.reconcileActions {
		actRes, err := reconcileActions(projCtx, q, cur, derived, now, cfg.dryRun)
		if err != nil {
			return ReprojectResult{}, err
		}
		res.Actions = actRes
	}

	return res, nil
}

// ReprojectMerchant keyset-paginates every subscription of merchantID in
// chunks of 500 and runs causal reprojection on each chunk in its own
// transaction.
func ReprojectMerchant(
	ctx context.Context,
	d *db.DB,
	merchantID uuid.UUID,
	now time.Time,
	dryRun bool,
) (*ReprojectMerchantSummary, error) {
	if d == nil {
		return nil, errors.New("subscriptionlog: reproject merchant requires a database handle")
	}
	if merchantID == uuid.Nil {
		return nil, errors.New("subscriptionlog: reproject merchant requires merchant_id")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	summary := &ReprojectMerchantSummary{
		MerchantID: merchantID,
		CheckedAt:  now,
		DryRun:     dryRun,
	}

	mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))
	var mc *subscriptionderive.MerchantContext
	if err := d.RunInMerchantConn(mctx, func(connCtx context.Context) error {
		var err error
		mc, err = subscriptionderive.LoadMerchantContext(connCtx, d.ReadGen(connCtx), merchantID, now)
		if err != nil {
			return err
		}
		mc.Policy = subscriptionderive.LoadDunningPolicy(connCtx, d)
		return nil
	}); err != nil {
		return nil, err
	}

	var afterID *uuid.UUID
	for {
		var page []gen.BillingSubscription
		if err := d.RunInMerchantConn(mctx, func(connCtx context.Context) error {
			var err error
			page, err = d.ReadGen(connCtx).ListSubscriptionDerivationPage(connCtx, gen.ListSubscriptionDerivationPageParams{
				MerchantID: merchantID,
				AfterID:    afterID,
				PageLimit:  reprojectPageSize,
			})
			return err
		}); err != nil {
			return summary, fmt.Errorf("reproject merchant: list page: %w", err)
		}
		if len(page) == 0 {
			return summary, nil
		}
		lastID := page[len(page)-1].ID
		afterID = &lastID

		ids := activeSubscriptionIDs(page)
		if len(ids) > 0 {
			chunkRes, err := Reproject(
				mctx,
				d,
				merchantID,
				ids,
				now,
				WithDryRun(dryRun),
				WithMerchantContext(mc),
				withContinueOnInvariantError(true),
			)
			if err != nil {
				return summary, err
			}
			accumulateReprojectSummary(summary, chunkRes)
		}
		if len(page) < reprojectPageSize {
			return summary, nil
		}
	}
}

// ReprojectMerchantInTx keyset-paginates every non-deleted subscription of
// merchantID in chunks of 500 and runs causal reprojection inside the caller's
// existing transaction held by txdb (for example, during a merchant archive
// restore).
func ReprojectMerchantInTx(
	ctx context.Context,
	txdb *db.DB,
	merchantID uuid.UUID,
	now time.Time,
	opts ...ReprojectOption,
) (*ReprojectMerchantSummary, error) {
	if txdb == nil {
		return nil, errors.New("subscriptionlog: reproject merchant requires a transaction db handle")
	}
	if merchantID == uuid.Nil {
		return nil, errors.New("subscriptionlog: reproject merchant requires merchant_id")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	cfg := resolveReprojectConfig(opts)
	mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))
	q := txdb.Gen(mctx)
	if !cfg.dryRun {
		if _, ok := q.DBTX().(pgx.Tx); !ok {
			return nil, ErrReprojectNoTransaction
		}
	}

	summary := &ReprojectMerchantSummary{
		MerchantID: merchantID,
		CheckedAt:  now,
		DryRun:     cfg.dryRun,
	}

	mc := cfg.merchantCtx
	var chunkOpts []ReprojectOption

	var afterID *uuid.UUID
	for {
		page, err := q.ListSubscriptionDerivationPage(mctx, gen.ListSubscriptionDerivationPageParams{
			MerchantID: merchantID,
			AfterID:    afterID,
			PageLimit:  reprojectPageSize,
		})
		if err != nil {
			return summary, fmt.Errorf("reproject merchant: list page: %w", err)
		}
		if len(page) == 0 {
			return summary, nil
		}
		lastID := page[len(page)-1].ID
		afterID = &lastID

		ids := activeSubscriptionIDs(page)
		if len(ids) > 0 {
			if mc == nil {
				mc, err = subscriptionderive.LoadMerchantContext(mctx, q, merchantID, now)
				if err != nil {
					return summary, err
				}
				if shouldLoadDunningPolicy(cfg) {
					mc.Policy = subscriptionderive.LoadDunningPolicy(mctx, txdb)
				}
			}
			if chunkOpts == nil {
				chunkOpts = make([]ReprojectOption, 0, len(opts)+2)
				chunkOpts = append(chunkOpts, opts...)
				chunkOpts = append(chunkOpts, WithMerchantContext(mc), withContinueOnInvariantError(true))
			}
			chunkRes, err := ReprojectInTx(mctx, txdb, merchantID, ids, now, chunkOpts...)
			if err != nil {
				return summary, err
			}
			accumulateReprojectSummary(summary, chunkRes)
		}
		if len(page) < reprojectPageSize {
			return summary, nil
		}
	}
}

func shouldLoadDunningPolicy(cfg reprojectConfig) bool {
	return !cfg.preserveRestoredState
}

func activeSubscriptionIDs(page []gen.BillingSubscription) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(page))
	for i := range page {
		if page[i].DeletedAt != nil {
			continue
		}
		ids = append(ids, page[i].ID)
	}
	return ids
}

func accumulateReprojectSummary(summary *ReprojectMerchantSummary, chunkRes []ReprojectResult) {
	for _, r := range chunkRes {
		summary.Checked++
		if r.InvariantErr != nil {
			summary.InvariantErrors++
			continue
		}
		if r.Changed {
			summary.Changed++
			if len(r.ChangedFields) > 0 {
				if summary.FieldCounts == nil {
					summary.FieldCounts = make(map[string]int, len(r.ChangedFields))
				}
				for _, field := range r.ChangedFields {
					summary.FieldCounts[field]++
				}
			}
		}
		summary.ActionsEnqueued += r.Actions.Enqueued
		summary.ActionsSuperseded += r.Actions.Superseded
	}
}

type deferredReprojectKey struct{}

type deferredReprojectCollector struct {
	mu   sync.Mutex
	subs map[uuid.UUID]struct{}
}

// WithDeferredReproject attaches a per-batch dirty subscription collector to
// ctx. If ctx already carries one, it is reused without shadowing.
func WithDeferredReproject(ctx context.Context) context.Context {
	if existing, ok := ctx.Value(deferredReprojectKey{}).(*deferredReprojectCollector); ok && existing != nil {
		return ctx
	}
	return context.WithValue(ctx, deferredReprojectKey{}, &deferredReprojectCollector{
		subs: make(map[uuid.UUID]struct{}),
	})
}

// RecordDeferredReproject records subID into ctx's deferred reprojection
// collector, reporting whether a collector was active on ctx.
func RecordDeferredReproject(ctx context.Context, subID uuid.UUID) bool {
	if subID == uuid.Nil {
		return false
	}
	c, ok := ctx.Value(deferredReprojectKey{}).(*deferredReprojectCollector)
	if !ok || c == nil {
		return false
	}
	c.mu.Lock()
	c.subs[subID] = struct{}{}
	c.mu.Unlock()
	return true
}

// FlushDeferredReproject drains all recorded subscription IDs from ctx and
// reprojects them once in a single sorted batch inside txdb's transaction.
func FlushDeferredReproject(
	ctx context.Context,
	txdb *db.DB,
	merchantID uuid.UUID,
	now time.Time,
	opts ...ReprojectOption,
) ([]ReprojectResult, error) {
	c, ok := ctx.Value(deferredReprojectKey{}).(*deferredReprojectCollector)
	if !ok || c == nil {
		return nil, nil
	}
	c.mu.Lock()
	ids := make([]uuid.UUID, 0, len(c.subs))
	for id := range c.subs {
		ids = append(ids, id)
	}
	clear(c.subs)
	c.mu.Unlock()
	if len(ids) == 0 {
		return nil, nil
	}
	return ReprojectInTx(ctx, txdb, merchantID, ids, now, opts...)
}

type derivedDiff struct {
	CoreChanged          bool
	TakeoverToEngine     bool
	ProviderReadChanged  bool
	PendingChanged       bool
	PendingClearDecision string
	TermsChanged         bool
	ChangedFields        []string

	UpdateParams   gen.UpdateSubscriptionAtParams
	ProviderReadAt *time.Time
	Pending        *models.ScheduledChange
	Terms          *models.ProviderTerms
}

func (d derivedDiff) Changed() bool {
	return d.CoreChanged || d.TakeoverToEngine || d.ProviderReadChanged || d.PendingChanged || d.TermsChanged
}

// NormalizeInput applies the same invoice/payment period normalization that
// ReprojectInTx performs before running subscriptionderive.Derive.
func NormalizeInput(in *subscriptionderive.Input) {
	normalizeReprojectInput(in, reprojectConfig{})
}

func normalizeReprojectInput(in *subscriptionderive.Input, cfg reprojectConfig) {
	if in == nil {
		return
	}
	invByID := make(map[uuid.UUID]*subscriptionderive.InvoiceFact, len(in.Invoices))
	baseStartByEnd := make(map[int64]time.Time)
	for i := range in.Invoices {
		inv := &in.Invoices[i]
		invByID[inv.ID] = inv
		if inv.BillKind != "adjustment" && inv.PeriodEndsAt != nil && !inv.PeriodEndsAt.IsZero() && inv.PeriodStartsAt != nil && !inv.PeriodStartsAt.IsZero() {
			endKey := inv.PeriodEndsAt.UTC().Truncate(time.Microsecond).UnixMicro()
			st := inv.PeriodStartsAt.UTC()
			if prev, ok := baseStartByEnd[endKey]; !ok || st.Before(prev) {
				baseStartByEnd[endKey] = st
			}
		}
	}
	for i := range in.Facts {
		f := in.Facts[i]
		if f.Type == subscriptionderive.FactOpeningAgreement && f.Opening != nil && f.Opening.PeriodEnd != nil && f.Opening.PeriodStart != nil {
			endKey := f.Opening.PeriodEnd.UTC().Truncate(time.Microsecond).UnixMicro()
			st := f.Opening.PeriodStart.UTC()
			if prev, ok := baseStartByEnd[endKey]; !ok || st.Before(prev) {
				baseStartByEnd[endKey] = st
			}
		}
	}
	// Mid-period adjustment invoices (seat additions, item adjustments) share
	// the cycle's existing PeriodEndsAt; keep the cycle's original PeriodStartsAt
	// so reprojection never moves current_period_starts_at forward mid-cycle.
	for i := range in.Invoices {
		inv := &in.Invoices[i]
		if inv.BillKind == "adjustment" && inv.PeriodEndsAt != nil && !inv.PeriodEndsAt.IsZero() {
			endKey := inv.PeriodEndsAt.UTC().Truncate(time.Microsecond).UnixMicro()
			if baseStart, ok := baseStartByEnd[endKey]; ok && (inv.PeriodStartsAt == nil || baseStart.Before(inv.PeriodStartsAt.UTC())) {
				s := baseStart
				inv.PeriodStartsAt = &s
			}
		}
		if cfg.keepCanceledEnd != nil && inv.PeriodEndsAt != nil && sameTimeMicro(inv.PeriodEndsAt, cfg.keepCanceledEnd) {
			inv.KeepCanceled = true
		}
	}
	for i := range in.Payments {
		p := &in.Payments[i]
		if p.InvoiceID != nil && p.PeriodEndsAt == nil {
			if inv, ok := invByID[*p.InvoiceID]; ok && inv.SourceKind != "provider_pre_schedule" && inv.PeriodEndsAt != nil && !inv.PeriodEndsAt.IsZero() {
				e := inv.PeriodEndsAt.UTC()
				p.PeriodEndsAt = &e
				if inv.PeriodStartsAt != nil && !inv.PeriodStartsAt.IsZero() {
					s := inv.PeriodStartsAt.UTC()
					p.PeriodStartsAt = &s
				}
			}
		}
		if cfg.keepCanceledEnd != nil && p.PeriodEndsAt != nil && sameTimeMicro(p.PeriodEndsAt, cfg.keepCanceledEnd) {
			p.KeepCanceled = true
		}
	}
	if cfg.preserveRestoredState || cfg.ignorePSPStale {
		in.Controls.PSPStale = false
	}
}

func preserveRestoredLifecycle(cur gen.BillingSubscription, in subscriptionderive.Input, d *subscriptionderive.DerivedSubscription) {
	if d == nil {
		return
	}
	switch models.SubscriptionStatus(cur.Status) {
	case models.StatusEnded:
		if d.Status == models.StatusEnded {
			return
		}
		er := models.EndReasonUnknown
		if cur.EndReason != nil && *cur.EndReason != "" {
			er = models.EndReason(*cur.EndReason)
		}
		endedAt := utcPtr(cur.EndedAt)
		canceledAt := utcPtr(cur.CanceledAt)
		if endedAt == nil && (d.ProviderReadAt != nil || d.CollectionPolicy == models.CollectionPolicyEngine) {
			if canceledAt != nil {
				t := *canceledAt
				endedAt = &t
			} else {
				t := cur.UpdatedAt.UTC()
				endedAt = &t
			}
		}
		d.Status = models.StatusEnded
		d.CancelAtPeriodEnd = false
		d.DunningState = nil
		d.EndReason = &er
		d.CanceledAt = canceledAt
		d.EndedAt = endedAt
		d.DeletionScheduledAt = utcPtr(cur.DeletionScheduledAt)
	case models.StatusPastDue:
		if d.Status != models.StatusActive || d.CancelAtPeriodEnd || len(in.Attempts) > 0 || cur.CurrentPeriodEndsAt == nil {
			return
		}
		if d.CurrentPeriodEndsAt != nil && d.CurrentPeriodEndsAt.UTC().After(cur.CurrentPeriodEndsAt.UTC()) {
			return
		}
		d.Status = models.StatusPastDue
		d.EndReason = nil
		d.CanceledAt = nil
		d.EndedAt = nil
		d.DeletionScheduledAt = nil
		d.DunningState = nil
		if d.CurrentPeriodEndsAt == nil {
			d.CurrentPeriodEndsAt = utcPtr(cur.CurrentPeriodEndsAt)
		}
	case models.StatusActive:
		if !cur.CancelAtPeriodEnd || d.Status != models.StatusActive || d.CancelAtPeriodEnd || cur.CanceledAt == nil || cur.EndReason == nil || *cur.EndReason == "" || cur.CurrentPeriodEndsAt == nil {
			return
		}
		er := models.EndReason(*cur.EndReason)
		d.EndReason = &er
		d.CanceledAt = utcPtr(cur.CanceledAt)
		if d.CurrentPeriodEndsAt == nil {
			d.CurrentPeriodEndsAt = utcPtr(cur.CurrentPeriodEndsAt)
		}
		if !d.CurrentPeriodEndsAt.UTC().After(in.Now.UTC()) {
			end := d.CurrentPeriodEndsAt.UTC()
			if d.CanceledAt != nil && end.Before(*d.CanceledAt) {
				end = *d.CanceledAt
			}
			d.Status = models.StatusEnded
			d.CancelAtPeriodEnd = false
			d.EndedAt = &end
			return
		}
		d.CancelAtPeriodEnd = true
		d.EndedAt = nil
	}
}

// applyDerivedToModel computes the exact minimal diff between a stored
// billing.subscriptions shadow row and the pure derived snapshot.
func applyDerivedToModel(cur gen.BillingSubscription, d subscriptionderive.DerivedSubscription, now time.Time) derivedDiff {
	return applyDerivedToModelWithAttribution(cur, d, Attribution{}, now)
}

func applyDerivedToModelWithAttribution(cur gen.BillingSubscription, d subscriptionderive.DerivedSubscription, by Attribution, now time.Time) derivedDiff {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	pendingClearDecision := d.PendingClearDecision
	if pendingClearDecision == "" {
		pendingClearDecision = "canceled"
	}
	if by.Decision == "applied" {
		pendingClearDecision = "applied"
	}

	takeoverToEngine := cur.CollectionPolicy != string(models.CollectionPolicyEngine) && d.CollectionPolicy == models.CollectionPolicyEngine

	targetStatus := string(d.Status)
	if targetStatus == "" {
		targetStatus = cur.Status
	}

	targetPriceID := cur.PriceID
	if d.PriceID != uuid.Nil {
		id := d.PriceID
		targetPriceID = &id
	}

	targetProductID := cur.ProductID
	if d.ProductID != uuid.Nil {
		targetProductID = d.ProductID
	}

	targetRail := cur.Rail
	if d.Rail != "" {
		targetRail = string(d.Rail)
	}

	targetPspID := cur.PspID
	if d.PspID != uuid.Nil {
		targetPspID = d.PspID
	}

	targetRailSubID := derefStr(cur.RailSubscriptionID)
	if d.RailSubscriptionID != "" {
		targetRailSubID = d.RailSubscriptionID
	} else if takeoverToEngine {
		targetRailSubID = ""
	}

	targetPaymentMethodID := cur.PaymentMethodID
	if d.PaymentMethodCleared {
		targetPaymentMethodID = nil
	} else if d.PaymentMethodID != nil {
		id := *d.PaymentMethodID
		targetPaymentMethodID = &id
	}

	targetEndReason := endReasonToStrPtr(d.EndReason)
	targetQuantity := int32PtrFromIntPtr(d.Quantity)
	if d.QuantityCleared && d.CollectionPolicy == models.CollectionPolicyEngine {
		targetQuantity = nil
	}
	targetAccessHours := int32PtrFromIntPtr(d.AccessDurationHoursSnapshot)
	targetProviderAccessDefault := d.ProviderAccessDefaultSnapshot
	targetCalendarAnchor := utcPtr(d.CalendarAnchorAt)
	targetStartedAt := utcPtr(d.StartedAt)
	targetPeriodStart := utcPtr(d.CurrentPeriodStartsAt)
	targetPeriodEnd := utcPtr(d.CurrentPeriodEndsAt)
	targetCanceledAt := utcPtr(d.CanceledAt)
	targetEndedAt := utcPtr(d.EndedAt)
	targetDeletionScheduledAt := utcPtr(d.DeletionScheduledAt)

	railSubChanged := !takeoverToEngine && derefStr(cur.RailSubscriptionID) != targetRailSubID
	statusChanged := cur.Status != targetStatus ||
		cur.CancelAtPeriodEnd != d.CancelAtPeriodEnd ||
		!sameText(cur.EndReason, targetEndReason)
	periodChanged := !sameTimeMicro(cur.CurrentPeriodStartsAt, targetPeriodStart) ||
		!sameTimeMicro(cur.CurrentPeriodEndsAt, targetPeriodEnd) ||
		!sameTimeMicro(cur.GraceCutoffAt, d.GraceCutoffAt)
	startedChanged := !sameTimeMicro(cur.StartedAt, targetStartedAt)
	canceledChanged := !sameTimeMicro(cur.CanceledAt, targetCanceledAt)
	endedChanged := !sameTimeMicro(cur.EndedAt, targetEndedAt)
	accessSnapshotChanged := !sameInt(cur.AccessDurationHoursSnapshot, targetAccessHours) ||
		cur.ProviderAccessDefaultSnapshot != targetProviderAccessDefault
	otherChanged := !sameTimeMicro(cur.DeletionScheduledAt, targetDeletionScheduledAt) ||
		!sameID(cur.PriceID, targetPriceID) ||
		cur.ProductID != targetProductID ||
		!sameInt(cur.Quantity, targetQuantity) ||
		!sameTimeMicro(cur.CalendarAnchorAt, targetCalendarAnchor) ||
		cur.Rail != targetRail ||
		cur.PspID != targetPspID ||
		railSubChanged ||
		!sameID(cur.PaymentMethodID, targetPaymentMethodID)
	coreChanged := statusChanged || periodChanged || startedChanged || canceledChanged || endedChanged || accessSnapshotChanged || otherChanged

	var providerReadChanged bool
	var targetProviderReadAt *time.Time
	if d.ProviderReadAt != nil && !d.ProviderReadAt.IsZero() {
		pr := d.ProviderReadAt.UTC().Truncate(time.Microsecond)
		if cur.ProviderReadAt == nil || pr.After(cur.ProviderReadAt.UTC().Truncate(time.Microsecond)) {
			providerReadChanged = true
			targetProviderReadAt = &pr
		}
	}

	pendingChanged := pendingFieldsDiffer(cur, d.Pending)
	termsChanged := termsFieldsDiffer(cur, d.ProviderTerms)

	var changedFields []string
	if statusChanged {
		changedFields = append(changedFields, "status")
	}
	if periodChanged {
		changedFields = append(changedFields, "period")
	}
	if startedChanged {
		changedFields = append(changedFields, "started_at")
	}
	if canceledChanged {
		changedFields = append(changedFields, "canceled_at")
	}
	if endedChanged {
		changedFields = append(changedFields, "ended_at")
	}
	if accessSnapshotChanged {
		changedFields = append(changedFields, "access_snapshot")
	}
	if providerReadChanged {
		changedFields = append(changedFields, "provider_read_at")
	}
	if termsChanged {
		changedFields = append(changedFields, "terms")
	}
	if pendingChanged {
		changedFields = append(changedFields, "pending")
	}
	if takeoverToEngine {
		changedFields = append(changedFields, "takeover")
	}
	if otherChanged {
		changedFields = append(changedFields, "other")
	}

	return derivedDiff{
		CoreChanged:          coreChanged,
		TakeoverToEngine:     takeoverToEngine,
		ProviderReadChanged:  providerReadChanged,
		PendingChanged:       pendingChanged,
		PendingClearDecision: pendingClearDecision,
		TermsChanged:         termsChanged,
		ChangedFields:        changedFields,
		UpdateParams: gen.UpdateSubscriptionAtParams{
			PriceID:                       targetPriceID,
			ProductID:                     targetProductID,
			AccessDurationHoursSnapshot:   targetAccessHours,
			ProviderAccessDefaultSnapshot: targetProviderAccessDefault,
			Status:                        targetStatus,
			CancelAtPeriodEnd:             d.CancelAtPeriodEnd,
			StartedAt:                     targetStartedAt,
			EndedAt:                       targetEndedAt,
			CurrentPeriodStartsAt:         targetPeriodStart,
			CurrentPeriodEndsAt:           targetPeriodEnd,
			GraceCutoffAt:                 utcPtr(d.GraceCutoffAt),
			Rail:                          targetRail,
			PspID:                         targetPspID,
			RailSubscriptionID:            targetRailSubID,
			PaymentMethodID:               targetPaymentMethodID,
			EndReason:                     targetEndReason,
			CanceledAt:                    targetCanceledAt,
			DeletionScheduledAt:           targetDeletionScheduledAt,
			Quantity:                      targetQuantity,
			CalendarAnchorAt:              targetCalendarAnchor,
			UpdatedAt:                     now,
			MerchantID:                    cur.MerchantID,
			ID:                            cur.ID,
			ExpectedVersion:               cur.RowVersion,
		},
		ProviderReadAt: targetProviderReadAt,
		Pending:        d.Pending,
		Terms:          d.ProviderTerms,
	}
}

func writeDerivedDiff(
	projCtx context.Context,
	q *gen.Queries,
	cur gen.BillingSubscription,
	diff derivedDiff,
	by Attribution,
	now time.Time,
) (gen.BillingSubscription, uuid.UUID, error) {
	var pendingChangeID uuid.UUID

	// Clear any existing pending change before CoreChanged so the
	// subscription_changes ('pending_change') row records the pre-move price_id
	// as from_price_id.
	if diff.PendingChanged && cur.PendingPriceID != nil {
		clearDecision := diff.PendingClearDecision
		if clearDecision == "" {
			clearDecision = "canceled"
		}
		id, err := q.SetPendingChange(projCtx, gen.SetPendingChangeParams{
			Now:            now.UTC(),
			Decision:       clearDecision,
			Origin:         text(by.Origin),
			Actor:          text(by.Actor),
			Executor:       text(by.Executor),
			OperationID:    by.OperationID,
			Reason:         text(by.CancelReason),
			MerchantID:     cur.MerchantID,
			SubscriptionID: cur.ID,
		})
		if err != nil {
			return cur, uuid.Nil, fmt.Errorf("reproject: clear pending change on %s: %w", cur.ID, err)
		}
		pendingChangeID = id
	}

	if diff.TakeoverToEngine {
		rows, err := writeLocked(projCtx, q, cur.MerchantID, []uuid.UUID{cur.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
			return q.TakeoverSubscriptionToEngine(projCtx, gen.TakeoverSubscriptionToEngineParams{
				MerchantID: cur.MerchantID,
				ID:         cur.ID,
				Now:        now.UTC(),
			})
		})
		if err != nil {
			return cur, uuid.Nil, fmt.Errorf("reproject: takeover subscription %s to engine: %w", cur.ID, err)
		}
		if len(rows) == 0 {
			return cur, uuid.Nil, fmt.Errorf("reproject: takeover to engine rejected for subscription %s", cur.ID)
		}
		cur = rows[0]
		diff.UpdateParams.ExpectedVersion = cur.RowVersion
	}

	if diff.CoreChanged {
		rows, err := writeLocked(projCtx, q, cur.MerchantID, []uuid.UUID{cur.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
			return q.UpdateSubscriptionAt(projCtx, diff.UpdateParams)
		})
		if err != nil {
			return cur, uuid.Nil, fmt.Errorf("reproject: update subscription %s: %w", cur.ID, err)
		}
		if len(rows) == 0 {
			return cur, uuid.Nil, fmt.Errorf("reproject: optimistic version conflict updating subscription %s", cur.ID)
		}
		cur = rows[0]
	}

	if diff.ProviderReadChanged && diff.ProviderReadAt != nil {
		rows, err := writeLocked(projCtx, q, cur.MerchantID, []uuid.UUID{cur.ID}, by, func(q *gen.Queries) ([]gen.BillingSubscription, error) {
			return q.StampProviderRead(projCtx, gen.StampProviderReadParams{
				MerchantID: cur.MerchantID,
				ID:         cur.ID,
				ReadAt:     *diff.ProviderReadAt,
			})
		})
		if err != nil {
			return cur, uuid.Nil, fmt.Errorf("reproject: stamp provider_read_at on %s: %w", cur.ID, err)
		}
		if len(rows) > 0 {
			cur = rows[0]
		}
	}

	if diff.PendingChanged && diff.Pending != nil && diff.Pending.PriceID != uuid.Nil {
		priceID := diff.Pending.PriceID
		effAt := diff.Pending.EffectiveAt.UTC()
		id, err := q.SetPendingChange(projCtx, gen.SetPendingChangeParams{
			Now:            now.UTC(),
			Decision:       "scheduled",
			Origin:         text(by.Origin),
			Actor:          text(by.Actor),
			Executor:       text(by.Executor),
			OperationID:    by.OperationID,
			Reason:         text(by.CancelReason),
			PriceID:        &priceID,
			Quantity:       int32PtrFromIntPtr(diff.Pending.Quantity),
			EffectiveAt:    &effAt,
			MerchantID:     cur.MerchantID,
			SubscriptionID: cur.ID,
		})
		if err != nil {
			return cur, uuid.Nil, fmt.Errorf("reproject: set pending change on %s: %w", cur.ID, err)
		}
		pendingChangeID = id
	}

	if diff.TermsChanged && diff.Terms != nil {
		anchorAt := now.UTC()
		if cur.TermsAnchorAt != nil && !cur.TermsAnchorAt.IsZero() {
			anchorAt = cur.TermsAnchorAt.UTC()
		} else if cur.CurrentPeriodEndsAt != nil && !cur.CurrentPeriodEndsAt.IsZero() {
			anchorAt = cur.CurrentPeriodEndsAt.UTC()
		}
		dueAt := anchorAt
		if cur.TermsDueAt != nil && !cur.TermsDueAt.IsZero() {
			dueAt = cur.TermsDueAt.UTC()
		} else if cur.CurrentPeriodEndsAt != nil && !cur.CurrentPeriodEndsAt.IsZero() {
			dueAt = cur.CurrentPeriodEndsAt.UTC()
		}
		if err := q.AcceptSubscriptionTerms(projCtx, gen.AcceptSubscriptionTermsParams{
			Source:         diff.Terms.Source,
			PriceID:        diff.Terms.PriceID,
			Amount:         diff.Terms.Amount,
			Currency:       diff.Terms.Currency,
			CadenceHours:   clampInt32(diff.Terms.Hours),
			CadenceMonths:  clampInt32(diff.Terms.Months),
			AnchorAt:       anchorAt,
			DueAt:          dueAt,
			MerchantID:     cur.MerchantID,
			SubscriptionID: cur.ID,
			Now:            now.UTC(),
		}); err != nil {
			return cur, uuid.Nil, fmt.Errorf("reproject: accept terms on %s: %w", cur.ID, err)
		}
	}

	if diff.PendingChanged || diff.TermsChanged {
		reloaded, err := q.GetSubscriptionByID(projCtx, gen.GetSubscriptionByIDParams{
			MerchantID: cur.MerchantID,
			ID:         cur.ID,
		})
		if err != nil {
			return cur, pendingChangeID, fmt.Errorf("reproject: reload subscription %s: %w", cur.ID, err)
		}
		cur = reloaded
	}

	return cur, pendingChangeID, nil
}

func shouldQueueVerification(cur gen.BillingSubscription, d subscriptionderive.DerivedSubscription) bool {
	if cur.CollectionPolicy == string(models.CollectionPolicyEngine) || cur.RailSubscriptionID == nil || *cur.RailSubscriptionID == "" {
		return false
	}
	if d.UnverifiedRisk {
		return true
	}
	return cur.ProviderReadAt == nil && cur.CurrentPeriodEndsAt == nil &&
		d.ProviderReadAt == nil && d.CurrentPeriodEndsAt == nil && d.Status.Live()
}

func pendingFieldsDiffer(cur gen.BillingSubscription, p *models.ScheduledChange) bool {
	if p == nil || p.PriceID == uuid.Nil {
		return cur.PendingPriceID != nil
	}
	if cur.PendingPriceID == nil {
		return true
	}
	pid := p.PriceID
	eff := p.EffectiveAt.UTC()
	return !sameID(cur.PendingPriceID, &pid) ||
		!sameInt(cur.PendingQuantity, int32PtrFromIntPtr(p.Quantity)) ||
		!sameTimeMicro(cur.PendingEffectiveAt, &eff)
}

func termsFieldsDiffer(cur gen.BillingSubscription, t *models.ProviderTerms) bool {
	if t == nil || t.Source == "" || t.PriceID == uuid.Nil || t.Currency == "" {
		return false
	}
	if cur.TermsSource == nil || *cur.TermsSource != t.Source {
		return true
	}
	pid := t.PriceID
	if !sameID(cur.TermsPriceID, &pid) {
		return true
	}
	if cur.TermsAmount == nil || *cur.TermsAmount != t.Amount {
		return true
	}
	if cur.TermsCurrency == nil || *cur.TermsCurrency != t.Currency {
		return true
	}
	h := clampInt32(t.Hours)
	m := clampInt32(t.Months)
	return !sameInt(cur.TermsCadenceHours, &h) || !sameInt(cur.TermsCadenceMonths, &m)
}

func sameTimeMicro(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.UTC().Truncate(time.Microsecond).Equal(b.UTC().Truncate(time.Microsecond))
}

func endReasonToStrPtr(r *models.EndReason) *string {
	if r == nil || *r == "" {
		return nil
	}
	s := string(*r)
	return &s
}

func int32PtrFromIntPtr(v *int) *int32 {
	if v == nil {
		return nil
	}
	n := clampInt32(*v)
	return &n
}

func clampInt32(v int) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
}
