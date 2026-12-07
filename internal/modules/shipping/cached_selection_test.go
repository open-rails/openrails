package shipping

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func TestSelectFromCachedOptionsAndStoredSnapshotRoundTrip(t *testing.T) {
	qid := "quote_cached_1"
	estMin := "2026-12-10"
	estMax := "2026-12-12"
	cached := []QuotedOption{
		{
			OptionID:         "opt_std",
			Code:             "standard",
			DisplayName:      "Standard",
			Amount:           5_990_000,
			OriginalAmount:   5_990_000,
			DeliveryEstimate: &billing.DeliveryEstimate{EstimatedDeliveryMin: &estMin, EstimatedDeliveryMax: &estMax},
		},
		{
			OptionID:       "opt_exp",
			Code:           "express",
			DisplayName:    "Express",
			Amount:         14_990_000,
			OriginalAmount: 14_990_000,
		},
	}

	settings := billing.ShippingSettings{
		Mode:             billing.ShippingModeExternal,
		DefaultSelection: billing.ShippingDefaultCheapest,
	}

	// Switch option by option_id using cached options (zero carrier calls).
	sel, err := SelectFromCachedOptions(settings, cached, "opt_exp", "", false)
	require.NoError(t, err)
	require.NotNil(t, sel)
	require.Equal(t, "opt_exp", sel.OptionID)
	require.Equal(t, int64(14_990_000), sel.Amount)

	// Switch option by speed code when available.
	selByCode, err := SelectFromCachedOptions(settings, cached, "", "express", false)
	require.NoError(t, err)
	require.Equal(t, "opt_exp", selByCode.OptionID)

	// Fallback to merchant default selection when requested speed code is unavailable.
	selFallback, err := SelectFromCachedOptions(settings, cached, "", "overnight", false)
	require.NoError(t, err)
	require.Equal(t, "opt_std", selFallback.OptionID, "must fall back to cheapest when code unavailable")

	// StoredSnapshot JSON round-trip & wire formatting.
	snap := StoredSnapshotFromCalculation(&Calculation{
		RequiresShipping: true,
		Provider:         billing.ShippingProviderExternal,
		QuoteID:          &qid,
		Selected:         &cached[0],
		ShippingAmount:   cached[0].Amount,
	})
	raw, err := MarshalOptionalJSON(snap)
	require.NoError(t, err)
	decoded := ParseStoredSnapshot(raw)
	require.NotNil(t, decoded)
	require.Equal(t, billing.ShippingProviderExternal, decoded.Provider)
	require.Equal(t, "opt_std", decoded.OptionID)
	require.Equal(t, int64(5_990_000), decoded.Amount)

	money := moneyutil.Wire{}
	wireSnap := WireStoredSnapshot(&money, "USD", decoded)
	require.NoError(t, money.Err)
	require.NotNil(t, wireSnap)
	require.Equal(t, catalog.Decimal("5.99"), wireSnap.Amount)
	require.Equal(t, "standard", wireSnap.Code)
	require.NotNil(t, wireSnap.DeliveryEstimate)
	require.Equal(t, "2026-12-10", *wireSnap.DeliveryEstimate.EstimatedDeliveryMin)

	// AddressFromCustomerAddress decodes saved billing.customer_addresses JSON.
	phone := "+14155550100"
	postalRaw, err := json.Marshal(billing.PostalAddress{
		Line1:      "123 Market St",
		City:       "San Francisco",
		State:      "CA",
		PostalCode: "94105",
		Country:    "US",
	})
	require.NoError(t, err)
	addr, err := AddressFromCustomerAddress(gen.BillingCustomerAddress{
		ID:            uuid.New(),
		RecipientName: "Jane Doe",
		Phone:         &phone,
		Address:       postalRaw,
	})
	require.NoError(t, err)
	require.Equal(t, "Jane Doe", addr.RecipientName)
	require.Equal(t, "+14155550100", addr.Phone)
	require.Equal(t, "San Francisco", addr.City)
	require.Equal(t, "US", addr.Country)
}
