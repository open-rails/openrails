//go:build integration

package billingimport_test

import (
	"context"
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
	"github.com/open-rails/openrails/internal/billingimport"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/rails"
	nmi "github.com/open-rails/openrails/internal/rails/nmi"
	"github.com/open-rails/openrails/internal/reconcile"
)

func testImportPostgres(t *testing.T, prefix string) (*db.DB, string) {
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
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	require.NoError(t, database.BindInsertOnlyRiver(ctx, schema))
	return database, schema
}

func testImportCatalog(t *testing.T, database *db.DB, schema string, mid billing.MerchantID, now time.Time) (pspID, prodA, prodB, priceA1, priceA2, priceB uuid.UUID, priceA1Pub, priceA2Pub, priceBPub billing.PriceID) {
	t.Helper()
	ctx := t.Context()
	pspID = uuid.New()
	prodA = uuid.New()
	prodB = uuid.New()
	priceA1 = uuid.New()
	priceA2 = uuid.New()
	priceB = uuid.New()
	var err error
	priceA1Pub, err = billing.NewPriceID("pro", "monthly-10", 1)
	require.NoError(t, err)
	priceA2Pub, err = billing.NewPriceID("pro", "monthly-20", 1)
	require.NoError(t, err)
	priceBPub, err = billing.NewPriceID("plus", "monthly-30", 1)
	require.NoError(t, err)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "imp-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-main",
		})
		require.NoError(t, err)
		require.NoError(t, q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}))
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false), ($1, $3, 'plus', 'Plus', 1, false)`, mid.UUID(), prodA, prodB)
		require.NoError(t, err)

		insertPrice := func(id, prod uuid.UUID, key string, pub billing.PriceID, amount int64, accessHours *int32, providerDefault bool) {
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, access_duration_hours, provider_access_default, created_at, updated_at)
				 VALUES ($1, $2, $3, 1, 0, $4, $5, 'fixed', false, true, $6::uuid, jsonb_build_object('psp_id', ($6::uuid)::text), $7, 'USD', 720, $8, $9, $10, $10)`,
				mid.UUID(), id, key, pub.String(), prod, pspID, amount, accessHours, providerDefault, now)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.price_psp_bindings (merchant_id, price_id, psp_id, rail, plan_id, configuration)
				 VALUES ($1, $2, $3, 'nmi', $4, '{}'::jsonb)`,
				mid.UUID(), id, pspID, pub.String())
			require.NoError(t, err)
		}
		h720 := int32(720)
		insertPrice(priceA1, prodA, "monthly-10", priceA1Pub, 10_000_000, &h720, false)
		insertPrice(priceA2, prodA, "monthly-20", priceA2Pub, 20_000_000, &h720, false)
		insertPrice(priceB, prodB, "monthly-30", priceBPub, 30_000_000, &h720, false)
		return nil
	})
	require.NoError(t, err)
	return
}

func TestLeanImportSkipsCanceledAndPreservesResolveScheduleAndRequested(t *testing.T) {
	database, schema := testImportPostgres(t, "imp_lean")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	pspID, prodA, _, _, _, _, priceA1Pub, _, _ := testImportCatalog(t, database, schema, mid, now)

	reg := rails.NewRegistry(nmi.New(nmi.Deps{DB: database}))

	custLive := billing.CustomerID(uuid.New())
	custCancComplete := billing.CustomerID(uuid.New())
	custCancNoStart := billing.CustomerID(uuid.New())
	custCancNoPrice := billing.CustomerID(uuid.New())
	custCancFutureEnd := billing.CustomerID(uuid.New())
	custByCharge := billing.CustomerID(uuid.New())
	startedAt := now.Add(-60 * 24 * time.Hour)
	endedAt := now.Add(-15 * 24 * time.Hour)
	futureEnd := now.Add(10 * 24 * time.Hour)

	res, err := billingimport.Import(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)), billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clockwork.NewFakeClockAt(now),
		Book: billingimport.DeclaredBilling{
			AsOf:       now,
			DefaultPSP: billing.PSPRef{Key: "nmi-main"},
			Customers: []billing.DeclaredCustomer{
				{Customer: custLive},
				{Customer: custCancComplete},
				{Customer: custCancNoStart},
				{Customer: custCancNoPrice},
				{Customer: custCancFutureEnd},
				{Customer: custByCharge},
			},
			Subscriptions: []billing.DeclaredSubscription{
				{SourceID: "sub-live", Customer: custLive, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_live_1"},
				// Complete past-ended legacy canceled row: skipped from psp_reads, state='landed' (B1).
				{SourceID: "sub-canc-complete", Customer: custCancComplete, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_canc_complete", StartedAt: &startedAt, End: &billing.DeclaredEnd{At: endedAt, EndReason: billing.EndReasonUser}},
				// Incomplete/future-ended canceled rows: MUST still queue into psp_reads with state='awaiting_read' (M1).
				{SourceID: "sub-canc-no-start", Customer: custCancNoStart, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_canc_nostart", End: &billing.DeclaredEnd{At: endedAt, EndReason: billing.EndReasonUser}},
				{SourceID: "sub-canc-no-price", Customer: custCancNoPrice, Product: billing.ProductID(prodA), Rail: billing.RailNMI, RailSubscriptionID: "sched_canc_noprice", StartedAt: &startedAt, End: &billing.DeclaredEnd{At: endedAt, EndReason: billing.EndReasonUser}},
				{SourceID: "sub-canc-future", Customer: custCancFutureEnd, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_canc_future", StartedAt: &startedAt, End: &billing.DeclaredEnd{At: futureEnd, EndReason: billing.EndReasonUser}},
				// Charge-named canceled row: MUST queue with 'resolve_schedule' and state='awaiting_schedule'.
				{SourceID: "sub-charge-canceled", Customer: custByCharge, Price: priceA1Pub, Rail: billing.RailNMI, RailTransactionID: "900012345", StartedAt: &startedAt, End: &billing.DeclaredEnd{At: endedAt, EndReason: billing.EndReasonUser}},
			},
		},
	})
	require.NoError(t, err)
	require.Empty(t, res.Blocked, "%+v", res.Reasons)
	require.ElementsMatch(t, []string{"sub-live", "sub-canc-complete", "sub-canc-no-start", "sub-canc-no-price", "sub-canc-future", "sub-charge-canceled"}, res.Imported)

	var importQueued, resolveQueued int
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FILTER (WHERE 'import' = ANY(reasons)), count(*) FILTER (WHERE 'resolve_schedule' = ANY(reasons))
		 FROM `+schema+`.psp_reads WHERE merchant_id = $1`, mid.UUID()).Scan(&importQueued, &resolveQueued))
	require.Equal(t, 4, importQueued, "live + 3 incomplete/future-ended canceled rows enter psp_reads; complete past-ended canceled row is skipped")
	require.Equal(t, 1, resolveQueued, "charge-named canceled row still enters psp_reads with 'resolve_schedule'")

	// B1: Verify import_records states and LiveProviderReadProgress waiting count exclude complete canceled rows.
	recordState := func(providerRef string) string {
		t.Helper()
		var st string
		require.NoError(t, database.DataPool().QueryRow(t.Context(),
			`SELECT state FROM `+schema+`.import_records WHERE merchant_id = $1 AND kind = 'subscription' AND provider_ref = $2`,
			mid.UUID(), providerRef).Scan(&st))
		return st
	}
	require.Equal(t, "landed", recordState("sched_canc_complete"), "complete past-ended canceled row must land as 'landed', never stuck in 'awaiting_read'")
	require.Equal(t, "awaiting_read", recordState("sched_live_1"))
	require.Equal(t, "awaiting_read", recordState("sched_canc_nostart"))
	require.Equal(t, "awaiting_read", recordState("sched_canc_noprice"))
	require.Equal(t, "awaiting_read", recordState("sched_canc_future"))
	require.Equal(t, "awaiting_schedule", recordState("900012345"))

	mctx := merchant.WithID(t.Context(), mid)
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		prog, err := database.Gen(ctx).LiveProviderReadProgress(ctx, gen.LiveProviderReadProgressParams{
			MerchantID: mid.UUID(), PspIds: []uuid.UUID{pspID},
		})
		require.NoError(t, err)
		require.Len(t, prog, 1)
		require.Equal(t, int64(2), prog[0].Waiting, "LiveProviderReadProgress waiting must count only the 2 live rows awaiting a read (sub-live + sub-canc-future), excluding ended rows")
		require.Equal(t, int64(2), prog[0].Queued, "LiveProviderReadProgress queued must count only the 2 live queued rows")
		return nil
	})
	require.NoError(t, err)

	// B1: Explicit QueueRequestedReads + ReadSubscriptionImportRecords on the complete canceled row
	// queues it on demand and transitions its import_record from 'landed' -> 'read'.
	var canceledID uuid.UUID
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = 'sched_canc_complete'`, mid.UUID()).Scan(&canceledID))
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		n, err := reconcile.QueueRequestedReads(ctx, txdb, mid.UUID(), pspID, []uuid.UUID{canceledID}, nil, now)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		rows, err := txdb.Gen(ctx).ReadSubscriptionImportRecords(ctx, gen.ReadSubscriptionImportRecordsParams{
			MerchantID: mid.UUID(), ID: canceledID, Status: string(models.StatusEnded),
		})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "landed", rows[0].PriorState)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "read", recordState("sched_canc_complete"), "on-demand read must transition 'landed' -> 'read'")
	var requestedCount int
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND subscription_id = $2 AND 'requested' = ANY(reasons)`, mid.UUID(), canceledID).Scan(&requestedCount))
	require.Equal(t, 1, requestedCount)
}

func TestFillImportedPricesAndClampedAccessHistoryAfterProviderRead(t *testing.T) {
	database, schema := testImportPostgres(t, "imp_gaps")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	_, prodA, _, priceA1, _, _, priceA1Pub, priceA2Pub, priceBPub := testImportCatalog(t, database, schema, mid, now)

	reg := rails.NewRegistry()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := clockwork.NewFakeClockAt(now)

	cust := billing.CustomerID(uuid.New())
	custOther := billing.CustomerID(uuid.New())
	startedAt := now.Add(-120 * 24 * time.Hour)
	endedAt := now.Add(-5 * 24 * time.Hour)

	// Pass 1: land live + canceled subscriptions with Product only (price_id IS NULL).
	res1, err := billingimport.Import(t.Context(), logger, billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clock,
		Book: billingimport.DeclaredBilling{
			AsOf:       now,
			DefaultPSP: billing.PSPRef{Key: "nmi-main"},
			Customers:  []billing.DeclaredCustomer{{Customer: cust}, {Customer: custOther}},
			Subscriptions: []billing.DeclaredSubscription{
				{SourceID: "sub-live", Customer: cust, Product: billing.ProductID(prodA), Rail: billing.RailNMI, RailSubscriptionID: "sched_live", StartedAt: &startedAt},
				{SourceID: "sub-canc", Customer: custOther, Product: billing.ProductID(prodA), Rail: billing.RailNMI, RailSubscriptionID: "sched_canc", StartedAt: &startedAt, End: &billing.DeclaredEnd{At: endedAt, EndReason: billing.EndReasonUser}},
			},
		},
	})
	require.NoError(t, err)
	require.Empty(t, res1.Blocked, "%+v", res1.Reasons)

	var liveSubID, cancSubID uuid.UUID
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = 'sched_live'`, mid.UUID()).Scan(&liveSubID))
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = 'sched_canc'`, mid.UUID()).Scan(&cancSubID))

	// Simulate Phase 1 provider read stamping provider_read_at AND a provider-verified
	// current period [now-30d, now] on liveSubID.
	providerWindowStart := now.Add(-30 * 24 * time.Hour)
	_, err = database.DataPool().Exec(t.Context(),
		`UPDATE `+schema+`.subscriptions SET provider_read_at = $2 WHERE merchant_id = $1 AND id = ANY($3::uuid[])`,
		mid.UUID(), now, []uuid.UUID{liveSubID, cancSubID})
	require.NoError(t, err)
	_, err = database.DataPool().Exec(t.Context(),
		`UPDATE `+schema+`.subscriptions SET current_period_starts_at = $3, current_period_ends_at = $4 WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), liveSubID, providerWindowStart, now)
	require.NoError(t, err)

	// Pass 2: re-import with Price set AND declared historical access windows:
	//   - [now-90d, now-60d]: wholly before provider window -> lands intact
	//   - [now-45d, now-15d]: straddles provider window -> clamped to [now-45d, now-30d]
	//   - [now-30d, now-5d]:  starts at provider window -> dropped
	//   - [now-20d, now-5d]:  wholly inside provider window -> dropped
	w1Start, w1End := now.Add(-90*24*time.Hour), now.Add(-60*24*time.Hour)
	w2Start, w2End := now.Add(-45*24*time.Hour), now.Add(-15*24*time.Hour)
	w3Start, w3End := now.Add(-30*24*time.Hour), now.Add(-5*24*time.Hour)
	w4Start, w4End := now.Add(-20*24*time.Hour), now.Add(-5*24*time.Hour)

	res2, err := billingimport.Import(t.Context(), logger, billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clock,
		Book: billingimport.DeclaredBilling{
			AsOf:       now,
			DefaultPSP: billing.PSPRef{Key: "nmi-main"},
			Subscriptions: []billing.DeclaredSubscription{
				{
					SourceID: "sub-live", Customer: cust, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_live",
					History: []billing.DeclaredAccessWindow{
						{StartsAt: w1Start, EndsAt: w1End},
						{StartsAt: w2Start, EndsAt: w2End},
						{StartsAt: w3Start, EndsAt: w3End},
						{StartsAt: w4Start, EndsAt: w4End},
					},
				},
				{
					SourceID: "sub-canc", Customer: custOther, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_canc",
					End: &billing.DeclaredEnd{At: endedAt, EndReason: billing.EndReasonUser},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Empty(t, res2.Blocked, "%+v", res2.Reasons)
	require.ElementsMatch(t, []string{"sub-live", "sub-canc"}, res2.Updated)

	// Verify FillImportedPrices populated price_id + access snapshots on both rows.
	for _, id := range []uuid.UUID{liveSubID, cancSubID} {
		var gotPrice *uuid.UUID
		var gotHours *int32
		var gotDefault bool
		require.NoError(t, database.DataPool().QueryRow(t.Context(),
			`SELECT price_id, access_duration_hours_snapshot, provider_access_default_snapshot FROM `+schema+`.subscriptions WHERE id = $1`, id).
			Scan(&gotPrice, &gotHours, &gotDefault))
		require.NotNil(t, gotPrice)
		require.Equal(t, priceA1, *gotPrice)
		require.NotNil(t, gotHours)
		require.Equal(t, int32(720), *gotHours)
		require.False(t, gotDefault)
	}

	// Verify LandImportedAccessHistory landed ONLY [w1Start, w1End] and clamped [w2Start, providerWindowStart].
	type accessWin struct{ start, end time.Time }
	rows, err := database.DataPool().Query(t.Context(),
		`SELECT starts_at, ends_at FROM `+schema+`.product_access
		 WHERE merchant_id = $1 AND source_type = 'book_history' AND source_id = $2
		 ORDER BY starts_at`, mid.UUID(), liveSubID.String())
	require.NoError(t, err)
	defer rows.Close()
	var gotWins []accessWin
	for rows.Next() {
		var w accessWin
		require.NoError(t, rows.Scan(&w.start, &w.end))
		gotWins = append(gotWins, w)
	}
	require.NoError(t, rows.Err())
	require.Len(t, gotWins, 2)
	require.True(t, gotWins[0].start.Equal(w1Start))
	require.True(t, gotWins[0].end.Equal(w1End))
	require.True(t, gotWins[1].start.Equal(w2Start))
	require.True(t, gotWins[1].end.Equal(providerWindowStart), "straddling window must clamp strictly before earliest subscription window")

	// Pass 3: re-import with a different price (same product or different product) must NEVER overwrite existing price_id,
	// and replaying the same history is idempotent.
	res3, err := billingimport.Import(t.Context(), logger, billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clock,
		Book: billingimport.DeclaredBilling{
			AsOf:       now,
			DefaultPSP: billing.PSPRef{Key: "nmi-main"},
			Subscriptions: []billing.DeclaredSubscription{
				{
					SourceID: "sub-live", Customer: cust, Price: priceA2Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_live",
					History: []billing.DeclaredAccessWindow{{StartsAt: w1Start, EndsAt: w1End}, {StartsAt: w2Start, EndsAt: w2End}},
				},
				{
					SourceID: "sub-canc", Customer: custOther, Price: priceBPub, Rail: billing.RailNMI, RailSubscriptionID: "sched_canc",
					End: &billing.DeclaredEnd{At: endedAt, EndReason: billing.EndReasonUser},
				},
			},
		},
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"sub-live", "sub-canc"}, res3.Skipped)

	for _, id := range []uuid.UUID{liveSubID, cancSubID} {
		var gotPrice uuid.UUID
		require.NoError(t, database.DataPool().QueryRow(t.Context(),
			`SELECT price_id FROM `+schema+`.subscriptions WHERE id = $1`, id).Scan(&gotPrice))
		require.Equal(t, priceA1, gotPrice, "existing price_id must never be overwritten")
	}
}

func TestListSubscriptionVaultRefsFallback(t *testing.T) {
	database, schema := testImportPostgres(t, "imp_vault_refs")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	pspID, prodA, _, priceA1, _, _, _, _, _ := testImportCatalog(t, database, schema, mid, now)

	custDirect := uuid.New()
	custPSPCustomer := uuid.New()
	custSolePM := uuid.New()
	custAmbiguous := uuid.New()
	custActiveAndRemoved := uuid.New()

	subDirect := uuid.New()
	subPSPCustomer := uuid.New()
	subSolePM := uuid.New()
	subAmbiguous := uuid.New()
	subActiveAndRemoved := uuid.New()

	mctx := merchant.WithID(t.Context(), mid)
	err := database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		for _, c := range []uuid.UUID{custDirect, custPSPCustomer, custSolePM, custAmbiguous, custActiveAndRemoved} {
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), c)
			require.NoError(t, err)
		}

		pmDirect := uuid.New()
		_, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmDirect, MerchantID: mid.UUID(), CustomerID: custDirect, Rail: string(models.RailNMI),
			RailCustomerRef: "vault_direct", RailMethodRef: "bill_1", PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)

		// Customer with psp_customers ref only (no payment_method_id on subscription).
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.psp_customers (merchant_id, customer_id, psp_id, remote_customer_ref, updated_at)
			 VALUES ($1, $2, $3, 'vault_psp_cust', $4)`, mid.UUID(), custPSPCustomer, pspID, now)
		require.NoError(t, err)

		// Customer with one imported payment_method on this PSP (payment_method_id NULL, default_payment_method_id NULL).
		_, err = q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: custSolePM, Rail: string(models.RailNMI),
			RailCustomerRef: "vault_sole_pm", RailMethodRef: "bill_sole", PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)

		// Customer with two distinct active vaults on the same PSP -> ambiguous -> must not guess.
		for _, ref := range []string{"vault_amb_1", "vault_amb_2"} {
			_, err = q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: custAmbiguous, Rail: string(models.RailNMI),
				RailCustomerRef: ref, RailMethodRef: "bill_" + ref, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
			})
			require.NoError(t, err)
		}

		// Customer with one active vault + one removed vault -> resolves uniquely to active vault.
		_, err = q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: custActiveAndRemoved, Rail: string(models.RailNMI),
			RailCustomerRef: "vault_active_only", RailMethodRef: "bill_act", PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		removedPMID := uuid.New()
		_, err = q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: removedPMID, MerchantID: mid.UUID(), CustomerID: custActiveAndRemoved, Rail: string(models.RailNMI),
			RailCustomerRef: "vault_old_removed", RailMethodRef: "bill_rem", PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `UPDATE `+schema+`.payment_methods SET status = 'removed' WHERE merchant_id = $1 AND id = $2`, mid.UUID(), removedPMID)
		require.NoError(t, err)

		insertSub := func(id, custID uuid.UUID, pmID *uuid.UUID, ref string) {
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, payment_method_id, status, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, $5, $6, 'active', 'nmi', 'nmi_schedule', true, $7, $8)`,
				mid.UUID(), id, custID, prodA, priceA1, pmID, ref, pspID)
			require.NoError(t, err)
		}
		insertSub(subDirect, custDirect, &pmDirect, "s_direct")
		insertSub(subPSPCustomer, custPSPCustomer, nil, "s_psp_cust")
		insertSub(subSolePM, custSolePM, nil, "s_sole_pm")
		insertSub(subAmbiguous, custAmbiguous, nil, "s_amb")
		insertSub(subActiveAndRemoved, custActiveAndRemoved, nil, "s_act_rem")

		rows, err := q.ListSubscriptionVaultRefs(ctx, gen.ListSubscriptionVaultRefsParams{
			MerchantID: mid.UUID(),
			Ids:        []uuid.UUID{subDirect, subPSPCustomer, subSolePM, subAmbiguous, subActiveAndRemoved},
		})
		require.NoError(t, err)
		got := map[uuid.UUID]string{}
		for _, r := range rows {
			got[r.ID] = r.RailCustomerRef
		}
		require.Equal(t, "vault_direct", got[subDirect])
		require.Equal(t, "vault_psp_cust", got[subPSPCustomer])
		require.Equal(t, "vault_sole_pm", got[subSolePM])
		require.Equal(t, "vault_active_only", got[subActiveAndRemoved])
		_, hasAmb := got[subAmbiguous]
		require.False(t, hasAmb, "ambiguous multi-vault customer must not guess a vault ref")
		return nil
	})
	require.NoError(t, err)
}

func TestImportProvisionalGraceAnchorsAtBookAsOf(t *testing.T) {
	database, schema := testImportPostgres(t, "imp_asof_grace")
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	asOf := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	midGapEnd := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	futureEnd := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	histStart := asOf.Add(-30 * 24 * time.Hour)

	mid := billing.MerchantID(uuid.New())
	_, _, _, _, _, _, priceA1Pub, _, _ := testImportCatalog(t, database, schema, mid, now)
	reg := rails.NewRegistry(nmi.New(nmi.Deps{DB: database}))

	custLive := billing.CustomerID(uuid.New())
	custMidGapCancel := billing.CustomerID(uuid.New())
	custFutureCancel := billing.CustomerID(uuid.New())

	res, err := billingimport.Import(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)), billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clockwork.NewFakeClockAt(now),
		Book: billingimport.DeclaredBilling{
			AsOf:       asOf,
			DefaultPSP: billing.PSPRef{Key: "nmi-main"},
			Customers: []billing.DeclaredCustomer{
				{Customer: custLive},
				{Customer: custMidGapCancel},
				{Customer: custFutureCancel},
			},
			Subscriptions: []billing.DeclaredSubscription{
				{
					SourceID: "sub-live", Customer: custLive, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_live_asof",
					StartedAt: &histStart,
					History:   []billing.DeclaredAccessWindow{{StartsAt: histStart, EndsAt: asOf}},
				},
				{
					SourceID: "sub-midgap-cancel", Customer: custMidGapCancel, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_midgap_cancel",
					StartedAt: &histStart,
					End:       &billing.DeclaredEnd{At: midGapEnd, EndReason: billing.EndReasonUser},
					History:   []billing.DeclaredAccessWindow{{StartsAt: histStart, EndsAt: asOf}},
				},
				{
					SourceID: "sub-future-cancel", Customer: custFutureCancel, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_future_cancel",
					StartedAt: &histStart,
					End:       &billing.DeclaredEnd{At: futureEnd, EndReason: billing.EndReasonUser},
					History:   []billing.DeclaredAccessWindow{{StartsAt: histStart, EndsAt: asOf}},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Empty(t, res.Blocked, "%+v", res.Reasons)

	ent := entitlements.NewEntitlementService(database, clockwork.NewFakeClockAt(now))
	mctx := merchant.WithID(t.Context(), mid)
	readGrace := func(cust billing.CustomerID) (starts time.Time, ends *time.Time) {
		t.Helper()
		rows, _, err := ent.ListProductAccessPage(mctx, entitlements.ProductAccessFilter{
			Customers: []uuid.UUID{cust.UUID()},
		}, nil, 50)
		require.NoError(t, err)
		for _, r := range rows {
			if r.SourceType == "grace" {
				return r.StartsAt, r.EndsAt
			}
		}
		t.Fatalf("expected derived grace window for customer %s, got %+v", cust, rows)
		return time.Time{}, nil
	}

	liveStart, liveEnd := readGrace(custLive)
	require.True(t, liveStart.Equal(asOf), "unverified book grace must anchor at book.AsOf, not now")
	require.Nil(t, liveEnd)

	midStart, midEnd := readGrace(custMidGapCancel)
	require.True(t, midStart.Equal(asOf), "mid-gap scheduled cancel must bridge [asOf, end.At)")
	require.NotNil(t, midEnd)
	require.True(t, midEnd.Equal(midGapEnd))

	futStart, futEnd := readGrace(custFutureCancel)
	require.True(t, futStart.Equal(asOf), "future scheduled cancel must bridge [asOf, end.At)")
	require.NotNil(t, futEnd)
	require.True(t, futEnd.Equal(futureEnd))

	// Verify canonical status: future-dated cancel lands active + cancel_at_period_end = true
	// with current_period_ends_at = futureEnd and ended_at IS NULL, while past-ended mid-gap
	// cancel lands ended with ended_at = midGapEnd.
	var futStatus string
	var futEndReason *string
	var futCAPE bool
	var futPeriodEnd, futEndedAt, futCanceledAt *time.Time
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT status, cancel_at_period_end, current_period_ends_at, ended_at, canceled_at, end_reason
		 FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = 'sched_future_cancel'`,
		mid.UUID()).Scan(&futStatus, &futCAPE, &futPeriodEnd, &futEndedAt, &futCanceledAt, &futEndReason))
	require.Equal(t, "active", futStatus)
	require.True(t, futCAPE)
	require.NotNil(t, futPeriodEnd)
	require.True(t, futPeriodEnd.Equal(futureEnd))
	require.Nil(t, futEndedAt)
	require.NotNil(t, futCanceledAt)
	require.NotNil(t, futEndReason)
	require.Equal(t, "user", *futEndReason)

	// Verify MRR projection records active level + scheduled churn at futureEnd.
	var mrrLevelCount int
	var mrrCancelEndsAt *time.Time
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FILTER (WHERE mrr_after > 0),
		        max(occurred_at) FILTER (WHERE scheduled AND mrr_after = 0)
		 FROM `+schema+`.mrr_movement_lines
		 WHERE merchant_id = $1 AND customer_id = $2`,
		mid.UUID(), custFutureCancel.UUID()).Scan(&mrrLevelCount, &mrrCancelEndsAt))
	require.GreaterOrEqual(t, mrrLevelCount, 1)
	require.NotNil(t, mrrCancelEndsAt)
	require.True(t, mrrCancelEndsAt.Equal(futureEnd))

	var midStatus string
	var midCAPE bool
	var midEndedAt *time.Time
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT status, cancel_at_period_end, ended_at
		 FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = 'sched_midgap_cancel'`,
		mid.UUID()).Scan(&midStatus, &midCAPE, &midEndedAt))
	require.Equal(t, "ended", midStatus)
	require.False(t, midCAPE)
	require.NotNil(t, midEndedAt)
	require.True(t, midEndedAt.Equal(midGapEnd))

	// Re-importing the same book must remain idempotent without flagging live_at_provider conflict,
	// and landing a future-dated cancel on an unread live subscription must transition it to
	// active + cancel_at_period_end = true rather than ended.
	res2, err := billingimport.Import(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)), billingimport.Options{
		DB:         database,
		Rails:      reg,
		MerchantID: mid,
		Clock:      clockwork.NewFakeClockAt(now),
		Book: billingimport.DeclaredBilling{
			AsOf:       asOf.Add(time.Hour),
			DefaultPSP: billing.PSPRef{Key: "nmi-main"},
			Customers: []billing.DeclaredCustomer{
				{Customer: custFutureCancel},
				{Customer: custLive},
			},
			Subscriptions: []billing.DeclaredSubscription{
				{
					SourceID: "sub-future-cancel", Customer: custFutureCancel, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_future_cancel",
					StartedAt: &histStart,
					End:       &billing.DeclaredEnd{At: futureEnd, EndReason: billing.EndReasonUser},
					History:   []billing.DeclaredAccessWindow{{StartsAt: histStart, EndsAt: asOf}},
				},
				{
					SourceID: "sub-live", Customer: custLive, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_live_asof",
					StartedAt: &histStart,
					End:       &billing.DeclaredEnd{At: futureEnd, EndReason: billing.EndReasonUser},
					History:   []billing.DeclaredAccessWindow{{StartsAt: histStart, EndsAt: asOf}},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Empty(t, res2.Blocked, "%+v", res2.Reasons)
	require.NotContains(t, res2.Reasons, "sub-future-cancel")

	var liveNowStatus string
	var liveNowCAPE bool
	var liveNowPeriodEnd, liveNowEndedAt *time.Time
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT status, cancel_at_period_end, current_period_ends_at, ended_at
		 FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND rail_subscription_id = 'sched_live_asof'`,
		mid.UUID()).Scan(&liveNowStatus, &liveNowCAPE, &liveNowPeriodEnd, &liveNowEndedAt))
	require.Equal(t, "active", liveNowStatus)
	require.True(t, liveNowCAPE)
	require.NotNil(t, liveNowPeriodEnd)
	require.True(t, liveNowPeriodEnd.Equal(futureEnd))
	require.Nil(t, liveNowEndedAt)
}

func TestImportExpiredHistorySkipsProvisionalGrace(t *testing.T) {
	database, schema := testImportPostgres(t, "imp_expired_hist")
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	asOf := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	oldStart := time.Date(2026, 8, 30, 0, 0, 0, 0, time.UTC)
	oldEnd := time.Date(2026, 10, 29, 0, 0, 0, 0, time.UTC)
	recentStart := time.Date(2026, 6, 4, 0, 0, 0, 0, time.UTC)
	recentEnd := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	liveStart := asOf.Add(-30 * 24 * time.Hour)

	mid := billing.MerchantID(uuid.New())
	_, _, _, _, _, _, priceA1Pub, _, _ := testImportCatalog(t, database, schema, mid, now)
	reg := rails.NewRegistry(nmi.New(nmi.Deps{DB: database}))

	custExpired := billing.CustomerID(uuid.New())
	custLapsed := billing.CustomerID(uuid.New())
	custLiveHist := billing.CustomerID(uuid.New())
	custNoHist := billing.CustomerID(uuid.New())

	book := billingimport.DeclaredBilling{
		AsOf:       asOf,
		DefaultPSP: billing.PSPRef{Key: "nmi-main"},
		Customers: []billing.DeclaredCustomer{
			{Customer: custExpired},
			{Customer: custLapsed},
			{Customer: custLiveHist},
			{Customer: custNoHist},
		},
		Subscriptions: []billing.DeclaredSubscription{
			{
				SourceID: "sub-expired-hist", Customer: custExpired, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_expired_hist",
				StartedAt: &oldStart,
				History:   []billing.DeclaredAccessWindow{{StartsAt: oldStart, EndsAt: oldEnd}},
			},
			{
				SourceID: "sub-lapsed-4d", Customer: custLapsed, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_lapsed_4d",
				StartedAt: &recentStart,
				History:   []billing.DeclaredAccessWindow{{StartsAt: recentStart, EndsAt: recentEnd}},
			},
			{
				SourceID: "sub-live-hist", Customer: custLiveHist, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_live_hist",
				StartedAt: &liveStart,
				History:   []billing.DeclaredAccessWindow{{StartsAt: liveStart, EndsAt: asOf}},
			},
			{
				SourceID: "sub-no-hist", Customer: custNoHist, Price: priceA1Pub, Rail: billing.RailNMI, RailSubscriptionID: "sched_no_hist",
				StartedAt: &liveStart,
			},
		},
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := clockwork.NewFakeClockAt(now)
	res, err := billingimport.Import(t.Context(), logger, billingimport.Options{
		DB: database, Rails: reg, MerchantID: mid, Clock: clock, Book: book,
	})
	require.NoError(t, err)
	require.Empty(t, res.Blocked, "%+v", res.Reasons)

	ent := entitlements.NewEntitlementService(database, clockwork.NewFakeClockAt(now))
	mctx := merchant.WithID(t.Context(), mid)
	countSource := func(cust billing.CustomerID, sourceType string) int {
		t.Helper()
		rows, _, err := ent.ListProductAccessPage(mctx, entitlements.ProductAccessFilter{
			Customers: []uuid.UUID{cust.UUID()},
		}, nil, 50)
		require.NoError(t, err)
		n := 0
		for _, r := range rows {
			if r.SourceType == sourceType {
				n++
			}
		}
		return n
	}

	require.Equal(t, 1, countSource(custExpired, "book_history"), "expired historical window still lands")
	require.Equal(t, 0, countSource(custExpired, "grace"), "history ending before book.AsOf must not open grace")
	require.Equal(t, 1, countSource(custLapsed, "book_history"), "lapsed historical window still lands")
	require.Equal(t, 0, countSource(custLapsed, "grace"), "history ending 4d before book.AsOf must not open grace")
	require.Equal(t, 1, countSource(custLiveHist, "book_history"))
	require.Equal(t, 1, countSource(custLiveHist, "grace"), "history reaching book.AsOf hands off to grace")
	require.Equal(t, 0, countSource(custNoHist, "book_history"))
	require.Equal(t, 1, countSource(custNoHist, "grace"), "omitted history still fails open with grace")

	// Re-importing the same unread book must also never invent grace for expired-history rows.
	res2, err := billingimport.Import(t.Context(), logger, billingimport.Options{
		DB: database, Rails: reg, MerchantID: mid, Clock: clock, Book: book,
	})
	require.NoError(t, err)
	require.Empty(t, res2.Blocked, "%+v", res2.Reasons)
	require.Equal(t, 0, countSource(custExpired, "grace"))
	require.Equal(t, 0, countSource(custLapsed, "grace"))
	require.Equal(t, 1, countSource(custLiveHist, "grace"))
	require.Equal(t, 1, countSource(custNoHist, "grace"))
}
