package manage

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
)

func TestPrepareProviderPriceUsesDeclaredArchiveState(t *testing.T) {
	product := &models.Product{ID: uuid.New(), Key: "member"}
	accounts := []merchants.PSPScope{{ID: uuid.New(), Key: "ccbill", Rail: "ccbill"}}
	decl := catalog.ApplyProviderPrice{
		PSP: "ccbill", FlexID: "681cb38f-afb9-4665-931f-2b896072178a", RecurringBillingOptionID: "0000000020",
		Currency: "USD", UnitAmount: new(catalog.Decimal("20")), BillingIntervalHours: new(720),
	}
	current := &models.Price{Archived: true, ProviderOwned: true}
	var service Service
	for _, archived := range []catalog.Field[bool]{{}, catalog.Value(false), catalog.Value(true)} {
		decl.Archived = archived
		prepared, err := service.prepareProviderPrice(t.Context(), accounts, product, "monthly", decl, current)
		require.NoError(t, err)
		require.Equal(t, archived.Value, prepared.request.Archived)
	}
}
