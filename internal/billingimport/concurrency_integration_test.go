//go:build integration

package billingimport

import (
	"context"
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
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

func openImportConcurrencyDB(t *testing.T, prefix string) (*db.DB, string, *slog.Logger) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	require.NoError(t, database.BindInsertOnlyRiver(ctx, schema))
	return database, schema, logger
}

func TestLandFreshSameCustomerRaceMergesInsteadOfRefusing(t *testing.T) {
	database, schema, logger := openImportConcurrencyDB(t, "imp_race")
	ctx := t.Context()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	startedAt := now.Add(-60 * 24 * time.Hour)
	histStart := now.Add(-60 * 24 * time.Hour)
	histEnd := now.Add(-30 * 24 * time.Hour)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custSame := uuid.New()
	custOther := uuid.New()
	existingSameID := uuid.New()
	existingOtherID := uuid.New()

	_, err := database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "imp-race-"+uuid.NewString()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'live', 'gw_race')`, mid.UUID(), pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`, mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, kind, currency, amount, billing_interval_hours, archived, revision, public_id, edits, provider_owned, provider_psp_id, provider_snapshot, provider_access_default) VALUES ($1, $2, $3, 'pro-30d', 'fixed', 'USD', 15000000, 720, false, 1, 'prc_race_1', 0, true, $4::uuid, jsonb_build_object('psp_id', ($4::uuid)::text, 'plan_id', 'plan_30d'), true)`, mid.UUID(), priceID, prodID, pspID)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2), ($1, $3)`, mid.UUID(), custSame, custOther)
	require.NoError(t, err)

	// Pre-seed two subscriptions as if a concurrent materializer/webhook landed
	// them between ListSubscriptionsByPSPSubIDs and LandImportedSubscriptions:
	// one for the declared customer (missing price_id and started_at), and one
	// for a foreign customer.
	_, err = database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
		id, merchant_id, customer_id, product_id, psp_id, rail, rail_subscription_id,
		status, collection_policy, card_subscription, created_at, updated_at
	) VALUES
		($1, $2, $3, $4, $5, 'nmi', 'sub_race_same', 'active', 'nmi_schedule', true, $6, $6),
		($7, $2, $8, $4, $5, 'nmi', 'sub_race_other', 'active', 'nmi_schedule', true, $6, $6)`,
		existingSameID, mid.UUID(), custSame, prodID, pspID, now, existingOtherID, custOther)
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	var price gen.BillingPrice
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var perr error
		price, perr = database.Gen(ctx).GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: mid.UUID(), ID: priceID})
		return perr
	}))

	// Invoke landFresh directly with two "fresh" landRows that collide with the
	// pre-seeded rows via ON CONFLICT DO NOTHING, then verify same-customer
	// conflict is returned for merge (never refused as ScheduleHeld) while
	// foreign-customer conflict is refused as ForeignCustomer.
	res := Result{Imported: []string{}, Updated: []string{}, Skipped: []string{}, Blocked: []string{}, Reasons: map[string]string{}}
	var raced []heldSub
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		clock := clockwork.NewFakeClockAt(now)
		l := &landing{
			db:       txdb,
			tx:       tx,
			q:        q,
			rails:    rails.DefaultStatic(),
			ent:      entitlements.NewEntitlementService(txdb, clock),
			log:      logger,
			merchant: mid.UUID(),
			book:     DeclaredBilling{AsOf: now},
			now:      now,
			res:      &res,
		}
		factSame := subFact{
			d: DeclaredSubscription{
				SourceID:           "src-same",
				Customer:           billing.CustomerID(custSame),
				Price:              billing.PriceID("prc_race_1"),
				Rail:               billing.RailNMI,
				RailSubscriptionID: "sub_race_same",
				StartedAt:          &startedAt,
				History:            []billing.DeclaredAccessWindow{{StartsAt: histStart, EndsAt: histEnd}},
			},
			psp:          pspID,
			price:        &price,
			recordSource: pspID.String() + ":sub_race_same",
			product:      prodID,
		}
		factOther := subFact{
			d: DeclaredSubscription{
				SourceID:           "src-other",
				Customer:           billing.CustomerID(custOther),
				Price:              billing.PriceID("prc_race_1"),
				Rail:               billing.RailNMI,
				RailSubscriptionID: "sub_race_other",
			},
			psp:          pspID,
			price:        &price,
			recordSource: pspID.String() + ":sub_race_other",
			product:      prodID,
		}
		// Swap customer on factOther so it disagrees with existingOtherID's custOther.
		factOther.d.Customer = billing.CustomerID(custSame)

		rowSame := newLandRow(0, factSame, now, now)
		rowOther := newLandRow(1, factOther, now, now)
		facts := map[uuid.UUID]subFact{
			rowSame.ID:  factSame,
			rowOther.ID: factOther,
		}
		_, gotRaced, lerr := l.landFresh(ctx, []landRow{rowSame, rowOther}, facts)
		if lerr != nil {
			return lerr
		}
		raced = gotRaced
		return nil
	}))

	require.Len(t, raced, 1, "same-customer conflict must be routed to merge path instead of refused")
	require.Equal(t, existingSameID, raced[0].sub.ID)
	require.Equal(t, "src-same", raced[0].f.d.SourceID)
	require.NotContains(t, res.Blocked, "src-same", "same-customer race must never be refused as schedule_held")
	require.Contains(t, res.Blocked, "src-other")
	require.Contains(t, res.Reasons["src-other"], string(billing.ImportReasonForeignCustomer))
}

func TestPaymentMethodsSavepointHandlesConcurrent23505(t *testing.T) {
	database, schema, logger := openImportConcurrencyDB(t, "imp_pm_sp")
	ctx := t.Context()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	custID := uuid.New()

	_, err := database.DataPool().Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "imp-pm-"+uuid.NewString()[:8])
	require.NoError(t, err)
	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "stripe-main", Rail: "stripe", Environment: "test", AccountID: "acct_pm_sp",
		}); err != nil {
			return err
		}
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		return err
	}))

	// Pre-create the exact card that createPaymentMethod will attempt to insert,
	// simulating a concurrent checkout/webhook/vault-hydration creating it after
	// GetPaymentMethodByPSPRefs returned pgx.ErrNoRows.
	existingCardID := uuidutil.NewV7()
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := database.NewWithPgxTx(tx).Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: existingCardID, MerchantID: mid.UUID(), CustomerID: custID, Rail: string(models.RailStripe),
			RailCustomerRef: "cus_race_1", RailMethodRef: "pm_race_1", PspID: &pspID,
			SyncStatus: string(models.SyncStatusVerified), CreatedAt: now, UpdatedAt: now,
		})
		return err
	}))

	pm := DeclaredPaymentMethod{
		SourceID:        "pm-src-race",
		Customer:        billing.CustomerID(custID),
		Rail:            billing.RailStripe,
		RailCustomerRef: "cus_race_1",
		RailMethodRef:   "pm_race_1",
	}

	// Inside a MerchantTx, createPaymentMethod hits real Postgres 23505 on
	// payment_methods_card_vault_instrument_key, rolls back ONLY its savepoint,
	// returns (false, nil), and leaves the outer transaction healthy for the
	// subsequent re-read and commit.
	var gotExisting gen.GetPaymentMethodByPSPRefsRow
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		l := &landing{db: txdb, tx: tx, q: q, log: logger, merchant: mid.UUID(), now: now}
		created, cerr := l.createPaymentMethod(ctx, uuidutil.NewV7(), pspID, pm)
		require.NoError(t, cerr)
		require.False(t, created, "23505 conflict must return created=false without error")

		var lerr error
		gotExisting, lerr = q.GetPaymentMethodByPSPRefs(ctx, gen.GetPaymentMethodByPSPRefsParams{
			MerchantID: mid.UUID(), PspID: pspID, RailCustomerRef: pm.RailCustomerRef, RailMethodRef: pm.RailMethodRef,
		})
		return lerr
	}))
	require.Equal(t, existingCardID, gotExisting.ID)
	require.Equal(t, custID, gotExisting.CustomerID)
}
