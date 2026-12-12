package handlers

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
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestBuildExpiringCardsSummary(t *testing.T) {
	t.Parallel()

	str := func(s string) *string { return &s }
	i32 := func(v int32) *int32 { return &v }
	i64 := func(v int64) *int64 { return &v }

	rows := []gen.SummarizeExpiringCardsRow{
		{ExpiryWindow: str("expired"), Status: "active", Currency: str("USD"), SubscriptionCount: i32(2), MonthlyMrr: i64(30_000_000)},
		{ExpiryWindow: str("expired"), Status: "past_due", Currency: str("USD"), SubscriptionCount: i32(1), MonthlyMrr: i64(15_000_000)},
		{ExpiryWindow: str("this_month"), Status: "active", Currency: str("USD"), SubscriptionCount: i32(2), MonthlyMrr: i64(20_000_000)},
		{ExpiryWindow: str("next_60_days"), Status: "active", Currency: str("USD"), SubscriptionCount: i32(3), MonthlyMrr: i64(25_000_000)},
		{ExpiryWindow: str("next_60_days"), Status: "past_due", Currency: str("USD"), SubscriptionCount: i32(1), MonthlyMrr: i64(10_000_000)},
		{ExpiryWindow: str("next_60_days"), Status: "active", Currency: str("EUR"), SubscriptionCount: i32(1), MonthlyMrr: i64(10_000_000)},
	}

	summary, err := buildExpiringCardsSummary(rows)
	require.NoError(t, err)

	require.Equal(t, 3, summary.Expired.Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("45"), Currency: catalog.Currency("USD")}}, summary.Expired.MRR)

	require.Equal(t, 2, summary.ThisMonth.Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("20"), Currency: catalog.Currency("USD")}}, summary.ThisMonth.MRR)

	require.Equal(t, 5, summary.Next60Days.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("10"), Currency: catalog.Currency("EUR")},
		{Amount: catalog.Decimal("35"), Currency: catalog.Currency("USD")},
	}, summary.Next60Days.MRR)

	require.Equal(t, 7, summary.ExpiringSoon.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("10"), Currency: catalog.Currency("EUR")},
		{Amount: catalog.Decimal("55"), Currency: catalog.Currency("USD")},
	}, summary.ExpiringSoon.MRR)

	require.Equal(t, 10, summary.Total.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("10"), Currency: catalog.Currency("EUR")},
		{Amount: catalog.Decimal("100"), Currency: catalog.Currency("USD")},
	}, summary.Total.MRR)

	require.Equal(t, 2, summary.PastDue.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("25"), Currency: catalog.Currency("USD")},
	}, summary.PastDue.MRR)
}

func TestValidExpiringCardFilter(t *testing.T) {
	t.Parallel()

	require.True(t, validExpiringCardFilter(""))
	require.True(t, validExpiringCardFilter(billing.ExpiringCardFilterExpired))
	require.True(t, validExpiringCardFilter(billing.ExpiringCardFilterThisMonth))
	require.True(t, validExpiringCardFilter(billing.ExpiringCardFilterNext60Days))
	require.True(t, validExpiringCardFilter(billing.ExpiringCardFilterExpiringSoon))
	require.False(t, validExpiringCardFilter("bogus"))
}

func TestExpiringCardRow(t *testing.T) {
	t.Parallel()

	brand := "visa"
	last4 := "4242"
	expM := int16(12)
	expY := int16(2026)
	cur := "USD"
	mrr := int64(19_990_000)
	win := "this_month"

	row := gen.ListExpiringCardsRow{
		SubscriptionID: uuid.New(),
		CustomerID:     uuid.New(),
		Status:         "active",
		ProductID:      uuid.New(),
		ProductName:    "Pro",
		Currency:       &cur,
		MonthlyMrr:     &mrr,
		CardBrand:      &brand,
		CardLast4:      &last4,
		CardExpMonth:   &expM,
		CardExpYear:    &expY,
		ExpiryWindow:   &win,
	}

	email := "alice@example.com"
	got, err := expiringCardRow(row, &billing.CustomerContact{Email: &email})
	require.NoError(t, err)
	require.Equal(t, billing.ExpiringCardWindowThisMonth, got.Window)
	require.NotNil(t, got.MonthlyAmount)
	require.Equal(t, catalog.Decimal("19.99"), *got.MonthlyAmount)
	require.NotNil(t, got.Currency)
	require.Equal(t, catalog.Currency("USD"), *got.Currency)
	require.NotNil(t, got.Card.Last4)
	require.Equal(t, "4242", *got.Card.Last4)
	require.NotNil(t, got.Card.ExpMonth)
	require.Equal(t, 12, *got.Card.ExpMonth)
	require.NotNil(t, got.Card.ExpYear)
	require.Equal(t, 2026, *got.Card.ExpYear)
}

func TestExpiringCardsQueries_AutoUpdatedAndUnpricedExclusion(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "exp_cards_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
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
	vaultID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "ec-"+uuid.NewString()[:8])
	require.NoError(t, err)

	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'acct_1')`, mid.UUID(), pspID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.card_vaults (merchant_id, id, psp_id, kind)
			VALUES ($1, $2, $3, 'nmi')`, mid.UUID(), vaultID, pspID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived)
			VALUES ($1, $2, 'prod-1', 'Pro', 'core', 1, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
			VALUES ($1, $2, $3, 'p-1', 'prod-1:p-1', 'fixed', 20000000, 'USD', 1, false, 1, 0)`,
			mid.UUID(), priceID, prodID)
		return err
	})
	require.NoError(t, err)

	seed := func(status string, withPrice bool, expMonth, expYear int16) (custID, pmID, subID uuid.UUID) {
		t.Helper()
		custID = uuid.New()
		pmID = uuid.New()
		subID = uuid.New()
		var pID *uuid.UUID
		if withPrice {
			pID = &priceID
		}
		err := database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.payment_methods (
				merchant_id, id, customer_id, psp_id, rail, custodian, card_vault_id, charge_via, status, card_brand, card_last4, card_exp_month, card_exp_year
			) VALUES ($1, $2, $3, $4, 'nmi', 'nmi', $5, 'pan_proxy', 'active', 'visa', '4242', $6, $7)`,
				mid.UUID(), pmID, custID, pspID, vaultID, expMonth, expYear); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, payment_method_id, status, rail, collection_policy, card_subscription,
				current_period_starts_at, current_period_ends_at, started_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'nmi', 'nmi_schedule', true, $9, $10, $9, $9, $9)`,
				mid.UUID(), subID, custID, pspID, prodID, pID, pmID, status, now.AddDate(0, -1, 0), now.AddDate(0, 0, 10))
			return err
		})
		require.NoError(t, err)
		return custID, pmID, subID
	}

	invNum := int64(0)
	addPay := func(custID uuid.UUID, subID, pmID *uuid.UUID, reversalKind *string, refundedPayID *uuid.UUID, occurredAt time.Time) uuid.UUID {
		t.Helper()
		invNum++
		invID := uuid.New()
		payID := uuid.New()
		var status *string
		if reversalKind != nil {
			s := "succeeded"
			status = &s
		}
		err := database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
				merchant_id, id, customer_id, number, origin, status, payment_status, collection_method, currency, subtotal, total, finalized_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, 'merchant', 'open', 'requires_payment_method', 'send_invoice', 'USD', 20000000, 20000000, $5, $5, $5)`,
				mid.UUID(), invID, custID, invNum, occurredAt); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.payments (
				merchant_id, id, customer_id, psp_id, rail, channel, transaction_id, invoice_id, subscription_id, payment_method_id,
				amount, currency, reversal_kind, refunded_payment_id, status, occurred_at
			) VALUES ($1, $2, $3, $4, 'nmi', 'rail', $5, $6, $7, $8, 20000000, 'USD', $9, $10, $11, $12)`,
				mid.UUID(), payID, custID, pspID, "tx-"+uuid.NewString(), invID, subID, pmID, reversalKind, refundedPayID, status, occurredAt)
			return err
		})
		require.NoError(t, err)
		return payID
	}

	// Included: active expired (11/2026) with only pre-expiry payment.
	cust1, pm1, subActiveExpired := seed("active", true, 11, 2026)
	addPay(cust1, &subActiveExpired, &pm1, nil, nil, time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC))

	// Included: past_due expired (11/2026) with pre-expiry payment + post-expiry dispute_reversal (positive amount, reversal_kind != NULL).
	cust2, pm2, subPastDueExpired := seed("past_due", true, 11, 2026)
	origPay2 := addPay(cust2, &subPastDueExpired, &pm2, nil, nil, time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC))
	rev := "dispute_reversal"
	addPay(cust2, &subPastDueExpired, &pm2, &rev, &origPay2, time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))

	// Included: active expiring this month (12/2026).
	_, _, subThisMonth := seed("active", true, 12, 2026)

	// Excluded: expired (07/2024) but settled positive payment on subscription_id after expiry (auto-updated).
	cust4, _, subAutoUpdatedSub := seed("active", true, 7, 2024)
	addPay(cust4, &subAutoUpdatedSub, nil, nil, nil, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC))

	// Excluded: expired (07/2024) but settled positive payment on payment_method_id after expiry.
	cust5, pm5, subAutoUpdatedPM := seed("active", true, 7, 2024)
	addPay(cust5, nil, &pm5, nil, nil, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC))

	// Excluded: expired (07/2024) active sub whose approved payment_attempt occurred after expiry (even without a payment row).
	cust6, pm6, subAutoUpdatedAttempt := seed("active", true, 7, 2024)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE billing.subscriptions SET current_period_starts_at = $3 WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subAutoUpdatedAttempt, time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO billing.payment_attempts (
			merchant_id, id, customer_id, subscription_id, payment_method_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
			amount, currency, attempted_at, renewal_due_at, step, outcome
		) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull',
			20000000, 'USD', $7, $7, '', 'approved')`,
			mid.UUID(), uuid.New(), cust6, subAutoUpdatedAttempt, pm6, pspID, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC))
		return err
	}))

	// Included: expired (07/2024) active sub with NO post-expiry payment,
	// approval, or provider last_billed_at (even if current_period_starts_at is
	// after card expiry — never suppress without confirmed post-expiry billing).
	_, _, subNoPostExpiryEvidence := seed("active", true, 7, 2024)

	// Excluded: unpriced subscription (terms_amount IS NULL AND price_id IS NULL).
	_, _, subUnpriced := seed("active", false, 11, 2026)

	q := database.Gen(mctx)
	rows, err := q.ListExpiringCards(mctx, gen.ListExpiringCardsParams{
		MerchantID: mid.UUID(),
		Now:        now,
		RowLimit:   100,
	})
	require.NoError(t, err)

	gotIDs := map[uuid.UUID]bool{}
	for _, r := range rows {
		gotIDs[r.SubscriptionID] = true
		require.NotNil(t, r.MonthlyMrr, "unpriced rows must be excluded")
	}
	require.Len(t, rows, 4)
	require.True(t, gotIDs[subActiveExpired])
	require.True(t, gotIDs[subPastDueExpired])
	require.True(t, gotIDs[subThisMonth])
	require.True(t, gotIDs[subNoPostExpiryEvidence])
	require.False(t, gotIDs[subAutoUpdatedSub])
	require.False(t, gotIDs[subAutoUpdatedPM])
	require.False(t, gotIDs[subAutoUpdatedAttempt])
	require.False(t, gotIDs[subUnpriced])

	summaryRows, err := q.SummarizeExpiringCards(mctx, gen.SummarizeExpiringCardsParams{
		MerchantID: mid.UUID(),
		Now:        now,
	})
	require.NoError(t, err)
	summary, err := buildExpiringCardsSummary(summaryRows)
	require.NoError(t, err)

	require.Equal(t, 3, summary.Expired.Count)
	require.Equal(t, 1, summary.ThisMonth.Count)
	require.Equal(t, 4, summary.Total.Count)
	require.Equal(t, 1, summary.PastDue.Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("20"), Currency: catalog.Currency("USD")}}, summary.PastDue.MRR)
}

// Replaces the removed unverified cadence-suppression heuristic test: NMI's
// auto-advanced next_billing_at / current_period_ends_at MUST NOT suppress an
// expired card without confirmed post-expiry payment/approval or real billing.
func TestExpiringCardsQueries_RequiresConfirmedPostExpiryBillingEvidence(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "exp_cad_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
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
	vaultID := uuid.New()
	prodID := uuid.New()
	monthlyPriceID := uuid.New()
	annualPriceID := uuid.New()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "ecad-"+uuid.NewString()[:8])
	require.NoError(t, err)

	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'acct_1')`, mid.UUID(), pspID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.card_vaults (merchant_id, id, psp_id, kind)
			VALUES ($1, $2, $3, 'nmi')`, mid.UUID(), vaultID, pspID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived)
			VALUES ($1, $2, 'prod-1', 'Pro', 'core', 1, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
			VALUES ($1, $2, $3, 'p-m', 'prod-1:p-m', 'fixed', 20000000, 'USD', 1, false, 1, 0)`,
			mid.UUID(), monthlyPriceID, prodID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
			VALUES ($1, $2, $3, 'p-y', 'prod-1:p-y', 'fixed', 240000000, 'USD', 12, false, 1, 0)`,
			mid.UUID(), annualPriceID, prodID)
		return err
	})
	require.NoError(t, err)

	tPtr := func(ts time.Time) *time.Time { return &ts }
	sPtr := func(s string) *string { return &s }

	seedSub := func(status string, priceID uuid.UUID, expM, expY int16, start, end *time.Time, railSubID *string) (uuid.UUID, uuid.UUID, uuid.UUID) {
		t.Helper()
		custID := uuid.New()
		pmID := uuid.New()
		subID := uuid.New()
		err := database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.payment_methods (
				merchant_id, id, customer_id, psp_id, rail, custodian, card_vault_id, charge_via, status, card_brand, card_last4, card_exp_month, card_exp_year
			) VALUES ($1, $2, $3, $4, 'nmi', 'nmi', $5, 'pan_proxy', 'active', 'visa', '4242', $6, $7)`,
				mid.UUID(), pmID, custID, pspID, vaultID, expM, expY); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, payment_method_id, status, rail, collection_policy, card_subscription,
				rail_subscription_id, current_period_starts_at, current_period_ends_at, started_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'nmi', 'nmi_schedule', true, $9, $10, $11, $12, $12, $12)`,
				mid.UUID(), subID, custID, pspID, prodID, priceID, pmID, status, railSubID, start, end, time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC))
			return err
		})
		require.NoError(t, err)
		return custID, pmID, subID
	}

	addSchedStatus := func(railSubID, status string, nextBillingAt, lastBilledAt *time.Time) {
		t.Helper()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO billing.provider_schedules (
				merchant_id, psp_id, rail, rail_subscription_id, status, next_billing_at, last_billed_at, observed_at, observation_source
			) VALUES ($1, $2, 'nmi', $3, $4, $5, $6, $7, 'roster')`,
				mid.UUID(), pspID, railSubID, status, nextBillingAt, lastBilledAt, now)
			return err
		}))
	}
	addSched := func(railSubID string, nextBillingAt, lastBilledAt *time.Time) {
		addSchedStatus(railSubID, "active", nextBillingAt, lastBilledAt)
	}

	addExpiredDecline := func(custID, subID, pmID uuid.UUID, at time.Time) {
		t.Helper()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO billing.payment_attempts (
				merchant_id, id, customer_id, subscription_id, payment_method_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
				amount, currency, attempted_at, renewal_due_at, step, outcome, decline_cause, reason, action
			) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull',
				20000000, 'USD', $7, $7, '', 'declined', 'customer', 'expired_card', 'fix_payment_method')`,
				mid.UUID(), uuid.New(), custID, subID, pmID, pspID, at)
			return err
		}))
	}

	dec20 := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	// Included: active NMI schedule whose next_billing_at / current_period_ends_at
	// auto-advanced past card expiry + cadence with ZERO post-expiry payments and an expired_card decline!
	c1, pm1, subAutoAdvancedDeclined := seedSub("active", monthlyPriceID, 7, 2024, nil, &dec20, sPtr("nmi-1"))
	addSched("nmi-1", &dec20, nil)
	addExpiredDecline(c1, subAutoAdvancedDeclined, pm1, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC))

	// Included: active NMI schedule with auto-advanced provider_schedules.next_billing_at and zero payments.
	_, _, subAutoAdvancedNoPay := seedSub("active", monthlyPriceID, 7, 2024, nil, nil, sPtr("nmi-2"))
	addSched("nmi-2", &dec20, nil)

	// Excluded: active schedule with confirmed real post-expiry last_billed_at and no later expired_card decline.
	_, _, subConfirmedLastBilled := seedSub("active", monthlyPriceID, 7, 2024, nil, &dec20, sPtr("nmi-3"))
	addSched("nmi-3", &dec20, tPtr(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)))

	// Included: active schedule with post-expiry last_billed_at contradicted by a later expired_card decline.
	c4, pm4, subLastBilledThenDeclined := seedSub("active", monthlyPriceID, 7, 2024, nil, &dec20, sPtr("nmi-4"))
	addSched("nmi-4", &dec20, tPtr(time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)))
	addExpiredDecline(c4, subLastBilledThenDeclined, pm4, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC))

	// Included: active annual plan with recently expired card (11/2026).
	_, _, subAnnualRecentlyExpired := seedSub("active", annualPriceID, 11, 2026, nil, tPtr(time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)), sPtr("nmi-5"))

	// Excluded: paused NMI provider schedule with an old expired card (05/2022).
	_, _, subPausedSchedule := seedSub("active", monthlyPriceID, 5, 2022, nil, nil, sPtr("nmi-6"))
	addSchedStatus("nmi-6", "paused", nil, nil)

	q := database.Gen(mctx)
	rows, err := q.ListExpiringCards(mctx, gen.ListExpiringCardsParams{
		MerchantID: mid.UUID(),
		Now:        now,
		RowLimit:   100,
	})
	require.NoError(t, err)

	gotIDs := map[uuid.UUID]bool{}
	for _, r := range rows {
		gotIDs[r.SubscriptionID] = true
	}
	require.Len(t, rows, 4)
	require.True(t, gotIDs[subAutoAdvancedDeclined])
	require.True(t, gotIDs[subAutoAdvancedNoPay])
	require.True(t, gotIDs[subLastBilledThenDeclined])
	require.True(t, gotIDs[subAnnualRecentlyExpired])
	require.False(t, gotIDs[subConfirmedLastBilled])
	require.False(t, gotIDs[subPausedSchedule], "paused provider schedule must be excluded from expiring cards")

	summaryRows, err := q.SummarizeExpiringCards(mctx, gen.SummarizeExpiringCardsParams{
		MerchantID: mid.UUID(),
		Now:        now,
	})
	require.NoError(t, err)
	summary, err := buildExpiringCardsSummary(summaryRows)
	require.NoError(t, err)
	require.Equal(t, 4, summary.Expired.Count)
	require.Equal(t, 4, summary.Total.Count)
}
