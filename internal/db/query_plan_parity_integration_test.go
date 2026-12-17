//go:build integration

package db_test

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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

type queryParityPG struct {
	pool   *pgxpool.Pool
	db     *db.DB
	schema string
	mid    uuid.UUID
	pspNMI uuid.UUID
	pspStr uuid.UUID
	ctx    context.Context
}

func newQueryParityPG(t *testing.T) *queryParityPG {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "qplan_parity_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := uuid.New()
	pspNMI := uuid.New()
	pspStr := uuid.New()
	ident := func(tbl string) string { return pgx.Identifier{schema, tbl}.Sanitize() }

	_, err = rawPool.Exec(ctx, fmt.Sprintf(
		"INSERT INTO %s (id, slug, status) VALUES ($1, $2, 'active')", ident("merchants"),
	), mid, "qplan-"+mid.String()[:8])
	require.NoError(t, err)

	for _, p := range []struct {
		id   uuid.UUID
		key  string
		rail string
	}{
		{pspNMI, "nmi", "nmi"},
		{pspStr, "stripe", "stripe"},
	} {
		_, err = rawPool.Exec(ctx, fmt.Sprintf(
			"INSERT INTO %s (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, $3, $4, 'test', $5)", ident("psps"),
		), p.id, mid, p.key, p.rail, "acct-"+p.key)
		require.NoError(t, err)
	}

	return &queryParityPG{
		pool:   rawPool,
		db:     database,
		schema: schema,
		mid:    mid,
		pspNMI: pspNMI,
		pspStr: pspStr,
		ctx:    merchant.WithID(ctx, billing.MerchantID(mid)),
	}
}

func (f *queryParityPG) tbl(name string) string {
	return pgx.Identifier{f.schema, name}.Sanitize()
}

func (f *queryParityPG) createCustomer(t *testing.T, email string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := f.pool.Exec(t.Context(),
		fmt.Sprintf("INSERT INTO %s (id, merchant_id) VALUES ($1, $2)", f.tbl("customers")),
		id, f.mid)
	require.NoError(t, err)
	if email != "" {
		_, err = f.pool.Exec(t.Context(),
			fmt.Sprintf("INSERT INTO %s (merchant_id, customer_id, email) VALUES ($1, $2, $3)", f.tbl("customer_contacts")),
			f.mid, id, email)
		require.NoError(t, err)
	}
	return id
}

func (f *queryParityPG) createProductAndPrice(t *testing.T, key, tierGroup string, entitlements []string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	prodID := uuid.New()
	priceID := uuid.New()
	var tg *string
	if tierGroup != "" {
		tg = &tierGroup
	}
	if entitlements == nil {
		entitlements = []string{}
	}
	_, err := f.pool.Exec(t.Context(),
		fmt.Sprintf("INSERT INTO %s (id, merchant_id, key, display_name, tier_group, tier_rank, archived, entitlements) VALUES ($1, $2, $3, $4, $5, 1, false, $6)", f.tbl("products")),
		prodID, f.mid, key, key, tg, entitlements)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(),
		fmt.Sprintf("INSERT INTO %s (id, merchant_id, product_id, key, revision, public_id, kind, amount, currency, billing_interval_months, archived, edits) VALUES ($1, $2, $3, $4, 1, $5, 'fixed', 10000000, 'USD', 1, false, 0)", f.tbl("prices")),
		priceID, f.mid, prodID, key+"-monthly", "prc_"+strings.ReplaceAll(priceID.String(), "-", "")[:16])
	require.NoError(t, err)
	return prodID, priceID
}

func TestListDueDunningSubscriptionsParity(t *testing.T) {
	f := newQueryParityPG(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	prodID, priceID := f.createProductAndPrice(t, "pro", "", nil)

	insertSub := func(status, policy, rail string, pspID uuid.UUID, periodEnd time.Time, railSubID *string) uuid.UUID {
		custID := f.createCustomer(t, "")
		subID := uuid.New()
		var endReason *string
		var endedAt *time.Time
		if status == "ended" {
			er := "user"
			endReason = &er
			endedAt = &periodEnd
		}
		_, err := f.pool.Exec(t.Context(),
			fmt.Sprintf(`INSERT INTO %s
				(id, merchant_id, customer_id, product_id, price_id, status, rail, psp_id, collection_policy, card_subscription,
				 current_period_starts_at, current_period_ends_at, end_reason, ended_at, rail_subscription_id)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, true, $10, $11, $12, $13, $14)`, f.tbl("subscriptions")),
			subID, f.mid, custID, prodID, priceID, status, rail, pspID, policy, periodEnd.Add(-30*24*time.Hour), periodEnd, endReason, endedAt, railSubID)
		require.NoError(t, err)
		return subID
	}

	invNum := int64(0)
	insertRenewalInvoice := func(subID, custID uuid.UUID, owner, collectionMethod, paymentStatus string, periodStart time.Time, nextAttempt *time.Time, wait *string, waitEnds *time.Time) {
		invNum++
		_, err := f.pool.Exec(t.Context(),
			fmt.Sprintf(`INSERT INTO %s
				(id, merchant_id, customer_id, subscription_id, origin, subscription_bill_kind, collection_owner,
				 status, number, finalized_at, payment_status, collection_method, currency, subtotal, total,
				 period_starts_at, period_ends_at, due_at,
				 dunning_declines, dunning_transient_declines, next_collection_attempt_at, dunning_wait, dunning_ends_at)
				VALUES ($1, $2, $3, $4, 'subscription', 'renewal', $5, 'open', $6, $9, $7, $8, 'USD', 10000000, 10000000,
				        $9, $10, $9, 1, 0, $11, $12, $13)`, f.tbl("invoices")),
			uuid.New(), f.mid, custID, subID, owner, invNum, paymentStatus, collectionMethod,
			periodStart, periodStart.Add(30*24*time.Hour), nextAttempt, wait, waitEnds)
		require.NoError(t, err)
	}

	custOf := func(subID uuid.UUID) uuid.UUID {
		var c uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(),
			fmt.Sprintf("SELECT customer_id FROM %s WHERE merchant_id = $1 AND id = $2", f.tbl("subscriptions")),
			f.mid, subID).Scan(&c))
		return c
	}

	// 1. Engine active sub overdue with NO renewal invoice -> DUE at periodEnd.
	dueNoInvPeriod := now.Add(-3 * time.Hour)
	subDueNoInv := insertSub("active", "engine", "stripe", f.pspStr, dueNoInvPeriod, nil)

	// 2. Engine active sub overdue, BUT open renewal invoice has future next_collection_attempt_at -> NOT DUE!
	subFutureRetry := insertSub("active", "engine", "stripe", f.pspStr, now.Add(-4*time.Hour), nil)
	futureAt := now.Add(2 * time.Hour)
	insertRenewalInvoice(subFutureRetry, custOf(subFutureRetry), "engine", "charge_automatically", "requires_payment_method", now.Add(-4*time.Hour), &futureAt, nil, nil)

	// 3. Engine past_due sub overdue, WITH dunning_wait='payment_method' whose dunning_ends_at > now -> NOT DUE!
	subFutureWait := insertSub("past_due", "engine", "stripe", f.pspStr, now.Add(-5*time.Hour), nil)
	waitPM := "payment_method"
	futureWait := now.Add(24 * time.Hour)
	insertRenewalInvoice(subFutureWait, custOf(subFutureWait), "engine", "charge_automatically", "requires_payment_method", now.Add(-5*time.Hour), nil, &waitPM, &futureWait)

	// 4. Engine past_due sub with dunning_wait='payment_method' whose dunning_ends_at <= now -> DUE at dunning_ends_at!
	dueWaitAt := now.Add(-1 * time.Hour)
	subDueWait := insertSub("past_due", "engine", "stripe", f.pspStr, now.Add(-10*time.Hour), nil)
	insertRenewalInvoice(subDueWait, custOf(subDueWait), "engine", "charge_automatically", "requires_payment_method", now.Add(-10*time.Hour), nil, &waitPM, &dueWaitAt)

	// 5. Engine past_due sub with next_collection_attempt_at <= now (requires_payment_method) -> DUE at next_collection_attempt_at!
	dueRetryAt := now.Add(-2 * time.Hour)
	subDueRetry := insertSub("past_due", "engine", "stripe", f.pspStr, now.Add(-8*time.Hour), nil)
	insertRenewalInvoice(subDueRetry, custOf(subDueRetry), "engine", "charge_automatically", "requires_payment_method", now.Add(-8*time.Hour), &dueRetryAt, nil, nil)

	// 6. Engine past_due sub with next_collection_attempt_at <= now BUT payment_status='processing' -> NOT DUE!
	subProcessing := insertSub("past_due", "engine", "stripe", f.pspStr, now.Add(-9*time.Hour), nil)
	procAt := now.Add(-30 * time.Minute)
	insertRenewalInvoice(subProcessing, custOf(subProcessing), "engine", "charge_automatically", "processing", now.Add(-9*time.Hour), &procAt, nil, nil)

	// 7. Engine active sub overdue WITH send_invoice open renewal invoice (no attempt, no wait) -> NOT DUE!
	subSendInv := insertSub("active", "engine", "stripe", f.pspStr, now.Add(-6*time.Hour), nil)
	insertRenewalInvoice(subSendInv, custOf(subSendInv), "engine", "send_invoice", "requires_payment_method", now.Add(-6*time.Hour), nil, nil, nil)

	// 8. Ended sub overdue -> NOT DUE!
	_ = insertSub("ended", "engine", "stripe", f.pspStr, now.Add(-24*time.Hour), nil)

	q := f.db.Gen(f.ctx)
	rows, err := q.ListDueDunningSubscriptions(f.ctx, gen.ListDueDunningSubscriptionsParams{
		MerchantID:    f.mid,
		Now:           now,
		Rails:         []string{"nmi", "stripe"},
		IncludeEngine: true,
		RowLimit:      100,
	})
	require.NoError(t, err)
	require.Len(t, rows, 3)

	// Ordered by due_at ASC: subDueNoInv (-3h), subDueRetry (-2h), subDueWait (-1h).
	require.Equal(t, subDueNoInv, rows[0].BillingSubscription.ID)
	require.True(t, rows[0].DueAt.Equal(dueNoInvPeriod))
	require.Equal(t, subDueRetry, rows[1].BillingSubscription.ID)
	require.True(t, rows[1].DueAt.Equal(dueRetryAt))
	require.Equal(t, subDueWait, rows[2].BillingSubscription.ID)
	require.True(t, rows[2].DueAt.Equal(dueWaitAt))

	// Verify keyset cursor pagination after row 0 returns rows 1 and 2.
	page2, err := q.ListDueDunningSubscriptions(f.ctx, gen.ListDueDunningSubscriptionsParams{
		MerchantID:    f.mid,
		Now:           now,
		Rails:         []string{"nmi", "stripe"},
		IncludeEngine: true,
		AfterDueAt:    &rows[0].DueAt,
		AfterID:       rows[0].BillingSubscription.ID,
		RowLimit:      100,
	})
	require.NoError(t, err)
	require.Len(t, page2, 2)
	require.Equal(t, subDueRetry, page2[0].BillingSubscription.ID)
	require.Equal(t, subDueWait, page2[1].BillingSubscription.ID)

	// Verify include_engine=false excludes all engine due rows.
	noEngine, err := q.ListDueDunningSubscriptions(f.ctx, gen.ListDueDunningSubscriptionsParams{
		MerchantID:    f.mid,
		Now:           now,
		Rails:         []string{"nmi", "stripe"},
		IncludeEngine: false,
		RowLimit:      100,
	})
	require.NoError(t, err)
	require.Empty(t, noEngine)
}

func TestConDuplicateSubscriptionsParity(t *testing.T) {
	f := newQueryParityPG(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	prodA, priceA := f.createProductAndPrice(t, "plan-a", "tier-1", []string{"ent:shared"})
	prodB, priceB := f.createProductAndPrice(t, "plan-b", "tier-1", []string{"ent:other"})
	prodC, priceC := f.createProductAndPrice(t, "plan-c", "tier-2", []string{"ent:shared"})
	prodD, priceD := f.createProductAndPrice(t, "plan-d", "tier-3", []string{"ent:unique"})

	insertProviderSub := func(custID, prodID, priceID uuid.UUID, tg string, startedAt time.Time, railSub string) uuid.UUID {
		subID := uuid.New()
		_, err := f.pool.Exec(t.Context(),
			fmt.Sprintf(`INSERT INTO %s
				(id, merchant_id, customer_id, product_id, price_id, tier_group, status, rail, psp_id, collection_policy, card_subscription,
				 rail_subscription_id, started_at, current_period_starts_at, current_period_ends_at)
				VALUES ($1, $2, $3, $4, $5, $6, 'active', 'nmi', $7, 'nmi_schedule', true, $8, $9, $9, $10)`, f.tbl("subscriptions")),
			subID, f.mid, custID, prodID, priceID, tg, f.pspNMI, railSub, startedAt, startedAt.Add(30*24*time.Hour))
		require.NoError(t, err)
		return subID
	}

	insertCharge := func(custID, subID uuid.UUID, occurredAt time.Time, txID string) {
		csID := uuid.New()
		_, err := f.pool.Exec(t.Context(),
			fmt.Sprintf(`INSERT INTO %s (id, merchant_id, customer_id, origin, status, payment_status, expires_at, currency, subtotal, discount_amount, tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total)
				VALUES ($1, $2, $3, 'merchant', 'open', 'requires_payment_method', $4, 'USD', 10000000, 0, 0, 0, 'none', 'none', 10000000)`, f.tbl("checkout_sessions")),
			csID, f.mid, custID, occurredAt.Add(time.Hour))
		require.NoError(t, err)
		_, err = f.pool.Exec(t.Context(),
			fmt.Sprintf(`INSERT INTO %s (id, merchant_id, customer_id, subscription_id, checkout_session_id, channel, rail, psp_id, transaction_id, amount, currency, occurred_at)
				VALUES ($1, $2, $3, $4, $5, 'rail', 'nmi', $6, $7, 10000000, 'USD', $8)`, f.tbl("payments")),
			uuid.New(), f.mid, custID, subID, csID, f.pspNMI, txID, occurredAt)
		require.NoError(t, err)
	}

	// Case 1: Same customer, two products overlapping via shared entitlement (prodA + prodC).
	custSame := f.createCustomer(t, "same@example.com")
	subSame1 := insertProviderSub(custSame, prodA, priceA, "tier-1", now.Add(-10*24*time.Hour), "sub-same-1")
	subSame2 := insertProviderSub(custSame, prodC, priceC, "tier-2", now.Add(-5*24*time.Hour), "sub-same-2")
	insertCharge(custSame, subSame1, now.Add(-9*24*time.Hour), "tx-old")
	latestCharge := now.Add(-2 * 24 * time.Hour)
	insertCharge(custSame, subSame1, latestCharge, "tx-new")
	// Unrelated product on same customer should NOT be returned.
	_ = insertProviderSub(custSame, prodD, priceD, "tier-3", now.Add(-4*24*time.Hour), "sub-unrelated")

	// Case 2: Two distinct customers sharing case-insensitive email, overlapping via tier_group (prodA + prodB).
	custEmail1 := f.createCustomer(t, "Alice@Example.com")
	custEmail2 := f.createCustomer(t, "alice@example.com")
	subEmail1 := insertProviderSub(custEmail1, prodA, priceA, "tier-1", now.Add(-8*24*time.Hour), "sub-email-1")
	subEmail2 := insertProviderSub(custEmail2, prodB, priceB, "tier-1", now.Add(-3*24*time.Hour), "sub-email-2")

	// Case 3: Two distinct customers with NO email on the same product -> NOT duplicates!
	custNoEmail1 := f.createCustomer(t, "")
	custNoEmail2 := f.createCustomer(t, "")
	_ = insertProviderSub(custNoEmail1, prodA, priceA, "tier-1", now.Add(-7*24*time.Hour), "sub-noemail-1")
	_ = insertProviderSub(custNoEmail2, prodA, priceA, "tier-1", now.Add(-6*24*time.Hour), "sub-noemail-2")

	q := f.db.Gen(f.ctx)
	all, err := q.ConDuplicateSubscriptions(f.ctx, gen.ConDuplicateSubscriptionsParams{
		MerchantID: f.mid,
		RowLimit:   100,
	})
	require.NoError(t, err)
	require.Len(t, all, 4)
	require.Equal(t, []uuid.UUID{subSame1, subEmail1, subSame2, subEmail2}, []uuid.UUID{all[0].ID, all[1].ID, all[2].ID, all[3].ID})
	require.True(t, all[0].LastChargeAt.Equal(latestCharge), "last_charge_at must equal max(occurred_at)")
	require.True(t, all[2].LastChargeAt.Equal(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)), "uncharged sub must return zero instant")

	// Customer-scoped query for custEmail1 must find both custEmail1 and custEmail2 via shared email.
	scoped, err := q.ConDuplicateSubscriptions(f.ctx, gen.ConDuplicateSubscriptionsParams{
		MerchantID: f.mid,
		CustomerID: &custEmail1,
		RowLimit:   100,
	})
	require.NoError(t, err)
	require.Len(t, scoped, 2)
	require.Equal(t, []uuid.UUID{subEmail1, subEmail2}, []uuid.UUID{scoped[0].ID, scoped[1].ID})
}

func TestListPSPAwaitingAndPruneAndAccessAndProfileAndSchedulesParity(t *testing.T) {
	f := newQueryParityPG(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	prodID, priceID := f.createProductAndPrice(t, "basic", "", nil)
	custID := f.createCustomer(t, "cust@example.com")

	// --- ListPSPAwaiting ---
	// Mark NMI PSP stale.
	_, err := f.pool.Exec(t.Context(),
		fmt.Sprintf("INSERT INTO %s (merchant_id, psp_id, stale_since) VALUES ($1, $2, $3)", f.tbl("psp_sync_state")),
		f.mid, f.pspNMI, now.Add(-time.Hour))
	require.NoError(t, err)

	subUnv := uuid.New()
	_, err = f.pool.Exec(t.Context(),
		fmt.Sprintf(`INSERT INTO %s (id, merchant_id, customer_id, product_id, price_id, status, rail, psp_id, collection_policy, card_subscription, rail_subscription_id)
			VALUES ($1, $2, $3, $4, $5, 'active', 'nmi', $6, 'nmi_schedule', true, 'rail-unv')`, f.tbl("subscriptions")),
		subUnv, f.mid, custID, prodID, priceID, f.pspNMI)
	require.NoError(t, err)

	subStaleActive := uuid.New()
	_, err = f.pool.Exec(t.Context(),
		fmt.Sprintf(`INSERT INTO %s (id, merchant_id, customer_id, product_id, price_id, status, rail, psp_id, collection_policy, card_subscription, rail_subscription_id, started_at, provider_read_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, 'active', 'nmi', $6, 'nmi_schedule', true, 'rail-stale', $8, $7, $8, $9)`, f.tbl("subscriptions")),
		subStaleActive, f.mid, custID, prodID, priceID, f.pspNMI, now.Add(-2*time.Hour), now.Add(-31*24*time.Hour), now.Add(-time.Hour))
	require.NoError(t, err)

	// Insert primary subscription_items and mrr_movement_lines entries (newer supersedes older).
	for _, subID := range []uuid.UUID{subUnv, subStaleActive} {
		_, err = f.pool.Exec(t.Context(),
			fmt.Sprintf(`INSERT INTO %s (id, merchant_id, subscription_id, customer_id, position, is_primary, product_id, price_id)
				VALUES ($1, $2, $1, $3, 0, true, $4, $5)`, f.tbl("subscription_items")),
			subID, f.mid, custID, prodID, priceID)
		require.NoError(t, err)
	}
	for idx, entry := range []struct {
		subID uuid.UUID
		at    time.Time
		mrr   int64
	}{
		{subUnv, now.Add(-2 * time.Hour), 5_000_000},
		{subUnv, now.Add(-1 * time.Hour), 10_000_000},
		{subStaleActive, now.Add(-1 * time.Hour), 20_000_000},
	} {
		_, err = f.pool.Exec(t.Context(),
			fmt.Sprintf(`INSERT INTO %s (merchant_id, id, subscription_id, subscription_item_id, customer_id, psp_id, currency, product_id, price_id, occurred_at, mrr_before, mrr_after, delta, subscriber_delta, cause, scheduled, stated_at, seq)
				VALUES ($1, $2, $3, $3, $4, $5, 'USD', $6, $7, $8, 0, $9, $9, 1, 'subscribed', false, $8, $10)`, f.tbl("mrr_movement_lines")),
			f.mid, uuid.Must(uuid.NewV7()), entry.subID, custID, f.pspNMI, prodID, priceID, entry.at, entry.mrr, idx+1)
		require.NoError(t, err)
	}

	q := f.db.Gen(f.ctx)
	awaiting, err := q.ListPSPAwaiting(f.ctx, gen.ListPSPAwaitingParams{MerchantID: f.mid, Now: now})
	require.NoError(t, err)
	require.Len(t, awaiting, 1)
	require.Equal(t, f.pspNMI, awaiting[0].PspID)
	require.Equal(t, "USD", awaiting[0].Currency)
	require.Equal(t, int64(2), awaiting[0].Subscriptions)
	require.Equal(t, int64(30_000_000), awaiting[0].Mrr)

	// --- ListUnresolvedScheduleSubscriptions ---
	// Both subUnv and subStaleActive have terms_source IS NULL on NMI.
	firstPage, err := q.ListUnresolvedScheduleSubscriptions(f.ctx, gen.ListUnresolvedScheduleSubscriptionsParams{
		MerchantID: f.mid, PspID: f.pspNMI, AfterID: uuid.Nil, RowLimit: 1,
	})
	require.NoError(t, err)
	require.Len(t, firstPage, 1)
	secondPage, err := q.ListUnresolvedScheduleSubscriptions(f.ctx, gen.ListUnresolvedScheduleSubscriptionsParams{
		MerchantID: f.mid, PspID: f.pspNMI, AfterID: firstPage[0].SubscriptionID, RowLimit: 10,
	})
	require.NoError(t, err)
	require.Len(t, secondPage, 1)
	require.NotEqual(t, firstPage[0].SubscriptionID, secondPage[0].SubscriptionID)
	require.True(t, firstPage[0].SubscriptionID.String() < secondPage[0].SubscriptionID.String())

	// --- ListExcessPaymentsForPSP & ListUngrantedGrantablePayments ---
	insertPurchasePayment := func(txID string) uuid.UUID {
		csID := uuid.New()
		_, err := f.pool.Exec(t.Context(),
			fmt.Sprintf(`INSERT INTO %s (id, merchant_id, customer_id, origin, status, payment_status, expires_at, currency, subtotal, discount_amount, tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total)
				VALUES ($1, $2, $3, 'merchant', 'open', 'requires_payment_method', $4, 'USD', 5000000, 0, 0, 0, 'none', 'none', 5000000)`, f.tbl("checkout_sessions")),
			csID, f.mid, custID, now)
		require.NoError(t, err)
		payID := uuid.New()
		_, err = f.pool.Exec(t.Context(),
			fmt.Sprintf(`INSERT INTO %s (id, merchant_id, customer_id, checkout_session_id, channel, rail, psp_id, transaction_id, amount, currency, occurred_at, created_at)
				VALUES ($1, $2, $3, $4, 'rail', 'nmi', $5, $6, 5000000, 'USD', $7, $7)`, f.tbl("payments")),
			payID, f.mid, custID, csID, f.pspNMI, txID, now.Add(-time.Hour))
		require.NoError(t, err)
		return payID
	}
	payKept := insertPurchasePayment("tx-kept")
	payExcessByPayID := insertPurchasePayment("tx-excess-1")
	payExcessBySourceID := insertPurchasePayment("tx-excess-2")

	excess, err := q.ListExcessPaymentsForPSP(f.ctx, gen.ListExcessPaymentsForPSPParams{
		MerchantID: f.mid, PspID: f.pspNMI, PresentTxns: []string{"tx-kept"}, ReadFrom: now,
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{payExcessByPayID, payExcessBySourceID}, excess)

	emptyGuard, err := q.ListExcessPaymentsForPSP(f.ctx, gen.ListExcessPaymentsForPSPParams{
		MerchantID: f.mid, PspID: f.pspNMI, PresentTxns: []string{}, ReadFrom: now,
	})
	require.NoError(t, err)
	require.Empty(t, emptyGuard)

	// Grant payExcessByPayID via payment_id and payExcessBySourceID via source_id only (payment_id NULL).
	_, err = f.pool.Exec(t.Context(),
		fmt.Sprintf(`INSERT INTO %s (id, merchant_id, customer_id, product_id, source_type, source_id, payment_id, starts_at)
			VALUES ($1, $2, $3, $4, 'purchase', 'src-payid', $5, $6)`, f.tbl("product_access")),
		uuid.New(), f.mid, custID, prodID, payExcessByPayID, now)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(),
		fmt.Sprintf(`INSERT INTO %s (id, merchant_id, customer_id, product_id, source_type, source_id, grant_reason, actor, starts_at)
			VALUES ($1, $2, $3, $4, 'grant', $5, 'staff', 'operator', $6)`, f.tbl("product_access")),
		uuid.New(), f.mid, custID, prodID, payExcessBySourceID.String(), now)
	require.NoError(t, err)

	ungranted, err := q.ListUngrantedGrantablePayments(f.ctx, gen.ListUngrantedGrantablePaymentsParams{
		MerchantID: f.mid, RowLimit: 100,
	})
	require.NoError(t, err)
	require.Len(t, ungranted, 1)
	require.Equal(t, payKept, ungranted[0].ID)

	// --- GetDashboardProfile has_usage parity (neither -> reopened usage only -> true) ---
	prof0, err := q.GetDashboardProfile(f.ctx, f.mid)
	require.NoError(t, err)
	require.False(t, prof0.HasUsage)

	_, err = f.pool.Exec(t.Context(),
		fmt.Sprintf(`INSERT INTO %s
			(id, merchant_id, customer_id, origin, status, number, finalized_at, payment_status, collection_method, currency, subtotal, total,
			 amount_paid, tax, billing_contacts, period_starts_at, period_ends_at, due_at,
			 dunning_declines, dunning_transient_declines, reopens_payment_id)
			VALUES ($1, $2, $3, 'usage', 'open', 1, $5, 'requires_payment_method', 'send_invoice', 'USD', 5000000, 5000000,
			        0, '{}'::jsonb, '[]'::jsonb, $4, $5, $5, 0, 0, $6)`, f.tbl("invoices")),
		uuid.New(), f.mid, custID, now.Add(-24*time.Hour), now, payKept)
	require.NoError(t, err)

	prof1, err := q.GetDashboardProfile(f.ctx, f.mid)
	require.NoError(t, err)
	require.True(t, prof1.HasUsage, "reopened usage invoice alone must still set has_usage=true")
}
