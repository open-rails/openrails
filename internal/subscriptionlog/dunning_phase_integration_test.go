//go:build integration

package subscriptionlog_test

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
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

func TestRecordDunningPhaseChangeEmitsChangeLogMRRAndHostEvent(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "sublog_dunning_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	mctx := merchant.WithID(ctx, mid)
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()
	subID := uuid.New()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	periodStart := now.AddDate(0, -1, 0)
	periodEnd := now.Add(-24 * time.Hour)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "sublog-"+uuid.NewString()[:8])
	require.NoError(t, err)

	var subRow gen.BillingSubscription
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		if _, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'acct_1')`, mid.UUID(), pspID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived)
			VALUES ($1, $2, 'prod-1', 'Prod 1', 'core', 1, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
			VALUES ($1, $2, $3, 'p-1', 'prod-1:p-1', 'fixed', 20000000, 'USD', 1, false, 1, 0)`,
			mid.UUID(), priceID, prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
			return err
		}
		subRow, err = subscriptionlog.Create(ctx, q, subscriptionlog.By(ctx, "created"), gen.CreateSubscriptionParams{
			ID:                    subID,
			MerchantID:            mid.UUID(),
			CustomerID:            custID,
			ProductID:             prodID,
			PriceID:               &priceID,
			Status:                string(models.StatusPastDue),
			StartedAt:             &periodStart,
			CurrentPeriodStartsAt: &periodStart,
			CurrentPeriodEndsAt:   &periodEnd,
			Rail:                  string(models.RailNMI),
			RailSubscriptionID:    "nmi-sub-phase-1",
			PspID:                 pspID,
			CollectionPolicy:      string(models.CollectionPolicyNMISchedule),
			CardSubscription:      true,
			CreatedAt:             now,
			UpdatedAt:             now,
		})
		return err
	})
	require.NoError(t, err)

	// Transition retrying -> awaiting_method via pure case change.
	t1 := now.Add(time.Hour)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		return subscriptionlog.RecordDunningPhaseChange(ctx, q, &subRow,
			models.DunningStateRetrying, models.DunningStateAwaitingMethod,
			t1, subscriptionlog.By(ctx, "renewal_declined"))
	})
	require.NoError(t, err)

	// Verify subscription_changes recorded from_dunning_state='retrying' -> to_dunning_state='awaiting_method'.
	var fromDS, toDS *string
	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT from_dunning_state, to_dunning_state
		FROM billing.subscription_changes
		WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'status' AND decision = 'renewal_declined'
		ORDER BY id DESC LIMIT 1`,
		mid.UUID(), subID).Scan(&fromDS, &toDS))
	require.NotNil(t, fromDS)
	require.Equal(t, "retrying", *fromDS)
	require.NotNil(t, toDS)
	require.Equal(t, "awaiting_method", *toDS)

	// Verify derived MRR risk reason reflects 'needs_payment_method' from subscription_changes.
	var riskReason *string
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT n.risk_reason FROM `+mrrhistory.NowSQL("$1::uuid", "", "$2::timestamptz")+` n WHERE n.subscription_id = $3`,
		mid.UUID(), t1.Add(time.Minute), subID).Scan(&riskReason))
	require.NotNil(t, riskReason)
	require.Equal(t, "needs_payment_method", *riskReason)

	// Verify host_events recorded subscription.updated with dunning_state = 'awaiting_method'.
	var eventType string
	var rawData []byte
	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT event_type, data
		FROM billing.eventlog_events
		WHERE merchant_id = $1 AND subject_id = $2 AND event_type = 'subscription.updated'
		ORDER BY "position" DESC LIMIT 1`,
		mid.UUID(), billing.SubscriptionID(subID).String()).Scan(&eventType, &rawData))
	require.Equal(t, "subscription.updated", eventType)
	var ev billing.SubscriptionHostEvent
	require.NoError(t, json.Unmarshal(rawData, &ev))
	require.NotNil(t, ev.DunningState)
	require.Equal(t, billing.DunningStateAwaitingMethod, *ev.DunningState)

	// Transition awaiting_method -> retrying restores risk_reason = 'past_due'.
	t2 := now.Add(2 * time.Hour)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		return subscriptionlog.RecordDunningPhaseChange(ctx, q, &subRow,
			models.DunningStateAwaitingMethod, models.DunningStateRetrying,
			t2, subscriptionlog.By(ctx, "method_replaced"))
	})
	require.NoError(t, err)
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT n.risk_reason FROM `+mrrhistory.NowSQL("$1::uuid", "", "$2::timestamptz")+` n WHERE n.subscription_id = $3`,
		mid.UUID(), t2.Add(time.Minute), subID).Scan(&riskReason))
	require.NotNil(t, riskReason)
	require.Equal(t, "past_due", *riskReason)
}
