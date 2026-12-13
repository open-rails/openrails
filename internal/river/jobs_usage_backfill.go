package riverjobs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/integrations/fx"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	usageBackfillUnavailableHold      = 30 * time.Second
	usageBackfillFailureRecordTimeout = 10 * time.Second
	usageBackfillOrphanBatch          = 100
	usageBackfillOrphanErrorMessage   = "usage backfill job orphaned: background job discarded, cancelled, or missing"
)

// UsageBackfillWorker ingests asynchronous usage backfill batches recorded in
// billing.usage_backfill_jobs in bounded chunks, snoozing while the event
// store is temporarily unreachable.
type UsageBackfillWorker struct {
	WorkerDefaults[jobargs.UsageBackfillArgs]
	DB     *db.DB
	Ledger *ledger.Service
	FX     *fx.Rates
	Fair   *usagestreams.FairGate
	Clock  clockwork.Clock
	Log    *slog.Logger
}

func (w *UsageBackfillWorker) Work(ctx context.Context, job *river.Job[jobargs.UsageBackfillArgs]) error {
	if w.DB == nil || w.Ledger == nil {
		return fmt.Errorf("usage backfill worker is not wired")
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.BackfillID == uuid.Nil {
		return river.JobCancel(errors.New("usage backfill: merchant_id and backfill_id are required"))
	}
	mid := billing.MerchantID(job.Args.MerchantID)
	clock := timeutil.FirstClock(w.Clock)

	store := w.DB.EventStore()
	if store == nil {
		err := eventstore.Required("usage")
		w.recordFailure(ctx, mid.UUID(), job.Args.BackfillID, string(billing.UsageBackfillFailed), err.Error(), clock.Now().UTC())
		return river.JobCancel(err)
	}
	if errors.Is(store.Availability(), eventstore.ErrUnavailable) {
		return river.JobSnooze(usageBackfillUnavailableHold)
	}
	ctx = merchant.WithID(ctx, mid)
	now := clock.Now().UTC()

	var done bool
	if err := w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		row, err := q.GetUsageBackfillJob(ctx, gen.GetUsageBackfillJobParams{
			MerchantID: mid.UUID(),
			ID:         job.Args.BackfillID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			done = true
			return nil
		}
		if err != nil {
			return err
		}
		if row.Status == string(billing.UsageBackfillCompleted) || row.Status == string(billing.UsageBackfillFailed) {
			done = true
			return nil
		}
		_, err = q.StartUsageBackfillJob(ctx, gen.StartUsageBackfillJobParams{
			MerchantID: mid.UUID(),
			ID:         job.Args.BackfillID,
			Now:        now,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			done = true
			return nil
		}
		return err
	}); err != nil {
		status := string(billing.UsageBackfillQueued)
		if isFinalBackfillAttempt(job) {
			status = string(billing.UsageBackfillFailed)
		}
		w.recordFailure(ctx, mid.UUID(), job.Args.BackfillID, status, err.Error(), clock.Now().UTC())
		return err
	}
	if done {
		return nil
	}

	syncer := usagestreams.Syncer{
		DB:     w.DB,
		Ledger: w.Ledger,
		FX:     w.FX,
		Fair:   w.Fair,
		Now:    clock.Now,
	}

	var totalAccepted int
	allRefused := slices.Clone(job.Args.EarlyRefusals)
	chunkSize := billing.UsageBackfillSyncLimit
	items := job.Args.Items
	for start := 0; start < len(items); start += chunkSize {
		if errors.Is(store.Availability(), eventstore.ErrUnavailable) {
			return river.JobSnooze(usageBackfillUnavailableHold)
		}

		end := min(start+chunkSize, len(items))
		accepted, refused, err := syncer.RunBackfillChunkItems(ctx, mid.UUID(), items[start:end])
		if err != nil {
			if errors.Is(err, eventstore.ErrUnavailable) {
				return river.JobSnooze(usageBackfillUnavailableHold)
			}
			w.recordAttemptFailure(ctx, job, mid.UUID(), err, clock.Now().UTC())
			return err
		}
		totalAccepted += accepted
		allRefused = append(allRefused, refused...)
	}

	if allRefused == nil {
		allRefused = []billing.UsageEventRefusal{}
	}
	slices.SortFunc(allRefused, func(a, b billing.UsageEventRefusal) int { return cmp.Compare(a.Index, b.Index) })
	refusedJSON, err := json.Marshal(allRefused)
	if err != nil {
		w.recordAttemptFailure(ctx, job, mid.UUID(), err, clock.Now().UTC())
		return err
	}
	finishedAt := clock.Now().UTC()
	if err := w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := gen.New(tx).CompleteUsageBackfillJob(ctx, gen.CompleteUsageBackfillJobParams{
			MerchantID:     mid.UUID(),
			ID:             job.Args.BackfillID,
			AcceptedCount:  int32(totalAccepted),   // #nosec G115 -- bounded by MaxUsageEvents
			RefusedCount:   int32(len(allRefused)), // #nosec G115 -- bounded by MaxUsageEvents
			RefusedDetails: refusedJSON,
			Now:            finishedAt,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}); err != nil {
		w.recordAttemptFailure(ctx, job, mid.UUID(), err, clock.Now().UTC())
		return err
	}
	return nil
}

func isFinalBackfillAttempt(job *river.Job[jobargs.UsageBackfillArgs]) bool {
	if job == nil {
		return true
	}
	maxAttempts := job.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = jobargs.UsageBackfillMaxAttempts
	}
	return job.Attempt >= maxAttempts
}

func (w *UsageBackfillWorker) recordAttemptFailure(ctx context.Context, job *river.Job[jobargs.UsageBackfillArgs], merchantID uuid.UUID, err error, now time.Time) {
	status := string(billing.UsageBackfillRunning)
	if isFinalBackfillAttempt(job) {
		status = string(billing.UsageBackfillFailed)
	}
	w.recordFailure(ctx, merchantID, job.Args.BackfillID, status, err.Error(), now)
}

func (w *UsageBackfillWorker) recordFailure(ctx context.Context, merchantID, backfillID uuid.UUID, status, errMsg string, now time.Time) {
	if len(errMsg) > 1024 {
		errMsg = errMsg[:1024]
	}
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageBackfillFailureRecordTimeout)
	defer cancel()
	fctx = merchant.WithID(fctx, billing.MerchantID(merchantID))
	if err := w.DB.MerchantTx(fctx, func(ctx context.Context, tx pgx.Tx) error {
		return gen.New(tx).FailUsageBackfillJob(ctx, gen.FailUsageBackfillJobParams{
			MerchantID: merchantID,
			ID:         backfillID,
			Status:     status,
			LastError:  errMsg,
			Now:        now,
		})
	}); err != nil {
		logx.Or(w.Log).ErrorContext(fctx, "usage backfill: failed to record failure status", logx.Err(err),
			"merchant_id", merchantID, "backfill_id", backfillID, "target_status", status)
	}
}

// ReconcileOrphanedUsageBackfillJobs marks nonterminal usage_backfill_jobs rows
// older than the usage backfill job timeout as failed when no active River job
// (available, pending, retryable, running, or scheduled) exists for them. This
// ensures discarded, cancelled, or missing River jobs never permanently wedge
// merchant archive export or idempotent retries.
func ReconcileOrphanedUsageBackfillJobs(ctx context.Context, d *db.DB, riverSchema string, now time.Time, log *slog.Logger) (int64, error) {
	if d == nil || strings.TrimSpace(riverSchema) == "" {
		return 0, nil
	}
	cutoff := now.Add(-Timeout(jobargs.KindUsageBackfill))
	stale, err := d.GenDirectory().ListStaleNonterminalUsageBackfillJobs(ctx, gen.ListStaleNonterminalUsageBackfillJobsParams{
		Cutoff:   cutoff,
		RowLimit: usageBackfillOrphanBatch,
	})
	if err != nil || len(stale) == 0 {
		return 0, err
	}
	riverTable := pgx.Identifier{riverSchema, "river_job"}.Sanitize()
	exists, err := d.GenDirectory().RiverQueueTableExists(ctx, riverTable)
	if err != nil || exists == nil || !*exists {
		return 0, err
	}
	ids := make([]string, len(stale))
	for i, row := range stale {
		ids[i] = row.ID.String()
	}
	type jobKey struct {
		merchantID string
		backfillID string
	}
	active := make(map[jobKey]struct{}, len(stale))
	rows, err := d.Pool().Query(ctx, `
		SELECT args->>'merchant_id', args->>'backfill_id'
		FROM `+riverTable+`
		WHERE kind = $1
		  AND state IN ('available', 'pending', 'retryable', 'running', 'scheduled')
		  AND (args->>'backfill_id') = ANY($2::text[])`,
		jobargs.KindUsageBackfill, ids)
	if err != nil {
		return 0, fmt.Errorf("reconcile orphaned usage backfill jobs: query river_job: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var midStr, bidStr *string
		if err := rows.Scan(&midStr, &bidStr); err != nil {
			return 0, fmt.Errorf("reconcile orphaned usage backfill jobs: scan river_job: %w", err)
		}
		if midStr != nil && bidStr != nil {
			active[jobKey{merchantID: *midStr, backfillID: *bidStr}] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("reconcile orphaned usage backfill jobs: %w", err)
	}

	logger := logx.Or(log)
	var reconciled int64
	var errs error
	for _, row := range stale {
		if _, ok := active[jobKey{merchantID: row.MerchantID.String(), backfillID: row.ID.String()}]; ok {
			continue
		}
		err := d.RunInMerchantScope(ctx, billing.MerchantID(row.MerchantID), "reconcile orphaned usage backfill", func(mctx context.Context) error {
			return d.MerchantTx(mctx, func(tctx context.Context, tx pgx.Tx) error {
				q := gen.New(tx)
				cur, err := q.GetUsageBackfillJob(tctx, gen.GetUsageBackfillJobParams{
					MerchantID: row.MerchantID,
					ID:         row.ID,
				})
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				if err != nil {
					return err
				}
				if cur.Status != string(billing.UsageBackfillQueued) && cur.Status != string(billing.UsageBackfillRunning) {
					return nil
				}
				errMsg := usageBackfillOrphanErrorMessage
				if cur.LastError != nil && strings.TrimSpace(*cur.LastError) != "" {
					errMsg = *cur.LastError
				}
				if err := q.FailUsageBackfillJob(tctx, gen.FailUsageBackfillJobParams{
					MerchantID: row.MerchantID,
					ID:         row.ID,
					Status:     string(billing.UsageBackfillFailed),
					LastError:  errMsg,
					Now:        now,
				}); err != nil {
					return err
				}
				reconciled++
				return nil
			})
		})
		if err != nil {
			logger.ErrorContext(ctx, "usage backfill: failed to reconcile orphaned job", logx.Err(err),
				"merchant_id", row.MerchantID, "backfill_id", row.ID)
			errs = errors.Join(errs, err)
		}
	}
	return reconciled, errs
}
