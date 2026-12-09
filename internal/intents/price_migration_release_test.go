package intents_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
)

func TestPriceMigrationReleaseMerchantHolds(t *testing.T) {
	mid, pspID, subID := uuid.New(), uuid.New(), uuid.New()
	ctx := merchant.WithID(t.Context(), billing.MerchantID(mid))
	intentRow := gen.BillingAction{
		ID:             uuid.New(),
		MerchantID:     mid,
		Rail:           string(models.RailStripe),
		IntentType:     intents.TypePriceMigrationRelease,
		SubscriptionID: &subID,
		PspID:          &pspID,
		Origin:         string(intents.OriginAdmin),
	}

	require.NotEmpty(t, intents.MerchantHolds(ctx, intentRow, controls.Controls{Writes: controls.ReadOnly, BookArmed: true}))
	require.Empty(t, intents.MerchantHolds(ctx, intentRow, controls.Controls{Writes: controls.Limited, BookArmed: true}))
	require.Empty(t, intents.MerchantHolds(ctx, intentRow, controls.Controls{Writes: controls.Full, BookArmed: true}))
}
