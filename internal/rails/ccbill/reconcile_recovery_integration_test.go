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
	subUnknown, subPriced, subEUR, subScheduleOnly := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	cust4 := uuid.New()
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
		for _, cid := range []uuid.UUID{cust1, cust2, cust3, cust4} {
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
		// 4. Active CCBill sub with only an old historical NEW (expired period) + fresh future provider_schedules:
		// must still be bounded to futureNext from provider_schedules.
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', false, '044444', 'active', $6, $6, true)`,
			mid.UUID(), subScheduleOnly, cust4, prodUSD, pspID, now.Add(-time.Hour)); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, next_billing_at, observed_at, observation_source)
			VALUES ($1, $2, 'ccbill', '044444', 'active', '2', $3, $4, 'probe')`,
			mid.UUID(), pspID, futureNext, now.Add(-time.Hour)); err != nil {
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
		// Historical NEW only (initial period already ended before now) + fresh future provider_schedules.
		{
			TransactionType: ccbillint.DataLinkTxnNew,
			Fields: []string{
				"NEW", "945280", "0001", "44444", signupAt.Format("2006-01-02 15:04:05"),
				"Bea", "Ray", "bea", "pw", "2 Main", "Town", "AZ", "85001", "US",
				"bea@example.com", "", "ACTIVE", "2.95", "5", "23.00", "30", "Y", "VISA", "", "",
			},
		},
	}

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return ApplyHistory(ctx, database, mid.UUID(), pspID, rows, now)
	}))

	// Verify subUnknown was priced, started, advanced to its paid REBILL period, and has NEW + REBILL + REFUND payments;
	// verify subScheduleOnly was bounded to futureNext from its fresh provider_schedules row.
	var gotUnknown, gotScheduleOnly gen.BillingSubscription
	var unknownPays, pricedPays, eurPays []gen.BillingPayment
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		var err error
		gotUnknown, err = q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subUnknown})
		if err != nil {
			return err
		}
		gotScheduleOnly, err = q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subScheduleOnly})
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
	wantUnknownStart := rebillAt.UTC().Truncate(24 * time.Hour)
	wantUnknownEnd := wantUnknownStart.Add(30 * 24 * time.Hour)
	require.NotNil(t, gotUnknown.CurrentPeriodEndsAt, "active CCBill sub with live paid REBILL must populate current_period_ends_at from paid invoice")
	require.True(t, gotUnknown.CurrentPeriodEndsAt.UTC().Equal(wantUnknownEnd), "expected paid REBILL period end %s, got %s", wantUnknownEnd, gotUnknown.CurrentPeriodEndsAt.UTC())

	require.NotNil(t, gotScheduleOnly.CurrentPeriodEndsAt, "active CCBill sub with fresh future provider_schedules.next_billing_at must populate current_period_ends_at")
	require.True(t, gotScheduleOnly.CurrentPeriodEndsAt.UTC().Equal(futureNext))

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

	require.Len(t, pricedPays, 2, "the two charges are booked, while the anonymous chargeback cannot name one")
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
	require.Zero(t, countCB)
	require.Empty(t, eurPays, "USD accounting DataLink row must not write payments onto a EUR subscription")

	// Verify every recorded REBILL payment has a matching approved payment_attempts row.
	var missingAttempts int
	require.NoError(t, database.DataPool().QueryRow(ctx, `
		SELECT count(*)
		FROM `+schema+`.payments p
		JOIN `+schema+`.invoices i ON i.merchant_id = p.merchant_id AND i.id = p.invoice_id
		WHERE p.merchant_id = $1
		  AND p.reversal_kind IS NULL
		  AND i.subscription_bill_kind = 'renewal'
		  AND NOT EXISTS (
		      SELECT 1 FROM `+schema+`.payment_attempts a
		      WHERE a.merchant_id = p.merchant_id
		        AND a.outcome = 'approved'
		        AND a.payment_id = p.id
		  )`, mid.UUID()).Scan(&missingAttempts))
	require.Zero(t, missingAttempts, "every settled CCBill DataLink renewal must have an approved payment_attempts row")

	var beforeReplayPayments int
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1`, mid.UUID()).Scan(&beforeReplayPayments))
	require.Equal(t, 6, beforeReplayPayments, "expected 3 (subUnknown) + 2 (subPriced; anonymous chargeback not booked) + 0 (subEUR) + 1 (subScheduleOnly) payments")

	// Replay ApplyHistory with the exact same rows: must be 100% idempotent with zero duplicates.
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return ApplyHistory(ctx, database, mid.UUID(), pspID, rows, now.Add(time.Minute))
	}))
	var totalPayments int
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1`, mid.UUID()).Scan(&totalPayments))
	require.Equal(t, beforeReplayPayments, totalPayments, "replaying ApplyHistory must create zero duplicate payments")
}

func TestApplyHistoryAdvancesPaidPeriodAndRejectsStalePreRenewalProbe(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "ccbill_stale_probe_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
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
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "CCBill Period"}},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)
	merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	database.SetMerchantConfig(merchSvc)

	pspID := uuid.New()
	prodUSD := uuid.New()
	priceUSD := uuid.New()
	custSameDay, custYesterday, custRepair, custDirectStale := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	subSameDay, subYesterday, subRepair, subDirectStale := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	dec11Probe := time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC)
	dec12DayStart := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	dec12DayEnd := time.Date(2026, 12, 12, 23, 59, 59, 0, time.UTC)
	dec11DayStart := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	dec11DayEnd := time.Date(2026, 12, 11, 23, 59, 59, 0, time.UTC)
	jan11 := time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC)
	jan10 := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		pool := database.DataPool()
		if _, err := pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "ccbill-period-"+uuid.NewString()[:8]); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'ccbill-main', 'ccbill', 'live', '945280')`, mid.UUID(), pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro-usd', 'Pro USD', 1, false, ARRAY['pro:usd'])`, mid.UUID(), prodUSD); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, provider_owned, provider_psp_id, provider_snapshot, archived, revision, edits, amount, currency, billing_interval_hours, provider_access_default)
			VALUES ($1, $2, $3, 'usd-30d', 'price_cc_usd30', 'fixed', true, $4::uuid, jsonb_build_object('psp_id', $4::uuid::text), false, 1, 0, 23000000, 'USD', 720, true)`,
			mid.UUID(), priceUSD, prodUSD, pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.price_psp_bindings (merchant_id, price_id, psp_id, rail, configuration, flex_id, recurring_billing_option_id)
			VALUES ($1, $2, $3, 'ccbill', '{}'::jsonb, 'flex_usd', 'opt_usd')`,
			mid.UUID(), priceUSD, pspID); err != nil {
			return err
		}
		for _, cid := range []uuid.UUID{custSameDay, custYesterday, custRepair, custDirectStale} {
			if _, err := pool.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid); err != nil {
				return err
			}
		}
		// (a) Same-day renewal (Dec 12 -> Jan 11) with stale Dec 11 probe (next_billing_at = Dec 12 23:59:59 > now).
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, '081001', 'active', $7, $8, true)`,
			mid.UUID(), subSameDay, custSameDay, prodUSD, priceUSD, pspID, now.Add(-60*24*time.Hour), dec11Probe); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, next_billing_at, observed_at, observation_source)
			VALUES ($1, $2, 'ccbill', '081001', 'active', '2', $3, $4, 'probe')`,
			mid.UUID(), pspID, dec12DayEnd, dec11Probe); err != nil {
			return err
		}
		// (b) Yesterday's renewal (Dec 11 -> Jan 10) with stale Dec 11 probe (next_billing_at = Dec 11 23:59:59 <= now).
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, '081002', 'active', $7, $8, true)`,
			mid.UUID(), subYesterday, custYesterday, prodUSD, priceUSD, pspID, now.Add(-60*24*time.Hour), dec11Probe); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, next_billing_at, observed_at, observation_source)
			VALUES ($1, $2, 'ccbill', '081002', 'active', '2', $3, $4, 'probe')`,
			mid.UUID(), pspID, dec11DayEnd, dec11Probe); err != nil {
			return err
		}
		// (c) Already-corrupted 1-day period (Dec 12 00:00 -> Dec 12 23:59:59) repaired when Dec 12 -> Jan 11 rebill applies.
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, '081003', 'active', $7, $8, $9, $10, true)`,
			mid.UUID(), subRepair, custRepair, prodUSD, priceUSD, pspID, now.Add(-60*24*time.Hour), dec12DayStart, dec12DayEnd, dec11Probe); err != nil {
			return err
		}
		// (d) Direct boundCCBillSchedulePeriod guard: stale Dec 11 probe + same-day probe with <48h span must never stamp 1-day period.
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, '081004', 'active', $7, $8, true)`,
			mid.UUID(), subDirectStale, custDirectStale, prodUSD, priceUSD, pspID, now.Add(-60*24*time.Hour), dec11Probe); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, next_billing_at, observed_at, observation_source)
			VALUES ($1, $2, 'ccbill', '081004', 'active', '2', $3, $4, 'probe')`,
			mid.UUID(), pspID, dec12DayEnd, dec11Probe); err != nil {
			return err
		}
		return nil
	}))

	rows := []ccbillint.DataLinkExportRow{
		{
			TransactionType: ccbillint.DataLinkTxnRebill,
			Fields:          []string{"REBILL", "945280", "0001", "81001", dec12DayStart.Format("2006-01-02 15:04:05"), "08100101", "23.00"},
		},
		{
			TransactionType: ccbillint.DataLinkTxnRebill,
			Fields:          []string{"REBILL", "945280", "0001", "81002", dec11DayStart.Format("2006-01-02 15:04:05"), "08100201", "23.00"},
		},
		{
			TransactionType: ccbillint.DataLinkTxnRebill,
			Fields:          []string{"REBILL", "945280", "0001", "81003", dec12DayStart.Format("2006-01-02 15:04:05"), "08100301", "23.00"},
		},
	}

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return ApplyHistory(ctx, database, mid.UUID(), pspID, rows, now)
	}))

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		gotSameDay, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subSameDay})
		require.NoError(t, err)
		require.NotNil(t, gotSameDay.CurrentPeriodStartsAt)
		require.NotNil(t, gotSameDay.CurrentPeriodEndsAt)
		require.True(t, gotSameDay.CurrentPeriodStartsAt.UTC().Equal(dec12DayStart), "same-day renewal start: got %s", gotSameDay.CurrentPeriodStartsAt.UTC())
		require.True(t, gotSameDay.CurrentPeriodEndsAt.UTC().Equal(jan11), "same-day renewal must land 2027-01-11, not 1-day stale probe; got %s", gotSameDay.CurrentPeriodEndsAt.UTC())

		gotYesterday, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subYesterday})
		require.NoError(t, err)
		require.NotNil(t, gotYesterday.CurrentPeriodStartsAt)
		require.NotNil(t, gotYesterday.CurrentPeriodEndsAt, "yesterday's renewal must populate current_period_ends_at instead of staying NULL")
		require.True(t, gotYesterday.CurrentPeriodStartsAt.UTC().Equal(dec11DayStart), "yesterday renewal start: got %s", gotYesterday.CurrentPeriodStartsAt.UTC())
		require.True(t, gotYesterday.CurrentPeriodEndsAt.UTC().Equal(jan10), "yesterday renewal must land 2027-01-10; got %s", gotYesterday.CurrentPeriodEndsAt.UTC())

		gotRepair, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subRepair})
		require.NoError(t, err)
		require.NotNil(t, gotRepair.CurrentPeriodEndsAt)
		require.True(t, gotRepair.CurrentPeriodEndsAt.UTC().Equal(jan11), "corrupted 1-day period must advance to 2027-01-11; got %s", gotRepair.CurrentPeriodEndsAt.UTC())

		// Direct boundCCBillSchedulePeriod checks: stale pre-renewal probe (ObservedAt = Dec 11 <= Dec 12 paidAt)
		// and same-day probe (ObservedAt = Dec 12 06:00 > Dec 12 00:00, but next_billing_at = Dec 12 23:59:59 -> <48h span)
		// must both be rejected.
		paidAt := dec12DayStart
		bounded, err := boundCCBillSchedulePeriod(ctx, database, nil, subDirectStale, "81004", &paidAt, now)
		require.NoError(t, err)
		require.False(t, bounded, "stale pre-renewal probe must never bound a 1-day period")

		_, err = database.DataPool().Exec(ctx, `UPDATE `+schema+`.provider_schedules SET observed_at = $3 WHERE merchant_id = $1 AND psp_id = $2 AND rail_subscription_id = '081004'`,
			mid.UUID(), pspID, dec12DayStart.Add(6*time.Hour))
		require.NoError(t, err)
		bounded, err = boundCCBillSchedulePeriod(ctx, database, nil, subDirectStale, "81004", &paidAt, now)
		require.NoError(t, err)
		require.False(t, bounded, "same-day probe leaving <48h span after a paid renewal must never bound a 1-day period")

		gotDirectStale, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subDirectStale})
		require.NoError(t, err)
		require.Nil(t, gotDirectStale.CurrentPeriodEndsAt)
		return nil
	}))
}
