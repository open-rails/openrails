//go:build integration

package converge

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

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/invoices"
)

func TestDuplicateOverlapBreakdown180dAndCreditAndTakeoverGatingPG(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "dup_overlap_1771_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	q := database.Gen(ctx)

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()
	nmiPSP, ccbillPSP := uuid.New(), uuid.New()
	prodID := uuid.New()
	priceUSD, priceEUR := uuid.New(), uuid.New()

	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid, "dup1771-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES
		  ($1, $2, 'nmi-1', 'nmi', 'test', 'gw-1'),
		  ($1, $3, 'ccbill-1', 'ccbill', 'test', '945280')
	`, mid, nmiPSP, ccbillPSP)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid, prodID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_hours, access_duration_hours, provider_access_default, created_at, updated_at) VALUES
		  ($1, $2, 'usd_m', 1, 0, 'pro:usd_m:v1', $3, 'fixed', false, false, 10000000, 'USD', 720, 720, false, $5, $5),
		  ($1, $4, 'eur_m', 1, 0, 'pro:eur_m:v1', $3, 'fixed', false, false, 10000000, 'EUR', 720, 720, false, $5, $5)
	`, mid, priceUSD, prodID, priceEUR, now)
	require.NoError(t, err)

	seedCharge := func(t *testing.T, custID, subID, priceID, pspID uuid.UUID, txnID string, amt int64, cur string, at time.Time) (uuid.UUID, uuid.UUID) {
		t.Helper()
		hours := 720
		inv, err := invoices.OpenRenewal(ctx, q, mid, invoices.Renewal{
			SubscriptionID: subID, CustomerID: custID, PriceID: priceID, ProductID: prodID,
			Description: "Pro", Subtotal: amt, Amount: amt, Currency: cur,
			PeriodStart: at, PeriodEnd: at.Add(30 * 24 * time.Hour),
			BillingIntervalHours: &hours, AccessDurationHours: &hours,
		}, at)
		require.NoError(t, err)
		payID := uuid.New()
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.payments (id, merchant_id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', $7, $8, $9, $10, $10)
		`, payID, mid, custID, subID, inv.ID, pspID, txnID, amt, cur, at)
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `UPDATE `+schema+`.invoices SET status = 'paid', payment_status = 'succeeded', payment_id = $3, completed_at = $4 WHERE merchant_id = $1 AND id = $2`, mid, inv.ID, payID, at)
		require.NoError(t, err)
		return payID, inv.ID
	}

	t.Run("nmi_schedule_kept_same_currency_offers_credit_and_takeover_with_180d_split", func(t *testing.T) {
		custID := uuid.New()
		keptID, dupID := uuid.New(), uuid.New()
		_, err := rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at) VALUES
			  ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-kept-1', 'active', $7, $8, $9, $10),
			  ($1, $11, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-dup-1', 'active', $12, $8, $9, $10)
		`, mid, keptID, custID, prodID, priceUSD, nmiPSP,
			now.Add(-300*24*time.Hour), now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour), now,
			dupID, now.Add(-250*24*time.Hour))
		require.NoError(t, err)

		// 3 charges on dup during overlap:
		//  - 220d ago: $10.00 (>180d, non-refundable older)
		//  - 45d ago:  $10.00 (within 180d) with $2.00 already refunded -> $8.00 net 180d
		//  - 15d ago:  $10.00 (within 180d) -> $10.00 net 180d
		// Totals: overlap_net_total = $28.00, refundable_180d_total = $18.00 (2 charges), non_refundable_older_total = $10.00.
		seedCharge(t, custID, dupID, priceUSD, nmiPSP, "txn-old", 10_000_000, "USD", now.Add(-220*24*time.Hour))
		payMid, invMid := seedCharge(t, custID, dupID, priceUSD, nmiPSP, "txn-mid", 10_000_000, "USD", now.Add(-45*24*time.Hour))
		seedCharge(t, custID, dupID, priceUSD, nmiPSP, "txn-new", 10_000_000, "USD", now.Add(-15*24*time.Hour))
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.payments (id, merchant_id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, reversal_kind, status, refund_reason, refunded_payment_id, occurred_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', 'txn-mid-ref', -2000000, 'USD', 'refund', 'succeeded', 'duplicate', $7, $8, $8)
		`, uuid.New(), mid, custID, dupID, invMid, nmiPSP, payMid, now.Add(-40*24*time.Hour))
		require.NoError(t, err)

		rows, err := q.ConDuplicateSubscriptions(ctx, gen.ConDuplicateSubscriptionsParams{MerchantID: mid, CustomerID: &custID, RowLimit: 50})
		require.NoError(t, err)
		findings, err := duplicateSubscriptionFindings(ctx, q, mid, rows, now)
		require.NoError(t, err)
		require.Len(t, findings, 1)

		br := findings[0].Evidence["blast_radius"].(map[string]any)
		require.Equal(t, "28000000", br["overlap_net_total"])
		require.Equal(t, "18000000", br["refundable_180d_total"])
		require.Equal(t, 2, br["refundable_180d_count"])
		require.Equal(t, "10000000", br["non_refundable_older_total"])

		actions := findings[0].Evidence["actions"].(map[string]any)
		require.Contains(t, actions, "credit_and_takeover", "nmi_schedule kept with same-currency overlap must offer credit_and_takeover")
	})

	t.Run("ccbill_kept_does_not_offer_credit_and_takeover", func(t *testing.T) {
		custID := uuid.New()
		keptID, dupID := uuid.New(), uuid.New()
		_, err := rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at) VALUES
			  ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', true, 'cb-kept-1', 'active', $7, $8, $9, $10),
			  ($1, $11, $3, $4, $5, $12, 'nmi', 'nmi_schedule', true, 'nmi-dup-cb', 'active', $13, $8, $9, $10)
		`, mid, keptID, custID, prodID, priceUSD, ccbillPSP,
			now.Add(-90*24*time.Hour), now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour), now,
			dupID, nmiPSP, now.Add(-60*24*time.Hour))
		require.NoError(t, err)
		seedCharge(t, custID, dupID, priceUSD, nmiPSP, "txn-cb-dup", 10_000_000, "USD", now.Add(-15*24*time.Hour))

		rows, err := q.ConDuplicateSubscriptions(ctx, gen.ConDuplicateSubscriptionsParams{MerchantID: mid, CustomerID: &custID, RowLimit: 50})
		require.NoError(t, err)
		findings, err := duplicateSubscriptionFindings(ctx, q, mid, rows, now)
		require.NoError(t, err)
		require.Len(t, findings, 1)

		actions := findings[0].Evidence["actions"].(map[string]any)
		require.NotContains(t, actions, "credit_and_takeover", "ccbill kept cannot be taken over to engine so must NOT offer credit_and_takeover")
	})

	t.Run("currency_mismatch_does_not_offer_credit_and_takeover", func(t *testing.T) {
		custID := uuid.New()
		keptID, dupID := uuid.New(), uuid.New()
		_, err := rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at) VALUES
			  ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, NULL, 'active', $7, $8, $9, $10),
			  ($1, $11, $3, $4, $12, $6, 'nmi', 'nmi_schedule', true, 'nmi-dup-eur', 'active', $13, $8, $9, $10)
		`, mid, keptID, custID, prodID, priceEUR, nmiPSP,
			now.Add(-90*24*time.Hour), now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour), now,
			dupID, priceUSD, now.Add(-60*24*time.Hour))
		require.NoError(t, err)
		seedCharge(t, custID, dupID, priceUSD, nmiPSP, "txn-cur-mm", 10_000_000, "USD", now.Add(-15*24*time.Hour))

		rows, err := q.ConDuplicateSubscriptions(ctx, gen.ConDuplicateSubscriptionsParams{MerchantID: mid, CustomerID: &custID, RowLimit: 50})
		require.NoError(t, err)
		findings, err := duplicateSubscriptionFindings(ctx, q, mid, rows, now)
		require.NoError(t, err)
		require.Len(t, findings, 1)

		actions := findings[0].Evidence["actions"].(map[string]any)
		require.NotContains(t, actions, "credit_and_takeover", "EUR kept vs USD dup must NOT offer credit_and_takeover")
	})
}
