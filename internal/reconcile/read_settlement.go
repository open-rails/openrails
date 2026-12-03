package reconcile

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// applyVerified decides every read row of one PSP, passes the batch's
// cancellations through the cancel gate once, and applies them. With NMI's
// client, the schedules read past NMIRebillDeadline then settle their cycles
// (settleNMICycles). It answers each row it could not settle with why; an
// error is the batch's.
func applyVerified(ctx context.Context, database *db.DB, lc *subscriptions.SubscriptionLifecycleService, provider Provider, psp uuid.UUID, subs []*models.Subscription, snaps map[uuid.UUID]*RemoteSnapshot, now time.Time, nmiClient *nmi.NMIClient) (map[uuid.UUID]error, error) {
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
			} else if r, ok := ResumeDecision(state, snap, now); nmiClient != nil && ok && r.Kind == TransitionCancel && overdueNMICycle(sub, now) {
				cancels++ // a skipped cycle's cutoff, which settleNMICycles applies
			}
		}
	}
	ctx = GateCancelPass(ctx, database, mid, provider, psp, cancels, now)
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
		if nmiClient != nil && read.PriceID != uuid.Nil && overdueNMICycle(&read, now) {
			overdue = append(overdue, &read)
		}
	}
	if len(overdue) > 0 {
		cycles, err := settleNMICycles(ctx, database, lc, nmiClient, overdue, snaps, now)
		if err != nil {
			return failed, err
		}
		for id, err := range cycles {
			failed[id] = err
		}
	}
	return failed, nil
}
