package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const (
	KindCancelAtPeriodEnd  = "openrails.subscription_period_end"
	cancelAtPeriodEndBatch = 200
)

// CancelAtPeriodEndWorker scans active subscriptions with cancel_at_period_end
// set whose current_period_ends_at has arrived and finalizes each directly in
// an atomic Postgres transaction (customer & subscription row locks, lifecycle
// transition, product_access recomputation, and deferred subscription_ended
// notice). Finalizing a scheduled period-end cancel is local DB convergence and
// executes regardless of writes=readonly or destructive_armed=false.
type CancelAtPeriodEndWorker struct {
	DB        *db.DB
	Lifecycle *subscriptions.SubscriptionLifecycleService
	Clock     clockwork.Clock
	Log       *slog.Logger
}

func (w CancelAtPeriodEndWorker) DueBy(ctx context.Context, at time.Time) (bool, error) {
	return w.DB.GenDirectory().PeriodEndCancelDueBy(ctx, at)
}

func (w CancelAtPeriodEndWorker) Pass(ctx context.Context) error {
	if w.Lifecycle == nil {
		return errors.New("period-end cancel: lifecycle not wired")
	}
	now := workerNow(w.Clock)
	args := gen.ListDuePeriodEndCancelsParams{Now: now, RowLimit: cancelAtPeriodEndBatch}
	failed := apperr.NewTally("period-end cancels")
	for {
		due, err := w.DB.GenDirectory().ListDuePeriodEndCancels(ctx, args)
		if err != nil {
			return errors.Join(failed.Err(), err)
		}
		for _, row := range due {
			if err := ctx.Err(); err != nil {
				return errors.Join(failed.Err(), err)
			}
			err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(row.MerchantID), "period-end cancel", func(ctx context.Context) error {
				return w.Lifecycle.FinalizePeriodEndCancel(ctx, row.ID)
			})
			failed.Add(fmt.Sprintf("%s/%s", row.MerchantID, row.ID), err)
		}
		if len(due) < cancelAtPeriodEndBatch {
			return failed.Err()
		}
		last := due[len(due)-1]
		args.AfterAt, args.AfterMerchantID, args.AfterID = &last.PeriodEndsAt, &last.MerchantID, &last.ID
	}
}
