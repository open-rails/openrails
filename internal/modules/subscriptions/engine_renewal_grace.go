package subscriptions

import (
	"context"
	"time"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
)

// Engine renewal grace keeps an engine member's access across the paid-period
// boundary until the engine's own renewal decides. A qualified renewal
// supersedes it; a decline follows dunning access rules, and cancellation or
// a terminal outcome ends it. All grace windows are computed deterministically
// by entitlements.RecomputeCustomerAccess.
//
// The allowance is a bounded share of the period, never a fixed day (24h would
// give an hourly member 24 free periods):
//
//	grace(period) = min(24h, max(2h, period/10))
//
// 10% caps unpaid access; 24h caps long periods; 2h is two hourly billing
// passes, the least a renewal waits to be admitted with one pass missed.
// 1h -> 2h, 1d -> 2h24m, 7d -> 16h48m, 30d/90d/365d -> 24h.

// EngineRenewalGrace returns grace(period); an unknown period fails closed.
func EngineRenewalGrace(period time.Duration) (time.Duration, error) {
	if period <= 0 {
		return 0, &collection.UnknownCycleError{CycleHours: int(period / time.Hour)}
	}
	return entitlements.RenewalGraceDuration(period), nil
}

// EngineAuthenticationWindow bounds how long a first payment may wait on an
// issuer authentication challenge the customer started. After it the engine
// closes the payment and the enrollment fails, releasing the product for a
// new attempt. A renewal's challenge waits at most EngineRenewalGrace of the
// renewal's period, the same bound as its access.
const EngineAuthenticationWindow = time.Hour

// EnsureRenewalGrace recomputes the customer's access projection for the
// merchant's current dunning and held-renewal policy. The caller owns its
// transaction and row lock.
func (s *SubscriptionLifecycleService) EnsureRenewalGrace(ctx context.Context, d *db.DB, sub *models.Subscription) error {
	if sub == nil {
		return nil
	}
	return s.newLifecycleEntitlementService(d).RecomputeCustomerAccess(ctx, sub.CustomerID)
}

// HoldRefusedRenewal holds the renewal due at due after its PSP refused the
// merchant's own account or request: no dunning, access by the held-renewal
// policy (restore: an unanswered send's grace ends first, as after proven
// nonexecution), and no send before retryAt (nil: the schedule stands). The
// caller owns the transaction and subscription lock.
func (s *SubscriptionLifecycleService) HoldRefusedRenewal(ctx context.Context, d *db.DB, sub *models.Subscription, due time.Time, retryAt *time.Time, restore bool) error {
	if sub.CanceledAt != nil || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(due) || (sub.Status != models.StatusActive && sub.Status != models.StatusPastDue) {
		return nil
	}
	if restore {
		if err := s.SetSubmittedRenewalGrace(ctx, d, sub, false); err != nil {
			return err
		}
	}
	if retryAt == nil {
		return nil
	}
	// The re-send is its renewal invoice's next attempt; no dunning case opens.
	c, ok, err := LockCase(ctx, d, sub)
	if err != nil || !ok {
		return err
	}
	at := retryAt.UTC()
	c.NextAttemptAt = &at
	return SaveCase(ctx, d, sub.MerchantID, c, s.now())
}

// SetSubmittedRenewalGrace recomputes the customer's access projection for an
// unanswered submission or after proven nonexecution. The caller owns the
// transaction and subscription lock.
func (s *SubscriptionLifecycleService) SetSubmittedRenewalGrace(ctx context.Context, d *db.DB, sub *models.Subscription, _ bool) error {
	if sub == nil {
		return nil
	}
	return s.newLifecycleEntitlementService(d).RecomputeCustomerAccess(ctx, sub.CustomerID)
}
