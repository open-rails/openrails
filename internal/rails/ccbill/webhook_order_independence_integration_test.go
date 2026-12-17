//go:build integration

package ccbill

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
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

func seedCCBillWebhookFixture(t *testing.T, prefix string, now time.Time) (*db.DB, string, billing.MerchantID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	require.NoError(t, database.BindInsertOnlyRiver(ctx, schema))

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), prefix+"-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "ccbill-live", Rail: "ccbill", Environment: "live", AccountID: "945280",
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`,
			mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'ccbill_monthly', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID); err != nil {
			return err
		}
		return nil
	}))

	return database, schema, mid, pspID, prodID, priceID, custID
}

func TestCCBillOutOfOrderLifecycleEventsParkAndReplay(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	database, schema, mid, pspID, prodID, priceID, custID := seedCCBillWebhookFixture(t, "ccbill_ooo", now)
	ctx := db.WithPSPID(merchant.WithID(t.Context(), mid), pspID)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := clockwork.NewFakeClockAt(now)
	subRepo := subscriptions.NewSubscriptionRepo(database, clock)
	paySvc := payments.NewPaymentService(database, clock)

	const railSubID = "0998877665544332299"
	cause := blocks.SubscriptionUnknown(pspID, rails.SubscriptionKey(string(models.RailCCBill), railSubID))

	cases := []struct {
		eventType CCBillWebhookEventType
		body      string
	}{
		{
			eventType: EventTypeCancellation,
			body:      fmt.Sprintf(`{"subscriptionId":"%s","clientAccnum":"945280","clientSubacc":"0001","timestamp":"%s","source":"failedRB","reason":"Failed Rebill"}`, railSubID, now.Format(time.DateTime)),
		},
		{
			eventType: EventTypeRenewalFailure,
			body:      fmt.Sprintf(`{"subscriptionId":"%s","transactionId":"0912233445566779988","clientAccnum":"945280","clientSubacc":"0001","timestamp":"%s","nextRetryDate":"2026-12-14","renewalDate":"2026-12-11","failureCode":"51","failureReason":"Declined"}`, railSubID, now.Format(time.DateTime)),
		},
		{
			eventType: EventTypeUserReactivation,
			body:      fmt.Sprintf(`{"subscriptionId":"%s","transactionId":"0912233445566779989","clientAccnum":"945280","clientSubacc":"0001","email":"secret@example.com","nextRenewalDate":"2027-01-11"}`, railSubID),
		},
		{
			eventType: EventTypeBillingDateChange,
			body:      fmt.Sprintf(`{"subscriptionId":"%s","clientAccnum":"945280","clientSubacc":"0001","timestamp":"%s","nextRenewalDate":"2027-01-15"}`, railSubID, now.Format(time.DateTime)),
		},
	}

	for _, tc := range cases {
		svc := &CCBillWebhookService{
			DB:               database,
			Clock:            clock,
			SubscriptionRepo: subRepo,
			PaymentService:   paySvc,
			Log:              logger,
			Data: CCBillWebhookEvent{
				EventType: tc.eventType,
				EventBody: json.RawMessage(tc.body),
			},
		}
		require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			return svc.handleCCBillWebhookDispatch(ctx)
		}))
	}

	// All four out-of-order events must be parked under SubscriptionUnknown,
	// preserving non-PII schedule/cancel fields while stripping PII like email.
	var cancelFacts blocks.OrphanFacts
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		items, err := blocks.PlaceRecords(ctx, database.Gen(ctx), mid.UUID(), cause, "", 20)
		require.NoError(t, err)
		require.Len(t, items, 4)
		for _, item := range items {
			require.NotContains(t, string(item.Body), "secret@example.com")
			var facts blocks.OrphanFacts
			require.NoError(t, json.Unmarshal(item.Body, &facts))
			var eventFields map[string]any
			require.NoError(t, json.Unmarshal(facts.Event, &eventFields))
			if facts.EventType == string(EventTypeCancellation) {
				cancelFacts = facts
				require.Equal(t, "failedRB", eventFields["source"])
			}
			if facts.EventType == string(EventTypeBillingDateChange) {
				require.Equal(t, "2027-01-15", eventFields["nextRenewalDate"])
			}
		}
		return nil
	}))
	require.Equal(t, string(EventTypeCancellation), cancelFacts.EventType)

	// Subscription lands later; replaying the kept Cancellation converges it to ended.
	subID := uuid.New()
	periodEnd := now.Add(15 * 24 * time.Hour)
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', true, $7, 'active', $8, $8, $9)`,
			mid.UUID(), subID, custID, prodID, priceID, pspID, railSubID, now.Add(-15*24*time.Hour), periodEnd)
		return err
	}))

	replaySvc := &CCBillWebhookService{
		DB:               database,
		Clock:            clock,
		SubscriptionRepo: subRepo,
		PaymentService:   paySvc,
		Log:              logger,
		Data: CCBillWebhookEvent{
			EventType: CCBillWebhookEventType(cancelFacts.EventType),
			EventBody: cancelFacts.Event,
		},
	}
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		return replaySvc.handleCCBillWebhookDispatch(ctx)
	}))

	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		sub, err := subRepo.GetByID(ctx, subID)
		require.NoError(t, err)
		require.Equal(t, models.StatusEnded, sub.Status)
		require.NotNil(t, sub.EndReason)
		require.Equal(t, models.EndReasonDunningExhausted, *sub.EndReason)
		return nil
	}))
}

func TestCCBillIgnoredExpirationDoesNotCorruptProviderSchedule(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	paidUntil := now.Add(15 * 24 * time.Hour)
	database, schema, mid, pspID, prodID, priceID, custID := seedCCBillWebhookFixture(t, "ccbill_exp_keep", now)
	ctx := db.WithPSPID(merchant.WithID(t.Context(), mid), pspID)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := clockwork.NewFakeClockAt(now)
	subRepo := subscriptions.NewSubscriptionRepo(database, clock)

	const railSubID = "0998877665544332200"
	subID := uuid.New()
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', true, $7, 'active', $8, $8, $9)`,
			mid.UUID(), subID, custID, prodID, priceID, pspID, railSubID, now.Add(-15*24*time.Hour), paidUntil); err != nil {
			return err
		}
		return reconcile.MirrorProviderSchedule(ctx, gen.New(tx), mid.UUID(), pspID, reconcile.ProviderCCBill, reconcile.RemoteSubscription{
			RailSubscriptionID: railSubID,
			Status:             reconcile.SubscriptionStatusActive,
			RawStatus:          "RenewalSuccess",
			NextBillingAt:      &paidUntil,
		}, now.Add(-time.Hour), reconcile.ObservationSourceWebhook, nil)
	}))

	// Expiration arrives while still inside paid period: ignored, and provider_schedules must remain active.
	svc := &CCBillWebhookService{
		DB:               database,
		Clock:            clock,
		SubscriptionRepo: subRepo,
		Log:              logger,
		Data: CCBillWebhookEvent{
			EventType: EventTypeExpiration,
			EventBody: json.RawMessage(fmt.Sprintf(`{"subscriptionId":"%s","clientAccnum":"945280","clientSubacc":"0001"}`, railSubID)),
		},
	}
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		return svc.handleExpiration(ctx)
	}))

	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		sub, err := subRepo.GetByID(ctx, subID)
		require.NoError(t, err)
		require.Equal(t, models.StatusActive, sub.Status)

		var scheduleStatus string
		err = database.DataPool().QueryRow(ctx,
			`SELECT status FROM `+schema+`.provider_schedules WHERE merchant_id = $1 AND psp_id = $2 AND rail_subscription_id = $3`,
			mid.UUID(), pspID, railSubID).Scan(&scheduleStatus)
		require.NoError(t, err)
		require.Equal(t, "active", scheduleStatus, "ignored CCBill expiration must not overwrite provider_schedules to canceled")
		return nil
	}))
}
