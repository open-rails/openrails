package subscriptions

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
)

// MoveRelease is what one release of a canceled migration's pushed Stripe
// schedule came to.
type MoveRelease struct {
	// Superseded is why the release is no longer needed.
	Superseded string
	// Parked is why the release cannot attempt a provider call yet.
	Parked string
	// ScheduleID is the Stripe subscription schedule observed or released.
	ScheduleID string
	// Status is the Stripe schedule status observed or returned.
	Status string
	// Resolution describes the settled or verified outcome.
	Resolution string
	// StillActive is true in VerifyReleaseMove when the schedule is still
	// active and attached on Stripe, so the release may be retried.
	StillActive bool
	// Sent is true when ReleaseSubscriptionSchedule was called, so a returned
	// error leaves the remote schedule state ambiguous unless blocked before
	// the wire (readonly/disarmed/PSP hold).
	Sent bool
}

func (s *PriceMigrationService) canRelease(rail models.Rail) bool {
	_, ok := rails.As[rails.PriceMigrationReleaser](s.rails, rail)
	return ok
}

// ReleaseSuperseded reports why a subscriber's schedule release is no longer
// needed. Empty when it still applies.
func (s *PriceMigrationService) ReleaseSuperseded(ctx context.Context, migrationID, subscriptionID uuid.UUID) (string, error) {
	_, _, reason, err := s.releaseSubject(ctx, migrationID, subscriptionID)
	return reason, err
}

func (s *PriceMigrationService) releaseSubject(ctx context.Context, migrationID, subscriptionID uuid.UUID) (gen.BillingPriceMigration, *models.Subscription, string, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingPriceMigration{}, nil, "", err
	}
	row, err := s.db.Gen(ctx).GetPriceMigration(ctx, gen.GetPriceMigrationParams{MerchantID: mid.UUID(), ID: migrationID})
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.BillingPriceMigration{}, nil, "the price migration is gone", nil
	}
	if err != nil {
		return gen.BillingPriceMigration{}, nil, "", err
	}
	m := row.BillingPriceMigration
	if m.CanceledAt == nil {
		return m, nil, "the price migration is not canceled", nil
	}
	sub, err := s.subscriptions.GetByID(ctx, subscriptionID)
	if db.IsNotFound(err) {
		return m, nil, "the subscription is gone", nil
	}
	if err != nil {
		return m, nil, "", err
	}
	if sub.Rail != models.RailStripe || strings.TrimSpace(sub.RailSubscriptionID) == "" {
		return m, sub, "the subscription has no Stripe schedule", nil
	}
	return m, sub, "", nil
}

// ReleaseMove releases the Stripe subscription schedule planted for one
// subscriber by a canceled price migration. beforeRelease durably records the
// schedule ID before the mutating release call so verification can inspect
// that exact schedule if the write outcome is ambiguous.
func (s *PriceMigrationService) ReleaseMove(ctx context.Context, migrationID, subscriptionID uuid.UUID, idempotencyKey string, beforeRelease func(ctx context.Context, scheduleID string) error) (MoveRelease, error) {
	m, sub, superseded, err := s.releaseSubject(ctx, migrationID, subscriptionID)
	if err != nil || superseded != "" {
		return MoveRelease{Superseded: superseded}, err
	}
	releaser, ok := rails.As[rails.PriceMigrationReleaser](s.rails, sub.Rail)
	if !ok {
		return MoveRelease{Parked: string(sub.Rail) + " schedule releaser not configured"}, nil
	}
	targetPSP := rails.PSPTarget{MerchantID: billing.MerchantID(sub.MerchantID), ID: sub.PspID, Rail: sub.Rail}
	subState, err := releaser.GetSubscriptionState(ctx, targetPSP, sub.RailSubscriptionID)
	if errors.Is(err, rails.ErrNotFound) {
		return MoveRelease{Resolution: "subscription_gone"}, nil
	}
	if err != nil {
		return MoveRelease{}, err
	}
	if subState.Status == "canceled" || subState.Status == "incomplete_expired" {
		return MoveRelease{Resolution: "subscription_ended", Status: subState.Status}, nil
	}
	scheduleID := strings.TrimSpace(subState.ScheduleID)
	if scheduleID == "" {
		return MoveRelease{Resolution: "already_released"}, nil
	}
	sched, err := releaser.GetScheduleState(ctx, targetPSP, scheduleID)
	if errors.Is(err, rails.ErrNotFound) {
		return MoveRelease{Resolution: "already_released", ScheduleID: scheduleID}, nil
	}
	if err != nil {
		return MoveRelease{ScheduleID: scheduleID}, err
	}
	if isStripeScheduleReleased(sched, sub.RailSubscriptionID) {
		return MoveRelease{Resolution: "already_released", ScheduleID: scheduleID, Status: sched.Status}, nil
	}
	targetStripePriceID := ""
	if sched.PriceMigrationKey == "" && sched.TierChangeKey == "" && s.prices != nil {
		target, err := s.prices.GetByID(ctx, m.ToPriceID)
		if err != nil {
			return MoveRelease{ScheduleID: scheduleID}, err
		}
		targetStripePriceID, _ = target.ForPSP(sub.PspID).GetStripeConfig()
	}
	migrationKey := m.ID.String() + ":" + sub.ID.String()
	if !scheduleOwnedByMigration(sched, migrationKey, targetStripePriceID) {
		return MoveRelease{Resolution: "schedule_owned_by_other", ScheduleID: scheduleID, Status: sched.Status}, nil
	}
	if beforeRelease != nil {
		if err := beforeRelease(ctx, scheduleID); err != nil {
			return MoveRelease{ScheduleID: scheduleID}, err
		}
	}
	released, err := releaser.ReleaseSubscriptionSchedule(ctx, targetPSP, scheduleID, idempotencyKey)
	if errors.Is(err, rails.ErrNotFound) {
		return MoveRelease{Resolution: "already_released", ScheduleID: scheduleID, Sent: true}, nil
	}
	if err != nil {
		return MoveRelease{ScheduleID: scheduleID, Sent: true}, err
	}
	return MoveRelease{Resolution: "released", ScheduleID: released.ID, Status: released.Status, Sent: true}, nil
}

// VerifyReleaseMove resolves an ambiguous price_migration_release attempt
// using provider reads only: released, canceled, completed, missing, or
// detached from the subscription all count as succeeded; still active and
// attached means the release did not apply and may be retried.
func (s *PriceMigrationService) VerifyReleaseMove(ctx context.Context, migrationID, subscriptionID uuid.UUID, knownScheduleID string) (MoveRelease, error) {
	m, sub, superseded, err := s.releaseSubject(ctx, migrationID, subscriptionID)
	if err != nil {
		return MoveRelease{}, err
	}
	if superseded != "" {
		return MoveRelease{Resolution: "superseded", Superseded: superseded}, nil
	}
	releaser, ok := rails.As[rails.PriceMigrationReleaser](s.rails, sub.Rail)
	if !ok {
		return MoveRelease{Parked: string(sub.Rail) + " schedule releaser not configured"}, nil
	}
	targetPSP := rails.PSPTarget{MerchantID: billing.MerchantID(sub.MerchantID), ID: sub.PspID, Rail: sub.Rail}
	scheduleID := strings.TrimSpace(knownScheduleID)
	if scheduleID != "" {
		sched, err := releaser.GetScheduleState(ctx, targetPSP, scheduleID)
		if errors.Is(err, rails.ErrNotFound) {
			return MoveRelease{Resolution: "already_released", ScheduleID: scheduleID}, nil
		}
		if err != nil {
			return MoveRelease{ScheduleID: scheduleID}, err
		}
		if isStripeScheduleReleased(sched, sub.RailSubscriptionID) {
			return MoveRelease{Resolution: "released", ScheduleID: scheduleID, Status: sched.Status}, nil
		}
		return MoveRelease{StillActive: true, ScheduleID: scheduleID, Status: sched.Status}, nil
	}
	subState, err := releaser.GetSubscriptionState(ctx, targetPSP, sub.RailSubscriptionID)
	if errors.Is(err, rails.ErrNotFound) {
		return MoveRelease{Resolution: "subscription_gone"}, nil
	}
	if err != nil {
		return MoveRelease{}, err
	}
	if subState.Status == "canceled" || subState.Status == "incomplete_expired" {
		return MoveRelease{Resolution: "subscription_ended", Status: subState.Status}, nil
	}
	scheduleID = strings.TrimSpace(subState.ScheduleID)
	if scheduleID == "" {
		return MoveRelease{Resolution: "already_released"}, nil
	}
	sched, err := releaser.GetScheduleState(ctx, targetPSP, scheduleID)
	if errors.Is(err, rails.ErrNotFound) {
		return MoveRelease{Resolution: "already_released", ScheduleID: scheduleID}, nil
	}
	if err != nil {
		return MoveRelease{ScheduleID: scheduleID}, err
	}
	if isStripeScheduleReleased(sched, sub.RailSubscriptionID) {
		return MoveRelease{Resolution: "released", ScheduleID: scheduleID, Status: sched.Status}, nil
	}
	targetStripePriceID := ""
	if sched.PriceMigrationKey == "" && sched.TierChangeKey == "" && s.prices != nil {
		target, err := s.prices.GetByID(ctx, m.ToPriceID)
		if err != nil {
			return MoveRelease{ScheduleID: scheduleID}, err
		}
		targetStripePriceID, _ = target.ForPSP(sub.PspID).GetStripeConfig()
	}
	migrationKey := m.ID.String() + ":" + sub.ID.String()
	if !scheduleOwnedByMigration(sched, migrationKey, targetStripePriceID) {
		return MoveRelease{Resolution: "schedule_owned_by_other", ScheduleID: scheduleID, Status: sched.Status}, nil
	}
	return MoveRelease{StillActive: true, ScheduleID: scheduleID, Status: sched.Status}, nil
}

func isStripeScheduleReleased(sched rails.StripeScheduleState, railSubscriptionID string) bool {
	switch sched.Status {
	case "released", "canceled", "completed":
		return true
	}
	return sched.SubscriptionID == "" || sched.SubscriptionID != railSubscriptionID
}

func scheduleOwnedByMigration(sched rails.StripeScheduleState, migrationKey, targetStripePriceID string) bool {
	if sched.TierChangeKey != "" {
		return false
	}
	if sched.PriceMigrationKey != "" {
		return sched.PriceMigrationKey == migrationKey
	}
	return targetStripePriceID != "" && len(sched.Phases) >= 2 && sched.Phases[1].PriceID == targetStripePriceID
}
