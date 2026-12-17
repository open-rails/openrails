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
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/pspimport"
	"github.com/open-rails/openrails/internal/rails"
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

	// Four vault-less live schedules: unique email match, unmatched email, ambiguous email, and no email.
	schedUnique := gateway.AddSchedule(nmimock.Schedule{Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: start, Email: "Matched@Example.com", Order: "ord-unique-1"})
	schedUnmatched := gateway.AddSchedule(nmimock.Schedule{Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: start, Email: "nobody@example.com", Order: "ord-none-1"})
	schedAmbiguous := gateway.AddSchedule(nmimock.Schedule{Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: start, Email: "shared@example.com", Order: "ord-dup-1"})
	schedNoEmail := gateway.AddSchedule(nmimock.Schedule{Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: start, Order: "ord-noemail-1"})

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
		require.ElementsMatch(t, []string{schedUnmatched, schedAmbiguous, schedNoEmail}, res.ConvergeGaps)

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

		gotCust, err = svc.Converge(pctx, schedNoEmail)
		require.NoError(t, err)
		require.Equal(t, uuid.Nil, gotCust)

		for _, tc := range []struct {
			ref          string
			orderID      string
			wantReason   string
			wantAction   string
			emailPresent bool
			matches      float64
			email        string
		}{
			{
				ref:          schedUnmatched,
				orderID:      "ord-none-1",
				wantReason:   "awaiting_host_customer",
				wantAction:   "Waiting for the host application to create a customer record for this email; OpenRails will link it automatically on the next roster sync.",
				emailPresent: true,
				matches:      0,
				email:        "nobody@example.com",
			},
			{
				ref:          schedAmbiguous,
				orderID:      "ord-dup-1",
				wantReason:   "ambiguous_email",
				wantAction:   "Multiple customers match this subscription's email",
				emailPresent: true,
				matches:      2,
				email:        "shared@example.com",
			},
			{
				ref:          schedNoEmail,
				orderID:      "ord-noemail-1",
				wantReason:   "customer_missing",
				wantAction:   "name no plan or no customer",
				emailPresent: false,
			},
		} {
			var subject, action string
			var raw []byte
			require.NoError(t, database.DataPool().QueryRow(ctx,
				`SELECT i.subject, i.action, it.body FROM `+schema+`.incident_items it
				 JOIN `+schema+`.incidents i ON i.id = it.incident_id
				 WHERE i.merchant_id = $1 AND i.type = 'orphan.unattributed' AND it.key = $2`,
				mid.UUID(), "subscription:"+tc.ref).Scan(&subject, &action, &raw))
			require.Equal(t, tc.wantReason, subject)
			require.Contains(t, action, tc.wantAction)
			if tc.email != "" {
				require.NotContains(t, string(raw), tc.email, "incident body must never contain raw email PII")
			}
			var body map[string]any
			require.NoError(t, json.Unmarshal(raw, &body))
			require.Equal(t, tc.wantReason, body["reason"])
			require.Equal(t, tc.orderID, body["order_id"])
			if tc.emailPresent {
				require.Equal(t, true, body["email_present"])
				require.Equal(t, tc.matches, body["email_matches"])
			} else {
				_, hasEmail := body["email_present"]
				require.False(t, hasEmail)
			}
		}
		return nil
	})
	require.NoError(t, err)
}

type defaultTestMerchantConfig struct{}

func (defaultTestMerchantConfig) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "test-merchant", billing.MerchantSettings{}, nil
}
func (defaultTestMerchantConfig) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}
func (defaultTestMerchantConfig) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}
func (defaultTestMerchantConfig) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}
func (defaultTestMerchantConfig) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}
func (defaultTestMerchantConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

type noopRiverInserter struct{}

func (noopRiverInserter) InsertTx(context.Context, pgx.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: 1}}, nil
}

func (noopRiverInserter) InsertManyTx(_ context.Context, _ pgx.Tx, params []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	out := make([]*rivertype.JobInsertResult, len(params))
	for i := range params {
		out[i] = &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: int64(i + 1)}}
	}
	return out, nil
}

func (noopRiverInserter) JobRetryTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{ID: 1}, nil
}

func (noopRiverInserter) JobListTx(context.Context, pgx.Tx, *river.JobListParams) (*river.JobListResult, error) {
	return &river.JobListResult{}, nil
}

func (noopRiverInserter) JobDeleteTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{ID: 1}, nil
}

type fakeIdentityDirectory struct {
	contacts []identity.Contact
}

func (f *fakeIdentityDirectory) Contacts(_ context.Context, _ billing.MerchantID, ids []uuid.UUID) (map[uuid.UUID]identity.Contact, error) {
	want := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	out := map[uuid.UUID]identity.Contact{}
	for _, c := range f.contacts {
		if want[c.CustomerID] {
			out[c.CustomerID] = c
		}
	}
	return out, nil
}

func (f *fakeIdentityDirectory) Search(_ context.Context, _ billing.MerchantID, query string, limit int) ([]identity.Contact, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []identity.Contact
	for _, c := range f.contacts {
		if len(out) >= limit {
			break
		}
		if strings.Contains(strings.ToLower(c.Email), q) || strings.Contains(strings.ToLower(c.Username), q) || strings.Contains(strings.ToLower(c.Name), q) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeIdentityDirectory) SearchCustomers(ctx context.Context, mid billing.MerchantID, query string, limit int, _ identity.CustomerFilter) ([]identity.Contact, error) {
	return f.Search(ctx, mid, query, limit)
}

func TestNMIDirectoryEmailAttributionVaultFallbackAndOrphanRecheck(t *testing.T) {
	database, schema := testNMIPostgres(t, "nmi_dir_recheck")
	database.SetRiverJobInserter(noopRiverInserter{})
	database.SetMerchantConfig(defaultTestMerchantConfig{})
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	start := now.Add(-15 * 24 * time.Hour).Truncate(24 * time.Hour)
	nextBill := now.Add(15 * 24 * time.Hour).Truncate(24 * time.Hour)

	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "23.00", Days: 30})

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	_, err := database.DataPool().Exec(t.Context(), `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "nmi-d-"+uuid.NewString()[:8])
	require.NoError(t, err)

	// Directory-only customers: NO rows yet in billing.customers or billing.customer_contacts.
	dirCustStream := uuid.New()
	dirCustVaulted := uuid.New()
	dirCustConverge := uuid.New()
	dirCustLateOrphan := uuid.New()
	dirCustLateVaulted := uuid.New()
	dirCustLateLegacy := uuid.New()
	// Substring trap: "not-alice@example.com" contains "alice@example.com", must NOT match!
	dirCustSubstringTrap := uuid.New()

	// Two customers sharing a vault: must NEVER guess via email fallback.
	custVaultA := uuid.New()
	custVaultB := uuid.New()
	sharedVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "7777"})
	unlinkedVaultMatch := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "8888"})
	unlinkedVaultLate := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "6666"})
	unlinkedVaultConverge := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "5555"})

	// 1. Vaultless schedule whose owner exists ONLY in identity.Directory -> lands inline via StreamBootstrap.
	schedDirStream := gateway.AddSchedule(nmimock.Schedule{Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: nextBill, Email: "alice@example.com", Order: "ord-dir-stream"})
	// 2. Vaulted schedule with 0 vault owners whose owner exists ONLY in identity.Directory -> lands inline via StreamBootstrap.
	schedVaultedFallback := gateway.AddSchedule(nmimock.Schedule{Vault: unlinkedVaultMatch, Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: nextBill, Email: "VaultOwner@Example.com", Order: "ord-vault-fallback"})
	// 3. Vaulted schedule with 2 vault owners -> must NOT guess via email, stays in ConvergeGaps and parks in customer.unlinked.
	schedVaultedMultiOwner := gateway.AddSchedule(nmimock.Schedule{Vault: sharedVault, Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: nextBill, Email: "alice@example.com", Order: "ord-vault-multi"})
	// 4. Vaultless schedule for waiting orphan re-check (no customer yet at first -> awaiting_host_customer).
	schedLateOrphan := gateway.AddSchedule(nmimock.Schedule{Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: nextBill, Email: "late-orphan@example.com", Order: "ord-late-orphan"})
	// 5. Vaulted schedule (0 vault owners) for waiting orphan re-check (no customer yet at first).
	schedLateVaulted := gateway.AddSchedule(nmimock.Schedule{Vault: unlinkedVaultLate, Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: nextBill, Email: "late-vaulted@example.com", Order: "ord-late-vaulted"})
	// 6. Vaultless schedule with NO email at all -> stays customer_missing and is never auto-adopted.
	schedNoEmail := gateway.AddSchedule(nmimock.Schedule{Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: nextBill, Order: "ord-no-email"})
	// 7. Vaultless schedule representing a pre-existing customer_missing item with email_present=true -> still auto-adopted on recheck.
	schedLateLegacy := gateway.AddSchedule(nmimock.Schedule{Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: nextBill, Email: "late-legacy@example.com", Order: "ord-late-legacy"})

	mctx := merchant.WithID(t.Context(), mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-dir",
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
		for _, cid := range []uuid.UUID{custVaultA, custVaultB} {
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid)
			require.NoError(t, err)
			_, err = q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: cid, Rail: string(models.RailNMI),
				RailCustomerRef: sharedVault, RailMethodRef: gateway.Vault(sharedVault).BillingID + "-" + cid.String()[:6], PspID: &pspID, CreatedAt: now, UpdatedAt: now,
			})
			require.NoError(t, err)
		}
		return nil
	})
	require.NoError(t, err)

	dir := &fakeIdentityDirectory{
		contacts: []identity.Contact{
			{CustomerID: dirCustStream, Email: "ALICE@example.com"},
			{CustomerID: dirCustSubstringTrap, Email: "not-alice@example.com"},
			{CustomerID: dirCustVaulted, Email: "vaultowner@example.com"},
			{CustomerID: dirCustConverge, Email: "converge-vault@example.com"},
		},
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := newMockNMIClient(t, gateway)
	rosters := &vaultRosters{}
	reader := NewPSPReader(client, database, rosters, mid.UUID(), pspID, true, func() time.Time { return now }).(*nmiPSPReader)
	reader.contacts = dir

	nmiRail := New(Deps{DB: database, Log: logger})
	importer := &pspimport.Importer{
		DB:    database,
		Rails: rails.NewRegistry(nmiRail),
		Clock: clockwork.NewFakeClockAt(now),
		Log:   logger,
	}
	convergeSvc := &NMIConvergeService{
		DB:                           database,
		Clock:                        clockwork.NewFakeClockAt(now),
		Rail:                         string(models.RailNMI),
		NMIClient:                    client,
		PriceService:                 catalog.NewPriceService(database),
		SubscriptionRepo:             subscriptions.NewSubscriptionRepo(database),
		SubscriptionLifecycleService: subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clockwork.NewFakeClockAt(now)),
		Adopter:                      importer,
		Contacts:                     dir,
		Log:                          logger,
	}

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		// Step 1: StreamBootstrap lands both the directory-only vaultless schedule and
		// the 0-owner vaulted schedule via ReadSchedules + identity.Directory,
		// without tripping on the substring trap or guessing on the 2-owner vault.
		res, err := reader.StreamBootstrap(ctx, reconcile.StreamingBootstrapOptions{LandGaps: true, DeferTransactions: true}, func([]string, reconcile.PSPReader) error {
			return nil
		})
		require.NoError(t, err)
		require.Len(t, res.LandedGaps, 2)
		require.ElementsMatch(t, []uuid.UUID{dirCustStream, dirCustVaulted}, res.LandedGapCustomers)
		require.ElementsMatch(t, []string{schedVaultedMultiOwner, schedLateOrphan, schedLateVaulted, schedNoEmail, schedLateLegacy}, res.ConvergeGaps)

		for _, tc := range []struct {
			ref  string
			want uuid.UUID
		}{
			{schedDirStream, dirCustStream},
			{schedVaultedFallback, dirCustVaulted},
		} {
			var got uuid.UUID
			require.NoError(t, database.DataPool().QueryRow(ctx,
				`SELECT customer_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = $2`,
				mid.UUID(), tc.ref).Scan(&got))
			require.Equal(t, tc.want, got, "subscription %s must land on directory customer UUID", tc.ref)
		}

		// Step 2: Converge handles a new 0-owner vaulted schedule matching a directory-only
		// customer (adopting cleanly), keeps a 2-owner vaulted schedule in customer.unlinked,
		// and parks the two unmatched schedules with email_present=true.
		schedConvergeVaulted := gateway.AddSchedule(nmimock.Schedule{Vault: unlinkedVaultConverge, Plan: "monthly", Amount: "23.00", Days: 30, Created: start, NextBilling: nextBill, Email: "converge-vault@example.com", Order: "ord-conv-vault"})
		pctx := db.WithPSPID(ctx, pspID)

		adoptedCust, err := convergeSvc.Converge(pctx, schedConvergeVaulted)
		require.NoError(t, err)
		require.Equal(t, dirCustConverge, adoptedCust, "converge must adopt 0-owner vaulted schedule via directory email match")

		var convCust uuid.UUID
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT customer_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = $2`,
			mid.UUID(), schedConvergeVaulted).Scan(&convCust))
		require.Equal(t, dirCustConverge, convCust)

		// 2-owner vault must NOT fall back to email even though alice@example.com uniquely matches dirCustStream.
		gotCust, err := convergeSvc.Converge(pctx, schedVaultedMultiOwner)
		require.NoError(t, err)
		require.Equal(t, uuid.Nil, gotCust)
		var multiRaw []byte
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT it.body FROM `+schema+`.incident_items it
			 JOIN `+schema+`.incidents i ON i.id = it.incident_id
			 WHERE i.merchant_id = $1 AND i.type = 'orphan.unplaced' AND it.key = $2 AND it.cleared_at IS NULL`,
			mid.UUID(), "subscription:"+schedVaultedMultiOwner).Scan(&multiRaw))
		var multiBody map[string]any
		require.NoError(t, json.Unmarshal(multiRaw, &multiBody))
		require.Equal(t, float64(2), multiBody["vault_owners"])
		_, hasEmailPresent := multiBody["email_present"]
		require.False(t, hasEmailPresent, "2-owner vault must not run email fallback")

		// Park the unmatched schedules:
		// - vaultless with email & 0 matches -> orphan.unattributed (subject/reason = awaiting_host_customer)
		// - 0-owner vault with email & 0 matches -> orphan.unplaced (customer.unlinked)
		// - vaultless without email -> orphan.unattributed (subject/reason = customer_missing)
		// - legacy customer_missing with email_present=true -> still re-checked on WalkRoster
		gotCust, err = convergeSvc.Converge(pctx, schedLateOrphan)
		require.NoError(t, err)
		require.Equal(t, uuid.Nil, gotCust)
		gotCust, err = convergeSvc.Converge(pctx, schedLateVaulted)
		require.NoError(t, err)
		require.Equal(t, uuid.Nil, gotCust)
		gotCust, err = convergeSvc.Converge(pctx, schedNoEmail)
		require.NoError(t, err)
		require.Equal(t, uuid.Nil, gotCust)
		require.NoError(t, (webhooks.UnplacedSubscription{
			PSP: pspID, Rail: string(models.RailNMI), Ref: schedLateLegacy, Price: "monthly", Unheld: true,
			Facts: map[string]any{"email_present": true, "email_matches": 0},
		}).Unattributed(pctx, database, "customer_missing"))

		var lateSubject, lateAction string
		var lateRaw []byte
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT i.subject, i.action, it.body FROM `+schema+`.incident_items it
			 JOIN `+schema+`.incidents i ON i.id = it.incident_id
			 WHERE i.merchant_id = $1 AND i.type = 'orphan.unattributed' AND it.key = $2 AND it.cleared_at IS NULL`,
			mid.UUID(), "subscription:"+schedLateOrphan).Scan(&lateSubject, &lateAction, &lateRaw))
		require.Equal(t, "awaiting_host_customer", lateSubject)
		require.Contains(t, lateAction, "Waiting for the host application")
		var lateBody map[string]any
		require.NoError(t, json.Unmarshal(lateRaw, &lateBody))
		require.Equal(t, "awaiting_host_customer", lateBody["reason"])
		require.Equal(t, true, lateBody["email_present"])
		require.Equal(t, float64(0), lateBody["email_matches"])
		require.Contains(t, lateBody["detail"], "Waiting for the host application")

		var noEmailSubject string
		var noEmailRaw []byte
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT i.subject, it.body FROM `+schema+`.incident_items it
			 JOIN `+schema+`.incidents i ON i.id = it.incident_id
			 WHERE i.merchant_id = $1 AND i.type = 'orphan.unattributed' AND it.key = $2 AND it.cleared_at IS NULL`,
			mid.UUID(), "subscription:"+schedNoEmail).Scan(&noEmailSubject, &noEmailRaw))
		require.Equal(t, "customer_missing", noEmailSubject)
		var noEmailBody map[string]any
		require.NoError(t, json.Unmarshal(noEmailRaw, &noEmailBody))
		require.Equal(t, "customer_missing", noEmailBody["reason"])

		// Step 3: Daily WalkRoster before the customers appear lands nothing and keeps all open.
		dailyReader1 := NewPSPReader(client, database, &vaultRosters{}, mid.UUID(), pspID, false, func() time.Time { return now.Add(24 * time.Hour) }).(*nmiPSPReader)
		dailyReader1.contacts = dir
		landed1, rest1, err := dailyReader1.WalkRoster(ctx, pspID, now.Add(24*time.Hour))
		require.NoError(t, err)
		require.Empty(t, landed1)
		require.Empty(t, rest1)

		// Now the waiting customers appear in identity.Directory (still no billing.customers / customer_contacts rows).
		dir.contacts = append(dir.contacts,
			identity.Contact{CustomerID: dirCustLateOrphan, Email: "late-orphan@example.com"},
			identity.Contact{CustomerID: dirCustLateVaulted, Email: "late-vaulted@example.com"},
			identity.Contact{CustomerID: dirCustLateLegacy, Email: "late-legacy@example.com"},
		)

		// Daily WalkRoster re-checks waiting email_present=true orphans (awaiting_host_customer,
		// legacy customer_missing, and vaulted customer.unlinked), lands all three, and clears their incidents!
		dailyReader2 := NewPSPReader(client, database, &vaultRosters{}, mid.UUID(), pspID, false, func() time.Time { return now.Add(48 * time.Hour) }).(*nmiPSPReader)
		dailyReader2.contacts = dir
		landed2, rest2, err := dailyReader2.WalkRoster(ctx, pspID, now.Add(48*time.Hour))
		require.NoError(t, err)
		require.Len(t, landed2, 3, "all waiting email_present orphans must land once customers appear in identity.Directory")
		require.Empty(t, rest2)

		for _, tc := range []struct {
			ref          string
			wantCust     uuid.UUID
			incidentType string
		}{
			{schedLateOrphan, dirCustLateOrphan, "orphan.unattributed"},
			{schedLateVaulted, dirCustLateVaulted, "orphan.unplaced"},
			{schedLateLegacy, dirCustLateLegacy, "orphan.unattributed"},
		} {
			var got uuid.UUID
			require.NoError(t, database.DataPool().QueryRow(ctx,
				`SELECT customer_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = $2`,
				mid.UUID(), tc.ref).Scan(&got))
			require.Equal(t, tc.wantCust, got)

			var openCount int
			require.NoError(t, database.DataPool().QueryRow(ctx,
				`SELECT count(*) FROM `+schema+`.incident_items it
				 JOIN `+schema+`.incidents i ON i.id = it.incident_id
				 WHERE i.merchant_id = $1 AND i.type = $2 AND it.key = $3 AND it.cleared_at IS NULL`,
				mid.UUID(), tc.incidentType, "subscription:"+tc.ref).Scan(&openCount))
			require.Zero(t, openCount, "orphan item %s must be cleared after landing", tc.ref)
		}

		// Schedule without email remains open under customer_missing.
		var noEmailOpen int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.incident_items it
			 JOIN `+schema+`.incidents i ON i.id = it.incident_id
			 WHERE i.merchant_id = $1 AND i.type = 'orphan.unattributed' AND i.subject = 'customer_missing' AND it.key = $2 AND it.cleared_at IS NULL`,
			mid.UUID(), "subscription:"+schedNoEmail).Scan(&noEmailOpen))
		require.Equal(t, 1, noEmailOpen)
		return nil
	})
	require.NoError(t, err)
}
