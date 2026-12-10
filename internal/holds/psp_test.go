package holds

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
)

func clearAllLocalHolds() {
	pspHeld.Range(func(k, _ any) bool {
		pspHeld.Delete(k)
		return true
	})
}

func TestOpenHeldMerchantsReturnsDBBackedHoldsWhenLocalMapEmpty(t *testing.T) {
	clearAllLocalHolds()
	t.Cleanup(clearAllLocalHolds)

	m1, m2 := uuid.New(), uuid.New()
	var gotTypes []string
	got, err := openHeldPSPMerchants(context.Background(), func(_ context.Context, arg gen.ListOpenHoldingIncidentsParams) ([]gen.BillingIncident, error) {
		gotTypes = arg.Types
		require.Equal(t, uuid.Nil, arg.AfterID)
		require.Equal(t, int32(heldIncidentsPage), arg.RowLimit)
		return []gen.BillingIncident{
			{ID: uuid.New(), MerchantID: &m1, Type: incidents.HoldPSPCredentials},
			{ID: uuid.New(), MerchantID: &m1, Type: incidents.HoldPSPCredentials},
			{ID: uuid.New(), MerchantID: nil, Type: incidents.HoldPSPCredentials},
			{ID: uuid.New(), MerchantID: &m2, Type: incidents.HoldPSPCredentials},
		}, nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{incidents.HoldPSPCredentials}, gotTypes)
	require.Empty(t, HeldPSPMerchants(), "local sync.Map stays empty")
	require.ElementsMatch(t, []uuid.UUID{m1, m2}, got)
}

func TestOpenHeldMerchantsMergesLocalAndPaginatesDB(t *testing.T) {
	clearAllLocalHolds()
	t.Cleanup(clearAllLocalHolds)

	localMerchant := uuid.New()
	localPSP := uuid.New()
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	NotePSPHeld(context.Background(), discard, PSPMissing(localMerchant, localPSP, "primary", "stripe", "api_key"))

	remoteMerchant := uuid.New()
	lastOfFirstPage := uuid.New()
	calls := 0
	got, err := openHeldPSPMerchants(context.Background(), func(_ context.Context, arg gen.ListOpenHoldingIncidentsParams) ([]gen.BillingIncident, error) {
		calls++
		if calls == 1 {
			require.Equal(t, uuid.Nil, arg.AfterID)
			page := make([]gen.BillingIncident, heldIncidentsPage)
			for i := range page {
				id := uuid.New()
				if i == heldIncidentsPage-1 {
					id = lastOfFirstPage
				}
				page[i] = gen.BillingIncident{ID: id, MerchantID: &localMerchant, Type: incidents.HoldPSPCredentials}
			}
			return page, nil
		}
		require.Equal(t, lastOfFirstPage, arg.AfterID)
		return []gen.BillingIncident{
			{ID: uuid.New(), MerchantID: &remoteMerchant, Type: incidents.HoldPSPCredentials},
		}, nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.ElementsMatch(t, []uuid.UUID{localMerchant, remoteMerchant}, got)
}

func TestOpenHeldMerchantsReturnsLocalHoldsOnDBError(t *testing.T) {
	clearAllLocalHolds()
	t.Cleanup(clearAllLocalHolds)

	localMerchant := uuid.New()
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	NotePSPHeld(context.Background(), discard, PSPMissing(localMerchant, uuid.New(), "primary", "nmi", "security_key"))

	wantErr := errors.New("db unavailable")
	got, err := openHeldPSPMerchants(context.Background(), func(_ context.Context, _ gen.ListOpenHoldingIncidentsParams) ([]gen.BillingIncident, error) {
		return nil, wantErr
	})
	require.ErrorIs(t, err, wantErr)
	require.Equal(t, []uuid.UUID{localMerchant}, got)
}
