package admission

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// ResolveBillingPolicy resolves a customer's policy for failed-usage grace:
// the merchant's terms and the levels its tier and held entitlements qualify
// it for at at.
func ResolveBillingPolicy(ctx context.Context, database *db.DB, customer billing.CustomerID, tier string, at time.Time) (models.BillingPolicy, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return models.BillingPolicy{}, err
	}
	settings, err := merchantconfig.NewStore(database).Settings(ctx)
	if errors.Is(err, merchantconfig.ErrNoSettings) {
		return models.BillingPolicy{}, nil
	}
	if err != nil {
		return models.BillingPolicy{}, err
	}
	var held map[uuid.UUID]map[string]bool
	if len(settings.Policy.Entitlements()) > 0 {
		err = database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			held, err = settings.HeldEntitlements(ctx, database.Gen(ctx), mid.UUID(), []uuid.UUID{customer.UUID()}, at)
			return err
		})
		if err != nil {
			return models.BillingPolicy{}, err
		}
	}
	return settings.Policy.For(tier, merchantconfig.Holds(held, customer.UUID())), nil
}
