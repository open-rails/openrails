package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/modules/invoices"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/opsmetric"
	"github.com/riverqueue/river"
)

const KindCleanupExpiredData = "openrails.cleanup_expired_data"

// CleanupInterval is the retention pass's cadence.
const CleanupInterval = time.Hour

const (
	// cleanupMerchantBatch caps one job's merchants; a full batch continues
	// in a new job after the last merchant handled.
	cleanupMerchantBatch = 200

	// cleanupDeleteBatch bounds ONE delete statement, and so one transaction.
	cleanupDeleteBatch = 1000

	// cleanupIndexedMaxBatches bounds one pass's deletes of one indexed
	// table across merchants (event log, carts, idempotency keys, Solana Pay
	// references); a larger backlog drains over the following passes.
	cleanupIndexedMaxBatches = 50

	// cleanupMerchantRowBudget bounds one merchant's share of one pass across
	// all its sweeps. A merchant with years of unswept rows drains over
	// several hourly passes instead of monopolising this one.
	cleanupMerchantRowBudget = 50_000
)

// CleanupConfig defines retention periods for various data types
type CleanupConfig struct {
	// WebhookEventRetention is how long completed webhook dedup marks
	// (webhook_events) are kept. Default: 90 days.
	WebhookEventRetention time.Duration

	// PaymentAttemptRetention is how long payment attempts, rebill cycles and
	// NMI history months are kept. Default: 25 months.
	PaymentAttemptRetention time.Duration
}

// clampInt32 narrows a small positive row/batch budget to sqlc's int32
// params; the clamp exists for the checker, not for expected values.
func clampInt32(v int) int32 {
	if v < 0 {
		return 0
	}
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(v)
}

// DefaultCleanupConfig is the one defaults path: Work never re-defaults, so a
// zero retention fails loudly instead of mass-deleting.
func DefaultCleanupConfig() CleanupConfig {
	return CleanupConfig{
		WebhookEventRetention: webhooks.WebhookEventRetention,

		PaymentAttemptRetention: retention.PaymentAttempts,
	}
}

func (c CleanupConfig) validate() error {
	if c.WebhookEventRetention <= 0 ||
		c.PaymentAttemptRetention <= 0 {
		return fmt.Errorf("cleanup worker config requires positive retentions (wire DefaultCleanupConfig()): %+v", c)
	}
	return nil
}

// CleanupExpiredDataArgs is one job of a retention pass. After continues the
// pass past the merchants a full batch handled.
type CleanupExpiredDataArgs struct {
	After *uuid.UUID `json:"after,omitempty"`
}

func (CleanupExpiredDataArgs) Kind() string { return KindCleanupExpiredData }

// InsertOpts runs each job of a pass once per period, in one attempt: the
// next period's pass retries what it left.
func (CleanupExpiredDataArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueBilling, MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByArgs: true, ByPeriod: CleanupInterval}}
}

type CleanupExpiredDataWorker struct {
	WorkerDefaults[CleanupExpiredDataArgs]
	DB     *db.DB
	Clock  clockwork.Clock
	Config CleanupConfig
	// RowBudget overrides cleanupMerchantRowBudget (0 = the default), so a test
	// can show a backlog draining over several bounded passes without seeding
	// tens of thousands of rows; registration never sets it.
	RowBudget int
	Log       *slog.Logger
}

func (CleanupExpiredDataWorker) Kind() string { return KindCleanupExpiredData }

// CleanupResult holds the count of deleted records per table
type CleanupResult struct {
	EventLog int64

	CustomerActionReservations int64
	NotificationEvents         int64
	Carts                      int64
	IdempotencyKeys            int64
	SolanaPayReferences        int64
	PeriodicLeases             int64
	WebhookEvents              int64
	HostOutbox                 int64
	PaymentAttempts            int64
	RebillCycles               int64
	ReportedCheckouts          int64
	SubscriptionTransitions    int64
	SubscriptionBillingChanges int64
	InvoiceAttempts            int64
	UnpaidInvoices             int64
	LimitWindows               int64
	Leases                     int64
	LimitAdjustments           int64
	UsageTotals                int64
	WebhookHealthDays          int64
	ListedRebills              int64
	ReconciliationFindings     int64
	ProviderIntents            int64
	OperationLog               int64
	ReleasedParks              int64
	CustomerMessages           int64
	// MerchantsBudgetCapped counts merchants whose backlog exceeded one pass's
	// row budget. Nonzero over many passes = the retention window is losing to
	// the write rate.
	MerchantsBudgetCapped int
}

// Work is the one retention owner. A pass's first job runs the
// deployment-wide sweeps (event log, notification journal, reservations,
// carts, idempotency keys, Solana Pay references and orphan
// leases); every job then runs each retention sweep once per
// merchant with due work, inside that merchant's scope and with the merchant
// predicate in the SQL:
//
//   - merchants come from an indexed work queue (only those holding a row
//     past one of this config's cutoffs), cleanupMerchantBatch per job;
//   - a full batch continues in a new job after the last merchant handled,
//     so the pass reaches every merchant with due work;
//   - each sweep deletes in bounded batches, so a huge backlog is many short
//     transactions rather than one long one.
func (w CleanupExpiredDataWorker) Work(ctx context.Context, job *river.Job[CleanupExpiredDataArgs]) error {
	next, err := w.sweep(ctx, job.Args.After)
	if next != nil {
		err = errors.Join(err, continuePass(ctx, CleanupExpiredDataArgs{After: next}))
	}
	return err
}

// sweep runs one job of a pass and returns where the next continues, if a
// full batch left merchants behind.
func (w CleanupExpiredDataWorker) sweep(ctx context.Context, after *uuid.UUID) (*uuid.UUID, error) {
	clock := w.Clock
	if clock == nil {
		clock = clockwork.NewRealClock()
	}

	config := w.Config
	if err := config.validate(); err != nil {
		return nil, err
	}

	now := clock.Now()
	started := clock.Now()
	result := CleanupResult{}
	var cleanupErr error

	logger := w.Log.With("worker", KindCleanupExpiredData)

	directory := w.DB.GenDirectory()
	if after == nil {
		w.sweepDeployment(ctx, now, config, &result, &cleanupErr)
	}

	dueWork := func(after *uuid.UUID, limit int32) ([]uuid.UUID, error) {
		return directory.ListRetentionWorkMerchants(ctx, gen.ListRetentionWorkMerchantsParams{
			WebhookCutoff:            now.Add(-config.WebhookEventRetention),
			OutboxCutoff:             now.Add(-retention.EventLog),
			AttemptCutoff:            now.Add(-config.PaymentAttemptRetention),
			TransitionCutoff:         now.Add(-retention.SubscriptionTransitions),
			InvoiceAttemptCutoff:     now.Add(-retention.ExpiredInvoiceAttempts),
			UnpaidInvoiceCutoff:      now.Add(-retention.UnpaidInvoices),
			CounterCutoff:            now.Add(-retention.MetricCounters),
			FindingCutoff:            now.Add(-retention.ResolvedFindings),
			ProviderWriteCutoff:      now.Add(-retention.ProviderWrites),
			ParkCutoff:               now.Add(-retention.ReleasedParks),
			LimitWindowCutoff:        now.Add(-retention.LimitWindows),
			ReachedLimitWindowCutoff: now.Add(-retention.ReachedLimitWindows),
			ReplayCutoff:             now.Add(-retention.Leases),
			MessageCutoff:            now.Add(-retention.CustomerMessages),
			ListedRebillCutoff:       now.Add(-retention.ListedRebills),
			UsageTotalsCutoff:        now.Add(-retention.UsageTotals),
			After:                    after,
			MerchantLimit:            limit,
		})
	}

	merchantIDs, err := dueWork(after, cleanupMerchantBatch)
	if err != nil {
		return nil, fmt.Errorf("cleanup expired data: list merchants with retention work: %w", err)
	}

	var next *uuid.UUID
	if len(merchantIDs) == cleanupMerchantBatch {
		next = &merchantIDs[len(merchantIDs)-1]
	}

	for _, merchantID := range merchantIDs {
		if err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(merchantID), "cleanup expired data", func(mctx context.Context) error {
			w.sweepMerchant(mctx, merchantID, now, config, &result, &cleanupErr)
			return nil
		}); err != nil {
			// One merchant's failure must not abort the rest of the sweep.
			logger.ErrorContext(ctx, "Cleanup: merchant pass failed; continuing", logx.Err(err), "merchant_id", merchantID)
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}

	opsmetric.Emit(ctx, w.Log, opsmetric.MetricRetentionSweep, []any{"worker", KindCleanupExpiredData, "merchants_with_work", len(merchantIDs), "merchants_budget_capped", result.MerchantsBudgetCapped, "continued", after != nil, "more_work_queued", next != nil, "duration_ms", clock.Now().Sub(started).Milliseconds(), "carts", result.Carts, "idempotency_keys", result.IdempotencyKeys, "solana_pay_references", result.SolanaPayReferences, "periodic_leases", result.PeriodicLeases, "notification_events", result.NotificationEvents, "event_log", result.EventLog, "webhook_events", result.WebhookEvents, "host_outbox", result.HostOutbox, "payment_attempts", result.PaymentAttempts, "rebill_cycles", result.RebillCycles, "reported_checkouts", result.ReportedCheckouts, "subscription_transitions", result.SubscriptionTransitions, "subscription_billing_changes", result.SubscriptionBillingChanges, "invoice_attempts", result.InvoiceAttempts, "unpaid_invoices", result.UnpaidInvoices, "limit_windows", result.LimitWindows, "leases", result.Leases, "limit_adjustments", result.LimitAdjustments, "usage_totals", result.UsageTotals, "webhook_health_days", result.WebhookHealthDays, "provider_listed_rebills", result.ListedRebills, "reconciliation_findings", result.ReconciliationFindings, "provider_intents", result.ProviderIntents, "operation_log", result.OperationLog, "released_parks", result.ReleasedParks, "customer_messages", result.CustomerMessages})

	if cleanupErr != nil {
		return next, fmt.Errorf("cleanup expired data: %w", cleanupErr)
	}
	return next, nil
}

// sweepDeployment runs the deployment-wide sweeps, once per pass.
func (w CleanupExpiredDataWorker) sweepDeployment(ctx context.Context, now time.Time, config CleanupConfig, result *CleanupResult, cleanupErr *error) {
	logger := w.Log.With("worker", KindCleanupExpiredData)
	for batch := 0; batch < cleanupIndexedMaxBatches; batch++ {
		n, err := eventlog.Prune(ctx, w.DB, now, cleanupDeleteBatch)
		if err != nil {
			*cleanupErr = errors.Join(*cleanupErr, err)
			break
		}
		result.EventLog += int64(n)
		if n < cleanupDeleteBatch {
			break
		}
	}

	for batch := 0; batch < cleanupIndexedMaxBatches; batch++ {
		n, err := w.DB.GenDirectory().PruneNotificationJournal(ctx, gen.PruneNotificationJournalParams{Cutoff: now.Add(-retention.EventLog), RowLimit: cleanupDeleteBatch})
		if err != nil {
			*cleanupErr = errors.Join(*cleanupErr, err)
			break
		}
		result.NotificationEvents += n
		if n < cleanupDeleteBatch {
			break
		}
		if batch == cleanupIndexedMaxBatches-1 {
			logger.WarnContext(ctx, "Cleanup: notification event retention reached its pass budget")
		}
	}

	for range cleanupIndexedMaxBatches {
		n, err := destructive.PruneCustomerActionReservations(ctx, w.DB, cleanupDeleteBatch)
		if err != nil {
			*cleanupErr = errors.Join(*cleanupErr, fmt.Errorf("prune customer action reservations: %w", err))
			break
		}
		result.CustomerActionReservations += n
		if n < cleanupDeleteBatch {
			break
		}
	}

	directory := w.DB.GenDirectory()
	// Indexed, bounded deletes across merchants.
	global := func(name string, total *int64, fn func(limit int32) (int64, error)) {
		for range cleanupIndexedMaxBatches {
			n, err := fn(cleanupDeleteBatch)
			if err != nil {
				logger.ErrorContext(ctx, "Cleanup: "+name+" failed", logx.Err(err))
				*cleanupErr = errors.Join(*cleanupErr, fmt.Errorf("%s: %w", name, err))
				return
			}
			*total += n
			if n < cleanupDeleteBatch {
				return
			}
		}
	}
	global("delete carts", &result.Carts, func(limit int32) (int64, error) {
		return invoices.DeleteExpiredCarts(ctx, w.DB, now, limit)
	})
	// Expiry is checked when a key is claimed; this only reclaims storage.
	global("delete expired idempotency keys", &result.IdempotencyKeys, func(limit int32) (int64, error) {
		return idempotency.DeleteExpired(ctx, w.DB, limit)
	})
	// Pending references and credited or review receipts are never selected.
	global("delete settled Solana Pay references", &result.SolanaPayReferences, func(limit int32) (int64, error) {
		return solanamodule.DeleteSettled(ctx, w.DB, now, limit)
	})
	global("delete orphan periodic leases", &result.PeriodicLeases, func(limit int32) (int64, error) {
		return directory.DeleteOrphanPeriodicLeases(ctx, gen.DeleteOrphanPeriodicLeasesParams{RetentionDays: retention.Days(retention.OrphanState), RowLimit: limit})
	})
}

// sweepMerchant runs the retention sweeps for one merchant, already inside
// its scope. Each batch gets its own transaction, so a failing sweep cannot
// roll back another's deletes and no transaction stays open across a large
// backlog.
func (w CleanupExpiredDataWorker) sweepMerchant(
	ctx context.Context, mid uuid.UUID, now time.Time, config CleanupConfig,
	result *CleanupResult, cleanupErr *error,
) {
	logger := w.Log.With("worker", KindCleanupExpiredData, "merchant_id", mid)

	budget := cleanupMerchantRowBudget
	if w.RowBudget > 0 {
		budget = w.RowBudget
	}
	rowBudget := budget
	capped := false

	// sweep loops one retention statement in cleanupDeleteBatch-sized bites
	// until it returns a short batch (nothing left) or the merchant's row
	// budget for this pass runs out.
	sweep := func(name string, total *int64, fn func(ctx context.Context, q *gen.Queries, limit int32) (int64, error)) {
		for budget > 0 {
			limit := cleanupDeleteBatch
			if budget < limit {
				limit = budget
			}
			var n int64
			if err := w.DB.MerchantTx(ctx, func(tctx context.Context, tx pgx.Tx) error {
				var err error
				n, err = fn(tctx, gen.New(tx), clampInt32(limit))
				return err
			}); err != nil {
				logger.ErrorContext(ctx, "Cleanup: "+name+" failed", logx.Err(err))
				*cleanupErr = errors.Join(*cleanupErr, fmt.Errorf("%s for merchant %s: %w", name, mid, err))
				return
			}
			*total += n
			budget -= int(n)
			if n < int64(limit) {
				return
			}
		}
		capped = true
	}

	// Webhook dedup marks.
	sweep("delete webhook events", &result.WebhookEvents, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteCompletedWebhookEventsBefore(ctx, gen.DeleteCompletedWebhookEventsBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-config.WebhookEventRetention), RowLimit: limit,
		})
	})

	// The host outbox dedupe journal, retained from ingestion.
	sweep("delete host outbox", &result.HostOutbox, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteHostOutboxBefore(ctx, gen.DeleteHostOutboxBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-retention.EventLog), RowLimit: limit,
		})
	})

	// Payment attempts and then the rebill cycles they leave empty.
	sweep("delete payment attempts", &result.PaymentAttempts, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeletePaymentAttemptsBefore(ctx, gen.DeletePaymentAttemptsBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-config.PaymentAttemptRetention), RowLimit: limit,
		})
	})
	sweep("delete rebill cycles", &result.RebillCycles, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteRebillCyclesBefore(ctx, gen.DeleteRebillCyclesBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-config.PaymentAttemptRetention), RowLimit: limit,
		})
	})
	// Checkout attempts a host reported; renewal ones went with their cycles.
	sweep("delete reported checkouts", &result.ReportedCheckouts, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteReportedCheckoutsBefore(ctx, gen.DeleteReportedCheckoutsBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-config.PaymentAttemptRetention), RowLimit: limit,
		})
	})

	// guarded names the table for billing.guard_retention_delete: the one
	// path that deletes an append-only fact, and only past its period.
	guarded := func(table string, fn func(ctx context.Context, q *gen.Queries, limit int32) (int64, error)) func(context.Context, *gen.Queries, int32) (int64, error) {
		return func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
			if err := q.DeclareRetentionSweep(ctx, table); err != nil {
				return 0, err
			}
			return fn(ctx, q, limit)
		}
	}

	sweep("delete operation log entries", &result.OperationLog, guarded("operation_log",
		func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
			return q.DeleteOperationLogPastRetention(ctx, gen.DeleteOperationLogPastRetentionParams{
				MerchantID: mid, RetentionDays: retention.Days(retention.ProviderWrites), RowLimit: limit,
			})
		}))

	// Subscription status history.
	sweep("delete subscription transitions", &result.SubscriptionTransitions, guarded("subscription_status_transitions",
		func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
			return q.DeleteSubscriptionTransitionsPastRetention(ctx, gen.DeleteSubscriptionTransitionsPastRetentionParams{
				MerchantID: mid, RetentionDays: retention.Days(retention.SubscriptionTransitions), RowLimit: limit,
			})
		}))

	sweep("delete subscription billing changes", &result.SubscriptionBillingChanges, guarded("subscription_billing_changes",
		func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
			return q.DeleteSubscriptionBillingChangesPastRetention(ctx, gen.DeleteSubscriptionBillingChangesPastRetentionParams{
				MerchantID: mid, RetentionDays: retention.Days(retention.SubscriptionTransitions), RowLimit: limit,
			})
		}))

	// Invoice attempts that expired without reaching a provider, then the
	// unpaid closed invoices that never started one.
	sweep("delete abandoned invoice attempts", &result.InvoiceAttempts, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteAbandonedInvoiceAttemptsBefore(ctx, gen.DeleteAbandonedInvoiceAttemptsBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-retention.ExpiredInvoiceAttempts), RowLimit: limit,
		})
	})
	sweep("delete unpaid invoices", &result.UnpaidInvoices, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteClosedUnpaidInvoices(ctx, gen.DeleteClosedUnpaidInvoicesParams{
			MerchantID: mid, Before: now.Add(-retention.UnpaidInvoices), RowLimit: limit,
		})
	})

	// Limit windows over: a day past their end, or 61 days once reached.
	sweep("delete limit windows", &result.LimitWindows, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteLimitWindowsBefore(ctx, gen.DeleteLimitWindowsBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-retention.LimitWindows), ReachedCutoff: now.Add(-retention.ReachedLimitWindows), RowLimit: limit,
		})
	})
	// Leases (with their holds) and adjustment records past the replay horizon.
	sweep("delete leases", &result.Leases, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteLeasesBefore(ctx, gen.DeleteLeasesBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-retention.Leases), RowLimit: limit,
		})
	})
	sweep("delete limit adjustments", &result.LimitAdjustments, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteLimitAdjustmentsBefore(ctx, gen.DeleteLimitAdjustmentsBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-retention.LimitAdjustments), RowLimit: limit,
		})
	})
	// A pricing period's running totals once no usage can enter it.
	sweep("delete closed usage totals", &result.UsageTotals, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteClosedUsageTotals(ctx, gen.DeleteClosedUsageTotalsParams{
			MerchantID: mid, Cutoff: now.Add(-retention.UsageTotals), RowLimit: limit,
		})
	})

	// Metric counters.
	sweep("delete webhook health days", &result.WebhookHealthDays, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteWebhookHealthDaysBefore(ctx, gen.DeleteWebhookHealthDaysBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-retention.MetricCounters), RowLimit: limit,
		})
	})

	sweep("delete listed rebills", &result.ListedRebills, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteProviderListedRebillsBefore(ctx, gen.DeleteProviderListedRebillsBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-retention.ListedRebills), RowLimit: limit,
		})
	})

	// Resolved findings.
	sweep("delete resolved findings", &result.ReconciliationFindings, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteResolvedFindingsBefore(ctx, gen.DeleteResolvedFindingsBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-retention.ResolvedFindings), RowLimit: limit,
		})
	})

	// Finished outbox intents. Intents that are the
	// record of money, a membership or an erasure are not outbox types.
	sweep("delete finished outbox intents", &result.ProviderIntents, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteFinishedOutboxIntentsBefore(ctx, gen.DeleteFinishedOutboxIntentsBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-retention.ProviderWrites), RowLimit: limit,
		})
	})

	// 13. Released parks.
	sweep("delete released parks", &result.ReleasedParks, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteReleasedParksBefore(ctx, gen.DeleteReleasedParksBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-retention.ReleasedParks), RowLimit: limit,
		})
	})

	// Customer messages' delivery records, kept as dispute evidence.
	sweep("delete customer messages", &result.CustomerMessages, func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
		return q.DeleteCustomerMessagesBefore(ctx, gen.DeleteCustomerMessagesBeforeParams{
			MerchantID: mid, Cutoff: now.Add(-retention.CustomerMessages), RowLimit: limit,
		})
	})

	if capped {
		result.MerchantsBudgetCapped++
		logger.WarnContext(ctx, "Cleanup: merchant hit this pass's row budget; the rest drains on the next pass", "row_budget", rowBudget)
	}
}
