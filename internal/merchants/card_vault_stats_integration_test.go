//go:build integration

package merchants

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

func TestCardVaultStatsAndConnectionActiveSubscriptions(t *testing.T) {
	svc, database, src, alpha, beta := testSolanaPostgres(t)
	ctx := t.Context()
	_, err := database.DataPool().Exec(ctx, `UPDATE billing.merchants SET environment = 'live' WHERE id IN ($1, $2)`, alpha.UUID(), beta.UUID())
	require.NoError(t, err)

	// Seed merchant Alpha with:
	// - External vaults: bt-live (basis_theory, active with cards), hs-empty (hyperswitch, unused)
	// - PSPs: nmi-primary (active, cards), nmi-empty (active, unused), nmi-archived (archived, legacy card),
	//         ccbill-main (excluded from card vaults), solana-main (excluded from card vaults).
	// Seed merchant Beta with its own NMI PSP + active card to prove tenant isolation.
	_, err = src.PutCustodian(ctx, alpha, "bt-live", merchantdocs.Custodian{
		Kind:        "basis_theory",
		Environment: "live",
		AccountID:   "ten_alpha_bt",
		Settings:    map[string]any{"public_api_key": "key_pub_bt"},
		Secrets:     map[string]string{"api_key": "key_priv_bt"},
	}, 0)
	require.NoError(t, err)
	_, err = src.PutCustodian(ctx, alpha, "hs-empty", merchantdocs.Custodian{
		Kind:        "hyperswitch",
		Environment: "live",
		AccountID:   "mer_alpha_hs",
		Settings:    map[string]any{"public_api_key": "pk_hs", "profile_id": "pro_hs"},
		Secrets:     map[string]string{"api_key": "sk_hs"},
	}, 0)
	require.NoError(t, err)
	_, err = src.PutPSP(ctx, alpha, "nmi-primary", merchantdocs.PSP{
		Rail:        "nmi",
		Environment: "live",
		AccountID:   "gw-primary",
		Secrets:     map[string]string{"security_key": "sec_primary"},
	}, 0)
	require.NoError(t, err)
	_, err = src.PutPSP(ctx, alpha, "nmi-empty", merchantdocs.PSP{
		Rail:        "nmi",
		Environment: "live",
		AccountID:   "gw-empty",
		Secrets:     map[string]string{"security_key": "sec_empty"},
	}, 0)
	require.NoError(t, err)
	_, err = src.PutPSP(ctx, alpha, "nmi-archived", merchantdocs.PSP{
		Rail:        "nmi",
		Environment: "live",
		AccountID:   "gw-archived",
		Archived:    true,
		Secrets:     map[string]string{"security_key": "sec_archived"},
	}, 0)
	require.NoError(t, err)
	_, err = src.PutPSP(ctx, alpha, "ccbill-main", merchantdocs.PSP{
		Rail:        "ccbill",
		Environment: "live",
		AccountID:   "900001",
		Settings:    map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"},
		Secrets:     map[string]string{"salt.0000": "salt_val"},
	}, 0)
	require.NoError(t, err)
	_, err = src.PutPSP(ctx, alpha, "solana-main", merchantdocs.PSP{
		Rail:        "solana",
		Environment: "mainnet",
		AccountID:   testSolanaTreasuryA,
	}, 0)
	require.NoError(t, err)
	_, err = src.PutPSP(ctx, beta, "beta-nmi", merchantdocs.PSP{
		Rail:        "nmi",
		Environment: "live",
		AccountID:   "gw-beta",
		Secrets:     map[string]string{"security_key": "sec_beta"},
	}, 0)
	require.NoError(t, err)

	_, err = svc.config.Reload(ctx, alpha)
	require.NoError(t, err)
	_, err = svc.config.Reload(ctx, beta)
	require.NoError(t, err)

	alphaJoined, err := svc.load(ctx, alpha)
	require.NoError(t, err)
	betaJoined, err := svc.load(ctx, beta)
	require.NoError(t, err)

	pspByKey := func(j joined, key string) PSPScope {
		for _, p := range j.psps {
			if p.Key == key {
				return p
			}
		}
		t.Fatalf("missing PSP %s", key)
		return PSPScope{}
	}
	custodianByKey := func(j joined, key string) CustodianScope {
		for _, c := range j.custodians {
			if c.Key == key {
				return c
			}
		}
		t.Fatalf("missing custodian %s", key)
		return CustodianScope{}
	}

	btCustodian := custodianByKey(alphaJoined, "bt-live")
	nmiPrimary := pspByKey(alphaJoined, "nmi-primary")
	nmiEmpty := pspByKey(alphaJoined, "nmi-empty")
	nmiArchived := pspByKey(alphaJoined, "nmi-archived")
	ccbillMain := pspByKey(alphaJoined, "ccbill-main")
	betaNMI := pspByKey(betaJoined, "beta-nmi")

	now := time.Now().UTC().Truncate(time.Microsecond)

	insertCustomer := func(ctx context.Context, mid billing.MerchantID) uuid.UUID {
		t.Helper()
		cid := uuid.New()
		_, err := database.DataPool().Exec(ctx,
			`INSERT INTO billing.customers (id, merchant_id) VALUES ($1, $2)`,
			cid, mid.UUID())
		require.NoError(t, err)
		return cid
	}

	insertPM := func(ctx context.Context, mid billing.MerchantID, customerID uuid.UUID, rail string, pspID *uuid.UUID, custodianID *uuid.UUID, ref, status string) {
		t.Helper()
		pmID := uuid.New()
		var setupRef *string
		if status == "requires_action" {
			s := "setup_" + ref
			setupRef = &s
		}
		_, err := database.Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID:              pmID,
			MerchantID:      mid.UUID(),
			CustomerID:      customerID,
			Rail:            rail,
			RailCustomerRef: "rc_" + ref,
			RailMethodRef:   "rm_" + ref,
			CreatedAt:       now,
			UpdatedAt:       now,
			PspID:           pspID,
			CardVaultID:     custodianID,
			ChargeVia:       "pan_proxy",
			SetupRef:        setupRef,
		})
		require.NoError(t, err)
		if status != "active" && status != "requires_action" {
			switch status {
			case "replaced":
				replacementID := uuid.New()
				_, err = database.Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
					ID:              replacementID,
					MerchantID:      mid.UUID(),
					CustomerID:      customerID,
					Rail:            rail,
					RailCustomerRef: "rc_repl_" + ref,
					RailMethodRef:   "rm_repl_" + ref,
					CreatedAt:       now,
					UpdatedAt:       now,
					PspID:           pspID,
					CardVaultID:     custodianID,
					ChargeVia:       "pan_proxy",
				})
				require.NoError(t, err)
				_, err = database.DataPool().Exec(ctx,
					`UPDATE billing.payment_methods SET status = 'replaced', replaced_by_id = $1 WHERE merchant_id = $2 AND id = $3`,
					replacementID, mid.UUID(), pmID)
				require.NoError(t, err)
				// Also close the replacement so only explicitly inserted active cards remain active.
				_, err = database.DataPool().Exec(ctx,
					`UPDATE billing.payment_methods SET status = 'closed' WHERE merchant_id = $1 AND id = $2`,
					mid.UUID(), replacementID)
				require.NoError(t, err)
			default:
				_, err = database.DataPool().Exec(ctx,
					`UPDATE billing.payment_methods SET status = $1 WHERE merchant_id = $2 AND id = $3`,
					status, mid.UUID(), pmID)
				require.NoError(t, err)
			}
		}
	}

	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		q := database.Gen(ctx)
		require.NoError(t, q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: alpha.UUID(), PspID: nmiPrimary.ID}))
		require.NoError(t, q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: alpha.UUID(), PspID: nmiEmpty.ID}))
		require.NoError(t, q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: alpha.UUID(), PspID: nmiArchived.ID}))

		// Register a hosted platform custodian row with a deployment-owned tenant ID
		// to verify AccountID is redacted (empty) in CardVaultStats.
		platformCustodian, err := q.RegisterCustodian(ctx, gen.RegisterCustodianParams{
			MerchantID:  alpha.UUID(),
			Key:         "platform",
			Kind:        "platform",
			Environment: "live",
			AccountID:   "bt_deployment_tenant_secret",
		})
		require.NoError(t, err)

		custA := insertCustomer(ctx, alpha)
		custB := insertCustomer(ctx, alpha)
		custC := insertCustomer(ctx, alpha)

		// Customer A has 2 active cards in nmi-primary (tests multi-card single-customer dedupe)
		// plus non-active cards (removed, closed, replaced, disputed, requires_action) that must NOT be counted.
		insertPM(ctx, alpha, custA, "nmi", &nmiPrimary.ID, nil, "a1", "active")
		insertPM(ctx, alpha, custA, "nmi", &nmiPrimary.ID, nil, "a2", "active")
		insertPM(ctx, alpha, custA, "nmi", &nmiPrimary.ID, nil, "a_removed", "removed")
		insertPM(ctx, alpha, custA, "nmi", &nmiPrimary.ID, nil, "a_closed", "closed")
		insertPM(ctx, alpha, custA, "nmi", &nmiPrimary.ID, nil, "a_replaced", "replaced")
		insertPM(ctx, alpha, custA, "nmi", &nmiPrimary.ID, nil, "a_disputed", "disputed")
		insertPM(ctx, alpha, custA, "nmi", &nmiPrimary.ID, nil, "a_req", "requires_action")

		// Customer B has 1 active card in nmi-primary, 2 active cards in bt-live, and 1 active card in hosted platform vault.
		insertPM(ctx, alpha, custB, "nmi", &nmiPrimary.ID, nil, "b1", "active")
		insertPM(ctx, alpha, custB, "nmi", nil, &btCustodian.ID, "bt_b1", "active")
		insertPM(ctx, alpha, custB, "nmi", nil, &btCustodian.ID, "bt_b2", "active")
		insertPM(ctx, alpha, custB, "nmi", nil, &btCustodian.ID, "bt_b_removed", "removed")
		insertPM(ctx, alpha, custB, "nmi", nil, &platformCustodian.ID, "plat_b1", "active")

		// Customer C has 1 active legacy card in archived nmi-archived.
		insertPM(ctx, alpha, custC, "nmi", &nmiArchived.ID, nil, "c1", "active")

		// Subscriptions for ListPSPConnections active_subscriptions test:
		// nmi-primary: 2 active + 1 past_due + 1 canceled + 1 soft-deleted active -> expect 2.
		// ccbill-main: 1 active -> expect 1.
		// nmi-empty: 0 -> expect 0.
		prodID := uuid.New()
		_, err = database.DataPool().Exec(ctx,
			`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
			prodID, alpha.UUID())
		require.NoError(t, err)
		insertSub := func(customerID uuid.UUID, psp PSPScope, status string, deleted bool) {
			subID := uuid.New()
			policy := "engine"
			if psp.Rail == "ccbill" {
				policy = "provider"
			}
			var canceledAt, endedAt, deletedAt, periodEnd *time.Time
			var cancelType, subStatus *string
			if status == "ended" {
				canceledAt = &now
				endedAt = &now
				ct := "user"
				cancelType = &ct
				ss := "user_cancel"
				subStatus = &ss
			}
			if status == "past_due" {
				pe := now.Add(24 * time.Hour)
				periodEnd = &pe
			}
			if deleted {
				deletedAt = &now
			}
			_, err := database.DataPool().Exec(ctx, `
				INSERT INTO billing.subscriptions
				    (id, merchant_id, customer_id, product_id, psp_id, rail, status, sub_status, collection_policy, card_subscription,
				     current_period_ends_at, canceled_at, cancel_type, ended_at, deleted_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
				subID, alpha.UUID(), customerID, prodID, psp.ID, psp.Rail, status, subStatus, policy, psp.Rail == "nmi",
				periodEnd, canceledAt, cancelType, endedAt, deletedAt)
			require.NoError(t, err)
		}
		insertSub(custA, nmiPrimary, "active", false)
		insertSub(custB, nmiPrimary, "active", false)
		insertSub(custC, nmiPrimary, "past_due", false)
		insertSub(custC, nmiPrimary, "ended", false)
		insertSub(custC, nmiPrimary, "active", true)
		insertSub(custA, ccbillMain, "active", false)
		return nil
	}))

	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, beta), func(ctx context.Context) error {
		require.NoError(t, database.Gen(ctx).EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: beta.UUID(), PspID: betaNMI.ID}))
		betaCust := insertCustomer(ctx, beta)
		insertPM(ctx, beta, betaCust, "nmi", &betaNMI.ID, nil, "beta1", "active")
		return nil
	}))

	stats, err := svc.CardVaultStats(ctx, alpha)
	require.NoError(t, err)

	// Expect 6 vaults for Alpha: bt-live, hs-empty, platform (external/hosted) +
	// nmi-archived, nmi-empty, nmi-primary (built-in).
	// CCBill, Solana, and Beta's NMI vault must NEVER appear.
	require.Len(t, stats, 6)
	byKey := map[string]billing.CardVaultStats{}
	for _, s := range stats {
		require.NotEqual(t, billing.RailCCBill, s.Rail, "CCBill must never appear in CardVaultStats")
		require.NotEqual(t, billing.RailSolana, s.Rail, "Solana must never appear in CardVaultStats")
		require.NotEqual(t, "beta-nmi", s.Key, "another merchant's vault must never leak")
		byKey[s.Key] = s
	}

	// External/hosted vaults come before built-in vaults.
	require.False(t, stats[0].BuiltIn)
	require.False(t, stats[1].BuiltIn)
	require.False(t, stats[2].BuiltIn)
	require.True(t, stats[3].BuiltIn)
	require.True(t, stats[4].BuiltIn)
	require.True(t, stats[5].BuiltIn)

	plat := byKey["platform"]
	require.Equal(t, billing.CardVaultStatsPlatform, plat.Kind)
	require.False(t, plat.BuiltIn)
	require.Nil(t, plat.PSPID)
	require.Equal(t, "", plat.AccountID, "hosted platform vault must never expose deployment-owned tenant ID")
	require.EqualValues(t, 1, plat.PaymentMethodsCount)
	require.EqualValues(t, 1, plat.UniqueCustomersCount)

	bt := byKey["bt-live"]
	require.Equal(t, billing.CardVaultStatsBasisTheory, bt.Kind)
	require.False(t, bt.BuiltIn)
	require.Nil(t, bt.PSPID)
	require.Equal(t, billing.EnvironmentLive, bt.Environment)
	require.Equal(t, "ten_alpha_bt", bt.AccountID)
	require.False(t, bt.Archived)
	require.EqualValues(t, 2, bt.PaymentMethodsCount)
	require.EqualValues(t, 1, bt.UniqueCustomersCount)

	hs := byKey["hs-empty"]
	require.Equal(t, billing.CardVaultStatsHyperSwitch, hs.Kind)
	require.False(t, hs.BuiltIn)
	require.Nil(t, hs.PSPID)
	require.Zero(t, hs.PaymentMethodsCount)
	require.Zero(t, hs.UniqueCustomersCount)

	primary := byKey["nmi-primary"]
	require.Equal(t, billing.CardVaultStatsNMI, primary.Kind)
	require.True(t, primary.BuiltIn)
	require.NotNil(t, primary.PSPID)
	require.Equal(t, billing.PSPID(nmiPrimary.ID), *primary.PSPID)
	require.Equal(t, billing.RailNMI, primary.Rail)
	require.Equal(t, "gw-primary", primary.AccountID)
	require.False(t, primary.Archived)
	require.EqualValues(t, 3, primary.PaymentMethodsCount)  // 2 from custA + 1 from custB
	require.EqualValues(t, 2, primary.UniqueCustomersCount) // custA and custB

	empty := byKey["nmi-empty"]
	require.Equal(t, billing.CardVaultStatsNMI, empty.Kind)
	require.True(t, empty.BuiltIn)
	require.Zero(t, empty.PaymentMethodsCount)
	require.Zero(t, empty.UniqueCustomersCount)

	archived := byKey["nmi-archived"]
	require.Equal(t, billing.CardVaultStatsNMI, archived.Kind)
	require.True(t, archived.BuiltIn)
	require.True(t, archived.Archived)
	require.EqualValues(t, 1, archived.PaymentMethodsCount)
	require.EqualValues(t, 1, archived.UniqueCustomersCount)

	// Verify ListPSPConnections active_subscriptions per PSP.
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		rows, err := database.Gen(ctx).ListPSPConnections(ctx, gen.ListPSPConnectionsParams{
			MerchantID:  alpha.UUID(),
			ErrorsSince: now.Add(-24 * time.Hour),
		})
		require.NoError(t, err)
		subsByPSP := map[uuid.UUID]int64{}
		for _, r := range rows {
			subsByPSP[r.PspID] = r.ActiveSubscriptions
		}
		require.EqualValues(t, 2, subsByPSP[nmiPrimary.ID])
		require.EqualValues(t, 1, subsByPSP[ccbillMain.ID])
		require.EqualValues(t, 0, subsByPSP[nmiEmpty.ID])
		return nil
	}))
}
