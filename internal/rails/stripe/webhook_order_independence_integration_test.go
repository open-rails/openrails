//go:build integration

package stripe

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
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
)

func seedStripeWebhookFixture(t *testing.T, prefix string, now time.Time) (*db.DB, string, billing.MerchantID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) {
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
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), prefix+"-"+uuid.NewString()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Stripe Test"}},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)
	merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	merchSvc.WithRails(rails.DefaultStatic())
	database.SetMerchantConfig(merchSvc)
	cache.SetSync(merchSvc.SyncConfig)
	_, err = cache.Reload(ctx, mid)
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "stripe-live", Rail: "stripe", Environment: "live", AccountID: "acct_live_1",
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
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text, 'stripe_price_id', 'price_stripe_1'), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.price_psp_bindings (merchant_id, price_id, psp_id, rail, price_ref, configuration)
			 VALUES ($1, $2, $3, 'stripe', 'price_stripe_1', '{}'::jsonb)`,
			mid.UUID(), priceID, pspID); err != nil {
			return err
		}
		return nil
	}))

	return database, schema, mid, pspID, prodID, priceID, custID
}

func TestStripeRefundBeforeSaleParksAndReplays(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	saleAt := now.Add(-10 * time.Minute)
	refundAt := now.Add(-5 * time.Minute)
	database, schema, mid, pspID, _, _, custID := seedStripeWebhookFixture(t, "stripe_ref_park", now)
	ctx := db.WithPSPID(merchant.WithID(t.Context(), mid), pspID)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := clockwork.NewFakeClockAt(now)
	paySvc := payments.NewPaymentService(database, clock)
	dispSvc := disputes.New(database, clock)

	svc := &StripeWebhookService{
		DB:             database,
		Clock:          clock,
		PaymentService: paySvc,
		Disputes:       dispSvc,
		Log:            logger,
	}

	rawRefund := json.RawMessage(fmt.Sprintf(`{
		"id": "re_early_1",
		"amount": 1000,
		"currency": "usd",
		"status": "succeeded",
		"charge": "ch_early_1",
		"payment_intent": "pi_early_1",
		"reason": "requested_by_customer",
		"created": %d
	}`, refundAt.Unix()))

	// 1. Refund arrives BEFORE original charge: must park on blocks.ChargeUnknown.
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		return svc.handleRefund(ctx, rawRefund)
	}))

	cause := blocks.ChargeUnknown(pspID, "ch_early_1")
	var facts blocks.OrphanFacts
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		items, err := blocks.PlaceRecords(ctx, database.Gen(ctx), mid.UUID(), cause, "", 10)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.NoError(t, json.Unmarshal(items[0].Body, &facts))
		require.Equal(t, "refund.updated", facts.EventType)
		return nil
	}))

	// 2. Original charge lands later.
	invID := uuid.New()
	saleID := uuid.New()
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.invoices (merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, finalized_at)
			 VALUES ($1, $2, $3, $4, 'checkout', 'open', 'USD', 10000000, 10000000, 1, 'requires_payment_method', 'charge_automatically', 'engine', $5)`,
			mid.UUID(), invID, custID, pspID, saleAt); err != nil {
			return err
		}
		if _, err := payments.NewPaymentService(database.NewWithPgxTx(tx), clock).CreateIfNotExists(ctx, &gen.BillingPayment{
			ID: saleID, CustomerID: custID, InvoiceID: &invID, PspID: &pspID,
			Rail: new(string(models.RailStripe)), TransactionID: "ch_early_1", Amount: 10_000_000, Currency: "USD",
			OccurredAt: saleAt, CreatedAt: saleAt,
		}); err != nil {
			return err
		}
		_, err := q.SetInvoicePaid(ctx, gen.SetInvoicePaidParams{MerchantID: mid.UUID(), ID: invID, PaymentID: &saleID, Now: saleAt})
		return err
	}))

	// 3. Replaying the kept event through Rail.ReplayOrphan books the refund.
	rail := &Rail{}
	dispatcher := &webhooks.WebhookDispatcher{
		DB:             database,
		PaymentService: paySvc,
		Clock:          clock,
		Disputes:       dispSvc,
		Log:            logger,
	}
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		return rail.ReplayOrphan(ctx, dispatcher, facts.EventType, facts.Ref, facts.Event)
	}))

	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		ref, err := paySvc.GetByPSPTransactionID(ctx, models.RailStripe, "re_early_1")
		require.NoError(t, err)
		require.NotNil(t, ref.RefundedPaymentID)
		require.Equal(t, saleID, *ref.RefundedPaymentID)
		require.EqualValues(t, -10_000_000, ref.Amount)
		return nil
	}))
}

func TestStripeRefundAfterDisputeHandlesErrRefundExceedsPayment(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	saleAt := now.Add(-10 * time.Minute)
	database, schema, mid, pspID, _, _, custID := seedStripeWebhookFixture(t, "stripe_ref_disp", now)
	ctx := db.WithPSPID(merchant.WithID(t.Context(), mid), pspID)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := clockwork.NewFakeClockAt(now)
	paySvc := payments.NewPaymentService(database, clock)
	dispSvc := disputes.New(database, clock)

	invID := uuid.New()
	saleID := uuid.New()
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.invoices (merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, finalized_at)
			 VALUES ($1, $2, $3, $4, 'checkout', 'open', 'USD', 10000000, 10000000, 1, 'requires_payment_method', 'charge_automatically', 'engine', $5)`,
			mid.UUID(), invID, custID, pspID, saleAt); err != nil {
			return err
		}
		ps := payments.NewPaymentService(database.NewWithPgxTx(tx), clock)
		if _, err := ps.CreateIfNotExists(ctx, &gen.BillingPayment{
			ID: saleID, CustomerID: custID, InvoiceID: &invID, PspID: &pspID,
			Rail: new(string(models.RailStripe)), TransactionID: "ch_disp_1", Amount: 10_000_000, Currency: "USD",
			OccurredAt: saleAt, CreatedAt: saleAt,
		}); err != nil {
			return err
		}
		if _, err := q.SetInvoicePaid(ctx, gen.SetInvoicePaidParams{MerchantID: mid.UUID(), ID: invID, PaymentID: &saleID, Now: saleAt}); err != nil {
			return err
		}
		// Chargeback already reversed the full charge amount.
		_, err := ps.Refund(ctx, saleID, "dp_1", 10_000_000, payments.ReversalChargeback)
		return err
	}))

	svc := &StripeWebhookService{
		DB:             database,
		Clock:          clock,
		PaymentService: paySvc,
		Disputes:       dispSvc,
		Log:            logger,
	}

	rawRefund := json.RawMessage(fmt.Sprintf(`{
		"id": "re_after_dp_1",
		"amount": 1000,
		"currency": "usd",
		"status": "succeeded",
		"charge": "ch_disp_1",
		"reason": "requested_by_customer",
		"created": %d
	}`, now.Unix()))

	// Refund after full dispute reversal must raise an idempotent LedgerUnbooked
	// repair alert and return nil instead of dead-lettering the webhook.
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		return svc.handleRefund(ctx, rawRefund)
	}))

	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		item, err := database.Gen(ctx).GetIncidentItemOfType(ctx, gen.GetIncidentItemOfTypeParams{
			MerchantID: mid.UUID(), Type: incidents.LedgerUnbooked, Key: "stripe:refund_reversal:re_after_dp_1",
		})
		require.NoError(t, err)
		require.Nil(t, item.ClearedAt)
		return nil
	}))
}

func TestStripeChargeSucceededBeforeInvoicePaidPopulatesCardSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	periodEnd := now.Add(30 * 24 * time.Hour)
	database, schema, mid, pspID, prodID, priceID, custID := seedStripeWebhookFixture(t, "stripe_card_ooo", now)
	ctx := db.WithPSPID(merchant.WithID(t.Context(), mid), pspID)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := clockwork.NewFakeClockAt(now)
	paySvc := payments.NewPaymentService(database, clock)
	subRepo := subscriptions.NewSubscriptionRepo(database, clock)

	subID := uuid.New()
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'stripe', 'provider', true, 'sub_stripe_card_1', 'active', $7, $7, $8)`,
			mid.UUID(), subID, custID, prodID, priceID, pspID, now, periodEnd)
		return err
	}))

	// 1. charge.succeeded arrives BEFORE invoice.paid (0 payment rows exist yet).
	svc := &StripeWebhookService{
		DB:             database,
		Clock:          clock,
		PaymentService: paySvc,
		Log:            logger,
	}
	rawCharge := json.RawMessage(`{
		"id": "ch_card_first",
		"payment_intent": "pi_card_first",
		"payment_method_details": {
			"card": {
				"brand": "visa",
				"last4": "4242"
			}
		}
	}`)
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		return svc.handleChargeSucceeded(ctx, rawCharge)
	}))

	// 2. invoice.paid then records the bill via RecordStripeBill carrying the expanded charge card snapshot.
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := database.NewWithPgxTx(tx)
		sub, err := subRepo.GetByID(ctx, subID)
		require.NoError(t, err)
		bill := StripeBill{
			ID:             "in_card_first",
			SubscriptionID: "sub_stripe_card_1",
			CustomerID:     "cus_1",
			Currency:       "USD",
			Status:         "paid",
			Reason:         "subscription_cycle",
			Total:          1000,
			AmountDue:      1000,
			AmountPaid:     1000,
			Lines: []StripeBillLine{{
				ID:          "il_card_first",
				PriceID:     "price_stripe_1",
				Description: "Pro Monthly",
				Amount:      1000,
				PeriodStart: now,
				PeriodEnd:   periodEnd,
			}},
			Payments: []StripeBillPayment{{
				ID:              "inpay_card_first",
				ChargeID:        "ch_card_first",
				PaymentIntentID: "pi_card_first",
				Kind:            "payment_intent",
				Status:          "paid",
				Currency:        "USD",
				CardBrand:       "visa",
				CardLast4:       "4242",
				Amount:          1000,
				PaidAt:          now,
			}},
		}
		_, err = RecordStripeBill(ctx, d, sub, bill, now)
		return err
	}))

	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		paid, err := paySvc.GetByPSPTransactionID(ctx, models.RailStripe, "ch_card_first")
		require.NoError(t, err)
		require.NotNil(t, paid.CardBrand)
		require.NotNil(t, paid.CardLast4)
		require.Equal(t, "visa", *paid.CardBrand)
		require.Equal(t, "4242", *paid.CardLast4)
		return nil
	}))
}
