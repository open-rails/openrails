package reconcile

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// OverdueCycleSettler is an optional capability on a PSPReader for rails whose
// overdue billing cycles require settlement after a decision read.
type OverdueCycleSettler interface {
	IsOverdueCycle(sub *models.Subscription, now time.Time) bool
	SettleOverdueCycles(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, overdue []*models.Subscription, snaps map[uuid.UUID]*RemoteSnapshot, now time.Time) (map[uuid.UUID]error, error)
}

// applyVerified decides every read row of one PSP, passes the batch's
// cancellations through the cancel gate once, and applies them. With an
// OverdueCycleSettler, schedules read past their rebill deadline then settle
// their overdue cycles. It answers each row it could not settle with why; an
// error is the batch's.
func applyVerified(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, provider Provider, psp uuid.UUID, subs []*models.Subscription, snaps map[uuid.UUID]*RemoteSnapshot, now time.Time, settler OverdueCycleSettler) (map[uuid.UUID]error, error) {
	if len(snaps) == 0 {
		return nil, nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	failed := map[uuid.UUID]error{}
	floor := EvidenceFloorFor(ctx, database, mid.UUID())
	cancels := 0
	for _, sub := range subs {
		if snap := snaps[sub.ID]; snap != nil {
			window, err := dunningWindowOf(ctx, database, sub)
			if err != nil {
				return nil, fmt.Errorf("verify %s: %w", sub.ID, err)
			}
			state, err := stateOf(ctx, database, sub)
			if err != nil {
				return nil, fmt.Errorf("verify %s: %w", sub.ID, err)
			}
			if Decide(state, EvidenceBundle{Snapshot: snap, EvidenceFloor: floor}, now, window).Kind == TransitionCancel {
				cancels++
			} else if r, ok := ResumeDecision(state, snap, now); settler != nil && ok && r.Kind == TransitionCancel && settler.IsOverdueCycle(sub, now) {
				cancels++ // a skipped cycle's cutoff, which SettleOverdueCycles applies
			}
		}
	}
	ctx = GateCancelPass(ctx, database, mid, provider, psp, cancels)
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
		// A cycle without its price is no obligation OpenRails collects.
		if settler != nil && read.PriceID != uuid.Nil && settler.IsOverdueCycle(&read, now) {
			overdue = append(overdue, &read)
		}
	}
	if len(overdue) > 0 {
		cycles, err := settler.SettleOverdueCycles(ctx, database, lc, overdue, snaps, now)
		if err != nil {
			return failed, err
		}
		for id, err := range cycles {
			failed[id] = err
		}
	}
	return failed, nil
}
