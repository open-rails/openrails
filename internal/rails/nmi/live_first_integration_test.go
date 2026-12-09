//go:build integration

package nmi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
)

func testNMIPostgres(t *testing.T, prefix string) (*db.DB, string) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	return database, schema
}

func TestStreamBootstrapInlineGapLandingAndMismatchProbing(t *testing.T) {
	database, schema := testNMIPostgres(t, "nmi_stream_gaps")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	start := now.Add(-20 * 24 * time.Hour).Truncate(24 * time.Hour)
	nextBill := now.Add(10 * 24 * time.Hour).Truncate(24 * time.Hour)

	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	_, err := database.DataPool().Exec(t.Context(), `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "nmi-s-"+uuid.NewString()[:8])
	require.NoError(t, err)

	custImported := uuid.New()
	custGapKnown := uuid.New()
	knownGapVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	unlinkedGapVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "9999"})

	// 2 live imported subs in OpenRails + 1 live gap on knownGapVault + 1 live gap on unlinkedGapVault
	// + 2 mismatch subs absent from live roster (1 tombstone, 1 E_RESOURCE_NOT_FOUND).
	impVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
	impLiveSched := gateway.AddSchedule(nmimock.Schedule{Vault: impVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: nextBill})
	knownGapSched := gateway.AddSchedule(nmimock.Schedule{Vault: knownGapVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: nextBill})
	unlinkedGapSched := gateway.AddSchedule(nmimock.Schedule{Vault: unlinkedGapVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: nextBill})
	tombstoneSched := gateway.AddSchedule(nmimock.Schedule{Vault: impVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: nextBill})
	gateway.DeleteSchedule(tombstoneSched)
	forgottenSched := gateway.AddSchedule(nmimock.Schedule{Vault: impVault, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: nextBill})
	gateway.ForgetSchedule(forgottenSched)

	impLiveSubID := uuid.New()
	tombstoneSubID := uuid.New()
	forgottenSubID := uuid.New()

	mctx := merchant.WithID(t.Context(), mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-stream",
		})
		require.NoError(t, err)
		require.NoError(t, q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}))
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.price_psp_bindings (merchant_id, price_id, psp_id, rail, plan_id, configuration)
			 VALUES ($1, $2, $3, 'nmi', 'monthly', '{}'::jsonb)`,
			mid.UUID(), priceID, pspID)
		require.NoError(t, err)
		for _, c := range []uuid.UUID{custImported, custGapKnown} {
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), c)
			require.NoError(t, err)
		}
		// Link knownGapVault to custGapKnown so inline gap landing lands knownGapSched on custGapKnown.
		_, err = q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: custGapKnown, Rail: string(models.RailNMI),
			RailCustomerRef: knownGapVault, RailMethodRef: gateway.Vault(knownGapVault).BillingID, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		// Seed imported subscriptions (live + 2 mismatches).
		for _, s := range []struct {
			id  uuid.UUID
			ref string
		}{
			{impLiveSubID, impLiveSched},
			{tombstoneSubID, tombstoneSched},
			{forgottenSubID, forgottenSched},
		} {
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, $5, 'active', 'nmi', 'nmi_schedule', true, $6, $7)`,
				mid.UUID(), s.id, custImported, prodID, priceID, s.ref, pspID)
			require.NoError(t, err)
		}
		return nil
	})
	require.NoError(t, err)

	rosters := &vaultRosters{}
	client := newMockNMIClient(t, gateway)
	reader := NewPSPReader(client, database, rosters, mid.UUID(), pspID, true, func() time.Time { return now }).(*nmiPSPReader)

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var matchedKeys []string
		res, err := reader.StreamBootstrap(ctx, reconcile.StreamingBootstrapOptions{LandGaps: true, DeferTransactions: true}, func(railKeys []string, pageReader reconcile.PSPReader) error {
			matchedKeys = append(matchedKeys, railKeys...)
			got := pageReader.Read(ctx, []*models.Subscription{{ID: impLiveSubID, MerchantID: mid.UUID(), PspID: pspID, RailSubscriptionID: impLiveSched, Status: models.StatusActive, PriceID: priceID}}, now)
			require.NoError(t, got[impLiveSubID].Err)
			require.True(t, got[impLiveSubID].TransactionsDeferred)
			return nil
		})
		require.NoError(t, err)
		require.True(t, res.Handled)
		require.True(t, res.RosterWalked)
		require.True(t, res.DeferredTransactions)
		require.ElementsMatch(t, []string{impLiveSched, knownGapSched, unlinkedGapSched}, matchedKeys)
		require.Len(t, res.LandedGaps, 1, "known-vault live gap must land inline during Phase 1")
		require.Equal(t, []uuid.UUID{custGapKnown}, res.LandedGapCustomers, "inline-landed gap customer must be returned for QueueCustomerConverge")
		require.Equal(t, []string{unlinkedGapSched}, res.ConvergeGaps, "unlinked-vault live gap must be queued for converge")

		// Verify Phase 1 issued zero /v5/customers, zero /v5/customers/{id}, zero /v5/subscriptions/{id}, zero query.php calls.
		reads := gateway.Reads()
		require.Equal(t, 1, reads["v5:subscriptions"])
		require.Zero(t, reads["v5:subscriptions/{id}"])
		require.Zero(t, reads["v5:customers"])
		require.Zero(t, reads["v5:customers/{id}"])
		require.Empty(t, gateway.Searches())

		// Verify the inline-landed live gap has status='active' and provider_read_at stamped!
		var status string
		var readAt *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT status, provider_read_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = $2`,
			mid.UUID(), knownGapSched).Scan(&status, &readAt))
		require.Equal(t, "active", status)
		require.NotNil(t, readAt)

		// Now simulate Run 2 (warm cache): probe ONLY the 2 mismatches concurrently without hitting /v5/subscriptions or /v5/customers!
		reader2 := NewPSPReader(client, database, rosters, mid.UUID(), pspID, true, func() time.Time { return now }).(*nmiPSPReader)
		res2, err := reader2.StreamBootstrap(ctx, reconcile.StreamingBootstrapOptions{LandGaps: true, DeferTransactions: true}, func([]string, reconcile.PSPReader) error {
			t.Fatal("warm cache must not re-stream")
			return nil
		})
		require.NoError(t, err)
		require.False(t, res2.Handled)
		require.True(t, res2.RosterWalked, "warm cache must remember roster was already walked inline")
		require.True(t, res2.DeferredTransactions)

		gotMismatch := reader2.Read(ctx, []*models.Subscription{
			{ID: tombstoneSubID, MerchantID: mid.UUID(), PspID: pspID, RailSubscriptionID: tombstoneSched, Status: models.StatusActive, PriceID: priceID},
			{ID: forgottenSubID, MerchantID: mid.UUID(), PspID: pspID, RailSubscriptionID: forgottenSched, Status: models.StatusActive, PriceID: priceID},
		}, now)
		require.NoError(t, gotMismatch[tombstoneSubID].Err)
		require.Equal(t, reconcile.SubscriptionStatusExpired, gotMismatch[tombstoneSubID].Terms.Status)
		require.False(t, gotMismatch[tombstoneSubID].Unheld)

		require.NoError(t, gotMismatch[forgottenSubID].Err)
		require.True(t, gotMismatch[forgottenSubID].Unheld, "E_RESOURCE_NOT_FOUND must set Unheld=true")

		readsAfter := gateway.Reads()
		require.Equal(t, 1, readsAfter["v5:subscriptions"], "warm cache must not re-page /v5/subscriptions")
		require.Equal(t, 2, readsAfter["v5:subscriptions/{id}"], "only the 2 mismatches must be probed")
		require.Zero(t, readsAfter["v5:customers"], "mismatch probe after StreamBootstrap must never trigger bulk /v5/customers dump")
		return nil
	})
	require.NoError(t, err)
}

func TestVaultlessNMIScheduleEmailFallback(t *testing.T) {
	database, schema := testNMIPostgres(t, "nmi_email_fallback")
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	start := now.Add(26 * 24 * time.Hour).Truncate(24 * time.Hour)

	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "23.00", Days: 30})

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custUnique := uuid.New()
	custDupA := uuid.New()
	custDupB := uuid.New()

	_, err := database.DataPool().Exec(t.Context(), `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "nmi-e-"+uuid.NewString()[:8])
	require.NoError(t, err)

	// Three vault-less live schedules: unique email match, unmatched email, ambiguous email.
	schedUnique := gateway.AddSchedule(nmimock.Schedule{Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: start, Email: "Matched@Example.com", Order: "ord-unique-1"})
	schedUnmatched := gateway.AddSchedule(nmimock.Schedule{Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: start, Email: "nobody@example.com", Order: "ord-none-1"})
	schedAmbiguous := gateway.AddSchedule(nmimock.Schedule{Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: start, Email: "shared@example.com", Order: "ord-dup-1"})

	mctx := merchant.WithID(t.Context(), mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-email",
		})
		require.NoError(t, err)
		require.NoError(t, q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}))
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 23000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.price_psp_bindings (merchant_id, price_id, psp_id, rail, plan_id, configuration)
			 VALUES ($1, $2, $3, 'nmi', 'monthly', '{}'::jsonb)`,
			mid.UUID(), priceID, pspID)
		require.NoError(t, err)
		for _, c := range []struct {
			id    uuid.UUID
			email string
		}{
			{custUnique, "matched@example.com"},
			{custDupA, "shared@example.com"},
			{custDupB, "SHARED@example.com"},
		} {
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), c.id)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customer_contacts (merchant_id, customer_id, email, reported_at) VALUES ($1, $2, $3, $4)`, mid.UUID(), c.id, c.email, now)
			require.NoError(t, err)
		}
		return nil
	})
	require.NoError(t, err)

	client := newMockNMIClient(t, gateway)
	rosters := &vaultRosters{}
	reader := NewPSPReader(client, database, rosters, mid.UUID(), pspID, true, func() time.Time { return now }).(*nmiPSPReader)

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		// 1. Roster gap landing batches ReadSchedules and lands the unique email match inline.
		res, err := reader.StreamBootstrap(ctx, reconcile.StreamingBootstrapOptions{LandGaps: true, DeferTransactions: true}, func([]string, reconcile.PSPReader) error {
			return nil
		})
		require.NoError(t, err)
		require.Len(t, res.LandedGaps, 1, "unique email match on vault-less schedule must land inline")
		require.Equal(t, []uuid.UUID{custUnique}, res.LandedGapCustomers)
		require.ElementsMatch(t, []string{schedUnmatched, schedAmbiguous}, res.ConvergeGaps)

		var landedCust uuid.UUID
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT customer_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = $2`,
			mid.UUID(), schedUnique).Scan(&landedCust))
		require.Equal(t, custUnique, landedCust)

		// 2. Converge on unmatched & ambiguous vault-less schedules records non-PII email_present/email_matches + order_id.
		svc := &NMIConvergeService{
			DB:               database,
			Clock:            clockwork.NewFakeClockAt(now),
			Rail:             string(models.RailNMI),
			NMIClient:        client,
			PriceService:     catalog.NewPriceService(database),
			SubscriptionRepo: subscriptions.NewSubscriptionRepo(database),
			Log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		pctx := db.WithPSPID(ctx, pspID)
		gotCust, err := svc.Converge(pctx, schedUnmatched)
		require.NoError(t, err)
		require.Equal(t, uuid.Nil, gotCust)

		gotCust, err = svc.Converge(pctx, schedAmbiguous)
		require.NoError(t, err)
		require.Equal(t, uuid.Nil, gotCust)

		for _, tc := range []struct {
			ref     string
			orderID string
			matches float64
			email   string
		}{
			{schedUnmatched, "ord-none-1", 0, "nobody@example.com"},
			{schedAmbiguous, "ord-dup-1", 2, "shared@example.com"},
		} {
			var raw []byte
			require.NoError(t, database.DataPool().QueryRow(ctx,
				`SELECT it.body FROM `+schema+`.incident_items it
				 JOIN `+schema+`.incidents i ON i.id = it.incident_id
				 WHERE i.merchant_id = $1 AND i.type = 'orphan.unattributed' AND it.key = $2`,
				mid.UUID(), "subscription:"+tc.ref).Scan(&raw))
			require.NotContains(t, string(raw), tc.email, "incident body must never contain raw email PII")
			var body map[string]any
			require.NoError(t, json.Unmarshal(raw, &body))
			require.Equal(t, true, body["email_present"])
			require.Equal(t, tc.matches, body["email_matches"])
			require.Equal(t, tc.orderID, body["order_id"])
		}
		return nil
	})
	require.NoError(t, err)
}
