//go:build integration

package nmi

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/nmimock"
)

func TestPaymentMethodSyncStatusHydrationAndVerification(t *testing.T) {
	database, schema := testNMIPostgres(t, "nmi_pm_sync_status")
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	custImported := uuid.New()
	custDirty := uuid.New()
	custMissing := uuid.New()

	pmImported := uuid.New()
	pmDirty := uuid.New()
	pmMissing := uuid.New()

	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	vaultImported := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1230"})
	vaultDirty := gateway.AddVault(nmimock.Card{Brand: "mastercard", Last4: "8888", Exp: "1131"})
	vaultMissing := "vault_deleted_at_psp"

	_, err := database.DataPool().Exec(t.Context(),
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "pm-sync-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(t.Context(), mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-sync", Rail: "nmi", Environment: "test", AccountID: "gw-sync",
		}); err != nil {
			return err
		}
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		for _, c := range []uuid.UUID{custImported, custDirty, custMissing} {
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), c); err != nil {
				return err
			}
		}

		// 1. Imported vault stub without card metadata starts unverified.
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmImported, MerchantID: mid.UUID(), CustomerID: custImported, Rail: string(models.RailNMI),
			RailCustomerRef: vaultImported, PspID: &pspID, SyncStatus: string(models.SyncStatusUnverified),
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}

		// 2. Existing card with stale metadata flagged dirty (unverified) via helper.
		staleBrand := "visa"
		staleLast4 := "1111"
		staleMonth := int16(1)
		staleYear := int16(2027)
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmDirty, MerchantID: mid.UUID(), CustomerID: custDirty, Rail: string(models.RailNMI),
			RailCustomerRef: vaultDirty, RailMethodRef: gateway.Vault(vaultDirty).BillingID, PspID: &pspID,
			CardBrand: &staleBrand, CardLast4: &staleLast4, CardExpMonth: &staleMonth, CardExpYear: &staleYear,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		flagged, err := payments.MarkPaymentMethodUnverified(ctx, q, mid.UUID(), pmDirty, now.Add(time.Second))
		require.NoError(t, err)
		require.True(t, flagged)

		// 3. Imported card whose vault does not exist at the PSP.
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmMissing, MerchantID: mid.UUID(), CustomerID: custMissing, Rail: string(models.RailNMI),
			RailCustomerRef: vaultMissing, PspID: &pspID, SyncStatus: string(models.SyncStatusUnverified),
			CreatedAt: now, UpdatedAt: now.Add(2 * time.Second),
		}); err != nil {
			return err
		}
		return nil
	}))

	client := newMockNMIClient(t, gateway)

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		dirtyBefore, err := payments.ListUnverifiedPaymentMethods(ctx, q, mid.UUID(), pspID, 10)
		require.NoError(t, err)
		require.Len(t, dirtyBefore, 3)

		checkAt := now.Add(5 * time.Minute)
		res, err := StepVaultHydration(ctx, database, client, mid.UUID(), pspID, "", false, checkAt)
		require.NoError(t, err)
		require.False(t, res.HasMore)

		// 1. Imported stub hydrated and verified.
		gotImported, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pmImported})
		require.NoError(t, err)
		require.Equal(t, string(models.SyncStatusVerified), gotImported.SyncStatus)
		require.NotNil(t, gotImported.SyncCheckedAt)
		require.True(t, gotImported.SyncCheckedAt.Equal(checkAt))
		require.Equal(t, "visa", models.DerefStr(gotImported.CardBrand))
		require.Equal(t, "4242", models.DerefStr(gotImported.CardLast4))
		require.NotNil(t, gotImported.CardExpMonth)
		require.Equal(t, int16(12), *gotImported.CardExpMonth)
		require.NotNil(t, gotImported.CardExpYear)
		require.Equal(t, int16(2030), *gotImported.CardExpYear)

		// 2. Dirty card with stale metadata restored to PSP ground truth and verified.
		gotDirty, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pmDirty})
		require.NoError(t, err)
		require.Equal(t, string(models.SyncStatusVerified), gotDirty.SyncStatus)
		require.NotNil(t, gotDirty.SyncCheckedAt)
		require.True(t, gotDirty.SyncCheckedAt.Equal(checkAt))
		require.Equal(t, "mastercard", models.DerefStr(gotDirty.CardBrand))
		require.Equal(t, "8888", models.DerefStr(gotDirty.CardLast4))
		require.NotNil(t, gotDirty.CardExpMonth)
		require.Equal(t, int16(11), *gotDirty.CardExpMonth)
		require.NotNil(t, gotDirty.CardExpYear)
		require.Equal(t, int16(2031), *gotDirty.CardExpYear)

		// 3. Missing vault transitioned unverified -> unconfirmed.
		gotMissing, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pmMissing})
		require.NoError(t, err)
		require.Equal(t, string(models.SyncStatusUnconfirmed), gotMissing.SyncStatus)
		require.NotNil(t, gotMissing.SyncCheckedAt)
		require.True(t, gotMissing.SyncCheckedAt.Equal(checkAt))

		// Only the unconfirmed method remains in the dirty-record index.
		dirtyAfter, err := payments.ListUnverifiedPaymentMethods(ctx, q, mid.UUID(), pspID, 10)
		require.NoError(t, err)
		require.Len(t, dirtyAfter, 1)
		require.Equal(t, pmMissing, dirtyAfter[0].ID)
		require.Equal(t, models.SyncStatusUnconfirmed, dirtyAfter[0].SyncStatus)
		return nil
	}))
}
