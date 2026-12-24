//go:build integration

package checkout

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
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	modcatalog "github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/invoices/fulfil"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func grantFiatCredit(t *testing.T, ctx context.Context, database *db.DB, mid, custID uuid.UUID, currency string, amount int64, sourceID string, now time.Time) uuid.UUID {
	t.Helper()
	var grantID uuid.UUID
	mctx := merchant.WithID(ctx, billing.MerchantID(mid))
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		book := ledger.NewBook(q, mid, func() time.Time { return now })
		desc := "test prepaid fiat credit"
		g, err := book.Issue(ctx, ledger.Issue{
			Customer:    custID,
			Currency:    currency,
			Amount:      amount,
			Source:      "admin",
			SourceID:    sourceID,
			Invoker:     "test",
			Funding:     ledger.FundingSource("grant"),
			Description: &desc,
		})
		if err != nil {
			return err
		}
		grantID = g.ID
		return nil
	}))
	return grantID
}

func readFiatBalance(t *testing.T, ctx context.Context, database *db.DB, mid, custID uuid.UUID, currency string, now time.Time) int64 {
	t.Helper()
	row, found, err := ledger.NewBook(database.Gen(ctx), mid, func() time.Time { return now }).Get(ctx, custID, currency)
	require.NoError(t, err)
	if !found {
		return 0
	}
	return row.Balance
}

func TestPrepaidFiatCreditDrawdownRenewalsCheckoutsUpgradesAndFirewall(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "prepaid_1771_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema + "_river", Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	poolCfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	poolCfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	schemaPool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	require.NoError(t, err)
	t.Cleanup(schemaPool.Close)

	database, err := db.NewWithPGXPool(logger, schemaPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(stubB1MerchantConfig{})
	rc, err := river.NewClient(riverpgxv5.New(schemaPool), &river.Config{Schema: schema + "_river"})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(now)
	cfg := billing.DefaultConfig()
	mid := uuid.New()
	pspID := merchants.PspID("nmi", "test", "gw-1")
	prodBasic := uuid.New()
	prodPro := uuid.New()
	prodOneOff := uuid.New()
	prodEUR := uuid.New()
	priceBasicUSD := uuid.New()
	priceProUSD := uuid.New()
	priceOneOffUSD := uuid.New()
	priceOneOffEUR := uuid.New()
	priceSubEUR := uuid.New()

	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, environment, status, writes, destructive_armed) VALUES ($1, $2, 'test', 'active', 'full', false)`, mid, "cr1771-"+mid.String()[:8])
	require.NoError(t, err)
	fs := merchantdocs.NewFileSource()
	fs.Put(billing.MerchantID(mid), merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Test Shop"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi-1": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw-1",
					Secrets:     map[string]string{"security_key": "sec-1"},
				},
			},
		},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)
	msvc, err := merchants.NewService(logger, database.DataPool(), cache, &cfg)
	require.NoError(t, err)
	msvc.WithRails(rails.DefaultStatic())
	database.SetMerchantConfig(msvc)
	cache.SetSync(msvc.SyncConfig)
	_, err = cache.Reload(ctx, billing.MerchantID(mid))
	require.NoError(t, err)
	require.NoError(t, database.Gen(ctx).EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid, PspID: pspID}))

	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived) VALUES
		  ($1, $2, 'basic', 'Basic', 'plans', 1, false),
		  ($1, $3, 'pro', 'Pro', 'plans', 2, false),
		  ($1, $4, 'pack', 'Pack', NULL, 0, false),
		  ($1, $5, 'eur_plan', 'EUR Plan', 'eur_plans', 1, false)
	`, mid, prodBasic, prodPro, prodOneOff, prodEUR)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_hours, access_duration_hours, provider_access_default, created_at, updated_at) VALUES
		  ($1, $2, 'basic_m', 1, 0, 'basic:basic_m:v1', $3, 'fixed', false, false, 10000000, 'USD', 720, 720, false, $10, $10),
		  ($1, $4, 'pro_m', 1, 0, 'pro:pro_m:v1', $5, 'fixed', false, false, 20000000, 'USD', 720, 720, false, $10, $10),
		  ($1, $6, 'pack_usd', 1, 0, 'pack:pack_usd:v1', $7, 'fixed', false, false, 10000000, 'USD', NULL, NULL, false, $10, $10),
		  ($1, $8, 'pack_eur', 1, 0, 'pack:pack_eur:v1', $7, 'fixed', false, false, 10000000, 'EUR', NULL, NULL, false, $10, $10),
		  ($1, $9, 'eur_m', 1, 0, 'eur_plan:eur_m:v1', $11, 'fixed', false, false, 10000000, 'EUR', 720, 720, false, $10, $10)
	`, mid, priceBasicUSD, prodBasic, priceProUSD, prodPro, priceOneOffUSD, prodOneOff, priceOneOffEUR, priceSubEUR, now, prodEUR)
	require.NoError(t, err)

	prodSvc := modcatalog.NewProductService(database)
	priceSvc := modcatalog.NewPriceService(database)
	entSvc := entitlements.NewEntitlementService(database, clk)
	paySvc := payments.NewPaymentService(database, clk)
	lc := subscriptions.NewSubscriptionLifecycleService(database, prodSvc, priceSvc, entSvc, paySvc, clk)
	invSvc := invoices.New(database, lc, clk)
	invSvc.RegisterFulfilment(fulfil.KindAccess, entitlements.AccessFulfilmentHandler())
	invSvc.RegisterFulfilment(fulfil.KindCredit, ledger.CreditFulfilmentHandler())
	invSvc.RegisterFulfilment(fulfil.KindRecurring, subscriptions.RecurringFulfilmentHandler(lc))
	invSvc.RegisterRenewalFulfilment(entitlements.RenewalFulfilmentHandler())
	sessSvc, collector := New(Deps{
		DB:            database,
		Config:        &cfg,
		Clock:         clk,
		Products:      prodSvc,
		Prices:        priceSvc,
		Subscriptions: subscriptions.NewSubscriptionRepo(database),
		Lifecycle:     lc,
		Payments:      paySvc,
		Entitlements:  entSvc,
		Invoices:      invSvc,
		Merchants:     func() *merchants.Service { return msvc },
	})
	seedInitialPaidInvoice := func(t *testing.T, subID, custID, prodID, priceID uuid.UUID, cur string, start, end time.Time) {
		t.Helper()
		hours := 720
		initInv, err := invoices.OpenRenewal(ctx, database.Gen(ctx), mid, invoices.Renewal{
			SubscriptionID: subID, CustomerID: custID, PriceID: priceID, ProductID: prodID,
			Description: "Initial", Subtotal: 10_000_000, Amount: 10_000_000, Currency: cur,
			PeriodStart: start, PeriodEnd: end,
			BillingIntervalHours: &hours, AccessDurationHours: &hours,
		}, start)
		require.NoError(t, err)
		payID := uuid.New()
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.payments (id, merchant_id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', $7, 10000000, $8, $9, $9)
		`, payID, mid, custID, subID, initInv.ID, pspID, "init-"+subID.String()[:8], cur, start)
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `
			UPDATE `+schema+`.invoices SET status = 'paid', payment_status = 'succeeded', payment_id = $3, completed_at = $4
			WHERE merchant_id = $1 AND id = $2
		`, mid, initInv.ID, payID, start)
		require.NoError(t, err)
	}
	mctx := merchant.WithID(ctx, billing.MerchantID(mid))

	t.Run("engine_renewal_full_offset_succeeds_without_card", func(t *testing.T) {
		custID := uuid.New()
		subID := uuid.New()
		_, err := rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
		require.NoError(t, err)

		// Active engine subscription with NO saved payment method (payment_method_id = NULL).
		prevStart := now.Add(-30 * 24 * time.Hour)
		prevEnd := now.Add(-time.Hour)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.subscriptions (
				id, merchant_id, customer_id, product_id, price_id, psp_id,
				rail, collection_policy, card_subscription, tier_group, status,
				started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, 'plans', 'active', $7, $7, $8, $7, $7)
		`, subID, mid, custID, prodBasic, priceBasicUSD, pspID, prevStart, prevEnd)
		require.NoError(t, err)
		seedInitialPaidInvoice(t, subID, custID, prodBasic, priceBasicUSD, "USD", prevStart, prevEnd)

		// Grant exact $10.00 USD prepaid credit.
		grantFiatCredit(t, ctx, database, mid, custID, "USD", 10_000_000, "full-offset-1", now)

		// Admit renewal: must settle inline for $0 even without any card on file!
		_, err = collector.AdmitDueSubscriptionCollection(mctx, subID, now)
		require.ErrorIs(t, err, ErrEngineCollectionSettledZero)

		// Balance depleted to 0.
		require.Equal(t, int64(0), readFiatBalance(t, ctx, database, mid, custID, "USD", now))

		// Subscription period advanced by 30 days (720h) and stayed active.
		subRow, err := database.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid, ID: subID})
		require.NoError(t, err)
		require.Equal(t, "active", subRow.Status)
		require.NotNil(t, subRow.CurrentPeriodEndsAt)
		require.True(t, subRow.CurrentPeriodEndsAt.After(now.Add(25*24*time.Hour)))

		// Renewal invoice is paid with credited_amount = $10.00 and no payment_id.
		var invStatus string
		var invTotal, invCredited int64
		err = rawPool.QueryRow(ctx, `
			SELECT status, total, credited_amount FROM `+schema+`.invoices
			WHERE merchant_id = $1 AND subscription_id = $2
			ORDER BY created_at DESC LIMIT 1
		`, mid, subID).Scan(&invStatus, &invTotal, &invCredited)
		require.NoError(t, err)
		require.Equal(t, "paid", invStatus)
		require.Equal(t, int64(10_000_000), invTotal)
		require.Equal(t, int64(10_000_000), invCredited)

		// Zero provider actions queued.
		var actionCount int
		err = rawPool.QueryRow(ctx, `SELECT count(*) FROM `+schema+`.actions WHERE merchant_id = $1 AND subscription_id = $2`, mid, subID).Scan(&actionCount)
		require.NoError(t, err)
		require.Equal(t, 0, actionCount)
	})

	t.Run("engine_renewal_partial_offset_and_void_rollback", func(t *testing.T) {
		custID := uuid.New()
		pmID := uuid.New()
		subID := uuid.New()
		_, err := rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
		require.NoError(t, err)
		_, err = database.Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: mid, CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault-partial", RailMethodRef: "bill-partial", PspID: &pspID,
			CreatedAt: now.Add(-30 * 24 * time.Hour), UpdatedAt: now.Add(-30 * 24 * time.Hour),
		})
		require.NoError(t, err)
		prevStart := now.Add(-30 * 24 * time.Hour)
		prevEnd := now.Add(-time.Hour)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.subscriptions (
				id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
				rail, collection_policy, card_subscription, tier_group, status,
				started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'engine', true, 'plans', 'active', $8, $8, $9, $8, $8)
		`, subID, mid, custID, prodBasic, priceBasicUSD, pmID, pspID, prevStart, prevEnd)
		require.NoError(t, err)
		seedInitialPaidInvoice(t, subID, custID, prodBasic, priceBasicUSD, "USD", prevStart, prevEnd)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.mandates (
				id, merchant_id, customer_id, payment_method_id, psp_id, rail, kind, subscription_id,
				status, card_brand, initial_transaction_id, accepted_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'recurring', $6, 'active', 'visa', 'init-partial', $7)
		`, uuid.New(), mid, custID, pmID, pspID, subID, prevStart)
		require.NoError(t, err)

		// Grant $4.00 USD credit toward $10.00 renewal.
		grantFiatCredit(t, ctx, database, mid, custID, "USD", 4_000_000, "partial-offset-1", now)

		action, err := collector.AdmitDueSubscriptionCollection(mctx, subID, now)
		require.NoError(t, err)
		require.Equal(t, intents.StatusPending, action.Status)
		require.NotNil(t, action.Amount)
		require.Equal(t, int64(6_000_000), *action.Amount, "action charge amount must be $10 - $4 = $6")

		payload, err := subscriptions.DecodeSubscriptionCollectionPayload(action)
		require.NoError(t, err)
		require.Equal(t, int64(4_000_000), payload.CreditedAmount)
		require.Equal(t, int64(6_000_000), payload.ChargeAmount())
		require.Equal(t, moneyutil.Cents(600), payload.AmountMinor)
		require.Equal(t, int64(0), readFiatBalance(t, ctx, database, mid, custID, "USD", now))

		// Verify invoice records total=$10.00 and credited_amount=$4.00.
		var invID uuid.UUID
		var invCredited int64
		err = rawPool.QueryRow(ctx, `
			SELECT id, credited_amount FROM `+schema+`.invoices
			WHERE merchant_id = $1 AND subscription_id = $2
			ORDER BY created_at DESC LIMIT 1
		`, mid, subID).Scan(&invID, &invCredited)
		require.NoError(t, err)
		require.Equal(t, int64(4_000_000), invCredited)

		// Start renewal collection (binds action.ID to the open invoice), then end the
		// subscription and report the collection unpaid -> voidRenewal restores $4.00 credit!
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			d := database.NewWithPgxTx(tx)
			invRow, err := d.Gen(ctx).LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: mid, ID: invID})
			if err != nil {
				return err
			}
			if err := invoices.StartRenewalCollection(ctx, d.Gen(ctx), invRow, action.ID, pspID, &pmID, now); err != nil {
				return err
			}
			if _, err := lc.CancelMembershipTx(ctx, d, &subscriptions.CancelMembershipParams{
				SubscriptionID: &subID,
				EndReason:      models.EndReasonUser,
				RevokeAccess:   true,
				Requested:      true,
			}); err != nil {
				return err
			}
			return invoices.RenewalUnpaid(ctx, d, mid, invID, action.ID, billing.PaymentFailure{Reason: billing.DeclineReason("card_declined"), Message: "declined"}, now)
		}))
		require.Equal(t, int64(4_000_000), readFiatBalance(t, ctx, database, mid, custID, "USD", now), "voiding unpaid partial-credit renewal must restore $4.00 credit")
	})

	t.Run("currency_firewall_eur_ignores_usd_credit", func(t *testing.T) {
		custID := uuid.New()
		pmID := uuid.New()
		subID := uuid.New()
		_, err := rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
		require.NoError(t, err)
		_, err = database.Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: mid, CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault-eur", RailMethodRef: "bill-eur", PspID: &pspID,
			CreatedAt: now.Add(-30 * 24 * time.Hour), UpdatedAt: now.Add(-30 * 24 * time.Hour),
		})
		require.NoError(t, err)

		// Customer has $50.00 USD credit, ZERO EUR credit.
		grantFiatCredit(t, ctx, database, mid, custID, "USD", 50_000_000, "usd-wallet-only", now)

		// 1. EUR one-off checkout preview must ignore USD credit.
		q, err := sessSvc.Preview(mctx, custID, []billing.LineParams{{PriceID: billing.PriceID("pack:pack_eur:v1")}}, "", nil, invoices.QuoteShippingOptions{})
		require.NoError(t, err)
		require.Equal(t, "EUR", q.Currency)
		require.Equal(t, int64(10_000_000), q.Total)
		require.Equal(t, int64(0), q.CreditedAmount)
		require.Equal(t, int64(10_000_000), q.AmountDue())

		// 2. EUR engine subscription renewal must ignore USD credit.
		prevStart := now.Add(-30 * 24 * time.Hour)
		prevEnd := now.Add(-time.Hour)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.subscriptions (
				id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
				rail, collection_policy, card_subscription, tier_group, status,
				started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'engine', true, 'eur_plans', 'active', $8, $8, $9, $8, $8)
		`, subID, mid, custID, prodEUR, priceSubEUR, pmID, pspID, prevStart, prevEnd)
		require.NoError(t, err)
		seedInitialPaidInvoice(t, subID, custID, prodEUR, priceSubEUR, "EUR", prevStart, prevEnd)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.mandates (
				id, merchant_id, customer_id, payment_method_id, psp_id, rail, kind, subscription_id,
				status, card_brand, initial_transaction_id, accepted_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'recurring', $6, 'active', 'visa', 'init-eur', $7)
		`, uuid.New(), mid, custID, pmID, pspID, subID, prevStart)
		require.NoError(t, err)

		action, err := collector.AdmitDueSubscriptionCollection(mctx, subID, now)
		require.NoError(t, err)
		require.Equal(t, int64(10_000_000), *action.Amount)
		payload, err := subscriptions.DecodeSubscriptionCollectionPayload(action)
		require.NoError(t, err)
		require.Equal(t, int64(0), payload.CreditedAmount)
		require.Equal(t, int64(50_000_000), readFiatBalance(t, ctx, database, mid, custID, "USD", now), "USD credit must never be touched by EUR renewal")
	})

	t.Run("checkout_previews_credit_and_draws_on_payment", func(t *testing.T) {
		custID := uuid.New()
		_, err := rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
		require.NoError(t, err)

		// A. Partial credit ($4) on $10 one-off checkout.
		grantFiatCredit(t, ctx, database, mid, custID, "USD", 4_000_000, "chk-partial-1", now)

		preview, err := sessSvc.Preview(mctx, custID, []billing.LineParams{{PriceID: billing.PriceID("pack:pack_usd:v1")}}, "", nil, invoices.QuoteShippingOptions{})
		require.NoError(t, err)
		require.Equal(t, int64(4_000_000), preview.CreditedAmount)
		require.Equal(t, int64(6_000_000), preview.AmountDue())

		wantSix := catalog.Decimal("6.00")
		sess, _, err := sessSvc.Create(mctx, CreateInput{
			CustomerID:    custID,
			Origin:        billing.CheckoutSessionOriginCustomer,
			Lines:         []billing.LineParams{{PriceID: billing.PriceID("pack:pack_usd:v1")}},
			ExpectedTotal: &wantSix,
			Key:           "chk-partial-key-1",
			Digest:        []byte("d-partial-1"),
		})
		require.NoError(t, err)
		require.Equal(t, string(billing.CheckoutSessionOpen), sess.Status)
		require.Equal(t, int64(4_000_000), sess.CreditedAmount)
		require.Equal(t, int64(6_000_000), sess.AmountDue())
		require.Equal(t, int64(4_000_000), readFiatBalance(t, ctx, database, mid, custID, "USD", now))

		// Expiring the unpaid session leaves the $4.00 balance unchanged.
		expired, err := sessSvc.Expire(mctx, billing.CheckoutSessionID(sess.ID), custID)
		require.NoError(t, err)
		require.Equal(t, string(billing.CheckoutSessionExpired), expired.Status)
		require.Equal(t, int64(4_000_000), readFiatBalance(t, ctx, database, mid, custID, "USD", now))

		// B. Full credit ($15 total now) on $10 one-off checkout settles on confirmation.
		grantFiatCredit(t, ctx, database, mid, custID, "USD", 11_000_000, "chk-full-1", now)
		wantZero := catalog.Decimal("0.00")
		settled, _, err := sessSvc.Create(mctx, CreateInput{
			CustomerID:    custID,
			Origin:        billing.CheckoutSessionOriginCustomer,
			Lines:         []billing.LineParams{{PriceID: billing.PriceID("pack:pack_usd:v1")}},
			ExpectedTotal: &wantZero,
			Key:           "chk-full-oneoff-1",
			Digest:        []byte("d-full-1"),
		})
		require.NoError(t, err)
		require.Equal(t, string(billing.CheckoutSessionOpen), settled.Status)
		require.Equal(t, int64(10_000_000), settled.CreditedAmount)
		require.Equal(t, int64(0), settled.AmountDue())
		require.NoError(t, sessSvc.PayFromCredit(mctx, settled))
		settled, err = sessSvc.Get(mctx, billing.CheckoutSessionID(settled.ID), custID)
		require.NoError(t, err)
		require.Equal(t, string(billing.CheckoutSessionComplete), settled.Status)
		require.Equal(t, int64(5_000_000), readFiatBalance(t, ctx, database, mid, custID, "USD", now))

		// C. Full credit on initial RECURRING checkout ($10/mo, balance topped up to $15) must stay OPEN so card capture is NOT bypassed.
		grantFiatCredit(t, ctx, database, mid, custID, "USD", 10_000_000, "chk-recurring-1", now)
		recSess, _, err := sessSvc.Create(mctx, CreateInput{
			CustomerID:    custID,
			Origin:        billing.CheckoutSessionOriginCustomer,
			Lines:         []billing.LineParams{{PriceID: billing.PriceID("basic:basic_m:v1")}},
			ExpectedTotal: &wantZero,
			Key:           "chk-full-recurring-1",
			Digest:        []byte("d-rec-1"),
		})
		require.NoError(t, err)
		require.Equal(t, string(billing.CheckoutSessionOpen), recSess.Status, "recurring initial checkout must NOT bypass card capture even when 100% credit-covered")
		require.Equal(t, int64(10_000_000), recSess.CreditedAmount)
		require.Equal(t, int64(0), recSess.AmountDue())
	})

	t.Run("upgrade_preview_applies_same_currency_credit", func(t *testing.T) {
		custID := uuid.New()
		pmID := uuid.New()
		subID := uuid.New()
		_, err := rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
		require.NoError(t, err)
		_, err = database.Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: mid, CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault-upg", RailMethodRef: "bill-upg", PspID: &pspID,
			CreatedAt: now.Add(-15 * 24 * time.Hour), UpdatedAt: now.Add(-15 * 24 * time.Hour),
		})
		require.NoError(t, err)
		// Mid-cycle active Basic ($10/mo) subscription -> upgrading to Pro ($20/mo) owes ~$5 proration.
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.subscriptions (
				id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
				rail, collection_policy, card_subscription, tier_group, status,
				started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'engine', true, 'plans', 'active', $8, $8, $9, $8, $8)
		`, subID, mid, custID, prodBasic, priceBasicUSD, pmID, pspID, now.Add(-15*24*time.Hour), now.Add(15*24*time.Hour))
		require.NoError(t, err)

		// Grant $3.00 USD credit (partial offset of ~$5 proration).
		grantFiatCredit(t, ctx, database, mid, custID, "USD", 3_000_000, "upg-credit-1", now)

		prev, err := collector.PreviewSubscriptionChange(mctx, &SubscriptionChangeRequest{
			SubscriptionID: subID,
			PriceID:        "pro:pro_m:v1",
		}, &CustomerIdentity{ID: billing.CustomerID(custID).String()})
		require.NoError(t, err)
		require.Equal(t, "now", prev.Effective)
		require.Equal(t, catalog.Decimal("12"), prev.AmountDueNow)
		require.Equal(t, catalog.Decimal("3"), prev.CreditedAmount)
		require.Equal(t, catalog.Decimal("12"), prev.AmountDue)
	})

	// Voiding an unpaid partial-credit renewal returns credit lapsing with the
	// grant it was drawn from, not as a never-expiring grant.
	t.Run("engine_renewal_void_gives_credit_back_lapsing_with_its_grant", func(t *testing.T) {
		custID := uuid.New()
		pmID := uuid.New()
		subID := uuid.New()
		_, err := rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
		require.NoError(t, err)
		_, err = database.Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: mid, CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault-void-exp", RailMethodRef: "bill-void-exp", PspID: &pspID,
			CreatedAt: now.Add(-30 * 24 * time.Hour), UpdatedAt: now.Add(-30 * 24 * time.Hour),
		})
		require.NoError(t, err)
		prevStart := now.Add(-30 * 24 * time.Hour)
		prevEnd := now.Add(-time.Hour)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.subscriptions (
				id, merchant_id, customer_id, product_id, price_id, payment_method_id, psp_id,
				rail, collection_policy, card_subscription, tier_group, status,
				started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'engine', true, 'plans', 'active', $8, $8, $9, $8, $8)
		`, subID, mid, custID, prodBasic, priceBasicUSD, pmID, pspID, prevStart, prevEnd)
		require.NoError(t, err)
		seedInitialPaidInvoice(t, subID, custID, prodBasic, priceBasicUSD, "USD", prevStart, prevEnd)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.mandates (
				id, merchant_id, customer_id, payment_method_id, psp_id, rail, kind, subscription_id,
				status, card_brand, initial_transaction_id, accepted_at
			) VALUES ($1, $2, $3, $4, $5, 'nmi', 'recurring', $6, 'active', 'visa', 'init-void-exp', $7)
		`, uuid.New(), mid, custID, pmID, pspID, subID, prevStart)
		require.NoError(t, err)

		expiresAt := now.Add(10 * 24 * time.Hour)
		var origGrantID uuid.UUID
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			book := ledger.NewBook(gen.New(tx), mid, func() time.Time { return now })
			desc := "expiring prepaid fiat credit"
			g, err := book.Issue(ctx, ledger.Issue{
				Customer:    custID,
				Currency:    "USD",
				Amount:      4_000_000,
				Source:      "admin",
				SourceID:    "void-exp-1",
				Invoker:     "test",
				Funding:     ledger.Grant,
				Description: &desc,
				ExpiresAt:   &expiresAt,
			})
			if err != nil {
				return err
			}
			origGrantID = g.ID
			return nil
		}))

		action, err := collector.AdmitDueSubscriptionCollection(mctx, subID, now)
		require.NoError(t, err)
		require.Equal(t, intents.StatusPending, action.Status)
		require.NotNil(t, action.Amount)
		require.Equal(t, int64(6_000_000), *action.Amount)

		payload, err := subscriptions.DecodeSubscriptionCollectionPayload(action)
		require.NoError(t, err)
		require.Equal(t, int64(4_000_000), payload.CreditedAmount)
		require.Equal(t, int64(0), readFiatBalance(t, ctx, database, mid, custID, "USD", now))

		var invID uuid.UUID
		err = rawPool.QueryRow(ctx, `
			SELECT id FROM `+schema+`.invoices
			WHERE merchant_id = $1 AND subscription_id = $2
			ORDER BY created_at DESC LIMIT 1
		`, mid, subID).Scan(&invID)
		require.NoError(t, err)

		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			d := database.NewWithPgxTx(tx)
			invRow, err := d.Gen(ctx).LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: mid, ID: invID})
			if err != nil {
				return err
			}
			if err := invoices.StartRenewalCollection(ctx, d.Gen(ctx), invRow, action.ID, pspID, &pmID, now); err != nil {
				return err
			}
			if _, err := lc.CancelMembershipTx(ctx, d, &subscriptions.CancelMembershipParams{
				SubscriptionID: &subID,
				EndReason:      models.EndReasonUser,
				RevokeAccess:   true,
				Requested:      true,
			}); err != nil {
				return err
			}
			return invoices.RenewalUnpaid(ctx, d, mid, invID, action.ID, billing.PaymentFailure{Reason: billing.DeclineReason("card_declined"), Message: "declined"}, now)
		}))

		require.Equal(t, int64(4_000_000), readFiatBalance(t, ctx, database, mid, custID, "USD", now))

		rows, err := rawPool.Query(ctx, `
			SELECT id, remaining, expires_at FROM `+schema+`.credit_grants
			WHERE merchant_id = $1 AND customer_id = $2 AND currency = 'USD'
		`, mid, custID)
		require.NoError(t, err)
		defer rows.Close()

		type grantRow struct {
			id        uuid.UUID
			remaining int64
			expiresAt *time.Time
		}
		var restored []grantRow
		for rows.Next() {
			var g grantRow
			require.NoError(t, rows.Scan(&g.id, &g.remaining, &g.expiresAt))
			if g.id != origGrantID {
				restored = append(restored, g)
			}
		}
		require.NoError(t, rows.Err())
		require.Len(t, restored, 1)
		require.Equal(t, int64(4_000_000), restored[0].remaining)
		require.NotNil(t, restored[0].expiresAt)
		require.True(t, restored[0].expiresAt.Equal(expiresAt), "got expires_at %v, want %v", restored[0].expiresAt, expiresAt)
	})
}
