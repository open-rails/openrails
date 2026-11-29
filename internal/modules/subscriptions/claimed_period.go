package subscriptions

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// CorrectClaimedPeriod replaces an unverified subscription's claimed paid
// period with what its provider's payments cover (none when start and end are
// nil): access the claim gave beyond it ends, what they cover stays, and the
// renewal grace an unverified row keeps follows the corrected end. It returns the corrected
// row, nil when the row is no longer unverified. The caller owns the
// transaction.
func (s *SubscriptionLifecycleService) CorrectClaimedPeriod(ctx context.Context, d *db.DB, id uuid.UUID, start, end *time.Time, now time.Time) (*models.Subscription, error) {
	repo := NewSubscriptionRepo(d)
	sub, err := repo.GetByIDForUpdate(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub.Status != models.StatusUnverified {
		return nil, nil
	}
	n, err := d.Gen(ctx).CorrectClaimedPeriod(ctx, gen.CorrectClaimedPeriodParams{PeriodStartsAt: start, PeriodEndsAt: end, MerchantID: sub.MerchantID, ID: sub.ID})
	if err != nil || n == 0 {
		return nil, err
	}
	cut := now
	if end != nil && end.After(now) {
		cut = *end
	}
	ents := s.newLifecycleEntitlementService(d)
	if err := ents.RevokeSourcesForSubscriptionAsOf(ctx, sub.CustomerID.String(), sub.ID, cut, models.AccessRevokeSuperseded, models.AccessSourceSubscription, models.AccessSourceGrace); err != nil {
		return nil, fmt.Errorf("end claimed access %s: %w", sub.ID, err)
	}
	if sub, err = repo.GetByIDForUpdate(ctx, id); err != nil {
		return nil, err
	}
	return sub, s.EnsureRenewalGrace(ctx, d, sub)
}
