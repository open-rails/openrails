//go:build integration

package ccbill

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
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestApplyHistoryRecordsPaymentsIdempotentlyAndBoundsPeriod(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "ccbill_hist_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "CCBill Hist"}},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)
	merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	database.SetMerchantConfig(merchSvc)
	pspID := uuid.New()
	prodUSD := uuid.New()
	priceUSD := uuid.New()
	prodEUR := uuid.New()
	priceEUR := uuid.New()
	cust1, cust2, cust3 := uuid.New(), uuid.New(), uuid.New()
	subUnknown, subPriced, subEUR := uuid.New(), uuid.New(), uuid.New()
	futureNext := now.Add(20 * 24 * time.Hour)
	existingEnd := now.Add(15 * 24 * time.Hour)
	existingStart := existingEnd.Add(-30 * 24 * time.Hour)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		pool := database.DataPool()
		if _, err := pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "ccbill-hist-"+uuid.NewString()[:8]); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'ccbill-main', 'ccbill', 'live', '945280')`, mid.UUID(), pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro-usd', 'Pro USD', 1, false, ARRAY['pro:usd']), ($1, $3, 'pro-eur', 'Pro EUR', 1, false, ARRAY['pro:eur'])`, mid.UUID(), prodUSD, prodEUR); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, provider_owned, provider_psp_id, provider_snapshot, archived, revision, edits, amount, currency, billing_interval_hours, provider_access_default)
			VALUES ($1, $2, $3, 'usd-30d', 'price_cc_usd30', 'fixed', true, $6::uuid, jsonb_build_object('psp_id', $6::uuid::text), false, 1, 0, 23000000, 'USD', 720, true),
			       ($1, $4, $5, 'eur-30d', 'price_cc_eur30', 'fixed', true, $6::uuid, jsonb_build_object('psp_id', $6::uuid::text), false, 1, 0, 23000000, 'EUR', 720, true)`,
			mid.UUID(), priceUSD, prodUSD, priceEUR, prodEUR, pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.price_psp_bindings (merchant_id, price_id, psp_id, rail, configuration, flex_id, recurring_billing_option_id)
			VALUES ($1, $2, $3, 'ccbill', '{}'::jsonb, 'flex_usd', 'opt_usd'), ($1, $4, $3, 'ccbill', '{}'::jsonb, 'flex_eur', 'opt_eur')`,
			mid.UUID(), priceUSD, pspID, priceEUR); err != nil {
			return err
		}
		for _, cid := range []uuid.UUID{cust1, cust2, cust3} {
			if _, err := pool.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid); err != nil {
				return err
			}
		}
		// 1. Active unpriced CCBill sub with NULL current_period_ends_at + future mirrored provider_schedules
		// (StampProviderRead fell back started_at to import time when viewSubscriptionStatus ran first).
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', false, '012345', 'active', $6, $6, true)`,
			mid.UUID(), subUnknown, cust1, prodUSD, pspID, now.Add(-time.Hour)); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, next_billing_at, observed_at, observation_source)
			VALUES ($1, $2, 'ccbill', '012345', 'active', '2', $3, $4, 'probe')`,
			mid.UUID(), pspID, futureNext, now.Add(-time.Hour)); err != nil {
			return err
		}
		// 2. Active already-priced CCBill sub with an existing webhook payment (tx 9001) to prove zero duplication.
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, '022222', 'active', $7, $8, $9, $10, true)`,
			mid.UUID(), subPriced, cust2, prodUSD, priceUSD, pspID, now.Add(-90*24*time.Hour), existingStart, existingEnd, now.Add(-time.Hour)); err != nil {
			return err
		}
		webhookInvID := uuid.New()
		webhookAt := now.Add(-3 * 24 * time.Hour)
		if _, err := pool.Exec(ctx, `INSERT INTO billing.invoices (id, merchant_id, customer_id, subscription_id, psp_id, origin, subscription_bill_kind, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, period_starts_at, period_ends_at, due_at, completed_at, finalized_at)
			VALUES ($1, $2, $3, $4, $5, 'subscription', 'renewal', 'paid', 'USD', 23000000, 23000000, 100, 'succeeded', 'charge_automatically', 'provider', $6, $7, $6, $6, $6)`,
			webhookInvID, mid.UUID(), cust2, subPriced, pspID, webhookAt, webhookAt.Add(30*24*time.Hour)); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.payments (merchant_id, id, customer_id, psp_id, subscription_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'ccbill', '9001', 23000000, 'USD', $7)`,
			mid.UUID(), uuid.New(), cust2, pspID, subPriced, webhookInvID, webhookAt); err != nil {
			return err
		}
		// 3. EUR CCBill sub: USD accounting amounts must never be written onto a EUR subscription.
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, '033333', 'active', $7, $8, true)`,
			mid.UUID(), subEUR, cust3, prodEUR, priceEUR, pspID, now.Add(-60*24*time.Hour), now.Add(-time.Hour)); err != nil {
			return err
		}
		return nil
	}))

	signupAt := now.Add(-35 * 24 * time.Hour)
	rebillAt := now.Add(-5 * 24 * time.Hour)
	refundAt := rebillAt.Add(2 * time.Hour)
	webhookAt := now.Add(-3 * 24 * time.Hour)
	newRebillAt := now.Add(-2 * 24 * time.Hour)
	chargebackAt := newRebillAt.Add(3 * time.Hour)

	rows := []ccbillint.DataLinkExportRow{
		{
			TransactionType: ccbillint.DataLinkTxnNew,
			Fields: []string{
				"NEW", "945280", "0001", "12345", signupAt.Format("2006-01-02 15:04:05"),
				"Ann", "Lee", "ann", "pw", "1 Main", "Town", "AZ", "85001", "US",
				"ann@example.com", "", "ACTIVE", "2.95", "5", "23.00", "30", "Y", "VISA", "", "",
			},
		},
		{
			TransactionType: ccbillint.DataLinkTxnRebill,
			Fields:          []string{"REBILL", "945280", "0001", "12345", rebillAt.Format("2006-01-02 15:04:05"), "05001", "23.00"},
		},
		{
			TransactionType: ccbillint.DataLinkTxnRefund,
			Fields:          []string{"REFUND", "945280", "0001", "12345", refundAt.Format("2006-01-02 15:04:05"), "23.00"},
		},
		// Already recorded by webhook (padded leading zero -> canonical "9001").
		{
			TransactionType: ccbillint.DataLinkTxnRebill,
			Fields:          []string{"REBILL", "945280", "0001", "22222", webhookAt.Format("2006-01-02 15:04:05"), "09001", "23.00"},
		},
		{
			TransactionType: ccbillint.DataLinkTxnRebill,
			Fields:          []string{"REBILL", "945280", "0001", "22222", newRebillAt.Format("2006-01-02 15:04:05"), "09002", "23.00"},
		},
		{
			TransactionType: ccbillint.DataLinkTxnChargeback,
			Fields:          []string{"CHARGEBACK", "945280", "0001", "22222", chargebackAt.Format("2006-01-02 15:04:05"), "23.00"},
		},
		// EUR subscription rebill must be skipped safely.
		{
			TransactionType: ccbillint.DataLinkTxnRebill,
			Fields:          []string{"REBILL", "945280", "0001", "33333", newRebillAt.Format("2006-01-02 15:04:05"), "07001", "23.00"},
		},
	}

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return ApplyHistory(ctx, database, mid.UUID(), pspID, rows, now)
	}))

	// Verify subUnknown was priced, started, bounded to futureNext, and has NEW + REBILL + REFUND payments.
	var gotUnknown gen.BillingSubscription
	var unknownPays, pricedPays, eurPays []gen.BillingPayment
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		var err error
		gotUnknown, err = q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subUnknown})
		if err != nil {
			return err
		}
		unknownPays, err = q.ListPaymentsPage(ctx, gen.ListPaymentsPageParams{MerchantID: mid.UUID(), SubscriptionID: &subUnknown, RowLimit: 20})
		if err != nil {
			return err
		}
		pricedPays, err = q.ListPaymentsPage(ctx, gen.ListPaymentsPageParams{MerchantID: mid.UUID(), SubscriptionID: &subPriced, RowLimit: 20})
		if err != nil {
			return err
		}
		eurPays, err = q.ListPaymentsPage(ctx, gen.ListPaymentsPageParams{MerchantID: mid.UUID(), SubscriptionID: &subEUR, RowLimit: 20})
		return err
	}))

	require.NotNil(t, gotUnknown.PriceID)
	require.Equal(t, priceUSD, *gotUnknown.PriceID)
	require.NotNil(t, gotUnknown.StartedAt)
	require.True(t, gotUnknown.StartedAt.UTC().Equal(signupAt))
	require.NotNil(t, gotUnknown.CurrentPeriodEndsAt, "active CCBill sub with future provider_schedules.next_billing_at must populate current_period_ends_at")
	require.True(t, gotUnknown.CurrentPeriodEndsAt.UTC().Equal(futureNext))

	require.Len(t, unknownPays, 3, "expected NEW + REBILL + REFUND rows in billing.payments")
	var hasNew, hasRebill, hasRefund bool
	var rebillPayID uuid.UUID
	for _, p := range unknownPays {
		switch {
		case p.TransactionID == "datalink:new:12345":
			hasNew = true
			require.Equal(t, int64(2950000), p.Amount)
			require.Nil(t, p.ReversalKind)
		case p.TransactionID == "5001":
			hasRebill = true
			rebillPayID = p.ID
			require.Equal(t, int64(23000000), p.Amount)
			require.Nil(t, p.ReversalKind)
		case p.ReversalKind != nil && *p.ReversalKind == "refund":
			hasRefund = true
			require.Equal(t, int64(-23000000), p.Amount)
			require.NotNil(t, p.RefundedPaymentID)
		}
	}
	require.True(t, hasNew && hasRebill && hasRefund, "expected NEW, REBILL, and REFUND rows")
	for _, p := range unknownPays {
		if p.ReversalKind != nil && *p.ReversalKind == "refund" {
			require.Equal(t, rebillPayID, *p.RefundedPaymentID)
		}
	}

	require.Len(t, pricedPays, 3, "expected existing webhook 9001 (no dup) + new 9002 + chargeback")
	var count9001, count9002, countCB int
	for _, p := range pricedPays {
		switch {
		case p.TransactionID == "9001":
			count9001++
		case p.TransactionID == "9002":
			count9002++
		case p.ReversalKind != nil && *p.ReversalKind == "chargeback":
			countCB++
			require.Equal(t, int64(-23000000), p.Amount)
		}
	}
	require.Equal(t, 1, count9001, "webhook payment 9001 must never be duplicated by DataLink")
	require.Equal(t, 1, count9002)
	require.Equal(t, 1, countCB)
	require.Empty(t, eurPays, "USD accounting DataLink row must not write payments onto a EUR subscription")

	// Replay ApplyHistory with the exact same rows: must be 100% idempotent with zero duplicates.
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return ApplyHistory(ctx, database, mid.UUID(), pspID, rows, now.Add(time.Minute))
	}))
	var totalPayments int
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1`, mid.UUID()).Scan(&totalPayments))
	require.Equal(t, 6, totalPayments, "replaying ApplyHistory must create zero duplicate payments")
}
