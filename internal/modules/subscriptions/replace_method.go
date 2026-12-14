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
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// ReplaceMethod decides a new card on a locked membership: one awaiting a
// card resumes dunning, and a delinquent one retries at the next due pass
// instead of waiting out the old card's schedule, its network advice or a
// held outcome, on its case invoice.
func ReplaceMethod(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) error {
	c, ok, err := LockCase(ctx, d, sub)
	if err != nil {
		return err
	}
	if _, err := Transition(sub, lifecycle.MethodReplaced{}, now); err != nil {
		return fmt.Errorf("replace method on %s: %w", sub.ID, err)
	}
	if !ok {
		return nil
	}
	forgetAdvice(&c)
	if sub.Status == models.StatusPastDue {
		// A card to charge: a send_invoice renewal is charged from now on.
		c.Method, c.Wait, c.EndsAt, c.NextAttemptAt = collection.MethodChargeAutomatically, collection.WaitNone, nil, &now
		// The new card is charged once more whatever the old one spent (a
		// held or spent case): that charge is the last the policy allows.
		policy, err := DunningPolicy(ctx, d)
		if err != nil {
			return err
		}
		if most, err := policy.MaxFailures(c.CycleHours()); err == nil && c.Declines >= most {
			c.Declines = most - 1
		}
		sub.RecordHistoryDecision(lifecycle.Name(lifecycle.MethodReplaced{}))
	}
	if err := SaveCase(ctx, d, sub.MerchantID, c, now); err != nil {
		return err
	}
	sub.DunningState = collection.DeriveDunningStatePtr(sub.Status, sub.CollectionPolicy, c, true)
	return nil
}

// forgetAdvice drops the network advice the card no longer charged drew,
// and the end at the next renewal a deferral by it set: the case ends as
// its policy has it.
func forgetAdvice(c *collection.Case) {
	if c.Wait == collection.WaitAdvice {
		c.Wait, c.EndsAt = collection.WaitNone, nil
	}
	c.AdvisedAt = nil
}

// ForgetAdvice is forgetAdvice for a card chosen without resuming dunning: a
// case the advice deferred takes the current policy's retry after its last
// charged decline.
func ForgetAdvice(ctx context.Context, d *db.DB, sub *models.Subscription) error {
	c, ok, err := LockCase(ctx, d, sub)
	if err != nil || !ok {
		return err
	}
	deferred := c.Wait == collection.WaitAdvice
	forgetAdvice(&c)
	if deferred && c.DeclinedAt != nil && c.Declines > 0 {
		policy, err := DunningPolicy(ctx, d)
		if err != nil {
			return err
		}
		next, ok, err := policy.NextAttemptAt(c.CycleHours(), c.Declines, *c.DeclinedAt)
		if err != nil || !ok {
			next = *c.DeclinedAt
		}
		c.NextAttemptAt = &next
	}
	if err := SaveCase(ctx, d, sub.MerchantID, c, sub.UpdatedAt); err != nil {
		return err
	}
	sub.DunningState = collection.DeriveDunningStatePtr(sub.Status, sub.CollectionPolicy, c, true)
	return nil
}

// WakeForReplacedMethod applies ReplaceMethod to every delinquent membership
// OpenRails collects (engine or NMI-owned) charged to paymentMethodID whose
// card was replaced in place, by the customer or an account updater. An NMI
// schedule it wakes is resumed at NMI through schedules (nil: none), in d's
// transaction: NMI or OpenRails may have paused it on the old card.
func WakeForReplacedMethod(ctx context.Context, d *db.DB, merchantID, paymentMethodID uuid.UUID, now time.Time, schedules ProviderCancelScheduler) error {
	return wakeReplacedMethod(ctx, d, merchantID, paymentMethodID, uuid.Nil, now, schedules)
}

// WakeSubscriptionForReplacedMethod is WakeForReplacedMethod scoped to one
// subscription whose mandate was re-consented on paymentMethodID.
func WakeSubscriptionForReplacedMethod(ctx context.Context, d *db.DB, merchantID, subscriptionID, paymentMethodID uuid.UUID, now time.Time, schedules ProviderCancelScheduler) error {
	return wakeReplacedMethod(ctx, d, merchantID, paymentMethodID, subscriptionID, now, schedules)
}

func wakeReplacedMethod(ctx context.Context, d *db.DB, merchantID, paymentMethodID, onlySubscription uuid.UUID, now time.Time, schedules ProviderCancelScheduler) error {
	ids, err := d.Gen(ctx).ListSubscriptionsToWake(ctx, gen.ListSubscriptionsToWakeParams{MerchantID: merchantID, PaymentMethodID: paymentMethodID, Now: now})
	if err != nil {
		return fmt.Errorf("list memberships to wake: %w", err)
	}
	repo := NewSubscriptionRepo(d)
	for _, id := range ids {
		if onlySubscription != uuid.Nil && id != onlySubscription {
			continue
		}
		sub, err := repo.GetByIDForUpdate(ctx, id)
		if err != nil {
			return err
		}
		collects := sub.CollectionPolicy == models.CollectionPolicyEngine || sub.CollectionPolicy == models.CollectionPolicyNMISchedule
		charged, err := PaymentMethodOf(ctx, d.Gen(ctx), sub)
		if err != nil {
			return err
		}
		// The query selected a wait or a retry not yet due on the old card.
		if !collects || charged == nil || *charged != paymentMethodID {
			continue
		}
		if sub.CollectionPolicy == models.CollectionPolicyEngine {
			beforeVersion := sub.RowVersion
			c, hasCase, err := LockCase(ctx, d, sub)
			if err != nil {
				return err
			}
			fromDunning := collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, hasCase)
			if err := ReplaceMethod(ctx, d, sub, now); err != nil {
				return err
			}
			q := d.Gen(ctx)
			by := subscriptionlog.By(ctx, lifecycle.Name(lifecycle.MethodReplaced{}))
			by.FromDunningState = string(fromDunning)
			factAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, subscriptionlog.FactPaymentMethodUpdated)
			if err != nil {
				return err
			}
			if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
				MerchantID:      sub.MerchantID,
				SubscriptionID:  sub.ID,
				FactType:        subscriptionlog.FactPaymentMethodUpdated,
				EffectiveAt:     factAt,
				ObservedAt:      now.UTC(),
				DedupeKey:       "wake_pm:" + uuidutil.NewV7().String(),
				Source:          subscriptionlog.NormalizeFactSource(by.Origin, "system"),
				Actor:           by.Actor,
				Executor:        by.Executor,
				OperationID:     by.OperationID,
				PaymentMethodID: sub.PaymentMethodID,
				Payload: map[string]any{
					"payment_method_id": sub.PaymentMethodID,
					"replaced":          true,
				},
			}); err != nil {
				return err
			}
			derived, err := ReprojectEngine(ctx, d, sub, maxTime(now, factAt), by)
			if err != nil {
				return err
			}
			if derived.Dunning != nil && derived.Dunning.Open && sub.Status == models.StatusPastDue {
				c2, ok2, cerr := LockCase(ctx, d, sub)
				if cerr != nil {
					return cerr
				}
				if ok2 && dunningCaseDiffers(c2, *derived.Dunning) {
					applyDerivedDunningToCase(&c2, *derived.Dunning)
					if err := SaveCase(ctx, d, sub.MerchantID, c2, now); err != nil {
						return err
					}
					sub.DunningState = collection.DeriveDunningStatePtr(sub.Status, sub.CollectionPolicy, c2, true)
				}
			}
			if sub.RowVersion == beforeVersion && sub.Status == models.StatusPastDue {
				toDunning := dunningStateOf(sub)
				if fromDunning != toDunning {
					if err := RecordCasePhaseChange(ctx, d, sub, fromDunning, toDunning, now, by); err != nil {
						return err
					}
				}
			}
			continue
		}
		if err := ReplaceMethod(ctx, d, sub, now); err != nil {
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
	ids, err = d.Gen(ctx).ListLiveSubscriptionsOnMethod(ctx, gen.ListLiveSubscriptionsOnMethodParams{MerchantID: merchantID, PaymentMethodID: paymentMethodID})
	if err != nil {
		return err
	}
	for _, id := range ids {
		if onlySubscription != uuid.Nil && id != onlySubscription {
			continue
		}
		sub, err := repo.GetByID(ctx, id)
		if err != nil {
			return err
		}
		if err := ResolveMethodNotice(ctx, d, sub, now); err != nil {
			return err
		}
	}
	return nil
}
