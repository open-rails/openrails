//go:build integration

package riverjobs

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
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/invariants"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
)

func TestOverdueRenewalsRunsForReadOnlyMerchant(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_dunning_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, time.December, 9, 12, 0, 0, 0, time.UTC)
	periodEnd := now.Add(-48 * time.Hour)
	mid := uuid.New()
	pspID := uuid.New()
	custID := uuid.New()
	prodID := uuid.New()
	subID := uuid.New()

	// Seed merchant explicitly in readonly posture.
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'readonly', false)`,
		mid, "dun-ro-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		pspID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, 'cus-ro')`,
		custID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, psp_id, status, rail,
			collection_policy, card_subscription, rail_subscription_id,
			started_at, current_period_ends_at, provider_read_at
		) VALUES ($1, $2, $3, $4, $5, 'active', 'nmi', 'nmi_schedule', true, 'nmi-sub-overdue', $6, $7, $6)
	`, subID, mid, custID, prodID, pspID, now.Add(-32*24*time.Hour), periodEnd)
	require.NoError(t, err)

	clk := clockwork.NewFakeClockAt(now)
	w := &DunningWorker{
		DB:        database,
		Clock:     clk,
		Lifecycle: subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clk),
		Log:       logger,
	}

	require.NoError(t, w.overdueRenewalsForMerchant(ctx, mid, overdueCutoffs{
		nmi:   now.Add(-24 * time.Hour),
		other: now.Add(-24 * time.Hour),
	}))

	// Overdue renewals only queues read-only verification (psp_reads with 'unverified')
	// and must not skip readonly merchants.
	var reasons []string
	err = database.DataPool().QueryRow(ctx,
		`SELECT reasons FROM billing.psp_reads WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subID).Scan(&reasons)
	require.NoError(t, err, "overdue renewals must queue read-only verification for readonly merchant")
	require.Contains(t, reasons, "unverified")
}

func TestCancelAtPeriodEndWorkerExecutesDirectlyUnderReadOnly(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_period_end_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	pastEnd := now.Add(-time.Hour)
	futureEnd := now.Add(24 * time.Hour)
	mid := uuid.New()
	pspID := uuid.New()
	custDue := uuid.New()
	custFuture := uuid.New()
	prodID := uuid.New()
	subDue := uuid.New()
	subFuture := uuid.New()

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'readonly', false)`,
		mid, "pec-ro-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		pspID, mid)
	require.NoError(t, err)
	for _, c := range []struct {
		id  uuid.UUID
		key string
	}{{custDue, "cus-due"}, {custFuture, "cus-future"}} {
		_, err = database.DataPool().Exec(ctx,
			`INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, $3)`,
			c.id, mid, c.key)
		require.NoError(t, err)
	}
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, psp_id, status, rail,
			collection_policy, card_subscription, cancel_at_period_end, end_reason, canceled_at,
			started_at, current_period_starts_at, current_period_ends_at
		) VALUES
			($1, $2, $3, $4, $5, 'active', 'nmi', 'engine', true, true, 'user', $6, $6, $6, $7),
			($8, $2, $9, $4, $5, 'active', 'nmi', 'engine', true, true, 'user', $6, $6, $6, $10)
	`, subDue, mid, custDue, prodID, pspID, now.Add(-30*24*time.Hour), pastEnd, subFuture, custFuture, futureEnd)
	require.NoError(t, err)

	clk := clockwork.NewFakeClockAt(now)
	lc := subscriptions.NewSubscriptionLifecycleService(
		database,
		catalog.NewProductService(database),
		catalog.NewPriceService(database),
		entitlements.NewEntitlementService(database, clk),
		payments.NewPaymentService(database, clk),
		clk,
	)
	w := CancelAtPeriodEndWorker{DB: database, Lifecycle: lc, Clock: clk, Log: logger}

	due, err := w.DueBy(ctx, now)
	require.NoError(t, err)
	require.True(t, due)

	require.NoError(t, w.Pass(ctx))

	var dueStatus string
	var dueCancelFlag bool
	var dueEndedAt *time.Time
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT status, cancel_at_period_end, ended_at FROM billing.subscriptions WHERE merchant_id = $1 AND id = $2`,
		mid, subDue).Scan(&dueStatus, &dueCancelFlag, &dueEndedAt))
	require.Equal(t, "ended", dueStatus, "due period-end cancel must finalize directly under readonly")
	require.False(t, dueCancelFlag)
	require.NotNil(t, dueEndedAt)
	require.True(t, dueEndedAt.Equal(pastEnd))

	var futureStatus string
	var futureCancelFlag bool
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT status, cancel_at_period_end FROM billing.subscriptions WHERE merchant_id = $1 AND id = $2`,
		mid, subFuture).Scan(&futureStatus, &futureCancelFlag))
	require.Equal(t, "active", futureStatus, "future period-end cancel must stay active")
	require.True(t, futureCancelFlag)

	var actionCount int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM billing.actions WHERE merchant_id = $1`, mid).Scan(&actionCount))
	require.Zero(t, actionCount, "period-end cancel must never create any billing.actions row")

	due, err = w.DueBy(ctx, now)
	require.NoError(t, err)
	require.False(t, due)
	require.NoError(t, w.Pass(ctx), "second pass must be an idempotent no-op")
}

func TestDunningWorkerDirectSubscriptionEndUnderReadOnlyAndStaleGuard(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_dun_end_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	periodStart := now.Add(-35 * 24 * time.Hour)
	periodEnd := now.Add(-5 * 24 * time.Hour)
	dunningEnd := now.Add(-time.Hour)

	mid := uuid.New()
	pspFresh := uuid.New()
	pspStale := uuid.New()
	prodID := uuid.New()
	custEngine := uuid.New()
	custNMI := uuid.New()
	custStale := uuid.New()
	subEngine := uuid.New()
	subNMI := uuid.New()
	subStale := uuid.New()

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'readonly', false)`,
		mid, "dun-end-ro-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES
			($1, $2, 'nmi-fresh', 'nmi', 'test', '579145'),
			($3, $2, 'nmi-stale', 'nmi', 'test', '579146')
	`, pspFresh, mid, pspStale)
	require.NoError(t, err)
	// Mark pspStale as stale (stale_since set, last read before now) so StaleRecord holds inferred ends.
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.psp_sync_state (merchant_id, psp_id, read_at, stale_since, last_pull_at)
		VALUES ($1, $2, $3, $4, $3)
	`, mid, pspStale, now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	require.NoError(t, err)
	for _, c := range []struct {
		id  uuid.UUID
		key string
	}{{custEngine, "cus-eng"}, {custNMI, "cus-nmi"}, {custStale, "cus-stale"}} {
		_, err = database.DataPool().Exec(ctx,
			`INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, $3)`,
			c.id, mid, c.key)
		require.NoError(t, err)
	}
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid)
	require.NoError(t, err)

	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, psp_id, status, rail,
			collection_policy, card_subscription, rail_subscription_id,
			started_at, current_period_starts_at, current_period_ends_at, provider_read_at
		) VALUES
			($1, $2, $3, $4, $5, 'past_due', 'nmi', 'engine', true, NULL, $6, $6, $7, $8),
			($9, $2, $10, $4, $5, 'past_due', 'nmi', 'nmi_schedule', true, 'nmi-sched-end-1', $6, $6, $7, $8),
			($11, $2, $12, $4, $13, 'past_due', 'nmi', 'nmi_schedule', true, 'nmi-sched-stale-1', $6, $6, $7, $14)
	`, subEngine, mid, custEngine, prodID, pspFresh, periodStart, periodEnd, now,
		subNMI, custNMI,
		subStale, custStale, pspStale, now.Add(-48*time.Hour))
	require.NoError(t, err)

	for i, s := range []struct {
		subID  uuid.UUID
		custID uuid.UUID
		owner  string
		pspID  uuid.UUID
		invNum int
	}{
		{subEngine, custEngine, "engine", pspFresh, 1},
		{subNMI, custNMI, "nmi_schedule", pspFresh, 2},
		{subStale, custStale, "nmi_schedule", pspStale, 3},
	} {
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.invoices (
				id, merchant_id, customer_id, subscription_id, origin, subscription_bill_kind,
				collection_owner, status, payment_status, currency, subtotal, discount_amount,
				shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
				tax_exempt, total, number, finalized_at, collection_method,
				period_starts_at, period_ends_at, due_at, dunning_declines, dunning_transient_declines,
				dunning_wait, dunning_ends_at
			) VALUES (
				$1, $2, $3, $4, 'subscription', 'renewal',
				$5, 'open', 'requires_payment_method', 'USD', 1000000, 0,
				0, 'none', 0, 0, 'none',
				'none', 1000000, $6, $7, 'charge_automatically',
				$8, $9, $8, 0, 0,
				'payment_method', $10
			)
		`, uuid.New(), mid, s.custID, s.subID, s.owner, s.invNum+i, periodEnd, periodEnd, periodEnd.Add(30*24*time.Hour), dunningEnd)
		require.NoError(t, err)
	}

	clk := clockwork.NewFakeClockAt(now)
	w := &DunningWorker{
		DB:                database,
		Clock:             clk,
		Rails:             rails.NewRegistry(),
		EngineCollections: &checkout.Collector{},
		DeferDelete:       intents.NewProviderCancelScheduler(database, intents.OriginSystem, "dunning ended"),
		Log:               logger,
	}

	require.NoError(t, w.DueMerchant(ctx, mid))

	statusOf := func(subID uuid.UUID) string {
		t.Helper()
		var st string
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT status FROM billing.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid, subID).Scan(&st))
		return st
	}

	var stalledEvidence []string
	iRows, err := database.DataPool().Query(ctx,
		`SELECT body::text FROM billing.incident_items WHERE merchant_id = $1 AND type = 'renewal.stalled'`, mid)
	require.NoError(t, err)
	for iRows.Next() {
		var body string
		require.NoError(t, iRows.Scan(&body))
		stalledEvidence = append(stalledEvidence, body)
	}
	iRows.Close()
	require.Empty(t, stalledEvidence, "unexpected renewal.stalled incidents")

	// 1. Engine awaiting-method subscription ended directly in Postgres, zero billing.actions rows.
	require.Equal(t, "ended", statusOf(subEngine), "engine awaiting_method must end directly under readonly")
	var engineActions int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM billing.actions WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subEngine).Scan(&engineActions))
	require.Zero(t, engineActions, "engine local ending must create zero billing.actions rows")

	// 2. NMI schedule awaiting-method subscription ended locally AND queued ONLY external provider_cancel.
	require.Equal(t, "ended", statusOf(subNMI), "NMI awaiting_method on fresh PSP must end directly under readonly")
	rows, err := database.DataPool().Query(ctx,
		`SELECT rail, intent_type, psp_id FROM billing.actions WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subNMI)
	require.NoError(t, err)
	defer rows.Close()
	type actRow struct {
		rail       string
		intentType string
		pspID      *uuid.UUID
	}
	var nmiActions []actRow
	for rows.Next() {
		var r actRow
		require.NoError(t, rows.Scan(&r.rail, &r.intentType, &r.pspID))
		nmiActions = append(nmiActions, r)
	}
	require.NoError(t, rows.Err())
	require.Len(t, nmiActions, 1, "only the external provider_cancel may enter billing.actions")
	require.Equal(t, "nmi", nmiActions[0].rail)
	require.Equal(t, intents.TypeProviderCancel, nmiActions[0].intentType)
	require.NotNil(t, nmiActions[0].pspID)
	require.Equal(t, pspFresh, *nmiActions[0].pspID)

	// 3. Stale-PSP NMI schedule is held by StaleRecord: stays past_due, zero actions, zero renewal.stalled incidents.
	require.Equal(t, "past_due", statusOf(subStale), "stale PSP record must prevent inferred local ending")
	var staleActions, stalledIncidents int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM billing.actions WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subStale).Scan(&staleActions))
	require.Zero(t, staleActions)
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM billing.incidents WHERE merchant_id = $1 AND type = 'renewal.stalled'`,
		mid).Scan(&stalledIncidents))
	require.Zero(t, stalledIncidents, "stale record hold must not raise renewal.stalled")
}

// armedNMIRailStub satisfies rails.Rail and rails.WriteReadinessChecker so
// DunningWorker treats NMI as armed in integration tests without live creds.
type armedNMIRailStub struct{ rails.Rail }

func newArmedNMIRegistry() *rails.Registry {
	base, _ := rails.DefaultStatic().Lookup(models.RailNMI)
	return rails.NewRegistry(armedNMIRailStub{Rail: base})
}

func (armedNMIRailStub) CheckArmed(context.Context, rails.PSPTarget) (bool, error) {
	return true, nil
}
func (armedNMIRailStub) CheckWritable(context.Context, rails.PSPTarget) error { return nil }

type stubDunningMerchantConfig struct{}

func (stubDunningMerchantConfig) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "Test Shop", billing.MerchantSettings{}, nil
}
func (stubDunningMerchantConfig) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}
func (stubDunningMerchantConfig) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}
func (stubDunningMerchantConfig) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}
func (stubDunningMerchantConfig) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}
func (stubDunningMerchantConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

func TestDunningWorkerNMIThreeDayProximityGuard(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_nmi_prox_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(stubDunningMerchantConfig{})
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()
	pspID := uuid.New()
	vaultID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid, "nmi-prox-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		pspID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.card_vaults (id, merchant_id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`,
		vaultID, mid, pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.prices (
			id, merchant_id, product_id, key, public_id, kind, amount, currency,
			billing_interval_hours, access_duration_hours, archived, revision, edits
		) VALUES ($1, $2, $3, 'monthly', 'pro:monthly', 'fixed', 10000000, 'USD', 720, 720, false, 1, 0)
	`, priceID, mid, prodID)
	require.NoError(t, err)

	invNum := 0
	type seededSub struct {
		custID  uuid.UUID
		subID   uuid.UUID
		invID   uuid.UUID
		pmID    uuid.UUID
		nextAt  time.Time
		periodA time.Time
	}
	seed := func(key, railSubID, dunningState string, resumed bool, nextBillingAt time.Time, scheduleNextAt *time.Time) seededSub {
		t.Helper()
		invNum++
		custID := uuid.New()
		subID := uuid.New()
		invID := uuid.New()
		pmID := uuid.New()
		periodAStart := nextBillingAt.Add(-30 * 24 * time.Hour)
		priorPeriodStart := periodAStart.Add(-30 * 24 * time.Hour)
		var resumedAt *time.Time
		if resumed {
			r := now.Add(-24 * time.Hour)
			resumedAt = &r
		}

		_, err := database.DataPool().Exec(ctx,
			`INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, $3)`,
			custID, mid, key)
		require.NoError(t, err)
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.payment_methods (
				id, merchant_id, customer_id, rail, psp_id, custodian, card_vault_id,
				rail_customer_ref, rail_method_ref, card_brand, card_last4, card_exp_month, card_exp_year,
				charge_via, status
			) VALUES ($1, $2, $3, 'nmi', $4, 'nmi', $5, $6, '1', 'visa', '4242', 12, 2030, 'pan_proxy', 'active')
		`, pmID, mid, custID, pspID, vaultID, "vault-"+key)
		require.NoError(t, err)
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.subscriptions (
				id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
				status, rail, collection_policy, card_subscription, rail_subscription_id,
				access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, 'past_due', 'nmi', 'nmi_schedule', true, $8, 720, $9, $9, $10, $11)
		`, subID, mid, custID, prodID, priceID, pmID, pspID, railSubID, priorPeriodStart, periodAStart, now)
		require.NoError(t, err)
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.mandates (
				id, merchant_id, customer_id, payment_method_id, psp_id, rail, kind, subscription_id,
				status, card_brand, initial_transaction_id, accepted_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'recurring', $6, 'active', 'visa', $7, $8)
		`, uuid.New(), mid, custID, pmID, pspID, subID, "init-tx-"+key, priorPeriodStart)
		require.NoError(t, err)
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.invoices (
				id, merchant_id, customer_id, subscription_id, origin, subscription_bill_kind,
				collection_owner, status, payment_status, currency, subtotal, discount_amount,
				shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
				tax_exempt, total, number, finalized_at, collection_method,
				period_starts_at, period_ends_at, due_at, next_collection_attempt_at,
				dunning_declines, dunning_transient_declines, dunning_resumed_at
			) VALUES (
				$1, $2, $3, $4, 'subscription', 'renewal',
				'nmi_schedule', 'open', 'requires_payment_method', 'USD', 10000000, 0,
				0, 'none', 0, 0, 'none',
				'none', 10000000, $5, $6, 'charge_automatically',
				$6, $7, $6, $8,
				0, 0, $9
			)
		`, invID, mid, custID, subID, invNum, periodAStart, nextBillingAt, now.Add(-time.Minute), resumedAt)
		require.NoError(t, err)
		// Seed initial active grace/access so we verify access stays intact after pass-over.
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.product_access (
				id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at
			) VALUES ($1, $2, $3, $4, 'subscription', $5, $6, $7)
		`, uuid.New(), mid, custID, prodID, subID.String(), priorPeriodStart, periodAStart)
		require.NoError(t, err)
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.product_access (
				id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at
			) VALUES ($1, $2, $3, $4, 'grace', $5, $6, NULL)
		`, uuid.New(), mid, custID, prodID, subID.String(), periodAStart)
		require.NoError(t, err)
		if scheduleNextAt != nil {
			_, err = database.DataPool().Exec(ctx, `
				INSERT INTO billing.provider_schedules (
					merchant_id, psp_id, rail, rail_subscription_id, status,
					next_billing_at, observed_at, observation_source
				) VALUES ($1, $2, 'nmi', $3, 'active', $4, $5, 'probe')
			`, mid, pspID, railSubID, *scheduleNextAt, now)
			require.NoError(t, err)
		}
		return seededSub{custID: custID, subID: subID, invID: invID, pmID: pmID, nextAt: nextBillingAt, periodA: periodAStart}
	}

	// 1. Resumed backlog sub with next_billing_at 2 days away -> must pass over period A.
	nearResumedNext := now.Add(48 * time.Hour)
	nearResumed := seed("near-resumed", "nmi-near-resumed", "resumed_backlog", true, nearResumedNext, &nearResumedNext)

	// 2. Steady-state retrying sub whose provider_schedules.next_billing_at is 2 days away -> must pass over period A.
	nearSchedNext := now.Add(48 * time.Hour)
	nearSteady := seed("near-steady", "nmi-near-steady", "retrying", false, now.Add(4*24*time.Hour), &nearSchedNext)

	// 3. Steady-state retrying sub with next_billing_at 5 days away -> must retry normally, with ExpiresAt capped at next - 72h.
	farNext := now.Add(5 * 24 * time.Hour)
	farSteady := seed("far-steady", "nmi-far-steady", "retrying", false, farNext, &farNext)

	reg := newArmedNMIRegistry()
	clk := clockwork.NewFakeClockAt(now)
	w := &DunningWorker{
		DB:          database,
		Clock:       clk,
		Rails:       reg,
		DeferDelete: intents.NewProviderCancelScheduler(database, intents.OriginSystem, "dunning ended"),
		Log:         logger,
	}

	require.NoError(t, w.DueMerchant(ctx, mid))

	// Verify both near-next-bill subscriptions cleanly gave up on period A:
	// status=active, dunning_state=NULL, current_period_ends_at=next_billing_at,
	// invoice voided, zero manual_rebill / provider_cancel actions, access intact.
	for _, tc := range []struct {
		name         string
		s            seededSub
		wantNextBill time.Time
	}{
		{"resumed_backlog 2d before next bill", nearResumed, nearResumedNext},
		{"steady-state 2d before provider_schedules.next_billing_at", nearSteady, nearSchedNext},
	} {
		var status string
		var dunningState, endReason *string
		var periodEnd, endedAt *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx, `
			SELECT s.status,
			       billing.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines),
			       s.end_reason, s.current_period_ends_at, s.ended_at
			FROM billing.subscriptions s
			LEFT JOIN LATERAL (
			    SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			      FROM billing.invoices i
			     WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			       AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
			       AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			     ORDER BY i.created_at, i.id LIMIT 1
			) dc ON true
			WHERE s.merchant_id = $1 AND s.id = $2
		`, mid, tc.s.subID).Scan(&status, &dunningState, &endReason, &periodEnd, &endedAt), tc.name)
		require.Equal(t, "active", status, tc.name)
		require.Nil(t, dunningState, tc.name)
		require.Nil(t, endReason, tc.name)
		require.Nil(t, endedAt, tc.name)
		require.NotNil(t, periodEnd, tc.name)
		require.True(t, periodEnd.Equal(tc.wantNextBill), "%s: current_period_ends_at=%v want %v", tc.name, periodEnd, tc.wantNextBill)

		var invStatus string
		var voidedAt, nextAttemptAt *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx, `
			SELECT status, voided_at, next_collection_attempt_at
			FROM billing.invoices WHERE merchant_id = $1 AND id = $2
		`, mid, tc.s.invID).Scan(&invStatus, &voidedAt, &nextAttemptAt), tc.name)
		require.Equal(t, "void", invStatus, tc.name)
		require.NotNil(t, voidedAt, tc.name)
		require.Nil(t, nextAttemptAt, tc.name)

		var actionCount int
		require.NoError(t, database.DataPool().QueryRow(ctx, `
			SELECT count(*) FROM billing.actions WHERE merchant_id = $1 AND subscription_id = $2
		`, mid, tc.s.subID).Scan(&actionCount), tc.name)
		require.Zero(t, actionCount, "%s: must enqueue zero manual_rebill or provider_cancel actions", tc.name)

		var liveAccess int
		require.NoError(t, database.DataPool().QueryRow(ctx, `
			SELECT count(*) FROM billing.product_access
			WHERE merchant_id = $1 AND customer_id = $2 AND product_id = $3
			  AND deleted_at IS NULL AND revoked_at IS NULL
			  AND starts_at <= $4 AND (ends_at IS NULL OR ends_at > $4)
		`, mid, tc.s.custID, prodID, now).Scan(&liveAccess), tc.name)
		require.Greater(t, liveAccess, 0, "%s: customer must keep live access", tc.name)

		var badHostEvents int
		require.NoError(t, database.DataPool().QueryRow(ctx, `
			SELECT count(*) FROM billing.eventlog_events
			WHERE merchant_id = $1 AND subject_id = $2
			  AND event_type IN ('subscription.renewed', 'subscription.canceled', 'subscription.ended')
		`, mid, tc.s.subID).Scan(&badHostEvents), tc.name)
		require.Zero(t, badHostEvents, "%s: pass-over must not emit renewed/canceled/ended host events", tc.name)
	}

	// Verify the 5-days-away subscription retried normally with expires_at capped at next_billing_at - 72h.
	var farStatus string
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT status FROM billing.subscriptions WHERE merchant_id = $1 AND id = $2`,
		mid, farSteady.subID).Scan(&farStatus))
	require.Equal(t, "past_due", farStatus)

	var farActionID uuid.UUID
	var farActionStatus string
	var farExpiresAt *time.Time
	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT id, status, expires_at FROM billing.actions
		WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'manual_rebill'
	`, mid, farSteady.subID).Scan(&farActionID, &farActionStatus, &farExpiresAt))
	require.Equal(t, intents.StatusPending, farActionStatus)
	require.NotNil(t, farExpiresAt)
	wantCutoff := farNext.Add(-collection.NMIDunningCutoffBeforeNextBill)
	require.True(t, !farExpiresAt.After(wantCutoff), "manual_rebill expires_at=%v must be <= next_billing_at-72h (%v)", farExpiresAt, wantCutoff)

	// Now simulate the parked manual_rebill aging into < 3 days before next_billing_at:
	// PrepareDispatch expires it without executing, and the next dunning pass cleanly passes over period A.
	later := farNext.Add(-48 * time.Hour)
	clk.Advance(later.Sub(now))
	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	expiredAction, err := intents.NewStore(database).PrepareDispatch(mctx, farActionID, later)
	require.NoError(t, err)
	require.Equal(t, intents.StatusExpired, expiredAction.Status, "parked manual_rebill aging inside 72h cutoff must expire before execution")

	require.NoError(t, w.DueMerchant(ctx, mid))
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT status FROM billing.subscriptions WHERE merchant_id = $1 AND id = $2`,
		mid, farSteady.subID).Scan(&farStatus))
	require.Equal(t, "active", farStatus, "after parked rebill expires inside 72h, dunning pass must pass over period A to active")
	var farInvStatus string
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT status FROM billing.invoices WHERE merchant_id = $1 AND id = $2`,
		mid, farSteady.invID).Scan(&farInvStatus))
	require.Equal(t, "void", farInvStatus)
}

func TestDunningWorkerLimitedWritesSkipsFixPaymentMethodOnMissingMandate(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_lim_mandate_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(stubDunningMerchantConfig{})
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	nextBill := now.Add(10 * 24 * time.Hour)
	periodAStart := nextBill.Add(-30 * 24 * time.Hour)
	priorStart := periodAStart.Add(-30 * 24 * time.Hour)

	mid := uuid.New()
	pspID := uuid.New()
	vaultID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()
	pmID := uuid.New()
	subID := uuid.New()
	invID := uuid.New()

	// Seed merchant in writes='limited' posture.
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'limited', false)`,
		mid, "lim-mandate-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		pspID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.card_vaults (id, merchant_id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`,
		vaultID, mid, pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.prices (
			id, merchant_id, product_id, key, public_id, kind, amount, currency,
			billing_interval_hours, access_duration_hours, archived, revision, edits
		) VALUES ($1, $2, $3, 'monthly', 'pro:monthly', 'fixed', 10000000, 'USD', 720, 720, false, 1, 0)
	`, priceID, mid, prodID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, 'cus-lim')`,
		custID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.payment_methods (
			id, merchant_id, customer_id, rail, psp_id, custodian, card_vault_id,
			rail_customer_ref, rail_method_ref, card_brand, card_last4, card_exp_month, card_exp_year,
			charge_via, status
		) VALUES ($1, $2, $3, 'nmi', $4, 'nmi', $5, 'vault-lim', '1', 'visa', '4242', 12, 2030, 'pan_proxy', 'active')
	`, pmID, mid, custID, pspID, vaultID)
	require.NoError(t, err)
	// Deliberately omit billing.mandates row so EnqueueScheduledManualRebill returns ErrMandateMissing.
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
			status, rail, collection_policy, card_subscription, rail_subscription_id,
			access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 'past_due', 'nmi', 'nmi_schedule', true, 'nmi-sub-lim', 720, $8, $8, $9, $10)
	`, subID, mid, custID, prodID, priceID, pmID, pspID, priorStart, periodAStart, now)
	require.NoError(t, err)
	resumedAt := now.Add(-24 * time.Hour)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.invoices (
			id, merchant_id, customer_id, subscription_id, origin, subscription_bill_kind,
			collection_owner, status, payment_status, currency, subtotal, discount_amount,
			shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
			tax_exempt, total, number, finalized_at, collection_method,
			period_starts_at, period_ends_at, due_at, next_collection_attempt_at,
			dunning_declines, dunning_transient_declines, dunning_resumed_at
		) VALUES (
			$1, $2, $3, $4, 'subscription', 'renewal',
			'nmi_schedule', 'open', 'requires_payment_method', 'USD', 10000000, 0,
			0, 'none', 0, 0, 'none',
			'none', 10000000, 1, $5, 'charge_automatically',
			$5, $6, $5, $7,
			0, 0, $8
		)
	`, invID, mid, custID, subID, periodAStart, nextBill, now.Add(-time.Minute), resumedAt)
	require.NoError(t, err)

	reg := newArmedNMIRegistry()
	clk := clockwork.NewFakeClockAt(now)
	w := &DunningWorker{
		DB:          database,
		Clock:       clk,
		Rails:       reg,
		DeferDelete: intents.NewProviderCancelScheduler(database, intents.OriginSystem, "dunning ended"),
		Log:         logger,
	}

	require.NoError(t, w.DueMerchant(ctx, mid))

	// Under writes=limited, missing mandate must NOT mutate customer state,
	// send customer notices, start the expiration clock, or enqueue schedule pause.
	var status string
	var dunningState *string
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT s.status,
		        billing.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines)
		 FROM billing.subscriptions s
		 LEFT JOIN LATERAL (
		     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
		       FROM billing.invoices i
		      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
		        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
		        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
		      ORDER BY i.created_at, i.id LIMIT 1
		 ) dc ON true
		 WHERE s.merchant_id = $1 AND s.id = $2`,
		mid, subID).Scan(&status, &dunningState))
	require.Equal(t, "past_due", status)
	require.NotNil(t, dunningState)
	require.Equal(t, "resumed_backlog", *dunningState, "limited writes must not transition resumed_backlog to awaiting_method")

	var dunningWait *string
	var dunningEndsAt *time.Time
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT dunning_wait, dunning_ends_at FROM billing.invoices WHERE merchant_id = $1 AND id = $2`,
		mid, invID).Scan(&dunningWait, &dunningEndsAt))
	require.Nil(t, dunningWait, "limited writes must not set dunning_wait=payment_method")
	require.Nil(t, dunningEndsAt, "limited writes must not start the awaiting_method expiration clock")

	var noticeJobs int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM `+pgx.Identifier{schema + "_river", "river_job"}.Sanitize()+` WHERE kind = 'openrails.customer_notice'`).Scan(&noticeJobs))
	require.Zero(t, noticeJobs, "limited writes must not queue customer notices")

	var actionCount int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM billing.actions WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subID).Scan(&actionCount))
	require.Zero(t, actionCount, "limited writes must not stage nmi_schedule_pause or provider_cancel")

	// Flipping to writes='full' with STILL zero billing.payments (ErrMandateMissing)
	// must NOT pause a live NMI schedule or transition to awaiting_method (A1).
	_, err = database.DataPool().Exec(ctx,
		`UPDATE billing.merchants SET writes = 'full' WHERE id = $1`, mid)
	require.NoError(t, err)

	require.NoError(t, w.DueMerchant(ctx, mid))

	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT s.status,
		        billing.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines)
		 FROM billing.subscriptions s
		 LEFT JOIN LATERAL (
		     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
		       FROM billing.invoices i
		      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
		        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
		        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
		      ORDER BY i.created_at, i.id LIMIT 1
		 ) dc ON true
		 WHERE s.merchant_id = $1 AND s.id = $2`,
		mid, subID).Scan(&status, &dunningState))
	require.Equal(t, "past_due", status)
	require.NotNil(t, dunningState)
	require.Equal(t, "resumed_backlog", *dunningState, "missing local mandate row must never pause or transition live NMI schedule to awaiting_method")

	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM billing.actions WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subID).Scan(&actionCount))
	require.Zero(t, actionCount, "missing local mandate row must not stage nmi_schedule_pause")

	// Recording a historical settled payment lets DunningWorker hydrate billing.mandates
	// on demand and enqueue manual_rebill cleanly without pausing the schedule.
	initInvID := uuid.New()
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.invoices (
			id, merchant_id, customer_id, subscription_id, origin, subscription_bill_kind,
			collection_owner, status, payment_status, currency, subtotal, discount_amount,
			shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
			tax_exempt, total, number, finalized_at, completed_at, collection_method,
			period_starts_at, period_ends_at, due_at
		) VALUES (
			$1, $2, $3, $4, 'subscription', 'initial',
			'nmi_schedule', 'paid', 'succeeded', 'USD', 10000000, 0,
			0, 'none', 0, 0, 'none',
			'none', 10000000, 2, $5, $5, 'charge_automatically',
			$5, $6, $5
		)
	`, initInvID, mid, custID, subID, priorStart, periodAStart)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.payments (
			id, merchant_id, customer_id, subscription_id, invoice_id, payment_method_id, psp_id,
			channel, rail, transaction_id, amount, currency, occurred_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 'rail', 'nmi', 'nmi_init_hist_1', 10000000, 'USD', $8, $8)
	`, uuid.New(), mid, custID, subID, initInvID, pmID, pspID, priorStart)
	require.NoError(t, err)

	require.NoError(t, w.DueMerchant(ctx, mid))

	var hydratedTxn string
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT COALESCE(initial_transaction_id, '') FROM billing.mandates WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'active'`,
		mid, subID).Scan(&hydratedTxn))
	require.Equal(t, "nmi_init_hist_1", hydratedTxn, "on-demand hydration must create recurring mandate from billing.payments")

	var rebillActions int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM billing.actions WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'manual_rebill'`,
		mid, subID).Scan(&rebillActions))
	require.Equal(t, 1, rebillActions, "after on-demand mandate hydration, manual_rebill must be admitted")

	// Explicit requires_reconsent mandate (ErrMandateNotActive) transitions to
	// awaiting_method and stages nmi_schedule_pause even under writes=readonly
	// (pure outbox: outbox executor holds the pause parked on hold.controls).
	_, err = database.DataPool().Exec(ctx, `UPDATE billing.merchants SET writes = 'readonly' WHERE id = $1`, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `DELETE FROM billing.actions WHERE merchant_id = $1 AND subscription_id = $2`, mid, subID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`UPDATE billing.mandates SET status = 'requires_reconsent' WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subID)
	require.NoError(t, err)

	require.NoError(t, w.DueMerchant(ctx, mid))

	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT s.status,
		        billing.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines)
		 FROM billing.subscriptions s
		 LEFT JOIN LATERAL (
		     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
		       FROM billing.invoices i
		      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
		        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
		        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
		      ORDER BY i.created_at, i.id LIMIT 1
		 ) dc ON true
		 WHERE s.merchant_id = $1 AND s.id = $2`,
		mid, subID).Scan(&status, &dunningState))
	require.Equal(t, "past_due", status)
	require.NotNil(t, dunningState)
	require.Equal(t, "awaiting_method", *dunningState, "requires_reconsent mandate under readonly must transition to awaiting_method")

	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT dunning_wait, dunning_ends_at FROM billing.invoices WHERE merchant_id = $1 AND id = $2`,
		mid, invID).Scan(&dunningWait, &dunningEndsAt))
	require.NotNil(t, dunningWait)
	require.Equal(t, "payment_method", *dunningWait)
	require.NotNil(t, dunningEndsAt)

	var pauseActions int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM billing.actions WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = $3`,
		mid, subID, intents.TypeNMISchedulePause).Scan(&pauseActions))
	require.Equal(t, 1, pauseActions, "readonly pure outbox must stage nmi_schedule_pause when transitioning requires_reconsent sub to awaiting_method")
}

func TestDunningWorkerPureOutboxReadOnlyStagingAndPaidSupersede(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_pure_outbox_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(stubDunningMerchantConfig{})
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	nextBill := now.Add(10 * 24 * time.Hour)
	periodA := nextBill.Add(-30 * 24 * time.Hour)
	priorStart := periodA.Add(-30 * 24 * time.Hour)

	mid := uuid.New()
	pspID := uuid.New()
	vaultID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()
	pmID := uuid.New()
	subID := uuid.New()
	invID := uuid.New()

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'readonly', false)`,
		mid, "pure-ro-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		pspID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.card_vaults (id, merchant_id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`,
		vaultID, mid, pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.prices (
			id, merchant_id, product_id, key, public_id, kind, amount, currency,
			billing_interval_hours, access_duration_hours, archived, revision, edits
		) VALUES ($1, $2, $3, 'monthly', 'pro:monthly', 'fixed', 10000000, 'USD', 720, 720, false, 1, 0)
	`, priceID, mid, prodID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, 'cus-ro-stage')`,
		custID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.payment_methods (
			id, merchant_id, customer_id, rail, psp_id, custodian, card_vault_id,
			rail_customer_ref, rail_method_ref, card_brand, card_last4, card_exp_month, card_exp_year,
			charge_via, status
		) VALUES ($1, $2, $3, 'nmi', $4, 'nmi', $5, 'vault-ro-stage', '1', 'visa', '4242', 12, 2030, 'pan_proxy', 'active')
	`, pmID, mid, custID, pspID, vaultID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
			status, rail, collection_policy, card_subscription, rail_subscription_id,
			access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 'past_due', 'nmi', 'nmi_schedule', true, 'nmi-sub-ro-stage', 720, $8, $8, $9, $10)
	`, subID, mid, custID, prodID, priceID, pmID, pspID, priorStart, periodA, now)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.mandates (
			id, merchant_id, customer_id, payment_method_id, psp_id, rail, kind, subscription_id,
			status, card_brand, initial_transaction_id, accepted_at
		) VALUES ($1, $2, $3, $4, $5, 'nmi', 'recurring', $6, 'active', 'visa', 'init-ro-stage', $7)
	`, uuid.New(), mid, custID, pmID, pspID, subID, priorStart)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.invoices (
			id, merchant_id, customer_id, subscription_id, psp_id, origin, subscription_bill_kind,
			collection_owner, status, payment_status, currency, subtotal, discount_amount,
			shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
			tax_exempt, total, number, finalized_at, collection_method,
			period_starts_at, period_ends_at, due_at, next_collection_attempt_at,
			dunning_declines, dunning_transient_declines
		) VALUES (
			$1, $2, $3, $4, $8, 'subscription', 'renewal',
			'nmi_schedule', 'open', 'requires_payment_method', 'USD', 10000000, 0,
			0, 'none', 0, 0, 'none',
			'none', 10000000, 1, $5, 'charge_automatically',
			$5, $6, $5, $7,
			1, 0
		)
	`, invID, mid, custID, subID, periodA, nextBill, now.Add(-time.Minute), pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.invoice_lines (
			id, merchant_id, invoice_id, customer_id, position, price_id, product_id, ownership, claim_key, description,
			unit_amount, amount, discount_amount, tax_amount, tax_inclusive_amount,
			billing_interval_hours, access_duration_hours
		) VALUES ($1, $2, $3, $6, 0, $4, $5, 'unique', 'pro', 'Pro', 10000000, 10000000, 0, 0, 0, 720, 720)
	`, uuid.New(), mid, invID, priceID, prodID, custID)
	require.NoError(t, err)

	reg := newArmedNMIRegistry()
	clk := clockwork.NewFakeClockAt(now)
	w := &DunningWorker{
		DB:          database,
		Clock:       clk,
		Rails:       reg,
		DeferDelete: intents.NewProviderCancelScheduler(database, intents.OriginSystem, "dunning ended"),
		Log:         logger,
	}

	// 1. Under writes='readonly', DunningWorker stages manual_rebill into billing.actions.
	require.NoError(t, w.DueMerchant(ctx, mid))
	var actID uuid.UUID
	var actStatus string
	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT id, status FROM billing.actions
		WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'manual_rebill'
	`, mid, subID).Scan(&actID, &actStatus))
	require.Equal(t, intents.StatusPending, actStatus)

	// 2. While parked on open invoice + past_due sub, paid_target_open_manual_rebill is 0.
	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	auditor := invariants.NewAuditor(database)
	results, err := auditor.AuditMerchant(mctx, mid, now)
	require.NoError(t, err)
	for _, r := range results {
		if r.Name == invariants.CheckPaidTargetOpenManualRebill {
			require.Zero(t, r.ViolationCount, "parked manual_rebill on open invoice must not trip invariant")
		}
	}

	// 3. When an observed payment settles the invoice while parked in readonly,
	// the parked manual_rebill is immediately superseded and paid_target_open_manual_rebill stays 0.
	railNMI := string(models.RailNMI)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		_, rerr := observed.Record(ctx, txdb, observed.Bill{
			PSPID:             pspID,
			CustomerID:        custID,
			SubscriptionID:    &subID,
			ExistingInvoiceID: &invID,
			ProviderReference: "nmi-paid-while-parked",
			Owner:             observed.OwnerNMISchedule,
			Kind:              "renewal",
			PeriodStart:       periodA,
			PeriodEnd:         nextBill,
			Total:             10000000,
			Currency:          "USD",
			Lines: []observed.Line{{
				PriceID:     &priceID,
				ProductID:   &prodID,
				Description: "Pro",
				UnitAmount:  10000000,
				Amount:      10000000,
			}},
			Settled:          true,
			SettlementSource: "cash",
			Payment: &gen.BillingPayment{
				ID:             uuid.New(),
				MerchantID:     mid,
				CustomerID:     custID,
				SubscriptionID: &subID,
				PspID:          &pspID,
				Channel:        string(models.ChannelRail),
				Rail:           &railNMI,
				TransactionID:  "txn-paid-while-parked",
				Amount:         10000000,
				Currency:       "USD",
				OccurredAt:     now,
				CreatedAt:      now,
			},
		}, now)
		return rerr
	}))

	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT status FROM billing.actions WHERE merchant_id = $1 AND id = $2`,
		mid, actID).Scan(&actStatus))
	require.Equal(t, intents.StatusSuperseded, actStatus, "settling target invoice while parked must supersede unsubmitted manual_rebill")

	results, err = auditor.AuditMerchant(mctx, mid, now)
	require.NoError(t, err)
	for _, r := range results {
		if r.Name == invariants.CheckPaidTargetOpenManualRebill {
			require.Zero(t, r.ViolationCount, "superseded manual_rebill after invoice payment must keep paid_target_open_manual_rebill=0")
		}
	}
}

func TestDunningWorkerErrorsRaiseRenewalStalledAndWaitProviderOnStale(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_dun_err_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(stubDunningMerchantConfig{})
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, time.December, 13, 10, 0, 0, 0, time.UTC)
	mid := uuid.New()
	pspID := uuid.New()
	vaultID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid, "dun-err-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		pspID, mid)
	require.NoError(t, err)
	// Mark PSP as caught up (stale_since IS NULL, caught_up_at IS NOT NULL).
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psp_sync_state (merchant_id, psp_id, read_at, caught_up_at, catch_up) VALUES ($1, $2, $3, $3, '{}'::jsonb)`,
		mid, pspID, now.Add(-time.Hour))
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.card_vaults (id, merchant_id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`,
		vaultID, mid, pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.prices (
			id, merchant_id, product_id, key, public_id, kind, amount, currency,
			billing_interval_hours, access_duration_hours, archived, revision, edits
		) VALUES ($1, $2, $3, 'monthly', 'pro:monthly', 'fixed', 23000000, 'USD', 720, 720, false, 1, 0)
	`, priceID, mid, prodID)
	require.NoError(t, err)

	// 1. Sub with missing payment method (DueUnusableMethod): must park into WaitProvider AND raise renewal.stalled.
	custNoPM, subNoPM, invNoPM := uuid.New(), uuid.New(), uuid.New()
	dueNoPM := now.Add(-5 * 24 * time.Hour).Truncate(24 * time.Hour)
	nextNoPM := dueNoPM.Add(30 * 24 * time.Hour)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, 'cus-nopm')`, custNoPM, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, psp_id,
			status, rail, collection_policy, card_subscription, rail_subscription_id,
			access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at
		) VALUES ($1, $2, $3, $4, $5, $6, 'past_due', 'nmi', 'nmi_schedule', true, 'nmi-nopm', 720, $7, $7, $8, $9)
	`, subNoPM, mid, custNoPM, prodID, priceID, pspID, dueNoPM.Add(-30*24*time.Hour), dueNoPM, now)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.invoices (
			id, merchant_id, customer_id, subscription_id, psp_id, origin, subscription_bill_kind,
			collection_owner, status, payment_status, currency, subtotal, discount_amount,
			shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
			tax_exempt, total, number, finalized_at, collection_method,
			period_starts_at, period_ends_at, due_at, next_collection_attempt_at,
			dunning_declines, dunning_transient_declines
		) VALUES ($1, $2, $3, $4, $5, 'subscription', 'renewal', 'nmi_schedule', 'open', 'requires_payment_method', 'USD', 23000000, 0, 0, 'none', 0, 0, 'none', 'none', 23000000, 101, $6, 'charge_automatically', $6, $7, $6, $8, 1, 0)
	`, invNoPM, mid, custNoPM, subNoPM, pspID, dueNoPM, nextNoPM, now.Add(-time.Hour))
	require.NoError(t, err)

	// 2. Sub with missing mandate on a caught-up PSP: must raise renewal.stalled without pausing NMI schedule.
	custNoMand, pmNoMand, subNoMand, invNoMand := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	dueNoMand := now.Add(-5 * 24 * time.Hour).Truncate(24 * time.Hour)
	nextNoMand := dueNoMand.Add(30 * 24 * time.Hour)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, 'cus-nomand')`, custNoMand, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.payment_methods (
			id, merchant_id, customer_id, rail, psp_id, custodian, card_vault_id,
			rail_customer_ref, rail_method_ref, card_brand, card_last4, card_exp_month, card_exp_year, charge_via, status
		) VALUES ($1, $2, $3, 'nmi', $4, 'nmi', $5, 'vault-nomand', '1', 'visa', '4242', 12, 2030, 'pan_proxy', 'active')
	`, pmNoMand, mid, custNoMand, pspID, vaultID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
			status, rail, collection_policy, card_subscription, rail_subscription_id,
			access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 'past_due', 'nmi', 'nmi_schedule', true, 'nmi-nomand', 720, $8, $8, $9, $10)
	`, subNoMand, mid, custNoMand, prodID, priceID, pmNoMand, pspID, dueNoMand.Add(-30*24*time.Hour), dueNoMand, now)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.invoices (
			id, merchant_id, customer_id, subscription_id, psp_id, origin, subscription_bill_kind,
			collection_owner, status, payment_status, currency, subtotal, discount_amount,
			shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
			tax_exempt, total, number, finalized_at, collection_method,
			period_starts_at, period_ends_at, due_at, next_collection_attempt_at,
			dunning_declines, dunning_transient_declines
		) VALUES ($1, $2, $3, $4, $5, 'subscription', 'renewal', 'nmi_schedule', 'open', 'requires_payment_method', 'USD', 23000000, 0, 0, 'none', 0, 0, 'none', 'none', 23000000, 102, $6, 'charge_automatically', $6, $7, $6, $8, 1, 0)
	`, invNoMand, mid, custNoMand, subNoMand, pspID, dueNoMand, nextNoMand, now.Add(-time.Hour))
	require.NoError(t, err)

	// 3. Stale past_due retrying sub (due 10d ago, window elapsed, next_billing_at 20d in future):
	// parkStaleSubscription must set dunning_wait='provider' and dunning_ends_at = nextBillingAt + 48h (never NULL/NULL).
	custStale, pmStale, subStale, invStale := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	dueStale := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	nextStale := time.Date(2027, time.January, 2, 0, 0, 0, 0, time.UTC)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, 'cus-stale-dec3')`, custStale, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.payment_methods (
			id, merchant_id, customer_id, rail, psp_id, custodian, card_vault_id,
			rail_customer_ref, rail_method_ref, card_brand, card_last4, card_exp_month, card_exp_year, charge_via, status
		) VALUES ($1, $2, $3, 'nmi', $4, 'nmi', $5, 'vault-stale', '1', 'visa', '4242', 12, 2030, 'pan_proxy', 'active')
	`, pmStale, mid, custStale, pspID, vaultID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
			status, rail, collection_policy, card_subscription, rail_subscription_id,
			access_duration_hours_snapshot, started_at, current_period_ends_at, provider_read_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 'past_due', 'nmi', 'nmi_schedule', true, 'nmi-stale-dec3', 720, $8, $9, $10)
	`, subStale, mid, custStale, prodID, priceID, pmStale, pspID, dueStale.Add(-30*24*time.Hour), dueStale, now)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.invoices (
			id, merchant_id, customer_id, subscription_id, psp_id, origin, subscription_bill_kind,
			collection_owner, status, payment_status, currency, subtotal, discount_amount,
			shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
			tax_exempt, total, number, finalized_at, collection_method,
			period_starts_at, period_ends_at, due_at, next_collection_attempt_at,
			dunning_declines, dunning_transient_declines, dunning_declined_at
		) VALUES ($1, $2, $3, $4, $5, 'subscription', 'renewal', 'nmi_schedule', 'open', 'requires_payment_method', 'USD', 23000000, 0, 0, 'none', 0, 0, 'none', 'none', 23000000, 103, $6, 'charge_automatically', $6, $7, $6, $8, 1, 0, $9)
	`, invStale, mid, custStale, subStale, pspID, dueStale, nextStale, dueStale.Add(48*time.Hour+9*time.Hour), dueStale.Add(9*time.Hour))
	require.NoError(t, err)

	clk := clockwork.NewFakeClockAt(now)
	w := &DunningWorker{
		DB:          database,
		Clock:       clk,
		Rails:       newArmedNMIRegistry(),
		DeferDelete: intents.NewProviderCancelScheduler(database, intents.OriginSystem, "dunning ended"),
		Log:         logger,
	}

	require.NoError(t, w.DueMerchant(ctx, mid))

	// Verify renewal.stalled raised for BOTH subNoPM (DueUnusableMethod) AND subNoMand (caught-up PSP ErrMandateMissing).
	for _, tc := range []struct {
		name  string
		subID uuid.UUID
	}{
		{"DueUnusableMethod", subNoPM},
		{"caught-up PSP ErrMandateMissing", subNoMand},
	} {
		var itemCnt int
		require.NoError(t, database.DataPool().QueryRow(ctx, `
			SELECT count(*) FROM billing.incident_items ii
			JOIN billing.incidents inc ON inc.merchant_id = ii.merchant_id AND inc.id = ii.incident_id
			WHERE ii.merchant_id = $1 AND ii.type = 'renewal.stalled' AND ii.key = $2 AND inc.state = 'open'
		`, mid, tc.subID.String()).Scan(&itemCnt), tc.name)
		require.Equal(t, 1, itemCnt, "%s must raise an open renewal.stalled item", tc.name)
	}

	// Verify subNoMand did NOT pause the NMI schedule or switch to awaiting_method.
	var nomandState *string
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT billing.derive_dunning_state(s.status, s.collection_policy, dc.id IS NOT NULL, dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines)
		 FROM billing.subscriptions s
		 LEFT JOIN LATERAL (
		     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
		       FROM billing.invoices i
		      WHERE s.status = 'past_due' AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
		        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
		        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
		      ORDER BY i.created_at, i.id LIMIT 1
		 ) dc ON true
		 WHERE s.merchant_id = $1 AND s.id = $2`,
		mid, subNoMand).Scan(&nomandState))
	require.NotNil(t, nomandState)
	require.Equal(t, "retrying", *nomandState)

	// Verify subStale moved to WaitProvider with dunning_ends_at = nextStale + 48h (NOT NULL/NULL limbo).
	var staleWait *string
	var staleEndsAt, staleNextAttempt *time.Time
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT dunning_wait, dunning_ends_at, next_collection_attempt_at FROM billing.invoices WHERE merchant_id = $1 AND id = $2`,
		mid, invStale).Scan(&staleWait, &staleEndsAt, &staleNextAttempt))
	require.NotNil(t, staleWait, "stale NMI past_due case must enter WaitProvider instead of NULL wait")
	require.Equal(t, string(collection.WaitProvider), *staleWait)
	require.Nil(t, staleNextAttempt)
	require.NotNil(t, staleEndsAt, "stale NMI past_due case must set dunning_ends_at")
	require.True(t, staleEndsAt.Equal(nextStale.Add(48*time.Hour)), "got dunning_ends_at=%v want %v", staleEndsAt, nextStale.Add(48*time.Hour))

	// Verify psp_reads was queued for subStale.
	var probeCnt int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM billing.psp_reads WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subStale).Scan(&probeCnt))
	require.Equal(t, 1, probeCnt)
}

func TestPassOverNMIDunningNearNextBillBlocksUnpaidMultiMonthSub(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_passover_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(stubDunningMerchantConfig{})
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	// Reproduces sub last paid Aug 17 with declines Sep 16, Oct 16, Nov 15,
	// settled to past_due (due Nov 15) on Dec 13 (40h before NMI's Dec 15 next_billing_at).
	now := time.Date(2026, time.December, 13, 8, 0, 0, 0, time.UTC)
	augPaid := time.Date(2026, time.August, 17, 18, 38, 42, 0, time.UTC)
	sepDecl := time.Date(2026, time.September, 16, 9, 20, 6, 0, time.UTC)
	octDecl := time.Date(2026, time.October, 16, 9, 39, 23, 0, time.UTC)
	novDue := time.Date(2026, time.November, 15, 0, 0, 0, 0, time.UTC)
	novDecl := time.Date(2026, time.November, 15, 11, 9, 42, 0, time.UTC)
	decNext := time.Date(2026, time.December, 15, 0, 0, 0, 0, time.UTC)

	mid, pspID, vaultID, prodID, priceID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid, "passover-blk-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		pspID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.card_vaults (id, merchant_id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`,
		vaultID, mid, pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.prices (
			id, merchant_id, product_id, key, public_id, kind, amount, currency,
			billing_interval_hours, access_duration_hours, archived, revision, edits
		) VALUES ($1, $2, $3, 'monthly', 'pro:monthly', 'fixed', 23000000, 'USD', 720, 720, false, 1, 0)
	`, priceID, mid, prodID)
	require.NoError(t, err)

	custID, pmID, subID, openInvID, paidInvID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, 'cus-3mo-unpaid')`, custID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.payment_methods (
			id, merchant_id, customer_id, rail, psp_id, custodian, card_vault_id,
			rail_customer_ref, rail_method_ref, card_brand, card_last4, card_exp_month, card_exp_year, charge_via, status
		) VALUES ($1, $2, $3, 'nmi', $4, 'nmi', $5, 'vault-3mo', '1', 'visa', '4242', 12, 2030, 'pan_proxy', 'active')
	`, pmID, mid, custID, pspID, vaultID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
			status, rail, collection_policy, card_subscription, rail_subscription_id,
			access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 'past_due', 'nmi', 'nmi_schedule', true, 'nmi-3mo-unpaid', 720, $8, NULL, $9, $10)
	`, subID, mid, custID, prodID, priceID, pmID, pspID, augPaid, novDue, now)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.provider_schedules (
			merchant_id, psp_id, rail, rail_subscription_id, status, next_billing_at, observed_at, observation_source
		) VALUES ($1, $2, 'nmi', 'nmi-3mo-unpaid', 'active', $3, $4, 'roster')
	`, mid, pspID, decNext, now)
	require.NoError(t, err)
	// Paid August invoice + payment.
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.invoices (
			id, merchant_id, customer_id, subscription_id, psp_id, origin, subscription_bill_kind,
			collection_owner, status, payment_status, currency, subtotal, discount_amount,
			shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
			tax_exempt, total, number, finalized_at, completed_at, collection_method,
			period_starts_at, period_ends_at, due_at
		) VALUES ($1, $2, $3, $4, $5, 'subscription', 'initial', 'nmi_schedule', 'paid', 'succeeded', 'USD', 23000000, 0, 0, 'none', 0, 0, 'none', 'none', 23000000, 1, $6, $6, 'charge_automatically', $6, $7, $6)
	`, paidInvID, mid, custID, subID, pspID, augPaid, augPaid.Add(30*24*time.Hour))
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.payments (
			id, merchant_id, customer_id, subscription_id, invoice_id, payment_method_id, psp_id,
			channel, rail, transaction_id, amount, currency, occurred_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 'rail', 'nmi', 'nmi-aug-paid', 23000000, 'USD', $8, $8)
	`, uuid.New(), mid, custID, subID, paidInvID, pmID, pspID, augPaid)
	require.NoError(t, err)
	// Three consecutive monthly declines: Sep 16, Oct 16, Nov 15.
	for i, at := range []time.Time{sepDecl, octDecl, novDecl} {
		_, err = database.DataPool().Exec(ctx, `
			INSERT INTO billing.payment_attempts (
				id, merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
				outcome, decline_cause, reason, action, response_code, response_text, transaction_id,
				amount, currency, attempted_at, renewal_due_at, subscription_id, step
			) VALUES ($1, $2, $3, $4, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull', 'declined', 'issuer', 'insufficient_funds', 'retry', '202', 'Insufficient funds', $5, 23000000, 'USD', $6, $7, $8, '')
		`, uuid.New(), mid, custID, pspID, fmt.Sprintf("tx-decl-%d", i), at, at.Truncate(24*time.Hour), subID)
		require.NoError(t, err)
	}
	// Open Nov 15 renewal invoice in dunning.
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.invoices (
			id, merchant_id, customer_id, subscription_id, psp_id, origin, subscription_bill_kind,
			collection_owner, status, payment_status, currency, subtotal, discount_amount,
			shipping_amount, shipping_provider, tax_amount, tax_inclusive_amount, tax_provider,
			tax_exempt, total, number, finalized_at, collection_method,
			period_starts_at, period_ends_at, due_at, next_collection_attempt_at,
			dunning_declines, dunning_transient_declines, dunning_resumed_at, dunning_declined_at
		) VALUES ($1, $2, $3, $4, $5, 'subscription', 'renewal', 'nmi_schedule', 'open', 'requires_payment_method', 'USD', 23000000, 0, 0, 'none', 0, 0, 'none', 'none', 23000000, 2, $6, 'charge_automatically', $6, $7, $6, $8, 1, 0, $8, $9)
	`, openInvID, mid, custID, subID, pspID, novDue, decNext, now.Add(-time.Hour), novDecl)
	require.NoError(t, err)

	clk := clockwork.NewFakeClockAt(now)
	w := &DunningWorker{
		DB:          database,
		Clock:       clk,
		Rails:       newArmedNMIRegistry(),
		DeferDelete: intents.NewProviderCancelScheduler(database, intents.OriginSystem, "dunning ended"),
		Log:         logger,
	}

	require.NoError(t, w.DueMerchant(ctx, mid))

	// Subscription MUST stay past_due on Nov 15 (NEVER returned to active with current_period_ends_at = Dec 15).
	var status string
	var periodEnd *time.Time
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT status, current_period_ends_at FROM billing.subscriptions WHERE merchant_id = $1 AND id = $2`,
		mid, subID).Scan(&status, &periodEnd))
	require.Equal(t, "past_due", status, "multi-month unpaid sub must NOT pass over back to active")
	require.NotNil(t, periodEnd)
	require.True(t, periodEnd.Equal(novDue), "current_period_ends_at must stay Nov 15, got %v", periodEnd)

	// Open renewal invoice stays open in WaitProvider through Dec 15 + 48h (no manual_rebill inside 72h cutoff).
	var invStatus string
	var wait *string
	var endsAt, nextAttempt *time.Time
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT status, dunning_wait, dunning_ends_at, next_collection_attempt_at FROM billing.invoices WHERE merchant_id = $1 AND id = $2`,
		mid, openInvID).Scan(&invStatus, &wait, &endsAt, &nextAttempt))
	require.Equal(t, "open", invStatus)
	require.NotNil(t, wait)
	require.Equal(t, string(collection.WaitProvider), *wait)
	require.Nil(t, nextAttempt)
	require.NotNil(t, endsAt)
	require.True(t, endsAt.Equal(decNext.Add(48*time.Hour)))

	// Zero manual_rebill actions queued, and zero unearned active subscription product_access through Dec 15.
	var actCnt int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM billing.actions WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subID).Scan(&actCnt))
	require.Zero(t, actCnt)

	var unearnedSubAccess int
	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT count(*) FROM billing.product_access
		WHERE merchant_id = $1 AND customer_id = $2 AND source_type = 'subscription' AND source_id = $3
		  AND deleted_at IS NULL AND revoked_at IS NULL AND ends_at > $4
	`, mid, custID, subID.String(), novDue).Scan(&unearnedSubAccess))
	require.Zero(t, unearnedSubAccess, "multi-month unpaid sub must not gain unearned active access through Dec 15")
}
