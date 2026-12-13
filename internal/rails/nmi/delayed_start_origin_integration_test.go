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
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestLandNMIRecordClampsFutureDelayedStartDateAndMRR(t *testing.T) {
	database, schema := testNMIPostgres(t, "nmi_future_start")
	now := time.Date(2026, 12, 13, 0, 37, 12, 0, time.UTC)
	futureStart := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	wantOrigin := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()

	_, err := database.DataPool().Exec(t.Context(),
		`INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "future-start-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(t.Context(), mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-live", Rail: "nmi", Environment: "live", AccountID: "gw-delay",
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

	rec := nmiint.V5Subscription{
		ID:               "sched_delayed_future",
		CustomerVaultID:  "vault_delayed_1",
		DelayedCondition: "active",
		StartDate:        futureStart.Format("2006-01-02"),
		NextBillingDate:  futureStart.Format("2006-01-02"),
		Amount:           "23.00",
		Plan: &nmiint.V5Plan{
			ID:           "plan_30d",
			DayFrequency: "30",
		},
	}

	var subID uuid.UUID
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var why string
		var lerr error
		subID, why, lerr = landNMIRecord(ctx, database, mid.UUID(), pspID, custID, rec, true, nil, now)
		require.Empty(t, why)
		return lerr
	}))
	require.NotEqual(t, uuid.Nil, subID)

	var status string
	var startedAt, periodEnd time.Time
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT status, started_at, current_period_ends_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), subID).Scan(&status, &startedAt, &periodEnd))
	require.Equal(t, "active", status)
	require.False(t, startedAt.After(now), "active delayed-start subscription must never have started_at > now")
	require.True(t, startedAt.Equal(wantOrigin), "expected started_at=%s, got %s", wantOrigin, startedAt)
	require.True(t, periodEnd.Equal(futureStart))

	// Rebuilding MRR must not emit any future-dated mrr_movement_lines rows.
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		return mrrhistory.RebuildSubscriptionsMRR(ctx, database.NewWithPgxTx(tx).Gen(ctx), mid.UUID(), []uuid.UUID{subID}, now)
	}))
	var futureMRR int
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FROM `+schema+`.mrr_movement_lines WHERE merchant_id = $1 AND subscription_id = $2 AND occurred_at > $3`,
		mid.UUID(), subID, now).Scan(&futureMRR))
	require.Zero(t, futureMRR, "mrr_movement_lines must not contain future-dated rows for delayed-start subscriptions")

	// Defense-in-depth: MaterializeSubscription directly clamps any future StartedAt <= now.
	farFuture := now.Add(45 * 24 * time.Hour)
	var matID uuid.UUID
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		res, merr := (&reconcile.PGLocalWriter{DB: database, Now: func() time.Time { return now }}).MaterializeSubscription(ctx, reconcile.MaterializeSubscriptionAction{
			Provider:           reconcile.ProviderNMI,
			PspID:              pspID,
			Rail:               "nmi",
			RailSubscriptionID: "sched_materialize_clamp",
			CustomerID:         custID,
			PriceID:            priceID,
			ProductID:          prodID,
			Status:             "active",
			PeriodEndsAt:       &farFuture,
			StartedAt:          farFuture,
			StartStated:        true,
		})
		matID = res.SubscriptionID
		return merr
	}))
	var clampedStart time.Time
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT started_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), matID).Scan(&clampedStart))
	require.True(t, clampedStart.Equal(now), "MaterializeSubscription must clamp future StartedAt to now")
}
