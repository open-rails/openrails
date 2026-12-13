package subscriptionlog

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/lifecycle"
)

// recordHostEvents emits standard dot-notation subscription.* host events for
// the write from old (nil on insert) to s, inside the write's transaction.
func recordHostEvents(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, fromDunning, toDunning *string, decision string) error {
	if s == nil || s.DeletedAt != nil {
		return nil
	}
	at := s.UpdatedAt.UTC()
	if at.IsZero() {
		at = s.CreatedAt.UTC()
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	emit := func(kind billing.HostEventType, dedupeKey string) error {
		return record(ctx, q, old, s, toDunning, kind, dedupeKey, at, s.EndedAt)
	}

	if old == nil {
		return emit(billing.HostEventSubscriptionCreated, "subscription.created:"+s.ID.String())
	}

	ver := strconv.FormatInt(s.RowVersion, 10)
	emittedSpecific := false

	// Scheduled period-end cancellation: subscription stays active with
	// cancel_at_period_end = true; subscription.ended waits until period end.
	if !old.CancelAtPeriodEnd && s.CancelAtPeriodEnd {
		if err := emit(billing.HostEventSubscriptionCanceled, "subscription.canceled:"+s.ID.String()+":"+ver); err != nil {
			return err
		}
		emittedSpecific = true
	}

	// Transition to ended (immediate cancel, expiry, chargeback, or
	// period-end finalization). A scheduled period-end cancellation already
	// emitted subscription.canceled when scheduled.
	if old.Status != "ended" && s.Status == "ended" {
		if !old.CancelAtPeriodEnd {
			if err := emit(billing.HostEventSubscriptionCanceled, "subscription.canceled:"+s.ID.String()+":"+ver); err != nil {
				return err
			}
		}
		emittedSpecific = true
		if subscriptionEndedAt(s, at) {
			if err := emit(billing.HostEventSubscriptionEnded, endedKey(s)); err != nil {
				return err
			}
		}
	}

	// Ended subscription whose remaining paid period was revoked immediately.
	if old.Status == "ended" && s.Status == "ended" && !subscriptionEndedAt(old, at) && subscriptionEndedAt(s, at) {
		if err := emit(billing.HostEventSubscriptionEnded, endedKey(s)); err != nil {
			return err
		}
		emittedSpecific = true
	}

	// Resumed from ended or scheduled period-end cancellation back to active.
	if (old.Status == "ended" || old.CancelAtPeriodEnd) && s.Status == "active" && !s.CancelAtPeriodEnd {
		if err := emit(billing.HostEventSubscriptionResumed, "subscription.resumed:"+s.ID.String()+":"+ver); err != nil {
			return err
		}
		emittedSpecific = true
	}

	// Entered past_due.
	if old.Status != "past_due" && s.Status == "past_due" {
		if err := emit(billing.HostEventSubscriptionPastDue, "subscription.past_due:"+s.ID.String()+":"+ver); err != nil {
			return err
		}
		emittedSpecific = true
	}

	if s.Status != "ended" && renewed(old, s, decision) {
		if err := emit(billing.HostEventSubscriptionRenewed, "subscription.renewed:"+s.ID.String()+":"+s.CurrentPeriodEndsAt.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		emittedSpecific = true
	}

	// Structural attribute update (plan/product/price/seats/payment method) or
	// status/period transition not already covered by a specialized event above.
	otherChanged := old.Status != s.Status || !sameText(fromDunning, toDunning) || old.CancelAtPeriodEnd != s.CancelAtPeriodEnd || !sameText(old.EndReason, s.EndReason) || !sameTime(old.CurrentPeriodEndsAt, s.CurrentPeriodEndsAt)
	if termsChanged(old, s) || (!emittedSpecific && otherChanged) {
		if err := emit(billing.HostEventSubscriptionUpdated, "subscription.updated:"+s.ID.String()+":"+ver); err != nil {
			return err
		}
	}
	return nil
}

// renewed reports an advanced paid period. A plan change starting inside the
// previous paid period is an update.
func renewed(old, s *gen.BillingSubscription, decision string) bool {
	if !periodAdvanced(old, s, decision) {
		return false
	}
	return !(s.CurrentPeriodStartsAt != nil && s.CurrentPeriodStartsAt.Before(*old.CurrentPeriodEndsAt) && termsChanged(old, s))
}

func periodAdvanced(old, s *gen.BillingSubscription, decision string) bool {
	if old == nil || s.DeletedAt != nil || decision == lifecycle.Name(lifecycle.RenewalReanchored{}) {
		return false
	}
	return old.CurrentPeriodEndsAt != nil && s.CurrentPeriodEndsAt != nil && s.CurrentPeriodEndsAt.After(*old.CurrentPeriodEndsAt)
}

func termsChanged(old, s *gen.BillingSubscription) bool {
	return old.ProductID != s.ProductID || !sameID(old.PriceID, s.PriceID) || !sameInt(old.Quantity, s.Quantity) || !sameID(old.PaymentMethodID, s.PaymentMethodID)
}

// RecordEnded records subscription.ended for s, ended at endedAt, in q's
// transaction: once per ending, and only for a canceled subscription.
func RecordEnded(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription, endedAt time.Time) error {
	if s.Status != "ended" || s.DeletedAt != nil {
		return nil
	}
	ended := endedAt.UTC()
	return record(ctx, q, nil, s, nil, billing.HostEventSubscriptionEnded, endedKey(s), ended, &ended)
}

// endedKey names one ending of s, so a subscription reactivated and ended
// again is told again: its cancel decision's instant, else (an import that
// recorded none) its end's, qualified by end reason and period end so a
// second ending at the same instant is still distinct.
func endedKey(s *gen.BillingSubscription) string {
	key := "subscription.ended:" + s.ID.String()
	switch {
	case s.CanceledAt != nil:
		key += ":" + s.CanceledAt.UTC().Format(time.RFC3339Nano)
	case s.EndedAt != nil:
		key += ":" + s.EndedAt.UTC().Format(time.RFC3339Nano)
	}
	if s.EndReason != nil && *s.EndReason != "" {
		key += ":" + *s.EndReason
	}
	if s.CurrentPeriodEndsAt != nil {
		key += ":" + s.CurrentPeriodEndsAt.UTC().Format(time.RFC3339Nano)
	}
	return key
}

func record(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, dunningState *string, kind billing.HostEventType, dedupeKey string, at time.Time, endedAt *time.Time) error {
	ev := billing.SubscriptionHostEvent{
		SubscriptionID:        billing.SubscriptionID(s.ID),
		CustomerID:            billing.CustomerID(s.CustomerID),
		ProductID:             billing.ProductID(s.ProductID),
		Status:                billing.SubscriptionStatus(s.Status),
		CancelAtPeriodEnd:     s.CancelAtPeriodEnd,
		Quantity:              s.Quantity,
		CurrentPeriodStartsAt: s.CurrentPeriodStartsAt,
		CurrentPeriodEndsAt:   s.CurrentPeriodEndsAt,
		CanceledAt:            s.CanceledAt,
		EndedAt:               endedAt,
	}
	if dunningState != nil {
		ds := billing.DunningState(*dunningState)
		ev.DunningState = &ds
	}
	if old != nil && old.Status != s.Status {
		ev.PreviousStatus = billing.SubscriptionStatus(old.Status)
	}
	if s.EndReason != nil {
		ev.EndReason = billing.EndReason(*s.EndReason)
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if err := hostevents.Record(ctx, q, hostevents.Fact{
		MerchantID:  s.MerchantID,
		EventType:   string(kind),
		SubjectType: "subscription",
		SubjectID:   s.ID,
		OccurredAt:  at,
		Data:        raw,
		DedupeKey:   dedupeKey,
	}); err != nil {
		return fmt.Errorf("subscriptionlog: %s %s: %w", kind, s.ID, err)
	}
	return nil
}

func subscriptionEndedAt(s *gen.BillingSubscription, at time.Time) bool {
	if s.EndedAt != nil {
		return !s.EndedAt.After(at)
	}
	return s.CurrentPeriodEndsAt == nil || !s.CurrentPeriodEndsAt.After(at)
}
