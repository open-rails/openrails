package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

const pausedEndedNMICancelBatch = 500

// StagePausedEndedNMICancel stages an idempotent provider_cancel action into
// billing.actions for an already-ended NMI schedule subscription observed with
// a still-present paused schedule at NMI. Active remote schedules must never
// call this helper (they remain operator-confirmed drift.still_billing_canceled
// incidents). Respects previously succeeded or operator-discarded cancel rows.
func StagePausedEndedNMICancel(ctx context.Context, database *db.DB, sub *models.Subscription, now time.Time) (bool, error) {
	if database == nil || sub == nil {
		return false, nil
	}
	if sub.Status != models.StatusEnded ||
		sub.CollectionPolicy != models.CollectionPolicyNMISchedule ||
		sub.Rail != models.RailNMI ||
		strings.TrimSpace(sub.RailSubscriptionID) == "" ||
		sub.PspID == uuid.Nil {
		return false, nil
	}
	mctx := merchant.WithID(ctx, billing.MerchantID(sub.MerchantID))
	staged := false
	err := database.RunInTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if bookOnly, err := subscriptionlog.BookOnlyNMIEnd(ctx, txdb, sub, now); err != nil || bookOnly {
			return err
		}
		key := intents.NMIDeleteIdempotencyKey(sub.ID, sub.PspID, sub.RailSubscriptionID)
		existing, err := q.GetActionByIdempotencyKey(ctx, gen.GetActionByIdempotencyKeyParams{
			MerchantID:     sub.MerchantID,
			IdempotencyKey: key,
		})
		switch {
		case err == nil:
			switch existing.Status {
			case intents.StatusDiscarded, intents.StatusSucceeded:
				return nil
			case intents.StatusPending, intents.StatusInFlight, intents.StatusUnknownNeedsVerify, intents.StatusFailedRetryable:
				if sub.DeletionScheduledAt != nil {
					return nil
				}
			}
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("stage paused ended nmi cancel %s: check existing action: %w", sub.ID, err)
		}
		if err := intents.NewProviderCancelScheduler(txdb, intents.OriginSystem, "already-ended NMI subscription still paused at provider").
			ScheduleProviderCancel(ctx, sub, now); err != nil {
			return fmt.Errorf("stage paused ended nmi cancel %s: %w", sub.ID, err)
		}
		staged = true
		return nil
	})
	return staged, err
}

// StagePausedEndedNMICancels stages idempotent provider_cancel actions for
// already-ended NMI schedule subscriptions whose mirrored provider_schedules
// row is paused and has no live, succeeded, or discarded provider_cancel yet.
func StagePausedEndedNMICancels(ctx context.Context, database *db.DB, merchantID uuid.UUID, now time.Time) (int, error) {
	if database == nil || merchantID == uuid.Nil {
		return 0, nil
	}
	mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))
	rows, err := database.Gen(mctx).ListPausedEndedNMISubscriptions(mctx, gen.ListPausedEndedNMISubscriptionsParams{
		MerchantID: merchantID,
		RowLimit:   pausedEndedNMICancelBatch,
	})
	if err != nil {
		return 0, fmt.Errorf("stage paused ended nmi cancels: list: %w", err)
	}
	staged := 0
	for i := range rows {
		sub, err := models.SubscriptionFromGen(rows[i])
		if err != nil {
			return staged, fmt.Errorf("stage paused ended nmi cancels: decode %s: %w", rows[i].ID, err)
		}
		ok, err := StagePausedEndedNMICancel(mctx, database, sub, now)
		if err != nil {
			return staged, err
		}
		if ok {
			staged++
		}
	}
	return staged, nil
}

// readSchedulePaused reports whether read states that sub's provider schedule
// is paused (never true for active, past_due, canceled, or unheld reads).
func readSchedulePaused(sub *models.Subscription, read *PSPRead) bool {
	if sub == nil || read == nil || read.Err != nil || read.Unheld {
		return false
	}
	if read.Terms != nil {
		return read.Terms.Paused
	}
	return snapshotSchedulePaused(sub, read.Snapshot)
}
