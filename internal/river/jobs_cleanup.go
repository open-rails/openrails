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
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/timeutil"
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
	// table across merchants (draft checkouts, idempotency keys, customer
	// sessions, deployment incidents and signal counts); a larger backlog
	// drains over the following passes.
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
	}
}

func (c CleanupConfig) validate() error {
	if c.WebhookEventRetention <= 0 {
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
	DB          *db.DB
	RiverSchema string
	Clock       clockwork.Clock
	Config      CleanupConfig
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

	CheckoutDrafts             int64
	IdempotencyKeys            int64
	CustomerSessions           int64
	WebhookEvents              int64
	AbandonedCollections       int64
	AbandonedCheckouts         int64
	AllowanceLog               int64
	UsageStreams               int64
	UsageTotals                int64
	UsageRatingFailures        int64
	UsageBackfillJobs          int64
	OrphanedUsageBackfillJobs  int64
	ExpiredCustomerDiscounts   int64
	CustomerDiscounts          int64
	ImportRecordPayloads       int64
	ProviderScheduleTombstones int64
	SignalCounts               int64
	Incidents                  int64
	ProviderIntents            int64
	KeptFacts                  int64
	// MerchantsBudgetCapped counts merchants whose backlog exceeded one pass's
	// row budget. Nonzero over many passes = the retention window is losing to
	// the write rate.
	MerchantsBudgetCapped int
}

// Work is the one retention owner. A pass's first job runs the
// deployment-wide sweeps (deployment incidents and signal counts,
// draft checkouts, idempotency keys and expired customer sessions);
// every job then runs each retention sweep once per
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
	clock := timeutil.FirstClock(w.Clock)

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
		w.sweepDeployment(ctx, now, &result, &cleanupErr)
	}

	dueWork := func(after *uuid.UUID, limit int32) ([]uuid.UUID, error) {
		return directory.ListRetentionWorkMerchants(ctx, gen.ListRetentionWorkMerchantsParams{
			EventLogCutoff:                  now.Add(-retention.EventLog),
			WebhookCutoff:                   now.Add(-config.WebhookEventRetention),
			AbandonedCollectionCutoff:       now.Add(-retention.AbandonedCollections),
			AbandonedCheckoutCutoff:         now.Add(-retention.AbandonedCheckouts),
			SignalCutoff:                    now.Add(-retention.SignalCounts),
			IncidentCutoff:                  now.Add(-retention.ResolvedIncidents),
			KeptCutoff:                      now.Add(-retention.KeptFacts),
			ProviderWriteCutoff:             now.Add(-retention.ProviderWrites),
			AllowanceLogCutoff:              now.Add(-retention.AllowanceLog),
			ReplayCutoff:                    now.Add(-retention.UsageStreams),
			UsageTotalsCutoff:               now.Add(-retention.UsageTotals),
			UsageRatingFailureCutoff:        now.Add(-retention.UsageRatingFailures),
			UsageBackfillJobCutoff:          now.Add(-retention.UsageBackfillJobs),
			Now:                             now,
			CustomerDiscountCutoff:          now.Add(-retention.CustomerDiscounts),
			ImportRecordPayloadCutoff:       now.Add(-retention.ImportRecordPayloads),
			ProviderScheduleTombstoneCutoff: now.Add(-retention.ProviderScheduleTombstones),
			After:                           after,
			MerchantLimit:                   limit,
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

	// A pass that found nothing to delete is routine.
	level := slog.LevelInfo
	if result == (CleanupResult{}) && cleanupErr == nil && next == nil {
		level = slog.LevelDebug
	}
	logx.EmitMetricAt(ctx, w.Log, level, logx.MetricRetentionSweep, []any{"worker", KindCleanupExpiredData, "merchants_with_work", len(merchantIDs), "merchants_budget_capped", result.MerchantsBudgetCapped, "continued", after != nil, "more_work_queued", next != nil, "duration_ms", clock.Now().Sub(started).Milliseconds(), "checkout_drafts", result.CheckoutDrafts, "idempotency_keys", result.IdempotencyKeys, "customer_sessions", result.CustomerSessions, "event_log", result.EventLog, "webhook_events", result.WebhookEvents, "abandoned_collections", result.AbandonedCollections, "abandoned_checkouts", result.AbandonedCheckouts, "allowance_log", result.AllowanceLog, "usage_streams", result.UsageStreams, "usage_totals", result.UsageTotals, "usage_rating_failures", result.UsageRatingFailures, "usage_backfill_jobs", result.UsageBackfillJobs, "orphaned_usage_backfill_jobs", result.OrphanedUsageBackfillJobs, "expired_customer_discounts", result.ExpiredCustomerDiscounts, "customer_discounts", result.CustomerDiscounts, "import_record_payloads", result.ImportRecordPayloads, "provider_schedule_tombstones", result.ProviderScheduleTombstones, "signal_counts", result.SignalCounts, "incidents", result.Incidents, "provider_intents", result.ProviderIntents, "kept_facts", result.KeptFacts})

	if cleanupErr != nil {
		return next, fmt.Errorf("cleanup expired data: %w", cleanupErr)
	}
	return next, nil
}

// sweepDeployment runs the deployment-wide sweeps, once per pass.
func (w CleanupExpiredDataWorker) sweepDeployment(ctx context.Context, now time.Time, result *CleanupResult, cleanupErr *error) {
	logger := w.Log.With("worker", KindCleanupExpiredData)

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
	global("delete the deployment's resolved incidents", &result.Incidents, func(limit int32) (int64, error) {
		return w.DB.GenDirectory().DeleteResolvedDeploymentIncidentsBefore(ctx, gen.DeleteResolvedDeploymentIncidentsBeforeParams{
			Cutoff: now.Add(-retention.ResolvedIncidents), RowLimit: limit,
		})
	})
	global("delete the deployment's signal counts", &result.SignalCounts, func(limit int32) (int64, error) {
		return w.DB.GenDirectory().DeleteDeploymentSignalCountsBefore(ctx, gen.DeleteDeploymentSignalCountsBeforeParams{
			Cutoff: now.Add(-retention.SignalCounts), RowLimit: limit,
		})
	})
	global("delete lapsed draft checkout sessions", &result.CheckoutDrafts, func(limit int32) (int64, error) {
		return w.DB.GenDirectory().DeleteExpiredCheckoutDrafts(ctx, gen.DeleteExpiredCheckoutDraftsParams{Now: now, RowLimit: limit})
	})
	// Expiry is checked when a key is claimed; this only reclaims storage.
	global("delete expired idempotency keys", &result.IdempotencyKeys, func(limit int32) (int64, error) {
		return idempotency.DeleteExpired(ctx, w.DB, limit)
	})
	// Expired sessions stay 24 hours past expires_at so recently expired
	// tokens answer credential_expired before storage is reclaimed.
	global("delete expired customer sessions", &result.CustomerSessions, func(limit int32) (int64, error) {
		return w.DB.GenDirectory().DeleteExpiredCustomerSessions(ctx, gen.DeleteExpiredCustomerSessionsParams{
			Cutoff:   now.Add(-retention.CustomerSessions),
			RowLimit: limit,
		})
	})
	if w.RiverSchema != "" {
		n, err := ReconcileOrphanedUsageBackfillJobs(ctx, w.DB, w.RiverSchema, now, logger)
		result.OrphanedUsageBackfillJobs += n
		if err != nil {
			logger.ErrorContext(ctx, "Cleanup: reconcile orphaned usage backfill jobs failed", logx.Err(err))
			*cleanupErr = errors.Join(*cleanupErr, fmt.Errorf("reconcile orphaned usage backfill jobs: %w", err))
		}
	}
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

	type merchantSweep struct {
		name  string
		total *int64
		fn    func(ctx context.Context, q *gen.Queries, limit int32) (int64, error)
	}

	sweeps := []merchantSweep{
		// Event log facts past retention.
		{
			name:  "prune event log",
			total: &result.EventLog,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return eventlog.PruneMerchantTx(ctx, q, mid, now, limit)
			},
		},
		// Webhook dedup marks.
		{
			name:  "delete webhook events",
			total: &result.WebhookEvents,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteCompletedWebhookEventsBefore(ctx, gen.DeleteCompletedWebhookEventsBeforeParams{
					MerchantID: mid, Cutoff: now.Add(-config.WebhookEventRetention), RowLimit: limit,
				})
			},
		},
		// Payment pages and wallets that expired without reaching a provider,
		// then the expired checkouts left with no collection.
		{
			name:  "delete abandoned collections",
			total: &result.AbandonedCollections,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteAbandonedCollectionsBefore(ctx, gen.DeleteAbandonedCollectionsBeforeParams{
					MerchantID: mid, Cutoff: now.Add(-retention.AbandonedCollections), RowLimit: limit,
				})
			},
		},
		{
			name:  "delete expired checkouts without a collection",
			total: &result.AbandonedCheckouts,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteExpiredUnattemptedCheckouts(ctx, gen.DeleteExpiredUnattemptedCheckoutsParams{
					MerchantID: mid, Before: now.Add(-retention.AbandonedCheckouts), RowLimit: limit,
				})
			},
		},
		// Exact allowance changes past their replay horizon.
		{
			name:  "delete allowance log",
			total: &result.AllowanceLog,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteAllowanceLogBefore(ctx, gen.DeleteAllowanceLogBeforeParams{
					MerchantID: mid, Cutoff: now.Add(-retention.AllowanceLog), RowLimit: limit,
				})
			},
		},
		// Usage streams (with their holds) past the replay horizon.
		{
			name:  "delete usage streams",
			total: &result.UsageStreams,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteUsageStreamsBefore(ctx, gen.DeleteUsageStreamsBeforeParams{
					MerchantID: mid, Cutoff: now.Add(-retention.UsageStreams), RowLimit: limit,
				})
			},
		},
		// A pricing period's running totals once no usage can enter it.
		{
			name:  "delete closed usage totals",
			total: &result.UsageTotals,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteClosedUsageTotals(ctx, gen.DeleteClosedUsageTotalsParams{
					MerchantID: mid, Cutoff: now.Add(-retention.UsageTotals), RowLimit: limit,
				})
			},
		},
		// Resolved or expired raw-usage rating failures past retention.
		{
			name:  "delete resolved usage rating failures",
			total: &result.UsageRatingFailures,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteResolvedUsageRatingFailuresBefore(ctx, gen.DeleteResolvedUsageRatingFailuresBeforeParams{
					MerchantID: mid, Cutoff: now.Add(-retention.UsageRatingFailures), RowLimit: limit,
				})
			},
		},
		// Completed or failed usage backfill jobs past retention.
		{
			name:  "delete terminal usage backfill jobs",
			total: &result.UsageBackfillJobs,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteTerminalUsageBackfillJobsBefore(ctx, gen.DeleteTerminalUsageBackfillJobsBeforeParams{
					MerchantID: mid, Cutoff: now.Add(-retention.UsageBackfillJobs), RowLimit: limit,
				})
			},
		},
		// Past-due unreserved active customer discount attachments transition to
		// expired, and expired or revoked attachments past retention are pruned.
		{
			name:  "expire past-due customer discounts",
			total: &result.ExpiredCustomerDiscounts,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.ExpireCustomerDiscountsBefore(ctx, gen.ExpireCustomerDiscountsBeforeParams{
					MerchantID: mid, Now: now, RowLimit: limit,
				})
			},
		},
		{
			name:  "delete terminal customer discounts",
			total: &result.CustomerDiscounts,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteTerminalCustomerDiscountsBefore(ctx, gen.DeleteTerminalCustomerDiscountsBeforeParams{
					MerchantID: mid, Cutoff: now.Add(-retention.CustomerDiscounts), RowLimit: limit,
				})
			},
		},
		// Raw JSONB payloads on settled non-subscription import records past
		// retention are scrubbed while retaining provenance columns.
		{
			name:  "scrub settled import record payloads",
			total: &result.ImportRecordPayloads,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.ScrubSettledImportRecordPayloadsBefore(ctx, gen.ScrubSettledImportRecordPayloadsBeforeParams{
					MerchantID: mid, Cutoff: now.Add(-retention.ImportRecordPayloads), Now: now, RowLimit: limit,
				})
			},
		},
		// Canceled or absent provider_schedules tombstones past retention whose
		// local subscription is ended or absent.
		{
			name:  "delete old provider schedule tombstones",
			total: &result.ProviderScheduleTombstones,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteOldProviderScheduleTombstonesBefore(ctx, gen.DeleteOldProviderScheduleTombstonesBeforeParams{
					MerchantID: mid, Cutoff: now.Add(-retention.ProviderScheduleTombstones), RowLimit: limit,
				})
			},
		},
		// Counted signals.
		{
			name:  "delete signal counts",
			total: &result.SignalCounts,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteSignalCountsBefore(ctx, gen.DeleteSignalCountsBeforeParams{
					MerchantID: mid, Cutoff: now.Add(-retention.SignalCounts), RowLimit: limit,
				})
			},
		},
		// Resolved incidents.
		{
			name:  "delete resolved incidents",
			total: &result.Incidents,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteResolvedIncidentsBefore(ctx, gen.DeleteResolvedIncidentsBeforeParams{
					MerchantID: mid, Cutoff: now.Add(-retention.ResolvedIncidents), RowLimit: limit,
				})
			},
		},
		// Kept provider facts past their retention.
		{
			name:  "expire kept provider facts",
			total: &result.KeptFacts,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return blocks.ExpireKeptFacts(ctx, q, mid, now.Add(-retention.KeptFacts), limit)
			},
		},
		// Finished outbox intents. Intents that are the
		// record of money, a membership or an erasure are not outbox types.
		{
			name:  "delete finished outbox intents",
			total: &result.ProviderIntents,
			fn: func(ctx context.Context, q *gen.Queries, limit int32) (int64, error) {
				return q.DeleteFinishedOutboxIntentsBefore(ctx, gen.DeleteFinishedOutboxIntentsBeforeParams{
					MerchantID: mid, Cutoff: now.Add(-retention.ProviderWrites), RowLimit: limit,
				})
			},
		},
	}

	runBatch := func(s merchantSweep, limit int) (hasMore bool) {
		if limit <= 0 {
			return true
		}
		var n int64
		if err := w.DB.MerchantTx(ctx, func(tctx context.Context, tx pgx.Tx) error {
			var err error
			n, err = s.fn(tctx, gen.New(tx), clampInt32(limit))
			return err
		}); err != nil {
			logger.ErrorContext(ctx, "Cleanup: "+s.name+" failed", logx.Err(err))
			*cleanupErr = errors.Join(*cleanupErr, fmt.Errorf("%s for merchant %s: %w", s.name, mid, err))
			return false
		}
		*s.total += n
		budget -= int(n)
		return n >= int64(limit)
	}

	// Phase 1: give every sweep a guaranteed initial floor (up to one batch of
	// cleanupDeleteBatch rows, scaled down when RowBudget is smaller in tests)
	// before spending remaining shared budget on backlog, so an active leading
	// table cannot starve downstream sweeps such as customer discount expiry.
	floor := min(cleanupDeleteBatch, max(1, rowBudget/len(sweeps)))
	pending := make([]merchantSweep, 0, len(sweeps))
	for i, s := range sweeps {
		if budget <= 0 {
			capped = true
			break
		}
		if runBatch(s, min(floor, budget)) {
			pending = append(pending, s)
		}
		if budget <= 0 && i+1 < len(sweeps) {
			capped = true
		}
	}

	// Phase 2: spend remaining budget round-robin across sweeps that still
	// have backlog so no single backlog monopolises the rest of the pass.
	for budget > 0 && len(pending) > 0 {
		nextPending := pending[:0]
		for _, s := range pending {
			if budget <= 0 {
				nextPending = append(nextPending, s)
				continue
			}
			if runBatch(s, min(cleanupDeleteBatch, budget)) {
				nextPending = append(nextPending, s)
			}
		}
		pending = nextPending
	}
	if len(pending) > 0 {
		capped = true
	}

	if capped {
		result.MerchantsBudgetCapped++
		logger.WarnContext(ctx, "Cleanup: merchant hit this pass's row budget; the rest drains on the next pass", "row_budget", rowBudget)
	}
}
