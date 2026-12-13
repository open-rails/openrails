//go:build integration

package nmi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func TestRecordNMIHistoryResolvesAlreadyLandedScheduleAndRecordsPayments(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	renewalAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	nextDue := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	database, schema, mid, pspID, prodID, priceID, custID := seedNMIWebhookFixture(t, "nmi_land_race", now)
	mctx := merchant.WithID(t.Context(), mid)
	pmID := uuid.New()
	racedLiveSubID := uuid.New()
	racedEndedSubID := uuid.New()

	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.price_psp_bindings (merchant_id, price_id, psp_id, rail, plan_id, configuration)
			 VALUES ($1, $2, $3, 'nmi', 'plan_race_monthly', '{}'::jsonb)`,
			mid.UUID(), priceID, pspID); err != nil {
			return err
		}
		_, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: mid.UUID(), CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault_race_1", RailMethodRef: "1", PspID: &pspID, CreatedAt: started, UpdatedAt: started,
		})
		return err
	}))

	clk := clockwork.NewFakeClockAt(now)
	lc := subscriptions.NewSubscriptionLifecycleService(
		database,
		catalog.NewProductService(database),
		catalog.NewPriceService(database),
		entitlements.NewEntitlementService(database, clk),
		payments.NewPaymentService(database, clk),
		clk,
	)

	// Simulate the concurrent import + psp_history race:
	// placeNMICharges sees neither schedule in billing.subscriptions, so
	// recordNMIHistory calls landNMISchedule -> GetSubscription. While
	// GetSubscription is in flight, the concurrent import inserts both rows
	// (one live, one already ended) right before landNMIRecord runs.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subscriptions/sched_race_live":
			_, err := database.DataPool().Exec(t.Context(),
				`INSERT INTO `+schema+`.subscriptions (
					merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id,
					rail, collection_policy, card_subscription, rail_subscription_id, status,
					started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot
				) VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, 'sched_race_live', 'active', $8, $9, $10, true)
				ON CONFLICT DO NOTHING`,
				mid.UUID(), racedLiveSubID, custID, prodID, priceID, pmID, pspID, started, renewalAt, nextDue)
			require.NoError(t, err)
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(nmiint.V5Subscription{
				ID:               "sched_race_live",
				CustomerVaultID:  "vault_race_1",
				DelayedCondition: "active",
				StartDate:        started.Format("2006-01-02"),
				NextBillingDate:  nextDue.Format("2006-01-02"),
				Amount:           "10.00",
				Plan:             &nmiint.V5Plan{ID: "plan_race_monthly", DayFrequency: "30"},
			}))
		case "/subscriptions/sched_race_deleted":
			_, err := database.DataPool().Exec(t.Context(),
				`INSERT INTO `+schema+`.subscriptions (
					merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id,
					rail, collection_policy, card_subscription, rail_subscription_id, status,
					started_at, ended_at, end_reason, provider_access_default_snapshot
				) VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, 'sched_race_deleted', 'ended', $8, $9, 'unknown', true)
				ON CONFLICT DO NOTHING`,
				mid.UUID(), racedEndedSubID, custID, prodID, priceID, pmID, pspID, started, renewalAt)
			require.NoError(t, err)
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(nmiint.V5Subscription{
				ID:               "sched_race_deleted",
				CustomerVaultID:  "vault_race_1",
				DelayedCondition: "inactive",
				StartDate:        started.Format("2006-01-02"),
				Amount:           "10.00",
				Plan:             &nmiint.V5Plan{ID: "plan_race_monthly", DayFrequency: "30"},
			}))
		default:
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<nm_response></nm_response>`))
		}
	}))
	t.Cleanup(srv.Close)

	client, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), mid.UUID(), pspID, "gw-race", &billing.NMIPSP{
		SecurityKey: "sec_key",
		Environment: billing.EnvironmentTest,
	})
	require.NoError(t, err)
	client.LoopbackFixture = true
	client.QueryURL = srv.URL
	client.V5BaseURL = srv.URL

	raw := []nmiint.QueryTransaction{
		{
			TransactionID:   "txn_race_live_1",
			SubscriptionID:  "sched_race_live",
			CustomerVaultID: "vault_race_1",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount:     "10.00",
				ActionType: "sale",
				Date:       renewalAt.Format(nmiint.QueryTimeFormat),
				Success:    "1",
			}},
		},
		{
			TransactionID:   "txn_race_deleted_1",
			SubscriptionID:  "sched_race_deleted",
			CustomerVaultID: "vault_race_1",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount:     "10.00",
				ActionType: "sale",
				Date:       renewalAt.Format(nmiint.QueryTimeFormat),
				Success:    "1",
			}},
		},
	}

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, raw, true, nil, now)
	}))

	// Both payments must be recorded on the concurrently-landed subscriptions.
	var liveSubID uuid.UUID
	var liveAmt int64
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT subscription_id, amount FROM `+schema+`.payments WHERE merchant_id = $1 AND transaction_id = 'txn_race_live_1'`,
		mid.UUID()).Scan(&liveSubID, &liveAmt))
	require.Equal(t, racedLiveSubID, liveSubID)
	require.Equal(t, int64(10_000_000), liveAmt)

	var deletedSubID uuid.UUID
	var deletedAmt int64
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT subscription_id, amount FROM `+schema+`.payments WHERE merchant_id = $1 AND transaction_id = 'txn_race_deleted_1'`,
		mid.UUID()).Scan(&deletedSubID, &deletedAmt))
	require.Equal(t, racedEndedSubID, deletedSubID)
	require.Equal(t, int64(10_000_000), deletedAmt)

	// Zero provider.unapplied incidents may be raised for either already-landed schedule.
	var unapplied int
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FROM `+schema+`.incidents WHERE merchant_id = $1 AND type = $2`,
		mid.UUID(), incidents.ProviderUnapplied).Scan(&unapplied))
	require.Zero(t, unapplied, "already-landed schedules must resolve existing subscription_id with zero provider.unapplied incidents")

	// Direct landNMIRecord call when the live schedule already has provider_read_at set
	// must also resolve cleanly and return the existing subscription id.
	_, err = database.DataPool().Exec(t.Context(),
		`UPDATE `+schema+`.subscriptions SET provider_read_at = $3 WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), racedLiveSubID, now)
	require.NoError(t, err)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		gotID, why, lerr := landNMIRecord(ctx, database, mid.UUID(), pspID, custID, nmiint.V5Subscription{
			ID:              "sched_race_live",
			CustomerVaultID: "vault_race_1",
			StartDate:       started.Format("2006-01-02"),
			NextBillingDate: nextDue.Format("2006-01-02"),
			Amount:          "10.00",
			Plan:            &nmiint.V5Plan{ID: "plan_race_monthly", DayFrequency: "30"},
		}, true, nil, now)
		require.NoError(t, lerr)
		require.Empty(t, why)
		require.Equal(t, racedLiveSubID, gotID)
		return nil
	}))
}
