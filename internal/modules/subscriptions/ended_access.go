package subscriptions

import (
	"context"
	"fmt"
	"time"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
)

// EndSubscriptionAccessAsOf ends the access a canceled subscription grants
// after cut: what a book or its provider's record no longer covers. The
// caller owns the transaction and the row's lock.
func (s *SubscriptionLifecycleService) EndSubscriptionAccessAsOf(ctx context.Context, d *db.DB, sub *models.Subscription, cut time.Time) error {
	if err := s.newLifecycleEntitlementService(d).RevokeSourcesForSubscriptionAsOf(ctx, sub.CustomerID.String(), sub.ID, cut, models.AccessRevokeSuperseded,
		models.AccessSourceSubscription, models.AccessSourceGrace); err != nil {
		return fmt.Errorf("end access of %s after %s: %w", sub.ID, cut.Format(time.RFC3339), err)
	}
	return nil
}
