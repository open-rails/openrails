package subscriptions

import (
	"context"
	"fmt"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// AdoptProviderPrice moves a provider-run subscription onto the provider
// price its provider now bills, with that price's access choice, and settles
// a scheduled change the move fulfils; a switch a price migration's push
// planted is that migration's applied move. sub is locked in d's transaction.
func AdoptProviderPrice(ctx context.Context, d *db.DB, sub *models.Subscription, price *models.Price, now time.Time, _ clockwork.Clock) error {
	if err := requireTx(d); err != nil {
		return err
	}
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
	q := d.Gen(ctx)
	by := subscriptionlog.By(ctx, "")
	factAt, err := monotonicFactTime(ctx, q, sub.MerchantID, sub.ID, now, subscriptionlog.FactPlanChanged)
	if err != nil {
		return fmt.Errorf("write the provider price: %w", err)
	}
	priceID := price.ID
	productID := price.ProductID
	if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
		FactType:       subscriptionlog.FactPlanChanged,
		EffectiveAt:    factAt,
		ObservedAt:     now.UTC(),
		DedupeKey:      "adopt_provider_price:" + sub.ID.String() + ":" + uuidutil.NewV7().String(),
		Source:         "provider",
		Actor:          by.Actor,
		Executor:       by.Executor,
		OperationID:    by.OperationID,
		PriceID:        &priceID,
		ProductID:      &productID,
		Payload: map[string]any{
			"price_id":                         price.ID,
			"product_id":                       price.ProductID,
			"access_duration_hours_snapshot":   price.AccessDurationHours,
			"provider_access_default_snapshot": price.ProviderAccessDefault,
		},
	}); err != nil {
		return fmt.Errorf("write the provider price: %w", err)
	}
	if _, err := ReprojectEngine(ctx, d, sub, maxTime(now, factAt), by, subscriptionlog.WithSkipVerification()); err != nil {
		return fmt.Errorf("write the provider price: %w", err)
	}
	return nil
}
