//go:build integration

package service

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
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	modcatalog "github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/incidentactions"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
)

type stubDupResMerchantConfig struct{}

func (stubDupResMerchantConfig) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "Dup Shop", billing.MerchantSettings{}, nil
}
func (stubDupResMerchantConfig) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}
func (stubDupResMerchantConfig) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}
func (stubDupResMerchantConfig) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}
func (stubDupResMerchantConfig) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}
func (stubDupResMerchantConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

type stubNMIRefundRail struct{}

func (stubNMIRefundRail) ID() models.Rail { return models.RailNMI }
func (stubNMIRefundRail) Descriptor() rails.Descriptor {
	d, _ := rails.Lookup(models.RailNMI)
	return d
}
func (stubNMIRefundRail) CheckRefundReady(context.Context, rails.PSPTarget) error { return nil }

func TestCreditAndTakeoverAndConvertToRefundDoubleDipProofPG(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "dupres_1771_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(stubDupResMerchantConfig{})
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(now)
	cfg := billing.DefaultConfig()

	mid := billing.MerchantID(uuid.New())
	pspID, prodID, priceID := uuid.New(), uuid.New(), uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, environment, status, writes, destructive_armed) VALUES ($1, $2, 'test', 'active', 'full', true)`, mid.UUID(), "dupres-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'gw-dupres')`, mid.UUID(), pspID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_hours, access_duration_hours, provider_access_default, created_at, updated_at)
		VALUES ($1, $2, 'monthly', 1, 0, 'pro:monthly:v1', $3, 'fixed', false, false, 10000000, 'USD', 720, 720, false, $4, $4)
	`, mid.UUID(), priceID, prodID, now)
	require.NoError(t, err)

	subRepo := subscriptions.NewSubscriptionRepo(database)
	prodSvc := modcatalog.NewProductService(database)
	priceSvc := modcatalog.NewPriceService(database)
	entSvc := entitlements.NewEntitlementService(database, clk)
	paySvc := payments.NewPaymentService(database, clk)
	lc := subscriptions.NewSubscriptionLifecycleService(database, prodSvc, priceSvc, entSvc, paySvc, clk)
	adminSubSvc := subscriptions.NewAdminSubscriptionService(subRepo, prodSvc, priceSvc, entSvc, paySvc, controls.View{DB: database}, clk)
	admissions := destructive.NewAdmissions(database, clk, destructive.ProviderOperations{})
	adminSubSvc.SetProviderCancelScheduler(intents.NewProviderCancelScheduler(database, intents.OriginAdmin, "admin cancel"))
	adminSubSvc.SetDestructiveAdmissions(admissions)

	svc := &Service{
		rt: &app.Runtime{
			DB:                    database,
			Clock:                 clk,
			Config:                &cfg,
			Log:                   logger,
			PaymentService:        paySvc,
			DestructiveAdmissions: admissions,
			Rails:                 rails.NewRegistry(stubNMIRefundRail{}),
		},
		Log: logger,
	}
	incSvc := incidentactions.New(logger, incidentactions.Deps{
		DB:                           database,
		Clock:                        clk,
		Config:                       &cfg,
		DestructiveAdmissions:        admissions,
		SubscriptionRepo:             subscriptions.NewSubscriptionRepo(database),
		PriceService:                 priceSvc,
		PaymentService:               paySvc,
		AdminSubscriptionService:     adminSubSvc,
		EntitlementService:           entSvc,
		SubscriptionLifecycleService: lc,
	})

	mctx := merchant.WithID(ctx, mid)
	adminCtx := billingauth.BindStaff(mctx, billingauth.Staff{
		Identity: billingauth.Identity{
			Subject: "ops@example.com",
			Issuer:  "https://issuer.example",
			Invoker: billingauth.Invoker{Issuer: "https://issuer.example", ID: "ops@example.com"},
		},
		Merchant: mid,
	})

	seedCharge := func(t *testing.T, custID, subID uuid.UUID, txnID string, amt int64, at time.Time) uuid.UUID {
		t.Helper()
		hours := 720
		inv, err := invoices.OpenRenewal(ctx, database.Gen(ctx), mid.UUID(), invoices.Renewal{
			SubscriptionID: subID, CustomerID: custID, PriceID: priceID, ProductID: prodID,
			Description: "Pro", Subtotal: amt, Amount: amt, Currency: "USD",
			PeriodStart: at, PeriodEnd: at.Add(30 * 24 * time.Hour),
			BillingIntervalHours: &hours, AccessDurationHours: &hours,
		}, at)
		require.NoError(t, err)
		payID := uuid.New()
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.payments (id, merchant_id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', $7, $8, 'USD', $9, $9)
		`, payID, mid.UUID(), custID, subID, inv.ID, pspID, txnID, amt, at)
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `UPDATE `+schema+`.invoices SET status = 'paid', payment_status = 'succeeded', payment_id = $3, completed_at = $4 WHERE merchant_id = $1 AND id = $2`, mid.UUID(), inv.ID, payID, at)
		require.NoError(t, err)
		return payID
	}

	t.Run("credit_and_takeover_partial_spend_and_double_dip_proof_convert_to_refund", func(t *testing.T) {
		custID := uuid.New()
		keptID, dupID := uuid.New(), uuid.New()
		_, err := rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at) VALUES
			  ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, NULL, 'active', $7, $8, $9, $10),
			  ($1, $11, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-dup-credit', 'active', $12, $8, $9, $10)
		`, mid.UUID(), keptID, custID, prodID, priceID, pspID,
			now.Add(-300*24*time.Hour), now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour), now,
			dupID, now.Add(-250*24*time.Hour))
		require.NoError(t, err)

		// 3 duplicate payments totaling $30.00:
		//  - payOld (220d ago): $10.00 (>180d, non-refundable by card)
		//  - payMid (45d ago):  $10.00 (within 180d)
		//  - payNew (15d ago):  $10.00 (within 180d)
		payOld := seedCharge(t, custID, dupID, "txn-dupres-old", 10_000_000, now.Add(-220*24*time.Hour))
		payMid := seedCharge(t, custID, dupID, "txn-dupres-mid", 10_000_000, now.Add(-45*24*time.Hour))
		payNew := seedCharge(t, custID, dupID, "txn-dupres-new", 10_000_000, now.Add(-15*24*time.Hour))

		// Open drift.duplicate_billing incident with credit_and_takeover offer.
		itemKey := "dup:" + dupID.String()
		itemBody := map[string]any{
			"customer_id": billing.CustomerID(custID).String(),
			"kept": map[string]any{
				"subscription_id": billing.SubscriptionID(keptID).String(),
				"currency":        "USD",
			},
			"duplicate": map[string]any{
				"subscription_id": billing.SubscriptionID(dupID).String(),
				"currency":        "USD",
			},
			"blast_radius": map[string]any{
				"currency":                   "USD",
				"overlap_net_total":          "30000000",
				"refundable_180d_total":      "20000000",
				"refundable_180d_count":      2,
				"non_refundable_older_total": "10000000",
			},
			"actions": map[string]any{
				"credit_and_takeover": map[string]any{
					"subscription_id":      billing.SubscriptionID(dupID).String(),
					"kept_subscription_id": billing.SubscriptionID(keptID).String(),
					"currency":             "USD",
					"credit_amount":        "30000000",
				},
			},
		}
		itemBodyRaw, err := json.Marshal(itemBody)
		require.NoError(t, err)
		incRow, err := incidents.Raise(ctx, database.Gen(ctx), incidents.Incident{
			Merchant: mid.UUID(),
			PSP:      &pspID,
			Type:     incidents.DriftDuplicateBilling,
			Subject:  "duplicate:" + dupID.String(),
			Action:   "Cancel duplicate subscription",
		}, incidents.Item{Key: itemKey, Body: itemBodyRaw})
		require.NoError(t, err)
		incID := incRow.ID

		// 1. Execute credit_and_takeover action.
		done, err := incSvc.ActOnIncident(adminCtx, incRow, mid.UUID(), incidents.ActionCreditAndTakeover, billing.IncidentActionParams{
			Items:  []string{itemKey},
			Reason: "credit duplicate overlap",
		})
		require.NoError(t, err)
		require.Len(t, done.Done, 1)
		require.NotEqual(t, billing.IncidentActionSkipped, done.Done[0].Outcome, "detail=%s", done.Done[0].Detail)

		// Verify duplicate subscription canceled locally.
		dupRow, err := database.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: dupID})
		require.NoError(t, err)
		require.NotEqual(t, string(models.StatusActive), dupRow.Status)

		// Verify $30.00 USD credit balance minted on customer.
		bal, found, err := ledger.NewBook(database.Gen(ctx), mid.UUID(), clk.Now).Get(ctx, custID, "USD")
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, int64(30_000_000), bal.Balance)

		// Verify duplicate_billing_resolved notice was recorded in eventlog_events.
		var noticeCount int
		err = rawPool.QueryRow(ctx, `SELECT count(*) FROM `+schema+`.eventlog_events WHERE merchant_id = $1 AND event_type = 'duplicate_billing_resolved'`, mid.UUID()).Scan(&noticeCount)
		require.NoError(t, err)
		require.Equal(t, 1, noticeCount)

		// Verify ListDuplicateResolutions returns the new record with live numbers.
		page, err := svc.ListDuplicateResolutions(mctx, billing.DuplicateResolutionListParams{
			IncidentID: billing.IncidentID(incID),
		})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		res := page.Items[0]
		require.Equal(t, billing.DuplicateResolutionCredited, res.Status)
		require.Equal(t, catalog.Decimal("30"), res.CreditAmount)
		require.Equal(t, catalog.Decimal("30"), res.RemainingCredit)
		require.Equal(t, catalog.Decimal("20"), res.Refundable180dAmount)
		require.Equal(t, 2, res.Refundable180dCount)

		// 2. Simulate customer spending $12.00 of the credit (leaving $18.00 < $20.00 180d eligible).
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			txq := gen.New(tx)
			if _, err := txq.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: custID}); err != nil {
				return err
			}
			book := ledger.NewBook(txq, mid.UUID(), clk.Now)
			applied, err := book.SpendInto(ctx, custID, "USD", 12_000_000, "openrails", "test_renewal", ledger.Coord{
				Operation: ledger.OpInvoice,
				Source:    "test_spend",
				SourceID:  "spend-12-" + custID.String(),
			}, nil)
			require.NoError(t, err)
			require.True(t, applied)
			return nil
		}))

		// Re-read resolution: live remaining_credit and refundable_180d_amount ceiling must both be $18.
		got, err := svc.GetDuplicateResolution(mctx, res.ID)
		require.NoError(t, err)
		require.Equal(t, catalog.Decimal("18"), got.RemainingCredit)
		require.Equal(t, catalog.Decimal("18"), got.Refundable180dAmount)

		// 3. Convert credit to refund -> DOUBLE-DIP PROOF:
		//    Must debit ONLY $18.00 (min($18 remaining, $20 180d eligible)), newest-first ($10 on payNew + $8 on payMid), NEVER touching payOld!
		conv, err := svc.ConvertDuplicateResolutionToRefund(adminCtx, "convert", res.ID, billing.ConvertDuplicateResolutionToRefundParams{
			Reason: "customer requested card refund",
		})
		require.NoError(t, err)
		require.False(t, conv.AlreadySpent)
		require.Equal(t, catalog.Decimal("0"), conv.Settled.Amount)
		require.Empty(t, conv.Settled.RefundIDs)
		require.Equal(t, catalog.Decimal("18"), conv.Pending.Amount)
		require.Len(t, conv.Pending.RefundIDs, 2)
		require.Equal(t, catalog.Decimal("0"), conv.Returned.Amount)
		require.Equal(t, catalog.Decimal("0"), conv.RemainingCredit)
		require.Equal(t, billing.DuplicateResolutionCredited, conv.Resolution.Status)
		require.Equal(t, catalog.Decimal("0"), conv.Resolution.RefundedAmount)
		require.Equal(t, catalog.Decimal("18"), conv.Resolution.PendingRefundAmount)

		// Verify exact per-charge refund amounts in billing.payments: payNew=-$10, payMid=-$8, payOld=0!
		var refOld, refMid, refNew int64
		require.NoError(t, rawPool.QueryRow(ctx, `SELECT COALESCE(SUM(-amount), 0) FROM `+schema+`.payments WHERE merchant_id = $1 AND refunded_payment_id = $2`, mid.UUID(), payOld).Scan(&refOld))
		require.NoError(t, rawPool.QueryRow(ctx, `SELECT COALESCE(SUM(-amount), 0) FROM `+schema+`.payments WHERE merchant_id = $1 AND refunded_payment_id = $2`, mid.UUID(), payMid).Scan(&refMid))
		require.NoError(t, rawPool.QueryRow(ctx, `SELECT COALESCE(SUM(-amount), 0) FROM `+schema+`.payments WHERE merchant_id = $1 AND refunded_payment_id = $2`, mid.UUID(), payNew).Scan(&refNew))
		require.Equal(t, int64(0), refOld, "charge older than 180 days must NEVER be refunded")
		require.Equal(t, int64(10_000_000), refNew, "newest 180d charge must be refunded in full first ($10)")
		require.Equal(t, int64(8_000_000), refMid, "second newest 180d charge must get exact remaining cap ($8)")

		// Verify customer balance is now 0.
		bal, _, err = ledger.NewBook(database.Gen(ctx), mid.UUID(), clk.Now).Get(ctx, custID, "USD")
		require.NoError(t, err)
		require.Equal(t, int64(0), bal.Balance)

		// 4. Repeat convert-to-refund -> idempotent AlreadySpent=true, zero additional debits/refunds!
		conv2, err := svc.ConvertDuplicateResolutionToRefund(adminCtx, "spent", res.ID, billing.ConvertDuplicateResolutionToRefundParams{})
		require.NoError(t, err)
		require.True(t, conv2.AlreadySpent)
		require.Empty(t, append(conv2.Settled.RefundIDs, conv2.Pending.RefundIDs...))
	})

	t.Run("convert_to_refund_180d_ceiling_leaves_older_amount_as_credit", func(t *testing.T) {
		custID := uuid.New()
		keptID, dupID := uuid.New(), uuid.New()
		_, err := rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at) VALUES
			  ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, NULL, 'active', $7, $8, $9, $10),
			  ($1, $11, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-dup-oldcap', 'active', $12, $8, $9, $10)
		`, mid.UUID(), keptID, custID, prodID, priceID, pspID,
			now.Add(-300*24*time.Hour), now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour), now,
			dupID, now.Add(-260*24*time.Hour))
		require.NoError(t, err)

		// $30 overlap: $20 older than 180d, $10 within 180d.
		seedCharge(t, custID, dupID, "txn-cap-old1", 10_000_000, now.Add(-240*24*time.Hour))
		seedCharge(t, custID, dupID, "txn-cap-old2", 10_000_000, now.Add(-210*24*time.Hour))
		seedCharge(t, custID, dupID, "txn-cap-new1", 10_000_000, now.Add(-20*24*time.Hour))

		// Mint $30 grant & persist duplicate_resolution directly.
		var grantID, resID uuid.UUID
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			txq := gen.New(tx)
			book := ledger.NewBook(txq, mid.UUID(), clk.Now)
			desc := "duplicate overlap credit"
			g, err := book.Issue(ctx, ledger.Issue{
				Customer: custID, Currency: "USD", Amount: 30_000_000,
				Funding: ledger.FundingSource("grant"), Source: "duplicate_overlap_credit",
				SourceID: "cap-test:" + dupID.String(), Invoker: "ops@example.com", Description: &desc,
			})
			if err != nil {
				return err
			}
			grantID = g.ID
			row, err := txq.CreateDuplicateResolution(ctx, gen.CreateDuplicateResolutionParams{
				MerchantID:              mid.UUID(),
				ID:                      uuid.New(),
				CustomerID:              custID,
				KeptSubscriptionID:      keptID,
				DuplicateSubscriptionID: dupID,
				CreditGrantID:           grantID,
				Currency:                "USD",
				CreditAmount:            30_000_000,
				Now:                     now,
			})
			if err != nil {
				return err
			}
			resID = row.ID
			return nil
		}))

		// Convert to refund: only $10 is within 180d -> debits $10 into pending reservation, leaves $20 credit.
		conv, err := svc.ConvertDuplicateResolutionToRefund(adminCtx, "window", billing.DuplicateResolutionID(resID), billing.ConvertDuplicateResolutionToRefundParams{})
		require.NoError(t, err)
		require.False(t, conv.AlreadySpent)
		require.Equal(t, catalog.Decimal("0"), conv.Settled.Amount)
		require.Empty(t, conv.Settled.RefundIDs)
		require.Equal(t, catalog.Decimal("10"), conv.Pending.Amount)
		require.Len(t, conv.Pending.RefundIDs, 1)
		require.Equal(t, catalog.Decimal("0"), conv.Returned.Amount)
		require.Equal(t, catalog.Decimal("20"), conv.RemainingCredit)
		require.Equal(t, billing.DuplicateResolutionCredited, conv.Resolution.Status)
		require.Equal(t, catalog.Decimal("0"), conv.Resolution.RefundedAmount)
		require.Equal(t, catalog.Decimal("10"), conv.Resolution.PendingRefundAmount)
	})
}
