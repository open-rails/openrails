package reconcile

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// renewFromRecordedCharges renews a live provider-run subscription from the
// charges a read of its provider just recorded for it, as a verification
// read renews it: an approved charge from its period's end (less the
// alignment slack) whose settled bill pays past that end advances the paid
// period (ApplyDecision), and a live declined cycle receipt with no later
// approved charge transitions an active subscription into past_due so dunning
// starts regardless of whether the schedule read advanced terms_due_at first.
// An earlier charge renews nothing, and a subscription OpenRails collects
// renews by its own collection. txns are as backfillSubscriptionPayments left
// them, each with its bill.
// RenewFromRecordedCharges renews a live provider-run subscription from its
// recorded renewal charges.
func RenewFromRecordedCharges(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, id uuid.UUID, txns []RemoteTransaction, now time.Time) error {
	return renewFromRecordedCharges(ctx, d, lc, id, txns, now)
}

func withinOneDay(a, b time.Time) bool {
	diff := a.UTC().Truncate(24 * time.Hour).Sub(b.UTC().Truncate(24 * time.Hour))
	return diff >= -24*time.Hour && diff <= 24*time.Hour
}

func renewFromRecordedCharges(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, id uuid.UUID, txns []RemoteTransaction, now time.Time) error {
	repo := subscriptions.NewSubscriptionRepo(d)
	sub, err := repo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if !sub.Status.Live() || sub.CollectionPolicy == models.CollectionPolicyEngine || sub.CurrentPeriodEndsAt == nil {
		return nil
	}
	cutoff := sub.CurrentPeriodEndsAt.Add(-AlignmentSlack(sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt))
	var paid []RemoteTransaction
	var latestApproved time.Time
	for _, t := range txns {
		if t.Success && chargeAttempt(t.Type) && t.OccurredAt.After(latestApproved) {
			latestApproved = t.OccurredAt
		}
	}
	for _, t := range subscriptionBackfill(txns, cutoff) {
		if t.Success && t.ObservedBill != nil {
			paid = append(paid, t)
		}
	}
	if len(paid) > 0 {
		applied, err := ApplyDecision(ctx, d, lc, sub, Decision{Kind: TransitionRenew, Backfill: paid, Reason: "recorded_renewal_charge",
			DecidedStatus: string(sub.Status), DecidedPeriodEnd: sub.CurrentPeriodEndsAt}, now)
		if err != nil {
			return err
		}
		if applied {
			sub, err = repo.GetByID(ctx, id)
			if err != nil {
				return err
			}
			if !sub.Status.Live() || sub.CurrentPeriodEndsAt == nil {
				return nil
			}
			cutoff = sub.CurrentPeriodEndsAt.Add(-AlignmentSlack(sub.CurrentPeriodStartsAt, sub.CurrentPeriodEndsAt))
		}
	}
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd {
		return nil
	}
	// Check billing.payments (not only the in-memory txns chunk) so a decline
	// arriving in a separate batch never rolls back or duns a cycle already
	// paid by a recorded approved charge.
	if latestPayment, perr := d.Gen(ctx).GetLatestChargeBySubscriptionID(ctx, gen.GetLatestChargeBySubscriptionIDParams{
		SubscriptionID: &sub.ID,
		MerchantID:     sub.MerchantID,
	}); perr == nil {
		if !latestPayment.OccurredAt.IsZero() && latestPayment.OccurredAt.UTC().After(latestApproved) {
			latestApproved = latestPayment.OccurredAt.UTC()
		}
	} else if !db.IsNotFound(perr) {
		return perr
	}
	var latestDecline *RemoteTransaction
	for i := range txns {
		t := &txns[i]
		if t.Success || !chargeAttempt(t.Type) || t.CycleAlreadyPaid || t.ObservedBill == nil || t.ObservedBill.SourceKind != observed.SourceCycle {
			continue
		}
		if !latestApproved.IsZero() && !t.OccurredAt.After(latestApproved) {
			continue
		}
		dueDay := t.ObservedBill.PeriodStart.UTC().Truncate(24 * time.Hour)
		endDay := t.ObservedBill.PeriodEnd.UTC().Truncate(24 * time.Hour)
		subEndDay := sub.CurrentPeriodEndsAt.UTC().Truncate(24 * time.Hour)
		allowSkew := t.ObservedBill.PeriodEnd.Sub(t.ObservedBill.PeriodStart) > 48*time.Hour
		dueMatches := dueDay.Equal(subEndDay) || (allowSkew && withinOneDay(dueDay, subEndDay))
		endMatches := endDay.Equal(subEndDay) || (allowSkew && withinOneDay(endDay, subEndDay))
		matchesCurrentDue := !t.OccurredAt.Before(cutoff) || dueMatches
		matchesPrematureFutureEnd := sub.CollectionPolicy == models.CollectionPolicyNMISchedule && endMatches && !t.ObservedBill.PeriodStart.After(now)
		if !matchesCurrentDue && !matchesPrematureFutureEnd {
			continue
		}
		if latestDecline == nil || t.OccurredAt.After(latestDecline.OccurredAt) {
			latestDecline = t
		}
	}
	if latestDecline == nil {
		return nil
	}
	due := latestDecline.ObservedBill.PeriodStart.UTC()
	charges, err := d.Gen(ctx).ListRecordedSubscriptionCharges(ctx, gen.ListRecordedSubscriptionChargesParams{
		MerchantID:      sub.MerchantID,
		SubscriptionIds: []uuid.UUID{sub.ID},
		Since:           due.Add(-24 * time.Hour),
	})
	if err != nil {
		return err
	}
	for _, ch := range charges {
		if ch.Status == "succeeded" {
			return nil
		}
	}
	var unpaidDue *time.Time
	endDay := latestDecline.ObservedBill.PeriodEnd.UTC().Truncate(24 * time.Hour)
	subEndDay := sub.CurrentPeriodEndsAt.UTC().Truncate(24 * time.Hour)
	dueDay := due.Truncate(24 * time.Hour)
	allowSkew := latestDecline.ObservedBill.PeriodEnd.Sub(latestDecline.ObservedBill.PeriodStart) > 48*time.Hour
	endMatches := endDay.Equal(subEndDay) || (allowSkew && withinOneDay(endDay, subEndDay))
	dueMatches := dueDay.Equal(subEndDay) || (allowSkew && withinOneDay(dueDay, subEndDay))
	if sub.CollectionPolicy == models.CollectionPolicyNMISchedule && endMatches && !dueMatches {
		unpaidDue = &due
	}
	window, err := dunningWindowOf(ctx, d, sub)
	if err != nil {
		return err
	}
	windowAnchor := *sub.CurrentPeriodEndsAt
	if unpaidDue != nil {
		windowAnchor = *unpaidDue
	}
	if now.Sub(windowAnchor) > window {
		return nil
	}
	_, err = ApplyDecision(ctx, d, lc, sub, Decision{
		Kind:             TransitionPastDue,
		Decline:          latestDecline,
		UnpaidDue:        unpaidDue,
		GraceEndsAt:      laterOf(windowAnchor, now).Add(PeriodGrace),
		Reason:           "recorded_renewal_decline",
		DecidedStatus:    string(sub.Status),
		DecidedPeriodEnd: sub.CurrentPeriodEndsAt,
	}, now)
	return err
}
