package subscriptions

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// CorrectPaidThrough moves the subscription's paid-through to what its
// provider's record covers, [start, end): a live row's paid period becomes
// it, an ended row ends at end or now, whichever is later, and access beyond
// that ends. nil when the row is gone.
func (s *SubscriptionLifecycleService) CorrectPaidThrough(ctx context.Context, d *db.DB, id uuid.UUID, start *time.Time, end, now time.Time) (*models.Subscription, error) {
	repo := NewSubscriptionRepo(d)
	sub, err := repo.GetByIDForUpdate(ctx, id)
	if err != nil {
		return nil, err
	}
	cut := end
	if cut.Before(now) {
		cut = now
	}
	q := d.Gen(ctx)
	rows, err := subscriptionlog.Write(ctx, q, sub.MerchantID, []uuid.UUID{sub.ID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.CorrectPaidThrough(ctx, gen.CorrectPaidThroughParams{PeriodStartsAt: start, PeriodEndsAt: end, EndsAt: cut, MerchantID: sub.MerchantID, ID: sub.ID, Now: now})
	})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if err := s.newLifecycleEntitlementService(d).RevokeSourcesForSubscriptionAsOf(ctx, sub.CustomerID.String(), sub.ID, cut, models.AccessRevokeSuperseded,
		models.AccessSourceSubscription, models.AccessSourceGrace); err != nil {
		return nil, fmt.Errorf("end uncovered access %s: %w", sub.ID, err)
	}
	if sub, err = repo.GetByIDForUpdate(ctx, id); err != nil {
		return nil, err
	}
	if sub.Status == models.StatusCanceled {
		return sub, nil
	}
	return sub, s.EnsureRenewalGrace(ctx, d, sub)
}
