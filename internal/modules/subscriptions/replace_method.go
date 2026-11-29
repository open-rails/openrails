package subscriptions

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
)

// ReplaceMethod decides a new card on a locked membership: one awaiting a
// card resumes dunning, and a delinquent one retries at the next due pass
// instead of waiting out the old card's schedule or its network advice.
func ReplaceMethod(sub *models.Subscription, now time.Time) error {
	held := sub.TerminalHeld()
	forgetAdvice(sub)
	if _, err := Transition(sub, lifecycle.MethodReplaced{}, now); err != nil {
		return fmt.Errorf("replace method on %s: %w", sub.ID, err)
	}
	if sub.Status == models.StatusPastDue {
		if held {
			sub.GraceEndsAt = nil
		}
		sub.NextRetryAt = &now
		sub.RecordHistoryDecision(lifecycle.Name(lifecycle.MethodReplaced{}))
	}
	return nil
}

// forgetAdvice drops the network advice the card sub no longer charges drew,
// and the end at the next renewal a deferral by it set: the case ends as its
// policy has it.
func forgetAdvice(sub *models.Subscription) {
	if sub.AdviceDeferred() {
		sub.GraceEndsAt = nil
	}
	sub.RetryAdvisedAt = nil
}

// ForgetAdvice is forgetAdvice for a card chosen without resuming dunning: a
// case the advice deferred takes the policy's retry after its last decline.
func ForgetAdvice(ctx context.Context, d *db.DB, sub *models.Subscription) error {
	deferred := sub.AdviceDeferred()
	forgetAdvice(sub)
	if !deferred || sub.LastRetryAt == nil || sub.RetryAttempts == nil {
		return nil
	}
	policy, err := CasePolicy(ctx, d, sub)
	if err != nil {
		return err
	}
	next, ok, err := policy.NextAttemptAt(caseCycleHours(sub, sub.Price), *sub.RetryAttempts, *sub.LastRetryAt)
	if err != nil || !ok {
		next = *sub.LastRetryAt
	}
	sub.NextRetryAt = &next
	return nil
}

// WakeForReplacedMethod applies ReplaceMethod to every delinquent membership
// OpenRails collects (engine or NMI-owned) charged to paymentMethodID whose
// card was replaced in place, by the customer or an account updater. An NMI
// schedule it wakes is resumed at NMI through schedules (nil: none), in d's
// transaction: NMI or OpenRails may have paused it on the old card.
func WakeForReplacedMethod(ctx context.Context, d *db.DB, merchantID, paymentMethodID uuid.UUID, now time.Time, schedules ProviderCancelScheduler) error {
	ids, err := d.Gen(ctx).ListSubscriptionsToWake(ctx, gen.ListSubscriptionsToWakeParams{MerchantID: merchantID, PaymentMethodID: paymentMethodID, Now: now})
	if err != nil {
		return fmt.Errorf("list memberships to wake: %w", err)
	}
	repo := NewSubscriptionRepo(d)
	for _, id := range ids {
		sub, err := repo.GetByIDForUpdate(ctx, id)
		if err != nil {
			return err
		}
		waiting := sub.Status == models.StatusAwaitingMethod || (sub.Status == models.StatusPastDue && (sub.NextRetryAt == nil || sub.NextRetryAt.After(now) || sub.RetryAdvisedAt != nil))
		collects := sub.CollectionPolicy == models.CollectionPolicyEngine || sub.CollectionPolicy == models.CollectionPolicyNMISchedule
		charged, err := PaymentMethodOf(ctx, d.Gen(ctx), sub)
		if err != nil {
			return err
		}
		if !collects || charged == nil || *charged != paymentMethodID || !waiting {
			continue
		}
		if err := ReplaceMethod(sub, now); err != nil {
			return err
		}
		if err := repo.UpdateAt(ctx, sub, now); err != nil {
			return err
		}
		if sub.CollectionPolicy == models.CollectionPolicyNMISchedule && schedules != nil {
			resume := schedules
			if tx := d.Tx(); tx != nil {
				resume = schedules.WithTx(tx)
			}
			if err := resume.HoldNMISchedule(ctx, sub, false, paymentMethodID.String()+":"+now.UTC().Format(time.RFC3339Nano), now); err != nil {
				return fmt.Errorf("resume the NMI schedule of %s: %w", sub.ID, err)
			}
		}
	}
	// Active subscriptions can also have an update-method notice (for example
	// an account updater requested a replacement before the next renewal).
	if d.Notifications() != nil {
		ids, err := d.Gen(ctx).ListLiveSubscriptionsOnMethod(ctx, gen.ListLiveSubscriptionsOnMethodParams{MerchantID: merchantID, PaymentMethodID: paymentMethodID})
		if err != nil {
			return err
		}
		for _, id := range ids {
			sub, err := repo.GetByID(ctx, id)
			if err != nil {
				return err
			}
			if err := WithdrawMethodNotice(ctx, d, sub.CustomerID, sub.ID); err != nil {
				return err
			}
		}
	}
	return nil
}
