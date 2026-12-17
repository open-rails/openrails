//go:build integration

package nmi

import (
	"context"
	"encoding/json"
	"io"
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
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
)

func seedNMIWebhookFixture(t *testing.T, prefix string, now time.Time) (*db.DB, string, billing.MerchantID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	database, schema := testNMIPostgresWithRiver(t, prefix)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()

	_, err := database.DataPool().Exec(t.Context(),
		`INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), prefix+"-"+uuid.NewString()[:8])
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "NMI Test"}},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)
	merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	merchSvc.WithRails(rails.DefaultStatic())
	database.SetMerchantConfig(merchSvc)
	cache.SetSync(merchSvc.SyncConfig)
	_, err = cache.Reload(t.Context(), mid)
	require.NoError(t, err)

	mctx := merchant.WithID(t.Context(), mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-live", Rail: "nmi", Environment: "live", AccountID: "gw-live",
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
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID); err != nil {
			return err
		}
		return nil
	}))

	return database, schema, mid, pspID, prodID, priceID, custID
}

func TestNMIRefundBeforeSaleParksAndReplays(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	saleAt := now.Add(-10 * time.Minute)
	refundAt := now.Add(-5 * time.Minute)
	database, schema, mid, pspID, _, _, custID := seedNMIWebhookFixture(t, "nmi_ref_park", now)
	ctx := db.WithPSPID(merchant.WithID(t.Context(), mid), pspID)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := clockwork.NewFakeClockAt(now)

	// Stub NMI query endpoint returning the confirmed refund transaction report.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<nm_response><transaction>` +
			`<transaction_id>txn_ref_1</transaction_id>` +
			`<original_transaction_id>txn_sale_1</original_transaction_id>` +
			`<currency>USD</currency>` +
			`<action><amount>10.00</amount><action_type>refund</action_type><date>` + refundAt.Format("20060102150405") + `</date><success>1</success></action>` +
			`</transaction></nm_response>`))
	}))
	t.Cleanup(srv.Close)
	nmiClient, err := nmiint.NewAccountClient(logger, mid.UUID(), pspID, "gw-live", &billing.NMIPSP{
		SecurityKey: "test_sec",
		Environment: billing.EnvironmentTest,
	})
	require.NoError(t, err)
	nmiClient.LoopbackFixture = true
	nmiClient.QueryURL = srv.URL
	nmiClient.UseTransport(srv.Client().Transport)

	paySvc := payments.NewPaymentService(database, clock)
	subRepo := subscriptions.NewSubscriptionRepo(database, clock)
	bodyJSON := json.RawMessage(`{"transaction_id":"txn_ref_1","amount":"10.00","currency":"USD"}`)

	svc := &NMIWebhookService{
		DB:               database,
		Clock:            clock,
		Rail:             string(models.RailNMI),
		SubscriptionRepo: subRepo,
		PaymentService:   paySvc,
		NMIResolver:      stubNMIResolver{client: nmiClient},
		Log:              logger,
		Data: NMIWebhookEvent{
			EventID:   "evt_nmi_ref_1",
			EventType: string(EventTypeNMIRefundSuccess),
			EventBody: bodyJSON,
		},
	}

	// 1. Refund arrives BEFORE the original sale is recorded: must park on blocks.ChargeUnknown.
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		return svc.handleRefundSuccess(ctx)
	}))

	cause := blocks.ChargeUnknown(pspID, "txn_sale_1")
	var keptBody json.RawMessage
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		items, err := blocks.PlaceRecords(ctx, database.Gen(ctx), mid.UUID(), cause, "", 10)
		require.NoError(t, err)
		require.Len(t, items, 1)
		var facts blocks.OrphanFacts
		require.NoError(t, json.Unmarshal(items[0].Body, &facts))
		require.Equal(t, blocks.OrphanEvent, facts.Kind)
		require.Equal(t, string(EventTypeNMIRefundSuccess), facts.EventType)
		keptBody = facts.Event
		return nil
	}))

	// 2. Original sale lands later.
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
			Rail: new(string(models.RailNMI)), TransactionID: "txn_sale_1", Amount: 10_000_000, Currency: "USD",
			OccurredAt: saleAt, CreatedAt: saleAt,
		}); err != nil {
			return err
		}
		_, err := q.SetInvoicePaid(ctx, gen.SetInvoicePaidParams{MerchantID: mid.UUID(), ID: invID, PaymentID: &saleID, Now: saleAt})
		return err
	}))

	// 3. Replaying the kept event books the refund against the original sale.
	svc.Data.EventBody = keptBody
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		return svc.handleWebhook(ctx)
	}))

	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		ref, err := paySvc.GetByPSPTransactionID(ctx, models.RailNMI, "txn_ref_1")
		require.NoError(t, err)
		require.NotNil(t, ref.RefundedPaymentID)
		require.Equal(t, saleID, *ref.RefundedPaymentID)
		require.EqualValues(t, -10_000_000, ref.Amount)
		return nil
	}))
}

func TestNMIChargebackBeforeSaleWithTransactionIDParksAndConverges(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	saleAt := now.Add(-5 * time.Minute)
	database, schema, mid, pspID, prodID, priceID, custID := seedNMIWebhookFixture(t, "nmi_cb_park", now)
	ctx := db.WithPSPID(merchant.WithID(t.Context(), mid), pspID)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := clockwork.NewFakeClockAt(now)

	paySvc := payments.NewPaymentService(database, clock)
	subRepo := subscriptions.NewSubscriptionRepo(database, clock)
	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clock)
	dispSvc := disputes.New(database, clock)

	batchBody := json.RawMessage(`{
		"count": 1,
		"chargebacks": [{
			"id": "cb_early_1",
			"transaction_id": "txn_cb_sale_1",
			"date": "2026-12-11",
			"customer_name": "Sensitive Name",
			"cc_number": "************4242",
			"amount": "10.00",
			"reason_code": "10.4",
			"reason": "Fraud"
		}]
	}`)

	svc := &NMIWebhookService{
		DB:                           database,
		Clock:                        clock,
		Rail:                         string(models.RailNMI),
		SubscriptionRepo:             subRepo,
		SubscriptionLifecycleService: lc,
		PaymentService:               paySvc,
		Disputes:                     dispSvc,
		Log:                          logger,
		Data: NMIWebhookEvent{
			EventID:   "evt_cb_early_1",
			EventType: string(EventTypeNMIChargebackComplete),
			EventBody: batchBody,
		},
	}

	// 1. Chargeback arrives before sale: dispute recorded with payment_id = NULL,
	// parked under blocks.ChargeUnknown (no PII), and NO LedgerUnbooked incident.
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		return svc.handleChargebackComplete(ctx)
	}))

	cause := blocks.ChargeUnknown(pspID, "txn_cb_sale_1")
	var keptBody json.RawMessage
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		items, err := blocks.PlaceRecords(ctx, database.Gen(ctx), mid.UUID(), cause, "", 10)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.NotContains(t, string(items[0].Body), "Sensitive Name", "kept orphan facts must not store customer PII")
		var facts blocks.OrphanFacts
		require.NoError(t, json.Unmarshal(items[0].Body, &facts))
		keptBody = facts.Event

		_, err = database.Gen(ctx).GetIncidentItemOfType(ctx, gen.GetIncidentItemOfTypeParams{
			MerchantID: mid.UUID(), Type: incidents.LedgerUnbooked, Key: unmatchedChargebackKey("cb_early_1", pspID),
		})
		require.ErrorIs(t, err, pgx.ErrNoRows)
		return nil
	}))

	// 2. Original sale + active subscription land.
	subID := uuid.New()
	invID := uuid.New()
	saleID := uuid.New()
	periodEnd := now.Add(30 * 24 * time.Hour)
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, 'nmi_sub_cb_1', 'active', $7, $7, $8)`,
			mid.UUID(), subID, custID, prodID, priceID, pspID, saleAt, periodEnd); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.invoices (merchant_id, id, customer_id, subscription_id, psp_id, origin, subscription_bill_kind, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, finalized_at, period_starts_at, period_ends_at, due_at)
			 VALUES ($1, $2, $3, $4, $5, 'subscription', 'initial', 'open', 'USD', 10000000, 10000000, 2, 'requires_payment_method', 'charge_automatically', 'nmi_schedule', $6, $6, $7, $6)`,
			mid.UUID(), invID, custID, subID, pspID, saleAt, periodEnd); err != nil {
			return err
		}
		if _, err := payments.NewPaymentService(database.NewWithPgxTx(tx), clock).CreateIfNotExists(ctx, &gen.BillingPayment{
			ID: saleID, CustomerID: custID, InvoiceID: &invID, SubscriptionID: &subID, PspID: &pspID,
			Rail: new(string(models.RailNMI)), TransactionID: "txn_cb_sale_1", Amount: 10_000_000, Currency: "USD",
			CardBrand: new("visa"), CardLast4: new("4242"), OccurredAt: saleAt, CreatedAt: saleAt,
		}); err != nil {
			return err
		}
		_, err := q.SetInvoicePaid(ctx, gen.SetInvoicePaidParams{MerchantID: mid.UUID(), ID: invID, PaymentID: &saleID, Now: saleAt})
		return err
	}))

	// 3. Replaying the kept event attaches the dispute, books the reversal, and cancels the subscription.
	svc.Data.EventBody = keptBody
	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		return svc.handleWebhook(ctx)
	}))

	require.NoError(t, database.RunInMerchantConn(ctx, func(ctx context.Context) error {
		disp, err := database.Gen(ctx).GetDisputeForUpdate(ctx, gen.GetDisputeForUpdateParams{
			MerchantID: mid.UUID(), PspID: pspID, ProviderRef: "cb_early_1",
		})
		require.NoError(t, err)
		require.NotNil(t, disp.PaymentID)
		require.Equal(t, saleID, *disp.PaymentID)
		require.NotNil(t, disp.ReversalPaymentID)

		rev, err := paySvc.GetByPSPTransactionID(ctx, models.RailNMI, "chargeback:cb_early_1")
		require.NoError(t, err)
		require.Equal(t, *disp.ReversalPaymentID, rev.ID)
		require.EqualValues(t, -10_000_000, rev.Amount)

		sub, err := subRepo.GetByID(ctx, subID)
		require.NoError(t, err)
		require.Equal(t, models.StatusEnded, sub.Status)
		require.NotNil(t, sub.EndReason)
		require.Equal(t, models.EndReasonChargeback, *sub.EndReason)
		return nil
	}))
}

func TestSetInvoicePaidStampsHistoricalPaymentOccurredAt(t *testing.T) {
	pullNow := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	historicalAt := time.Date(2025, 8, 15, 10, 30, 0, 0, time.UTC)
	database, schema, mid, pspID, _, _, custID := seedNMIWebhookFixture(t, "nmi_inv_paid_at", pullNow)
	ctx := db.WithPSPID(merchant.WithID(t.Context(), mid), pspID)
	clock := clockwork.NewFakeClockAt(pullNow)

	invID := uuid.New()
	payID := uuid.New()
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.invoices (merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, finalized_at)
			 VALUES ($1, $2, $3, $4, 'checkout', 'open', 'USD', 10000000, 10000000, 10, 'requires_payment_method', 'charge_automatically', 'nmi_schedule', $5)`,
			mid.UUID(), invID, custID, pspID, historicalAt); err != nil {
			return err
		}
		if _, err := payments.NewPaymentService(database.NewWithPgxTx(tx), clock).CreateIfNotExists(ctx, &gen.BillingPayment{
			ID: payID, CustomerID: custID, InvoiceID: &invID, PspID: &pspID,
			Rail: new(string(models.RailNMI)), TransactionID: "txn_hist_1", Amount: 10_000_000, Currency: "USD",
			OccurredAt: historicalAt, CreatedAt: historicalAt,
		}); err != nil {
			return err
		}
		n, err := q.SetInvoicePaid(ctx, gen.SetInvoicePaidParams{
			MerchantID: mid.UUID(), ID: invID, PaymentID: &payID, Now: pullNow,
		})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)

		inv, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: invID})
		require.NoError(t, err)
		require.NotNil(t, inv.CompletedAt)
		require.WithinDuration(t, historicalAt, *inv.CompletedAt, 0, "historical pulled invoice completed_at must match payment occurred_at")
		return nil
	}))
}
