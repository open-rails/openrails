package subscriptions

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/collection"
)

// A provider-billed subscription whose deadline passed with no word from its
// provider is asked by id: it moves to unverified, keeping access. A clock
// reading is never evidence, so neither ends or charges anything.

// AskProviderPastGrace moves a provider-billed past_due row whose grace ended
// at or before now with no retry scheduled. Reports whether it moved.
func (s *SubscriptionLifecycleService) AskProviderPastGrace(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (bool, error) {
	period := sub.CurrentPeriodEndsAt
	return s.Decide(ctx, d, sub.ID, lifecycle.DunningStale{}, EffectOptions{}, func(ctx context.Context, d *db.DB, locked *models.Subscription) (bool, error) {
		if locked.Status != models.StatusPastDue || locked.CollectionPolicy == models.CollectionPolicyEngine || !samePeriodEnd(period, locked.CurrentPeriodEndsAt) {
			return false, nil
		}
		if locked.CollectionPolicy == models.CollectionPolicyNMISchedule {
			c, hasCase, err := LockCase(ctx, d, locked)
			if err != nil {
				return false, err
			}
			if collection.DeriveDunningState(locked.Status, locked.CollectionPolicy, c, hasCase) == models.DunningStateAwaitingMethod {
				return false, nil
			}
			return hasCase && c.Wait == collection.WaitProvider && c.EndsAt != nil && !c.EndsAt.After(now), nil
		}
		// A provider-run row is asked once its provider's grace passed unread
		// (the overdue scan's rule).
		return true, nil
	})
}

// AskProviderOverdueRenewal moves an active provider-billed row still on the
// period that ended at periodEnd: only a renewal advances it, and a payment
// recorded since is none. Reports whether it moved.
func (s *SubscriptionLifecycleService) AskProviderOverdueRenewal(ctx context.Context, d *db.DB, id uuid.UUID, periodEnd time.Time) (bool, error) {
	return s.Decide(ctx, d, id, lifecycle.RenewalOverdue{}, EffectOptions{}, func(_ context.Context, _ *db.DB, locked *models.Subscription) (bool, error) {
		return locked.Status == models.StatusActive && !locked.CancelAtPeriodEnd && locked.CollectionPolicy != models.CollectionPolicyEngine && samePeriodEnd(&periodEnd, locked.CurrentPeriodEndsAt), nil
	})
}
