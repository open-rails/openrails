package reconcile

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// OverdueCycleSettler is an optional capability on a PSPReader for rails whose
// overdue billing cycles require settlement after a decision read.
type OverdueCycleSettler interface {
	IsOverdueCycle(sub *models.Subscription, now time.Time) bool
	SettleOverdueCycles(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, overdue []*models.Subscription, snaps map[uuid.UUID]*RemoteSnapshot, now time.Time) (map[uuid.UUID]error, error)
}

// applyVerified decides and applies every read row of one PSP. With an
// OverdueCycleSettler, schedules read past their rebill deadline then settle
// their overdue cycles. It answers which rows were settled conclusively, each
// row it could not settle with why, and any batch-level error.
func applyVerified(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, subs []*models.Subscription, snaps map[uuid.UUID]*RemoteSnapshot, now time.Time, settler OverdueCycleSettler) (map[uuid.UUID]bool, map[uuid.UUID]error, error) {
	if len(snaps) == 0 {
		return nil, nil, nil
	}
	conclusive := map[uuid.UUID]bool{}
	failed := map[uuid.UUID]error{}
	var overdue []*models.Subscription
	for _, sub := range subs {
		snap := snaps[sub.ID]
		if snap == nil {
			continue
		}
		read := *sub // the row as read: its converge may move it
		res, err := ConvergeSubscriptionFromSnapshot(ctx, database.Log, database, lc, sub, snap, now, 0)
		if err != nil {
			failed[sub.ID] = err
			continue
		}
		database.Log.DebugContext(ctx, "verify: decided from the provider read", "subscription_id", sub.ID, "transition", res.Decision.Kind.String(), "reason", res.Decision.Reason, "applied", res.Applied)
		if decisionConclusive(sub, res) {
			conclusive[sub.ID] = true
		}
		// A cycle without its price is no obligation OpenRails collects.
		if settler != nil && read.PriceID != uuid.Nil && settler.IsOverdueCycle(&read, now) {
			overdue = append(overdue, &read)
		}
	}
	if len(overdue) > 0 {
		cycles, err := settler.SettleOverdueCycles(ctx, database, lc, overdue, snaps, now)
		if err != nil {
			return conclusive, failed, err
		}
		for id, err := range cycles {
			failed[id] = err
		}
		repo := subscriptions.NewSubscriptionRepo(database)
		for _, prev := range overdue {
			if failed[prev.ID] != nil || conclusive[prev.ID] {
				continue
			}
			cur, err := repo.GetByID(ctx, prev.ID)
			if err != nil {
				continue
			}
			if cur.Status != prev.Status || !sameTimePtr(cur.CurrentPeriodEndsAt, prev.CurrentPeriodEndsAt) {
				conclusive[prev.ID] = true
			}
		}
	}
	return conclusive, failed, nil
}

func decisionConclusive(sub *models.Subscription, res SubscriptionConvergence) bool {
	switch res.Decision.Kind {
	case TransitionParkUnknown:
		return false
	case TransitionNone:
		switch res.Decision.Reason {
		case "cancel_at_period_end_scheduled",
			"terminal_or_pending_status",
			"engine_collection_owned",
			"roster_past_due_within_paid_period":
			return true
		case reasonProviderSchedulePaused:
			return sub.CurrentPeriodEndsAt != nil
		}
		return false
	case TransitionPastDue:
		return sub.Status == models.StatusPastDue
	case TransitionCancel:
		return sub.Status == models.StatusEnded || (res.Decision.KeepsPaidTime && sub.CancelAtPeriodEnd)
	case TransitionRenew, TransitionFirstPeriod:
		return res.Applied
	default:
		return true
	}
}

func sameTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}
