package subscriptions

import (
	"context"
	"fmt"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// AdoptProviderPrice moves a provider-run subscription onto the provider
// price its provider now bills, with that price's access choice, and settles
// a scheduled change the move fulfils; a switch a price migration's push
// planted is that migration's applied move. A move to another product ends the old
// product's grace and opens the new product's access in the same
// transaction. sub is locked in d's transaction.
func AdoptProviderPrice(ctx context.Context, d *db.DB, sub *models.Subscription, price *models.Price, now time.Time, clock clockwork.Clock) error {
	if err := requireTx(d); err != nil {
		return err
	}
	oldProduct := sub.ProductID
	sub.PriceID, sub.ProductID = price.ID, price.ProductID
	// The new price's immutable access choice is the one accepted with it.
	sub.AccessDurationHoursSnapshot = price.AccessDurationHours
	sub.ProviderAccessDefaultSnapshot = price.ProviderAccessDefault
	if err := ProviderMovedPrice(ctx, d, sub, price.ID, now); err != nil {
		return fmt.Errorf("settle the scheduled change: %w", err)
	}
	// A switch a price migration's push planted is that migration's move.
	migration, err := PushedMigration(ctx, d, sub, price.ID)
	if err != nil {
		return fmt.Errorf("the migration that moved it: %w", err)
	}
	if migration != nil {
		ctx = subscriptionlog.WithPriceMigration(ctx, *migration)
	}
	if err := NewSubscriptionRepo(d).UpdateAt(ctx, sub, now); err != nil {
		return fmt.Errorf("write the provider price: %w", err)
	}
	if oldProduct == price.ProductID {
		return nil
	}
	if err := entitlements.NewEntitlementService(d, clock).RecomputeCustomerAccessAt(ctx, sub.CustomerID, now); err != nil {
		return fmt.Errorf("recompute moved product access: %w", err)
	}
	return nil
}
