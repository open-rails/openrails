package reconcile

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// renewFromRecordedCharges renews a live provider-run subscription from the
// charges a read of its provider just recorded for it, as a verification
// read renews it: an approved charge from its period's end (less the
// alignment slack) whose settled bill pays past that end advances the paid
// period (ApplyDecision). An earlier charge renews nothing, and a
// subscription OpenRails collects renews by its own collection. txns are as
// backfillSubscriptionPayments left them, each with its bill.
// RenewFromRecordedCharges renews a live provider-run subscription from its
// recorded renewal charges.
func RenewFromRecordedCharges(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, id uuid.UUID, txns []RemoteTransaction, now time.Time) error {
	return renewFromRecordedCharges(ctx, d, lc, id, txns, now)
}

func renewFromRecordedCharges(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, id uuid.UUID, txns []RemoteTransaction, now time.Time) error {
	sub, err := subscriptions.NewSubscriptionRepo(d).GetByID(ctx, id)
	if err != nil {
		return err
	}
	if !sub.Status.Live() || sub.CollectionPolicy == models.CollectionPolicyEngine || sub.CurrentPeriodEndsAt == nil {
		return nil
	}
	cutoff := sub.CurrentPeriodEndsAt.Add(-AlignmentSlack(sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt))
	var paid []RemoteTransaction
	for _, t := range subscriptionBackfill(txns, cutoff) {
		if t.Success && t.ObservedBill != nil {
			paid = append(paid, t)
		}
	}
	if len(paid) == 0 {
		return nil
	}
	_, err = ApplyDecision(ctx, d, lc, sub, Decision{Kind: TransitionRenew, Backfill: paid, Reason: "recorded_renewal_charge",
		DecidedStatus: string(sub.Status), DecidedPeriodEnd: sub.CurrentPeriodEndsAt}, now)
	return err
}
