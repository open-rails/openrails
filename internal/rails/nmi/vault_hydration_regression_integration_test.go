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
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestLandNMIRecordHydratesPeriodStartFromChargeAndCycle(t *testing.T) {
	database, schema := testNMIPostgres(t, "nmi_land_ps")
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()

	_, err := database.DataPool().Exec(t.Context(),
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "land-ps-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(t.Context(), mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-live", Rail: "nmi", Environment: "live", AccountID: "gw-ps",
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`,
			mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_30d', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text, 'plan_id', 'plan_30d'), 23000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.price_psp_bindings (merchant_id, price_id, psp_id, rail, plan_id, configuration)
			 VALUES ($1, $2, $3, 'nmi', 'plan_30d', '{}'::jsonb)`,
			mid.UUID(), priceID, pspID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		return err
	}))

	// 1. Live schedule with an approved charge in the current cycle: current_period_starts_at = charge time.
	chargeAt := time.Date(2026, 11, 22, 9, 15, 0, 0, time.UTC)
	nextBill := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	recWithCharge := nmiint.V5Subscription{
		ID:              "sched_with_charge",
		CustomerVaultID: "vault_ps_1",
		StartDate:       "2026-06-20",
		NextBillingDate: nextBill.Format("2006-01-02"),
		Amount:          "23.00",
		Plan:            &nmiint.V5Plan{ID: "plan_30d", DayFrequency: "30"},
	}
	var subWithChargeID, subNoChargeID uuid.UUID
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var why string
		var lerr error
		subWithChargeID, why, lerr = landNMIRecord(ctx, database, mid.UUID(), pspID, custID, recWithCharge, true, []reconcile.RemoteTransaction{
			{TransactionID: "txn_ps_1", Type: reconcile.TransactionTypeSale, Success: true, OccurredAt: chargeAt, Amount: "23.00", Currency: "USD"},
		}, now)
		require.Empty(t, why)
		if lerr != nil {
			return lerr
		}

		// 2. Live schedule with NO charges in batch: current_period_starts_at = NextBillingAt - 30d.
		recNoCharge := nmiint.V5Subscription{
			ID:              "sched_no_charge",
			CustomerVaultID: "vault_ps_1",
			StartDate:       "2026-06-20",
			NextBillingDate: nextBill.Format("2006-01-02"),
			Amount:          "23.00",
			Plan:            &nmiint.V5Plan{ID: "plan_30d", DayFrequency: "30"},
		}
		subNoChargeID, why, lerr = landNMIRecord(ctx, database, mid.UUID(), pspID, custID, recNoCharge, true, nil, now)
		require.Empty(t, why)
		return lerr
	}))

	var ps1, ps2 *time.Time
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT current_period_starts_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), subWithChargeID).Scan(&ps1))
	require.NotNil(t, ps1)
	require.True(t, ps1.UTC().Equal(chargeAt), "got %s want %s", ps1.UTC(), chargeAt)

	wantCycleStart := nextBill.Add(-30 * 24 * time.Hour)
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT current_period_starts_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), subNoChargeID).Scan(&ps2))
	require.NotNil(t, ps2)
	require.True(t, ps2.UTC().Equal(wantCycleStart), "got %s want %s", ps2.UTC(), wantCycleStart)
}

func TestVaultHydrationMultiVaultScheduleLinkingAndUnconfirmedPaymentFallback(t *testing.T) {
	database, schema := testNMIPostgres(t, "nmi_mv_hydr")
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	_, err := database.DataPool().Exec(t.Context(),
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "mv-hydr-"+uuid.NewString()[:8])
	require.NoError(t, err)

	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})

	// Multi-vault customer holds two distinct live vaults on the same PSP.
	vA := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "1111", Exp: "0530"})
	vB := gateway.AddVault(nmimock.Card{Brand: "mastercard", Last4: "2222", Exp: "0630"})

	custMulti := uuid.New()
	custDeleted := uuid.New()
	custUnconf := uuid.New()

	pmMultiA, pmMultiB := uuid.New(), uuid.New()
	pmDeleted := uuid.New()
	pmAlreadyUnconf := uuid.New()
	subMultiA, subMultiB, subMultiAmbig := uuid.New(), uuid.New(), uuid.New()

	mctx := merchant.WithID(t.Context(), mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-mv", Rail: "nmi", Environment: "test", AccountID: "gw-mv",
		}); err != nil {
			return err
		}
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_mv_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID); err != nil {
			return err
		}
		for _, cid := range []uuid.UUID{custMulti, custDeleted, custUnconf} {
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid); err != nil {
				return err
			}
		}

		// Multi-vault customer owns both vA and vB.
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmMultiA, MerchantID: mid.UUID(), CustomerID: custMulti, Rail: string(models.RailNMI),
			RailCustomerRef: vA, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmMultiB, MerchantID: mid.UUID(), CustomerID: custMulti, Rail: string(models.RailNMI),
			RailCustomerRef: vB, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}

		// Three unlinked active subscriptions on custMulti:
		// subMultiA -> provider_schedules names vA
		// subMultiB -> provider_schedules names vB
		// subMultiAmbig -> no provider_schedules row (must NOT guess)
		for _, s := range []struct {
			id  uuid.UUID
			ref string
		}{
			{subMultiA, "s_mv_a"},
			{subMultiB, "s_mv_b"},
			{subMultiAmbig, "s_mv_ambig"},
		} {
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, $5, 'active', 'nmi', 'nmi_schedule', true, $6, $7)`,
				mid.UUID(), s.id, custMulti, prodID, priceID, s.ref, pspID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, remote_customer_ref, observed_at, observation_source)
			 VALUES ($1, $2, 'nmi', 's_mv_a', 'active', $3, $4, 'roster'),
			        ($1, $2, 'nmi', 's_mv_b', 'active', $5, $4, 'roster')`,
			mid.UUID(), pspID, vA, now, vB); err != nil {
			return err
		}

		// Deleted vault (unverified -> transitions to unconfirmed) with blank brand/last4
		// backed by a settled payment carrying card_brand='visa', card_last4='4242'.
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmDeleted, MerchantID: mid.UUID(), CustomerID: custDeleted, Rail: string(models.RailNMI),
			RailCustomerRef: "vault_deleted_at_nmi", PspID: &pspID, SyncStatus: string(models.SyncStatusUnverified),
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		delInvID := uuid.New()
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.invoices (merchant_id, id, customer_id, origin, status, payment_status, collection_method, collection_owner, number, currency, subtotal, total, finalized_at, completed_at, created_at, updated_at)
			 VALUES ($1, $2, $3, 'checkout', 'paid', 'succeeded', 'charge_automatically', 'nmi_schedule', 1, 'USD', 10000000, 10000000, $4, $4, $4, $4)`,
			mid.UUID(), delInvID, custDeleted, now.Add(-24*time.Hour)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.payments (id, merchant_id, customer_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at, created_at, payment_method_id, card_brand, card_last4)
			 VALUES ($1, $2, $3, $4, $5, 'rail', 'nmi', 'txn_del_1', 10000000, 'USD', $6, $6, $7, 'visa', '4242')`,
			uuid.New(), mid.UUID(), custDeleted, delInvID, pspID, now.Add(-24*time.Hour), pmDeleted); err != nil {
			return err
		}

		// Already-unconfirmed payment method with existing brand='amex' and blank last4:
		// FillMissingOnly must preserve brand='amex' while filling last4='9999' and keeping sync_status='unconfirmed'.
		amex := "amex"
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmAlreadyUnconf, MerchantID: mid.UUID(), CustomerID: custUnconf, Rail: string(models.RailNMI),
			RailCustomerRef: "vault_already_unconfirmed", PspID: &pspID, CardBrand: &amex,
			SyncStatus: string(models.SyncStatusUnconfirmed), CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		uncInvID := uuid.New()
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.invoices (merchant_id, id, customer_id, origin, status, payment_status, collection_method, collection_owner, number, currency, subtotal, total, finalized_at, completed_at, created_at, updated_at)
			 VALUES ($1, $2, $3, 'checkout', 'paid', 'succeeded', 'charge_automatically', 'nmi_schedule', 2, 'USD', 10000000, 10000000, $4, $4, $4, $4)`,
			mid.UUID(), uncInvID, custUnconf, now.Add(-12*time.Hour)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.payments (id, merchant_id, customer_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at, created_at, payment_method_id, card_brand, card_last4)
			 VALUES ($1, $2, $3, $4, $5, 'rail', 'nmi', 'txn_unc_1', 10000000, 'USD', $6, $6, $7, 'visa', '9999')`,
			uuid.New(), mid.UUID(), custUnconf, uncInvID, pspID, now.Add(-12*time.Hour), pmAlreadyUnconf)
		return err
	}))

	client := newMockNMIClient(t, gateway)

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		res, err := StepVaultHydration(ctx, database, client, mid.UUID(), pspID, "", false, now)
		require.NoError(t, err)
		require.Equal(t, 2, res.SubscriptionsLinked, "both schedule-matched multi-vault subs must link; ambiguous sub must not")

		var gotA, gotB, gotAmbig *uuid.UUID
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`, mid.UUID(), subMultiA).Scan(&gotA))
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`, mid.UUID(), subMultiB).Scan(&gotB))
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`, mid.UUID(), subMultiAmbig).Scan(&gotAmbig))

		require.NotNil(t, gotA)
		require.Equal(t, pmMultiA, *gotA, "subMultiA must link to vault A payment method")
		require.NotNil(t, gotB)
		require.Equal(t, pmMultiB, *gotB, "subMultiB must link to vault B payment method")
		require.Nil(t, gotAmbig, "multi-vault sub without provider_schedules.remote_customer_ref must stay unlinked")

		q := database.Gen(ctx)
		delGot, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pmDeleted})
		require.NoError(t, err)
		require.Equal(t, string(models.SyncStatusUnconfirmed), delGot.SyncStatus, "deleted vault must stay unconfirmed")
		require.Equal(t, "visa", models.DerefStr(delGot.CardBrand))
		require.Equal(t, "4242", models.DerefStr(delGot.CardLast4))

		uncGot, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pmAlreadyUnconf})
		require.NoError(t, err)
		require.Equal(t, string(models.SyncStatusUnconfirmed), uncGot.SyncStatus, "already-unconfirmed method must stay unconfirmed")
		require.Equal(t, "amex", models.DerefStr(uncGot.CardBrand), "FillMissingOnly must preserve existing card_brand")
		require.Equal(t, "9999", models.DerefStr(uncGot.CardLast4))
		return nil
	}))
}
