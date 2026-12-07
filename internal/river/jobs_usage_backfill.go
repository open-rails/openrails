package riverjobs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const usageBackfillUnavailableHold = 30 * time.Second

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
	store := w.DB.EventStore()
	if store == nil {
		return river.JobCancel(eventstore.Required("usage"))
	}
	if errors.Is(store.Availability(), eventstore.ErrUnavailable) {
		return river.JobSnooze(usageBackfillUnavailableHold)
	}
	mid := billing.MerchantID(job.Args.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	clock := timeutil.FirstClock(w.Clock)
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
			status := string(billing.UsageBackfillRunning)
			if job.Attempt >= job.MaxAttempts {
				status = string(billing.UsageBackfillFailed)
			}
			w.recordFailure(ctx, mid.UUID(), job.Args.BackfillID, status, err.Error(), clock.Now().UTC())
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
		return err
	}
	finishedAt := clock.Now().UTC()
	return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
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
	})
}

func (w *UsageBackfillWorker) recordFailure(ctx context.Context, merchantID, backfillID uuid.UUID, status, errMsg string, now time.Time) {
	if len(errMsg) > 1024 {
		errMsg = errMsg[:1024]
	}
	_ = w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return gen.New(tx).FailUsageBackfillJob(ctx, gen.FailUsageBackfillJobParams{
			MerchantID: merchantID,
			ID:         backfillID,
			Status:     status,
			LastError:  errMsg,
			Now:        now,
		})
	})
}
