//go:build integration

package reconcile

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
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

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

func testReconcilePostgresWithRiver(t *testing.T, prefix string) (*db.DB, string) {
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
	database.SetMerchantConfig(defaultTestMerchantConfig{})
	return database, schema
}

func TestPhase2aHotWindowSettlementAndOutageSafety(t *testing.T) {
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_hotwin")
	ctx := t.Context()
	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)
	bookAsOf := now.Add(-2 * time.Hour)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceMonthlyID := uuid.New()
	priceAnnualID := uuid.New()

	custPaid := uuid.New()
	custDeclined := uuid.New()
	custOverdueDeclined := uuid.New()
	custAnnual := uuid.New()
	custUncharged := uuid.New()
	custUnheld := uuid.New()

	subPaid := uuid.New()
	subDeclined := uuid.New()
	subOverdueDeclined := uuid.New()
	subAnnual := uuid.New()
	subUncharged := uuid.New()
	subUnheld := uuid.New()

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "hot-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-hot",
		})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, billing_interval_months, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $6::uuid, jsonb_build_object('psp_id', ($6::uuid)::text), 10000000, 'USD', 720, NULL, true, $4, $4),
			        ($1, $5, 'annual',  1, 0, 'pro_annual_v1',  $3, 'fixed', false, true, $6::uuid, jsonb_build_object('psp_id', ($6::uuid)::text), 99000000, 'USD', NULL, 12, true, $4, $4)`,
			mid.UUID(), priceMonthlyID, prodID, now, priceAnnualID, pspID)
		require.NoError(t, err)

		for _, c := range []uuid.UUID{custPaid, custDeclined, custOverdueDeclined, custAnnual, custUncharged, custUnheld} {
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), c)
			require.NoError(t, err)
		}

		// Seed 5 Phase-1 deferred live subs (status=active, current_period_ends_at=NULL, provider_read_at=now)
		// plus 1 unheld sub (provider_read_at=NULL, parked in psp_reads with last_read_at=now) that must not block unread checks.
		started := now.Add(-180 * 24 * time.Hour)
		insertSub := func(id, custID, priceID uuid.UUID, ref string, readAt *time.Time) {
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, started_at, provider_read_at, rail, collection_policy, card_subscription, rail_subscription_id, psp_id, provider_access_default_snapshot)
				 VALUES ($1, $2, $3, $4, $5, 'active', $6, $7, 'nmi', 'nmi_schedule', true, $8, $9, true)`,
				mid.UUID(), id, custID, prodID, priceID, started, readAt, ref, pspID)
			require.NoError(t, err)
		}
		insertSub(subPaid, custPaid, priceMonthlyID, "s_paid", &now)
		insertSub(subDeclined, custDeclined, priceMonthlyID, "s_decl", &now)
		insertSub(subOverdueDeclined, custOverdueDeclined, priceMonthlyID, "s_overdue_decl", &now)
		insertSub(subAnnual, custAnnual, priceAnnualID, "s_ann", &now)
		insertSub(subUncharged, custUncharged, priceMonthlyID, "s_uncharged", &now)
		insertSub(subUnheld, custUnheld, priceMonthlyID, "s_unheld", nil)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at, attempts, last_read_at)
			 VALUES ($1, $2, $3, ARRAY['unverified'], $4, 1, $5)`,
			mid.UUID(), subUnheld, pspID, now.Add(time.Hour), now)
		require.NoError(t, err)

		// Accept ProviderTerms (as Phase 1 StreamBootstrap does).
		require.NoError(t, observed.AcceptTerms(ctx, txdb, "nmi_subscription:s_paid", observed.Terms{
			SubscriptionID: subPaid, PriceID: priceMonthlyID, Amount: 10_000_000, Currency: "USD",
			FromDue: now.Add(20 * 24 * time.Hour), Hours: 720,
		}, now))
		require.NoError(t, observed.AcceptTerms(ctx, txdb, "nmi_subscription:s_decl", observed.Terms{
			SubscriptionID: subDeclined, PriceID: priceMonthlyID, Amount: 10_000_000, Currency: "USD",
			FromDue: now.Add(27 * 24 * time.Hour), Hours: 720,
		}, now))
		// H1: Overdue schedule (FromDue <= now) with a hot-window decline must settle directly into dunning.
		require.NoError(t, observed.AcceptTerms(ctx, txdb, "nmi_subscription:s_overdue_decl", observed.Terms{
			SubscriptionID: subOverdueDeclined, PriceID: priceMonthlyID, Amount: 10_000_000, Currency: "USD",
			FromDue: now.Add(-2 * 24 * time.Hour), Hours: 720,
		}, now))
		require.NoError(t, observed.AcceptTerms(ctx, txdb, "nmi_subscription:s_ann", observed.Terms{
			SubscriptionID: subAnnual, PriceID: priceAnnualID, Amount: 99_000_000, Currency: "USD",
			FromDue: now.Add(180 * 24 * time.Hour), Months: 12,
		}, now))
		require.NoError(t, observed.AcceptTerms(ctx, txdb, "nmi_subscription:s_uncharged", observed.Terms{
			SubscriptionID: subUncharged, PriceID: priceMonthlyID, Amount: 10_000_000, Currency: "USD",
			FromDue: now.Add(10 * 24 * time.Hour), Hours: 720,
		}, now))

		// Open initial import stale episode (stale_since = bookAsOf, read_at = NULL, caught_up_at = NULL, failure = NULL).
		require.NoError(t, q.OpenImportedPSPEpisodes(ctx, gen.OpenImportedPSPEpisodesParams{
			MerchantID: mid.UUID(), PspIds: []uuid.UUID{pspID}, AsOf: bookAsOf,
		}))
		return nil
	})
	require.NoError(t, err)

	// Record hot-window payment for subPaid (now - 10d) and hot-window decline for subDeclined (now - 3d)
	// via the same BackfillSubscriptionPayments / recordScheduleAttempts path that StepHistory uses.
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		repo := subscriptions.NewSubscriptionRepo(database)
		paidSub, err := repo.GetByID(ctx, subPaid)
		require.NoError(t, err)
		paidTxns := []RemoteTransaction{{
			TransactionID:  "txn_paid_1",
			SubscriptionID: "s_paid",
			Type:           TransactionTypeSale,
			Success:        true,
			AmountCents:    1000,
			Currency:       "USD",
			OccurredAt:     now.Add(-10 * 24 * time.Hour),
		}}
		_, err = BackfillSubscriptionPayments(ctx, database, paidSub, paidTxns, now, HistoryLookback)
		require.NoError(t, err)

		declSub, err := repo.GetByID(ctx, subDeclined)
		require.NoError(t, err)
		declTxns := []RemoteTransaction{{
			TransactionID:  "txn_decl_1",
			SubscriptionID: "s_decl",
			Type:           TransactionTypeSale,
			Success:        false,
			AmountCents:    1000,
			Currency:       "USD",
			OccurredAt:     now.Add(-3 * 24 * time.Hour),
			DeclineCode:    "200",
			DeclineReason:  "Declined",
		}}
		require.NoError(t, recordScheduleAttempts(payments.ObservedVia(ctx, "pull"), database.Gen(ctx), declSub, declTxns))

		overdueDeclSub, err := repo.GetByID(ctx, subOverdueDeclined)
		require.NoError(t, err)
		overdueDeclTxns := []RemoteTransaction{{
			TransactionID:  "txn_overdue_decl_1",
			SubscriptionID: "s_overdue_decl",
			Type:           TransactionTypeSale,
			Success:        false,
			AmountCents:    1000,
			Currency:       "USD",
			OccurredAt:     now.Add(-2 * 24 * time.Hour),
			DeclineCode:    "200",
			DeclineReason:  "Declined",
		}}
		return recordScheduleAttempts(payments.ObservedVia(ctx, "pull"), database.Gen(ctx), overdueDeclSub, overdueDeclTxns)
	})
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	v := &Verifier{
		DB:    database,
		Clock: clockwork.NewFakeClockAt(now),
		Log:   logger,
	}
	v.init()

	runStep := func(cursor time.Time, at time.Time, wait time.Duration) {
		t.Helper()
		err := database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			if err := database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor, WatermarkAt: cursor,
			}); err != nil {
				return err
			}
			return v.finishHistoryStep(ctx, mid, pspID, ProviderNMI, at, wait)
		})
		require.NoError(t, err)
	}

	// Step 1: cursor only at now - 28d (still inside 60d hot window) -> must NOT settle or clear stale_since yet,
	// and PSPFreshness must expose HistoryKnownFrom = now - 28d.
	stepCursor := now.Add(-28 * 24 * time.Hour)
	runStep(stepCursor, now, time.Second)

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		fresh, rows, err := PSPFreshness(ctx, database.Gen(ctx), mid.UUID(), &pspID, now)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.False(t, fresh[pspID].Current, "stale_since must stay open before hot window is crossed")
		require.NotNil(t, fresh[pspID].HistoryKnownFrom)
		require.True(t, fresh[pspID].HistoryKnownFrom.Equal(stepCursor))
		return nil
	})
	require.NoError(t, err)

	// Step 2: cursor crosses HotHistoryWindow (now - 63d) while Phase 2b continues (wait = 1s).
	stepCursor = now.Add(-63 * 24 * time.Hour)
	runStep(stepCursor, now, time.Second)

	// Verify hot-window settlement outcomes for all 5 deferred subs!
	var paidStatus, declStatus, overdueDeclStatus, annStatus, unchStatus string
	var unchAttempts int32
	var unchLastRead *time.Time
	var paidEnd, annEnd *time.Time
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT status, current_period_ends_at FROM `+schema+`.subscriptions WHERE id = $1`, subPaid).Scan(&paidStatus, &paidEnd))
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT status FROM `+schema+`.subscriptions WHERE id = $1`, subDeclined).Scan(&declStatus))
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT status FROM `+schema+`.subscriptions WHERE id = $1`, subOverdueDeclined).Scan(&overdueDeclStatus))
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT status, current_period_ends_at FROM `+schema+`.subscriptions WHERE id = $1`, subAnnual).Scan(&annStatus, &annEnd))
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT status FROM `+schema+`.subscriptions WHERE id = $1`, subUncharged).Scan(&unchStatus))
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT attempts, last_read_at FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND subscription_id = $2`, mid.UUID(), subUncharged).Scan(&unchAttempts, &unchLastRead))

	require.Equal(t, "active", paidStatus, "paid hot-window monthly sub activates")
	require.NotNil(t, paidEnd)
	require.True(t, paidEnd.Equal(now.Add(20*24*time.Hour)))

	require.Equal(t, "past_due", declStatus, "declined hot-window sub enters dunning, never falsely active")
	require.Equal(t, "past_due", overdueDeclStatus, "H1: overdue schedule with hot-window decline enters dunning instead of dumping to unconfirmed")

	require.Equal(t, "active", annStatus, "annual sub whose cycle start has not been covered by history stays active without premature period confirmation")
	require.Nil(t, annEnd, "annual sub with cycleStart before history cursor must not be assumed paid before history covers cycleStart")

	require.Equal(t, "active", unchStatus, "short-cycle sub with zero hot-window charges must stay parked for verification")
	require.Equal(t, int32(1), unchAttempts)
	require.NotNil(t, unchLastRead)

	// H1: Because past_due/unconfirmed rows remain in ListCatchUpSubscriptions,
	// tryCompleteHotWindowCatchUp must NOT prematurely clear stale_since and
	// MUST hand off that remainder by queueing CatchUpArgs.
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		fresh, rows, err := PSPFreshness(ctx, database.Gen(ctx), mid.UUID(), &pspID, now)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.False(t, fresh[pspID].Current, "H1: stale_since must stay open while past_due/unconfirmed catch-up rows remain")
		require.NotNil(t, rows[0].StaleSince)
		require.NotNil(t, fresh[pspID].HistoryKnownFrom)
		require.True(t, fresh[pspID].HistoryKnownFrom.Equal(stepCursor))
		return nil
	})
	require.NoError(t, err)
	var catchUpJobs int
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.river_job WHERE kind = $1`, KindPSPCatchUp).Scan(&catchUpJobs))
	require.Equal(t, 1, catchUpJobs, "H1: tryCompleteHotWindowCatchUp must queue CatchUpArgs for remaining catch-up rows")

	// Once those remaining catch-up rows are resolved (e.g. ended), the next
	// hot-window step sees zero ListCatchUpSubscriptions and completes catch-up!
	_, err = database.DataPool().Exec(ctx,
		`UPDATE `+schema+`.subscriptions SET status = 'ended', end_reason = 'user', ended_at = $2, provider_read_at = COALESCE(provider_read_at, $2)
		 WHERE merchant_id = $1 AND id = ANY($3::uuid[])`,
		mid.UUID(), now, []uuid.UUID{subDeclined, subOverdueDeclined, subAnnual, subUncharged, subUnheld})
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`DELETE FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND subscription_id = ANY($2::uuid[])`,
		mid.UUID(), []uuid.UUID{subDeclined, subOverdueDeclined, subAnnual, subUncharged, subUnheld})
	require.NoError(t, err)
	runStep(stepCursor, now, time.Second)

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		fresh, rows, err := PSPFreshness(ctx, database.Gen(ctx), mid.UUID(), &pspID, now)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.True(t, fresh[pspID].Current, "CompletePSPCatchUp must clear stale_since once hot window is crossed and no catch-up remainder exists")
		require.Nil(t, rows[0].StaleSince)
		require.NotNil(t, rows[0].CaughtUpAt)
		require.NotNil(t, fresh[pspID].HistoryKnownFrom)
		require.True(t, fresh[pspID].HistoryKnownFrom.Equal(stepCursor))
		return nil
	})
	require.NoError(t, err)

	// Step 3 (Outage safety): simulate a genuine live outage DURING Phase 2b backfill!
	outageAt := now.Add(10 * time.Minute)
	v.Clock = clockwork.NewFakeClockAt(outageAt)
	require.NoError(t, RecordPSPRead(mctx, database, mid.UUID(), pspID, outageAt, ErrProviderUnread))

	// Phase 2b continues walking backward to now - 120d: MUST NEVER clear stale_since on a genuine outage!
	stepCursor = now.Add(-120 * 24 * time.Hour)
	runStep(stepCursor, outageAt, time.Second)

	// Even if the transient failure clears (e.g. a single read succeeded) while stale_since stays open,
	// CaughtUpAt != nil guarantees Phase 2b still refuses to close the live outage episode.
	require.NoError(t, RecordPSPReadProgress(mctx, database, mid.UUID(), pspID, outageAt.Add(time.Minute)))
	stepCursor = now.Add(-150 * 24 * time.Hour)
	runStep(stepCursor, outageAt.Add(time.Minute), time.Second)

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		fresh, rows, err := PSPFreshness(ctx, database.Gen(ctx), mid.UUID(), &pspID, outageAt.Add(2*time.Minute))
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.False(t, fresh[pspID].Current, "Phase 2b must NEVER clear stale_since during a genuine live outage")
		require.NotNil(t, rows[0].StaleSince)
		require.True(t, rows[0].StaleSince.Equal(outageAt))
		require.NotNil(t, fresh[pspID].HistoryKnownFrom)
		require.True(t, fresh[pspID].HistoryKnownFrom.Equal(stepCursor))
		return nil
	})
	require.NoError(t, err)

	// B2: When an already-live PSP (!isInitialImportStaleEpisode) has an open
	// stale episode and deferred rows just settled (hadDeferred=true),
	// tryCompleteHotWindowCatchUp must queue CatchUpArgs instead of stranding stale_since.
	_, err = database.DataPool().Exec(ctx, `DELETE FROM `+schema+`.river_job WHERE kind = $1`, KindPSPCatchUp)
	require.NoError(t, err)
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return v.tryCompleteHotWindowCatchUp(ctx, mid, pspID, ProviderNMI, outageAt.Add(3*time.Minute), true)
	})
	require.NoError(t, err)
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.river_job WHERE kind = $1`, KindPSPCatchUp).Scan(&catchUpJobs))
	require.Equal(t, 1, catchUpJobs, "B2: already-live stale PSP with settled deferred rows must queue CatchUpArgs")
}

func TestInitialImportDeferGateAndUnsettledFilter(t *testing.T) {
	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)
	stale := now.Add(-time.Hour)
	past := now.Add(-2 * time.Hour)
	beforeHot := now.Add(-30 * 24 * time.Hour)
	pastHot := now.Add(-63 * 24 * time.Hour)

	// H3: Only a fresh initial import with no prior reads, pulls, webhooks, catch-ups, or failures qualifies.
	pure := gen.ListPSPFreshnessRow{StaleSince: &stale}
	require.True(t, isInitialImportStaleEpisode(pure))
	require.False(t, historyCrossedHotWindow(pure, now))

	withPull := pure
	withPull.LastPullAt = &past
	require.False(t, isInitialImportStaleEpisode(withPull), "H3: pull-only live PSP must not match initial import episode")

	withWebhook := pure
	withWebhook.LastWebhookAt = &past
	require.False(t, isInitialImportStaleEpisode(withWebhook), "H3: webhook-active live PSP must not match initial import episode")

	withCaughtUp := pure
	withCaughtUp.CaughtUpAt = &past
	require.False(t, isInitialImportStaleEpisode(withCaughtUp))

	// B2: History cursor crossing HotHistoryWindow closes the Phase-1 defer gate.
	withinHot := pure
	withinHot.HistoryKnownFrom = &beforeHot
	require.False(t, historyCrossedHotWindow(withinHot, now))
	crossedHot := pure
	crossedHot.HistoryKnownFrom = &pastHot
	require.True(t, historyCrossedHotWindow(crossedHot, now))

	// M3: ListHotWindowUnsettledByIDs selects ONLY Phase-1 deferred rows (provider_read_at IS NOT NULL, awaiting_provider).
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_m3")
	ctx := t.Context()
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	custID := uuid.New()
	subDeferred := uuid.New()
	subCheckout := uuid.New()
	subUnconfirmed := uuid.New()

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "m3-"+uuid.NewString()[:8])
	require.NoError(t, err)
	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-m3"})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		insertSub := func(id uuid.UUID, ref string, readAt *time.Time) {
			started := now.Add(-30 * 24 * time.Hour)
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, status, started_at, provider_read_at, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, 'active', $5, $6, 'nmi', 'nmi_schedule', true, $7, $8)`,
				mid.UUID(), id, custID, prodID, started, readAt, ref, pspID)
			require.NoError(t, err)
		}
		insertSub(subDeferred, "s_def", &now)
		insertSub(subCheckout, "s_chk", nil)
		insertSub(subUnconfirmed, "s_unc", &now)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at, attempts, last_read_at)
			 VALUES ($1, $2, $3, ARRAY['unverified'], $4, 1, $5)`,
			mid.UUID(), subUnconfirmed, pspID, now.Add(time.Hour), now)
		require.NoError(t, err)

		got, err := q.ListHotWindowUnsettledByIDs(ctx, gen.ListHotWindowUnsettledByIDsParams{
			MerchantID: mid.UUID(), PspID: pspID, Ids: []uuid.UUID{subDeferred, subCheckout, subUnconfirmed},
		})
		require.NoError(t, err)
		require.Equal(t, []uuid.UUID{subDeferred}, got, "M3: only Phase-1 deferred rows are skipped during Phase 2a verify runs")
		return nil
	})
	require.NoError(t, err)
}

func TestRecordScheduleAttemptsCycleAnchorUnverified(t *testing.T) {
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_m4")
	ctx := t.Context()
	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()
	subID := uuid.New()
	nextDue := now.Add(20 * 24 * time.Hour)
	expectedCycleDue := nextDue.Add(-720 * time.Hour) // now - 10d

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "m4-"+uuid.NewString()[:8])
	require.NoError(t, err)
	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-m4"})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		started := now.Add(-60 * 24 * time.Hour)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, started_at, provider_read_at, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
			 VALUES ($1, $2, $3, $4, $5, 'active', $6, $7, 'nmi', 'nmi_schedule', true, 's_retry', $8)`,
			mid.UUID(), subID, custID, prodID, priceID, started, now, pspID)
		require.NoError(t, err)
		return observed.AcceptTerms(ctx, txdb, "nmi_subscription:s_retry", observed.Terms{
			SubscriptionID: subID, PriceID: priceID, Amount: 10_000_000, Currency: "USD",
			FromDue: nextDue, Hours: 720,
		}, now)
	})
	require.NoError(t, err)

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
		require.NoError(t, err)
		require.Nil(t, sub.CurrentPeriodEndsAt)
		txns := []RemoteTransaction{
			{TransactionID: "retry_1", SubscriptionID: "s_retry", Type: TransactionTypeSale, Success: false, AmountCents: 1000, Currency: "USD", OccurredAt: expectedCycleDue.Add(2 * time.Hour), DeclineCode: "200", DeclineReason: "Declined"},
			{TransactionID: "retry_2", SubscriptionID: "s_retry", Type: TransactionTypeSale, Success: false, AmountCents: 1000, Currency: "USD", OccurredAt: expectedCycleDue.Add(3 * 24 * time.Hour), DeclineCode: "200", DeclineReason: "Declined"},
			{TransactionID: "retry_3", SubscriptionID: "s_retry", Type: TransactionTypeSale, Success: false, AmountCents: 1000, Currency: "USD", OccurredAt: expectedCycleDue.Add(7 * 24 * time.Hour), DeclineCode: "200", DeclineReason: "Declined"},
		}
		return recordScheduleAttempts(payments.ObservedVia(ctx, "pull"), database.Gen(ctx), sub, txns)
	})
	require.NoError(t, err)

	rows, err := database.DataPool().Query(ctx,
		`SELECT renewal_due_at FROM `+schema+`.payment_attempts WHERE merchant_id = $1 AND subscription_id = $2 ORDER BY attempted_at`,
		mid.UUID(), subID)
	require.NoError(t, err)
	defer rows.Close()
	var dues []time.Time
	for rows.Next() {
		var d time.Time
		require.NoError(t, rows.Scan(&d))
		dues = append(dues, d.UTC())
	}
	require.Len(t, dues, 3)
	for i, d := range dues {
		require.True(t, d.Equal(expectedCycleDue), "M4: retry %d renewal_due_at=%s must anchor to cycle due %s", i+1, d, expectedCycleDue)
	}
}

func TestAdoptPaymentMethodFillMissingOnlyTOCTOU(t *testing.T) {
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_m5")
	ctx := t.Context()
	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	custID := uuid.New()
	pmID := uuid.New()
	brand := "visa"
	last4 := "4242"

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "m5-"+uuid.NewString()[:8])
	require.NoError(t, err)
	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-m5"})
		require.NoError(t, err)
		require.NoError(t, q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}))
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: mid.UUID(), CustomerID: custID, Rail: string(models.RailNMI),
			RailCustomerRef: "v_m5", RailMethodRef: "b_m5", PspID: &pspID,
			CardBrand: &brand, CardLast4: &last4, CreatedAt: now, UpdatedAt: now,
		})
		return err
	})
	require.NoError(t, err)

	w := &PGLocalWriter{DB: database, Now: func() time.Time { return now }}
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		// M5: Concurrent card update already populated brand=visa, last4=4242 while exp is missing.
		// FillMissingOnly=true must fill exp ONLY and never overwrite brand or last4.
		changed, err := w.AdoptPaymentMethod(ctx, AdoptPaymentMethodAction{
			PaymentMethodID: pmID,
			Card:            models.Card{Brand: "mastercard", Last4: "9999", ExpMonth: 12, ExpYear: 2029},
			FillMissingOnly: true,
		})
		require.NoError(t, err)
		require.True(t, changed)

		// Second call when all fields are now populated must be a complete no-op.
		changed2, err := w.AdoptPaymentMethod(ctx, AdoptPaymentMethodAction{
			PaymentMethodID: pmID,
			Card:            models.Card{Brand: "amex", Last4: "0001", ExpMonth: 1, ExpYear: 2030},
			FillMissingOnly: true,
		})
		require.NoError(t, err)
		require.False(t, changed2, "M5: FillMissingOnly must be a no-op once all fields are present")
		return nil
	})
	require.NoError(t, err)

	var gotBrand, gotLast4 *string
	var gotMonth, gotYear *int16
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT card_brand, card_last4, card_exp_month, card_exp_year FROM `+schema+`.payment_methods WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), pmID).Scan(&gotBrand, &gotLast4, &gotMonth, &gotYear))
	require.Equal(t, "visa", models.DerefStr(gotBrand), "M5: existing card_brand must not be overwritten")
	require.Equal(t, "4242", models.DerefStr(gotLast4), "M5: existing card_last4 must not be overwritten")
	require.NotNil(t, gotMonth)
	require.Equal(t, int16(12), *gotMonth)
	require.NotNil(t, gotYear)
	require.Equal(t, int16(2029), *gotYear)
}

func TestSettlePSPReadFillsMissingBilledCardDetails(t *testing.T) {
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_billed_card")
	ctx := t.Context()
	now := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()

	pmBlank := uuid.New()
	pmPopulated := uuid.New()
	pmPartial := uuid.New()
	pmClosed := uuid.New()

	subBlank := uuid.New()
	subPopulated := uuid.New()
	subPartial := uuid.New()
	subClosed := uuid.New()

	existingBrand := "visa"
	existingLast4 := "1111"
	existingExpMonth := int16(6)
	existingExpYear := int16(2028)

	_, err := database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "bc-"+uuid.NewString()[:8])
	require.NoError(t, err)
	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-bc"}); err != nil {
			return err
		}
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, kind, currency, amount, billing_interval_hours, archived, revision, public_id, edits, provider_owned, provider_psp_id, provider_snapshot, provider_access_default) VALUES ($1, $2, $3, 'pro-30d', 'fixed', 'USD', 20000000, 720, false, 1, 'prc_bc_1', 0, true, $4::uuid, jsonb_build_object('psp_id', ($4::uuid)::text, 'plan_id', 'gold'), true)`, mid.UUID(), priceID, prodID, pspID); err != nil {
			return err
		}
		for _, pm := range []gen.CreatePaymentMethodParams{
			{ID: pmBlank, MerchantID: mid.UUID(), CustomerID: custID, Rail: string(models.RailNMI), RailCustomerRef: "v_blank", RailMethodRef: "b_blank", PspID: &pspID, CreatedAt: now, UpdatedAt: now},
			{ID: pmPopulated, MerchantID: mid.UUID(), CustomerID: custID, Rail: string(models.RailNMI), RailCustomerRef: "v_pop", RailMethodRef: "b_pop", PspID: &pspID, CardBrand: &existingBrand, CardLast4: &existingLast4, CardExpMonth: &existingExpMonth, CardExpYear: &existingExpYear, CreatedAt: now, UpdatedAt: now},
			{ID: pmPartial, MerchantID: mid.UUID(), CustomerID: custID, Rail: string(models.RailNMI), RailCustomerRef: "v_part", RailMethodRef: "b_part", PspID: &pspID, CardBrand: &existingBrand, CreatedAt: now, UpdatedAt: now},
			{ID: pmClosed, MerchantID: mid.UUID(), CustomerID: custID, Rail: string(models.RailNMI), RailCustomerRef: "v_closed", RailMethodRef: "b_closed", PspID: &pspID, CreatedAt: now, UpdatedAt: now},
		} {
			if _, err := q.CreatePaymentMethod(ctx, pm); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE `+schema+`.payment_methods SET status = $3 WHERE merchant_id = $1 AND id = $2`, mid.UUID(), pmClosed, payments.CardStatusClosed); err != nil {
			return err
		}
		for _, s := range []struct {
			id  uuid.UUID
			ref string
		}{
			{subBlank, "sched_blank"},
			{subPopulated, "sched_pop"},
			{subPartial, "sched_part"},
			{subClosed, "sched_closed"},
		} {
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				rail_subscription_id, status, started_at, current_period_ends_at, provider_access_default_snapshot, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, $7, 'active', $8, $9, true, $8, $8)`,
				mid.UUID(), s.id, custID, prodID, priceID, pspID, s.ref, now.Add(-24*time.Hour), now.Add(29*24*time.Hour)); err != nil {
				return err
			}
		}
		return nil
	}))

	settle := func(subID uuid.UUID, billed PSPBilledCard) {
		t.Helper()
		require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			loaded, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
			if err != nil {
				return err
			}
			_, err = settlePSPRead(ctx, database, nil, loaded, &PSPRead{Billed: &billed}, now)
			return err
		}))
	}

	type pmRow struct {
		brand      *string
		last4      *string
		expMonth   *int16
		expYear    *int16
		status     string
		syncStatus string
		version    int32
	}
	loadPM := func(pmID uuid.UUID) pmRow {
		t.Helper()
		var r pmRow
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT card_brand, card_last4, card_exp_month, card_exp_year, status, sync_status, version FROM `+schema+`.payment_methods WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), pmID).Scan(&r.brand, &r.last4, &r.expMonth, &r.expYear, &r.status, &r.syncStatus, &r.version))
		return r
	}
	loadSubPM := func(subID uuid.UUID) *uuid.UUID {
		t.Helper()
		var pmID *uuid.UUID
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subID).Scan(&pmID))
		return pmID
	}

	// 1. Existing method without details -> details filled via provider_read card version.
	settle(subBlank, PSPBilledCard{
		CustomerRef: "v_blank",
		MethodRef:   "b_blank",
		Card:        models.Card{Brand: "visa", Last4: "4242", ExpMonth: 12, ExpYear: 2029},
	})
	require.Equal(t, &pmBlank, loadSubPM(subBlank))
	gotBlank := loadPM(pmBlank)
	require.Equal(t, "visa", models.DerefStr(gotBlank.brand))
	require.Equal(t, "4242", models.DerefStr(gotBlank.last4))
	require.NotNil(t, gotBlank.expMonth)
	require.Equal(t, int16(12), *gotBlank.expMonth)
	require.NotNil(t, gotBlank.expYear)
	require.Equal(t, int16(2029), *gotBlank.expYear)
	require.Equal(t, models.SyncStatusVerified, models.NormalizeSyncStatus(gotBlank.syncStatus))
	require.Equal(t, int32(1), gotBlank.version)

	// 2. Existing method with details -> unchanged (never overwritten, no version bump).
	settle(subPopulated, PSPBilledCard{
		CustomerRef: "v_pop",
		MethodRef:   "b_pop",
		Card:        models.Card{Brand: "mastercard", Last4: "9999", ExpMonth: 1, ExpYear: 2030},
	})
	require.Equal(t, &pmPopulated, loadSubPM(subPopulated))
	gotPop := loadPM(pmPopulated)
	require.Equal(t, "visa", models.DerefStr(gotPop.brand))
	require.Equal(t, "1111", models.DerefStr(gotPop.last4))
	require.NotNil(t, gotPop.expMonth)
	require.Equal(t, int16(6), *gotPop.expMonth)
	require.NotNil(t, gotPop.expYear)
	require.Equal(t, int16(2028), *gotPop.expYear)
	require.Equal(t, int32(0), gotPop.version)

	// 3. Existing method with partial details -> only missing fields filled.
	settle(subPartial, PSPBilledCard{
		CustomerRef: "v_part",
		MethodRef:   "b_part",
		Card:        models.Card{Brand: "mastercard", Last4: "7777", ExpMonth: 5, ExpYear: 2031},
	})
	require.Equal(t, &pmPartial, loadSubPM(subPartial))
	gotPartial := loadPM(pmPartial)
	require.Equal(t, "visa", models.DerefStr(gotPartial.brand))
	require.Equal(t, "7777", models.DerefStr(gotPartial.last4))
	require.NotNil(t, gotPartial.expMonth)
	require.Equal(t, int16(5), *gotPartial.expMonth)
	require.NotNil(t, gotPartial.expYear)
	require.Equal(t, int16(2031), *gotPartial.expYear)
	require.Equal(t, int32(1), gotPartial.version)

	// 4. Status-final method -> keeps final status and version, adopts missing last4/exp in place.
	settle(subClosed, PSPBilledCard{
		CustomerRef: "v_closed",
		MethodRef:   "b_closed",
		Card:        models.Card{Brand: "visa", Last4: "3333", ExpMonth: 8, ExpYear: 2029},
	})
	require.Equal(t, &pmClosed, loadSubPM(subClosed))
	gotClosed := loadPM(pmClosed)
	require.Equal(t, payments.CardStatusClosed, gotClosed.status)
	require.Equal(t, int32(0), gotClosed.version)
	require.Equal(t, "3333", models.DerefStr(gotClosed.last4))
	require.NotNil(t, gotClosed.expMonth)
	require.Equal(t, int16(8), *gotClosed.expMonth)
	require.NotNil(t, gotClosed.expYear)
	require.Equal(t, int16(2029), *gotClosed.expYear)
	require.Equal(t, models.SyncStatusVerified, models.NormalizeSyncStatus(gotClosed.syncStatus))
}

func TestBackfillRecordsScheduleAttemptsHistoricalRenewalsAndRecovery(t *testing.T) {
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_hist_att")
	ctx := t.Context()
	now := time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	custRenewed := uuid.New()
	custRecovered := uuid.New()
	custInitialOnly := uuid.New()
	subRenewed := uuid.New()
	subRecovered := uuid.New()
	subInitialOnly := uuid.New()

	nextDue := now.Add(20 * 24 * time.Hour)
	cycle1 := nextDue.Add(-720 * time.Hour)     // now - 10d (Phase 2a)
	cycle2 := nextDue.Add(-2 * 720 * time.Hour) // now - 40d (Phase 2a)
	cycle3 := nextDue.Add(-3 * 720 * time.Hour) // now - 70d (Phase 2b, post-settlement)

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "histatt-"+uuid.NewString()[:8])
	require.NoError(t, err)
	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-histatt"})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID)
		require.NoError(t, err)
		for _, c := range []uuid.UUID{custRenewed, custRecovered, custInitialOnly} {
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), c)
			require.NoError(t, err)
		}
		insertSub := func(id, custID uuid.UUID, ref string, started time.Time) {
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, started_at, provider_read_at, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, $5, 'active', $6, $7, 'nmi', 'nmi_schedule', true, $8, $9)`,
				mid.UUID(), id, custID, prodID, priceID, started, now, ref, pspID)
			require.NoError(t, err)
			require.NoError(t, observed.AcceptTerms(ctx, txdb, "nmi_subscription:"+ref, observed.Terms{
				SubscriptionID: id, PriceID: priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: nextDue, Hours: 720,
			}, now))
		}
		insertSub(subRenewed, custRenewed, "s_hist_ren", now.Add(-180*24*time.Hour))
		insertSub(subRecovered, custRecovered, "s_hist_rec", now.Add(-180*24*time.Hour))
		insertSub(subInitialOnly, custInitialOnly, "s_hist_init", cycle1)
		return nil
	})
	require.NoError(t, err)

	// BackfillSubscriptionPayments alone records the schedule's payment_attempts.
	runHistoryBatch := func(subID uuid.UUID, txns []RemoteTransaction) {
		t.Helper()
		err := database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
			require.NoError(t, err)
			_, err = BackfillSubscriptionPayments(ctx, database, sub, txns, now, HistoryLookback)
			return err
		})
		require.NoError(t, err)
	}

	// Phase 2a (unverified, current_period_ends_at IS NULL):
	// 1) subRenewed has two approved renewals in the hot window.
	runHistoryBatch(subRenewed, []RemoteTransaction{
		{TransactionID: "ren_c1", SubscriptionID: "s_hist_ren", Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: cycle1},
		{TransactionID: "ren_c2", SubscriptionID: "s_hist_ren", Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: cycle2},
	})
	// 2) subRecovered declined at cycle1 then succeeded 2 days later on retry.
	runHistoryBatch(subRecovered, []RemoteTransaction{
		{TransactionID: "rec_decl", SubscriptionID: "s_hist_rec", Type: TransactionTypeSale, Success: false, AmountCents: 1000, Currency: "USD", OccurredAt: cycle1.Add(time.Hour), DeclineCode: "200", DeclineReason: "Declined"},
		{TransactionID: "rec_ok", SubscriptionID: "s_hist_rec", Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: cycle1.Add(48 * time.Hour)},
	})
	// 3) subInitialOnly had ONLY its initial signup charge on started_at's day.
	runHistoryBatch(subInitialOnly, []RemoteTransaction{
		{TransactionID: "init_only", SubscriptionID: "s_hist_init", Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: cycle1},
	})

	// Simulate Phase 2a settlement (subRenewed now verified with current_period_ends_at = nextDue),
	// then Phase 2b pulls an older historical renewal at cycle3 (before cutoff).
	_, err = database.DataPool().Exec(ctx,
		`UPDATE `+schema+`.subscriptions SET current_period_starts_at = $3, current_period_ends_at = $4
		 WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), subRenewed, cycle1, nextDue)
	require.NoError(t, err)
	runHistoryBatch(subRenewed, []RemoteTransaction{
		{TransactionID: "ren_c3", SubscriptionID: "s_hist_ren", Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: cycle3},
	})
	// Replay of ren_c1 (like ReadTransactionsWindow) must be idempotent.
	runHistoryBatch(subRenewed, []RemoteTransaction{
		{TransactionID: "ren_c1", SubscriptionID: "s_hist_ren", Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: cycle1},
	})

	// Verify subInitialOnly has ZERO rebill attempts (initial signup is never a rebill)
	// and records exactly one kind='initial' new-card attempt with renewal_due_at IS NULL.
	var initRebillAttempts int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM `+schema+`.payment_attempts
		 WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'rebill'`,
		mid.UUID(), subInitialOnly).Scan(&initRebillAttempts))
	require.Zero(t, initRebillAttempts, "initial signup charge must never become a synthetic rebill attempt")

	var initAttempts int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM `+schema+`.payment_attempts
		 WHERE merchant_id = $1 AND subscription_id = $2
		   AND kind = 'initial' AND card_entry = 'new' AND outcome = 'approved'
		   AND renewal_due_at IS NULL AND invoice_id IS NOT NULL AND payment_id IS NOT NULL`,
		mid.UUID(), subInitialOnly).Scan(&initAttempts))
	require.Equal(t, 1, initAttempts, "initial signup charge must record a kind='initial' payment attempt")

	// Verify subRenewed has 3 approved rebill attempts across Phase 2a + Phase 2b with invoice_id & payment_id linked.
	var renApproved int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM `+schema+`.payment_attempts
		 WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'rebill' AND outcome = 'approved'
		   AND invoice_id IS NOT NULL AND payment_id IS NOT NULL`,
		mid.UUID(), subRenewed).Scan(&renApproved))
	require.Equal(t, 3, renApproved, "all 3 historical renewals across Phase 2a and Phase 2b must record approved attempts")

	// Verify subRecovered's decline and retry share the exact same renewal_due_at and resolve as collected (recovered).
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		renewals, err := database.Gen(ctx).ListRenewals(ctx, gen.ListRenewalsParams{
			MerchantID:            mid.UUID(),
			SubscriptionIds:       []uuid.UUID{subRecovered},
			Now:                   now,
			EngineDeadlineSeconds: 3600,
			SolanaDeadlineSeconds: 3600,
			RowLimit:              10,
		})
		require.NoError(t, err)
		require.Len(t, renewals, 1, "decline and approved retry must collapse onto one renewal cycle")
		require.True(t, renewals[0].DueAt.Equal(cycle1))
		require.Equal(t, "declined", renewals[0].FirstOutcome)
		require.Equal(t, "collected", renewals[0].Outcome)
		require.Equal(t, "late_provider_charge", renewals[0].RecoveredBy)
		return nil
	})
	require.NoError(t, err)
}

func TestBackfillPaymentCardsRefundsAndEndedSubAttempts(t *testing.T) {
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_backfill")
	ctx := t.Context()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custEnded := uuid.New()
	custOneOff := uuid.New()
	subEnded := uuid.New()

	started := now.Add(-60 * 24 * time.Hour)
	ren1 := started.Add(720 * time.Hour)

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "backfill-"+uuid.NewString()[:8])
	require.NoError(t, err)
	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-backfill"})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 23000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID)
		require.NoError(t, err)
		for _, c := range []uuid.UUID{custEnded, custOneOff} {
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), c)
			require.NoError(t, err)
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, end_reason, canceled_at, started_at, ended_at, provider_read_at, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
			 VALUES ($1, $2, $3, $4, $5, 'ended', 'user', $7, $6, $7, $8, 'nmi', 'nmi_schedule', true, 's_ended_hist', $9)`,
			mid.UUID(), subEnded, custEnded, prodID, priceID, started, ren1.Add(5*24*time.Hour), now, pspID)
		return err
	})
	require.NoError(t, err)

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subEnded)
		require.NoError(t, err)
		require.Nil(t, sub.CurrentPeriodEndsAt)

		txns := []RemoteTransaction{
			{
				TransactionID: "ended_init_1", SubscriptionID: "s_ended_hist",
				Type: TransactionTypeSale, Success: true, AmountCents: 2300, Currency: "USD", OccurredAt: started,
				Answer: decline.Evidence{CardBrand: "VISA", CardLast4: "4242", AVS: "Y", CVV: "M"},
			},
			{
				TransactionID: "ended_ren_decl", SubscriptionID: "s_ended_hist",
				Type: TransactionTypeSale, Success: false, AmountCents: 2300, Currency: "USD", OccurredAt: ren1.Add(time.Hour),
				DeclineCode: "200", DeclineReason: "Insufficient Funds",
				Answer: decline.Evidence{CardBrand: "Visa", CardLast4: "4242", Code: "200", Text: "Insufficient Funds"},
			},
			{
				TransactionID: "ended_ren_ok", SubscriptionID: "s_ended_hist",
				Type: TransactionTypeSale, Success: true, AmountCents: 2300, Currency: "USD", OccurredAt: ren1.Add(48 * time.Hour),
				Answer: decline.Evidence{CardBrand: "Mastercard", CardLast4: "8888"},
			},
			// Separate NMI refund linked via OriginalTransactionID with negative amount.
			{
				TransactionID: "ended_ref_1", OriginalTransactionID: "ended_ren_ok", SubscriptionID: "s_ended_hist",
				Type: TransactionTypeRefund, Success: true, AmountCents: -2300, Currency: "USD", OccurredAt: ren1.Add(72 * time.Hour),
			},
			// Inline refund on initial sale (same TransactionID as sale).
			{
				TransactionID: "ended_init_1", OriginalTransactionID: "ended_init_1", SubscriptionID: "s_ended_hist",
				Type: TransactionTypeRefund, Success: true, AmountCents: -1000, Currency: "USD", OccurredAt: started.Add(24 * time.Hour),
			},
			// Unmatchable refund referencing an absent transaction must still emit pull.reversal.unlinked.
			{
				TransactionID: "ended_ref_unlinked", OriginalTransactionID: "missing_sale_999", SubscriptionID: "s_ended_hist",
				Type: TransactionTypeRefund, Success: true, AmountCents: -2300, Currency: "USD", OccurredAt: ren1.Add(96 * time.Hour),
			},
			// Failed refund attempt must neither record a payment nor raise pull.reversal.unlinked.
			{
				TransactionID: "ended_ref_failed", OriginalTransactionID: "ended_ren_ok", SubscriptionID: "s_ended_hist",
				Type: TransactionTypeRefund, Success: false, AmountCents: -2300, Currency: "USD", OccurredAt: ren1.Add(97 * time.Hour),
			},
		}
		inserted, err := BackfillSubscriptionPayments(ctx, database, sub, txns, now, HistoryLookback)
		require.NoError(t, err)
		require.Equal(t, 4, inserted, "expected 2 charges + 2 linked refunds inserted")

		// Idempotent replay inserts 0 new rows.
		replayed, err := BackfillSubscriptionPayments(ctx, database, sub, txns, now, HistoryLookback)
		require.NoError(t, err)
		require.Zero(t, replayed)

		require.NoError(t, recordScheduleAttempts(payments.ObservedVia(ctx, "pull"), database.Gen(ctx), sub, txns))

		// One-off customer payment also stamps card_brand/card_last4 and records an initial attempt.
		oneOff := &RemoteTransaction{
			TransactionID: "oneoff_sale_1", Type: TransactionTypeSale, Success: true,
			AmountCents: 1500, Currency: "USD", OccurredAt: now.Add(-2 * 24 * time.Hour),
			Answer: decline.Evidence{CardBrand: "Amex", CardLast4: "0005", AVS: "Y", CVV: "M"},
		}
		return RecordCustomerPayment(ctx, database, mid.UUID(), pspID, custOneOff, oneOff.TransactionID, oneOff, nil, now)
	})
	require.NoError(t, err)

	// 1. Verify card_brand & card_last4 on billing.payments (charges + inherited on refunds + one-off).
	checkCard := func(txnID, wantBrand, wantLast4 string) {
		t.Helper()
		var brand, last4 *string
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT card_brand, card_last4 FROM `+schema+`.payments WHERE merchant_id = $1 AND transaction_id = $2`,
			mid.UUID(), txnID).Scan(&brand, &last4))
		require.Equal(t, wantBrand, models.DerefStr(brand), "transaction %s card_brand", txnID)
		require.Equal(t, wantLast4, models.DerefStr(last4), "transaction %s card_last4", txnID)
	}
	checkCard("ended_init_1", "visa", "4242")
	checkCard("ended_ren_ok", "mastercard", "8888")
	checkCard("ended_ref_1", "mastercard", "8888")
	checkCard("refund:ended_init_1", "visa", "4242")
	checkCard("oneoff_sale_1", "amex", "0005")

	// 2. Verify linked refund rows and pull.reversal.unlinked only for genuinely unlinked reversal.
	var refundCount int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM `+schema+`.payments
		 WHERE merchant_id = $1 AND reversal_kind = 'refund' AND status = 'succeeded' AND refunded_payment_id IS NOT NULL`,
		mid.UUID()).Scan(&refundCount))
	require.Equal(t, 2, refundCount)

	var unlinkedSubjects []string
	rows, err := database.DataPool().Query(ctx,
		`SELECT subject FROM `+schema+`.incidents WHERE merchant_id = $1 AND type = $2 AND state = 'open'`,
		mid.UUID(), string(FindingReversalUnlinked))
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var subj string
		require.NoError(t, rows.Scan(&subj))
		unlinkedSubjects = append(unlinkedSubjects, subj)
	}
	require.Equal(t, []string{"nmi:ended_ref_unlinked"}, unlinkedSubjects)

	// 3. Verify ended subscription recorded initial attempt (with AVS/CVV) AND both declined + approved rebill attempts sharing renewal_due_at.
	var initAVS, initCVV *string
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT avs_result, cvv_result FROM `+schema+`.payment_attempts
		 WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'initial' AND card_entry = 'new' AND renewal_due_at IS NULL`,
		mid.UUID(), subEnded).Scan(&initAVS, &initCVV))
	require.Equal(t, "Y", models.DerefStr(initAVS))
	require.Equal(t, "M", models.DerefStr(initCVV))

	var rebillCount, distinctDues int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*), count(DISTINCT renewal_due_at) FROM `+schema+`.payment_attempts
		 WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'rebill'`,
		mid.UUID(), subEnded).Scan(&rebillCount, &distinctDues))
	require.Equal(t, 2, rebillCount, "ended subscription must record both declined and approved renewal attempts")
	require.Equal(t, 1, distinctDues, "ended subscription retries on same cycle must share one renewal_due_at")

	var oneOffAttempts int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM `+schema+`.payment_attempts
		 WHERE merchant_id = $1 AND customer_id = $2 AND transaction_id = 'oneoff_sale_1'
		   AND kind = 'initial' AND card_entry = 'new' AND outcome = 'approved'`,
		mid.UUID(), custOneOff).Scan(&oneOffAttempts))
	require.Equal(t, 1, oneOffAttempts)
}
