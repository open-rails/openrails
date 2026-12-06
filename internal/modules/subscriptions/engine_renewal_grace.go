package subscriptions

import (
	"context"
	"fmt"
	"time"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
)

// Engine renewal grace keeps an engine member's access across the paid-period
// boundary until the engine's own renewal decides. A qualified renewal
// supersedes it; a decline follows dunning access rules, and cancellation or
// a terminal outcome revokes it.
//
// A renewal with nothing sent past its allowance is held (collection stopped:
// fleet halted, limited/readonly writes, breaker). By default the member keeps
// access, and life.renewal.held reports the backlog. With
// access_while_renewal_held=suspend, access ends at the allowance while nothing
// is sent. An active subscription's sent renewal keeps access while unresolved
// past its settle delay; proven nonexecution restores the held-renewal policy.
// A renewal the PSP refused for the merchant (HoldRefusedRenewal) is held the
// same way and sent again after intents.MerchantRefusalBackoff.
//
// The allowance is a bounded share of the period, never a fixed day (24h would
// give an hourly member 24 free periods):
//
//	grace(period) = min(24h, max(2h, period/10))
//
// 10% caps unpaid access; 24h caps long periods; 2h is two hourly billing
// passes, the least a renewal waits to be admitted with one pass missed.
// 1h -> 2h, 1d -> 2h24m, 7d -> 16h48m, 30d/90d/365d -> 24h.
const (
	engineGraceCap      = 24 * time.Hour
	engineGraceFloor    = 2 * time.Hour
	engineGraceFraction = 10
)

// EngineRenewalGrace returns grace(period); an unknown period fails closed.
func EngineRenewalGrace(period time.Duration) (time.Duration, error) {
	if period <= 0 {
		return 0, &collection.UnknownCycleError{CycleHours: int(period / time.Hour)}
	}
	return min(engineGraceCap, max(engineGraceFloor, period/engineGraceFraction)), nil
}

// renewalAllowance is grace(period), the widest for an unknown period: as
// unknown keeps access.
func renewalAllowance(period time.Duration) time.Duration {
	if grace, err := EngineRenewalGrace(period); err == nil {
		return grace
	}
	return engineGraceCap
}

// EngineAuthenticationWindow bounds how long a first payment may wait on an
// issuer authentication challenge the customer started. After it the engine
// closes the payment and the enrollment fails, releasing the product for a
// new attempt. A renewal's challenge waits at most EngineRenewalGrace of the
// renewal's period, the same bound as its access.
const EngineAuthenticationWindow = time.Hour

// pushRenewalGrace appends explicit grace of every live item on sub after
// matched paid access and billing boundaries: open-ended by default, bounded
// when the merchant suspends held renewals of an engine subscription. Paid
// grants remain finite for both engine and provider schedules.
func pushRenewalGrace(ctx context.Context, d *db.DB, ent *entitlements.EntitlementService, sub *models.Subscription, periodStart *time.Time, periodEnd time.Time) error {
	if ent == nil || sub == nil || sub.CanceledAt != nil || !lifecycle.Status(sub.Status).Live() {
		return nil
	}
	policy, err := DunningPolicy(ctx, d)
	if err != nil {
		return err
	}
	liveItems, err := d.Gen(ctx).ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return fmt.Errorf("load live items for renewal grace %s: %w", sub.ID, err)
	}
	if len(liveItems) > 0 {
		for _, item := range liveItems {
			if err := pushItemRenewalGraceWithPolicy(ctx, ent, sub, item, policy, periodStart, periodEnd); err != nil {
				return err
			}
		}
		return nil
	}
	if !accessMatchesBillingPeriod(sub, periodStart, periodEnd) {
		return nil
	}
	duration := periodSpan(sub, periodStart, periodEnd)
	if !sub.ProviderAccessDefaultSnapshot {
		duration = time.Duration(*sub.AccessDurationHoursSnapshot) * time.Hour
	}
	// No cycle known (no period start, no price): the widest grace.
	grace := renewalAllowance(duration)
	start := *subscriptionAccessEnd(sub, periodStart)
	end := start.Add(grace)
	p := entitlements.PushAccessParams{UserID: sub.CustomerID.String(), ProductID: sub.ProductID, NotBefore: &start, EndsAt: &end, SourceType: models.AccessSourceGrace, SourceID: sub.ID.String(), Quantity: sub.Quantity}
	// Suspending stops only a renewal OpenRails sends: a provider bills its own,
	// and a late word from it is no evidence to end access on.
	if !policy.SuspendWhenHeld || sub.CollectionPolicy != models.CollectionPolicyEngine {
		p.EndsAt, p.Indefinite = nil, true
	}
	if _, err := ent.PushAccess(ctx, p); err != nil {
		return fmt.Errorf("grant renewal grace %s: %w", sub.ID, err)
	}
	return nil
}

func pushItemRenewalGrace(ctx context.Context, d *db.DB, ent *entitlements.EntitlementService, sub *models.Subscription, item gen.BillingSubscriptionItem, periodStart *time.Time, periodEnd time.Time) error {
	if ent == nil || sub == nil || sub.CanceledAt != nil || !lifecycle.Status(sub.Status).Live() {
		return nil
	}
	policy, err := DunningPolicy(ctx, d)
	if err != nil {
		return err
	}
	return pushItemRenewalGraceWithPolicy(ctx, ent, sub, item, policy, periodStart, periodEnd)
}

func pushItemRenewalGraceWithPolicy(ctx context.Context, ent *entitlements.EntitlementService, sub *models.Subscription, item gen.BillingSubscriptionItem, policy collection.Policy, periodStart *time.Time, periodEnd time.Time) error {
	if !itemAccessMatchesBillingPeriod(sub, item, periodStart, periodEnd) {
		return nil
	}
	duration := periodSpan(sub, periodStart, periodEnd)
	if !item.ProviderAccessDefaultSnapshot && item.AccessDurationHoursSnapshot != nil {
		duration = time.Duration(*item.AccessDurationHoursSnapshot) * time.Hour
	}
	grace := renewalAllowance(duration)
	endPtr := itemAccessEnd(sub, item, periodStart)
	if endPtr == nil {
		return nil
	}
	start := *endPtr
	end := start.Add(grace)
	p := entitlements.PushAccessParams{
		UserID:     sub.CustomerID.String(),
		ProductID:  item.ProductID,
		NotBefore:  &start,
		EndsAt:     &end,
		SourceType: models.AccessSourceGrace,
		SourceID:   sub.ID.String(),
		Quantity:   models.DerefIntPtr(item.Quantity),
	}
	if !policy.SuspendWhenHeld || sub.CollectionPolicy != models.CollectionPolicyEngine {
		p.EndsAt, p.Indefinite = nil, true
	}
	if _, err := ent.PushAccess(ctx, p); err != nil {
		return fmt.Errorf("grant renewal grace %s item %s: %w", sub.ID, item.ID, err)
	}
	return nil
}

// EnsureRenewalGrace materializes the merchant's renewal-hold policy for an
// existing paid subscription. The caller owns its transaction and row lock;
// imports use the same path as observed provider renewals.
func (s *SubscriptionLifecycleService) EnsureRenewalGrace(ctx context.Context, d *db.DB, sub *models.Subscription) error {
	if sub.CurrentPeriodEndsAt == nil {
		return nil
	}
	if sub.Status == models.StatusPastDue || sub.Status == models.StatusAwaitingMethod {
		return dunningAccess(ctx, d, s.newLifecycleEntitlementService(d), sub, s.now())
	}
	return pushRenewalGrace(ctx, d, s.newLifecycleEntitlementService(d), sub, sub.CurrentPeriodStartsAt, *sub.CurrentPeriodEndsAt)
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

// SetSubmittedRenewalGrace keeps access for an unanswered submission, or
// restores the held-renewal policy after proven nonexecution. The caller owns
// the transaction and subscription lock.
func (s *SubscriptionLifecycleService) SetSubmittedRenewalGrace(ctx context.Context, d *db.DB, sub *models.Subscription, unresolved bool) error {
	if unresolved && sub.Status != models.StatusActive {
		return nil
	}
	if sub.CanceledAt != nil || !lifecycle.Status(sub.Status).Live() || sub.CurrentPeriodEndsAt == nil || !accessMatchesBillingPeriod(sub, sub.CurrentPeriodStartsAt, *sub.CurrentPeriodEndsAt) {
		return nil
	}
	policy, err := DunningPolicy(ctx, d)
	if err != nil || !policy.SuspendWhenHeld {
		return err
	}
	ent := s.newLifecycleEntitlementService(d)
	if !unresolved {
		if err := ent.RevokeSourcesForSubscription(ctx, sub.CustomerID.String(), sub.ID, models.AccessRevokeSuperseded, models.AccessSourceGrace); err != nil {
			return fmt.Errorf("end submitted renewal grace %s: %w", sub.ID, err)
		}
		return s.EnsureRenewalGrace(ctx, d, sub)
	}
	liveItems, err := d.Gen(ctx).ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return fmt.Errorf("load live items for submitted renewal grace %s: %w", sub.ID, err)
	}
	if len(liveItems) > 0 {
		for _, item := range liveItems {
			if !itemAccessMatchesBillingPeriod(sub, item, sub.CurrentPeriodStartsAt, *sub.CurrentPeriodEndsAt) {
				continue
			}
			endPtr := itemAccessEnd(sub, item, sub.CurrentPeriodStartsAt)
			if endPtr == nil {
				continue
			}
			start := *endPtr
			if _, err := ent.PushAccess(ctx, entitlements.PushAccessParams{UserID: sub.CustomerID.String(), ProductID: item.ProductID, NotBefore: &start, Indefinite: true, SourceType: models.AccessSourceGrace, SourceID: sub.ID.String(), Quantity: models.DerefIntPtr(item.Quantity)}); err != nil {
				return fmt.Errorf("keep access for submitted renewal %s item %s: %w", sub.ID, item.ID, err)
			}
		}
		return nil
	}
	start := *subscriptionAccessEnd(sub, sub.CurrentPeriodStartsAt)
	if _, err := ent.PushAccess(ctx, entitlements.PushAccessParams{UserID: sub.CustomerID.String(), ProductID: sub.ProductID, NotBefore: &start, Indefinite: true, SourceType: models.AccessSourceGrace, SourceID: sub.ID.String(), Quantity: sub.Quantity}); err != nil {
		return fmt.Errorf("keep access for submitted renewal %s: %w", sub.ID, err)
	}
	return nil
}
