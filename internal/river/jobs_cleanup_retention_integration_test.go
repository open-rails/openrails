//go:build integration

package riverjobs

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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/retention"
)

func TestCleanupExpiredDataWorkerRetentionSweeps(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	}
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN and OPENRAILS_E2E_DSN are not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "cleanup_ret_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	pspID := uuid.New()
	discID := uuid.New()
	discID2 := uuid.New()
	discID3 := uuid.New()
	discID4 := uuid.New()
	discID5 := uuid.New()

	tbl := func(name string) string {
		return pgx.Identifier{schema, name}.Sanitize()
	}

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("merchants")+` (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid.UUID(), "ret-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("psps")+` (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'gw-1')`,
		mid.UUID(), pspID)
	require.NoError(t, err)

	for i, id := range []uuid.UUID{discID, discID2, discID3, discID4, discID5} {
		_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("discounts")+` (merchant_id, id, name, kind, percent_bps, duration) VALUES ($1, $2, $3, 'percent', 1000, 'once')`,
			mid.UUID(), id, fmt.Sprintf("Promo %d", i))
		require.NoError(t, err)
	}

	// 1. Outbox intents (Owner decision 2026-12-11: 90-day retention): finished
	// operational types older than 90d are pruned; operational types <90d and
	// permanent financial/mandate/suppression-guard types stay.
	require.Equal(t, 90*retention.Day, retention.ProviderWrites)
	require.Equal(t, 90*retention.Day, retention.AbandonedCheckouts)
	oldActionAt := now.Add(-retention.ProviderWrites - 24*time.Hour)
	recentActionAt := now.Add(-retention.ProviderWrites + 24*time.Hour)
	freshActionAt := now.Add(-10 * 24 * time.Hour)

	insertAction := func(intentType, rail string, psp *uuid.UUID, updatedAt time.Time) uuid.UUID {
		t.Helper()
		id := uuid.New()
		_, ierr := rawPool.Exec(ctx, `INSERT INTO `+tbl("actions")+`
			(id, merchant_id, rail, psp_id, intent_type, idempotency_key, status, next_attempt_at, origin, executed_at, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'succeeded', $7, 'system', $7, $7, $7)`,
			id, mid.UUID(), rail, psp, intentType, intentType+":"+id.String(), updatedAt)
		require.NoError(t, ierr)
		return id
	}

	prunedActions := []uuid.UUID{
		insertAction("provider_cancel", "nmi", &pspID, oldActionAt),
		insertAction("price_migration_release", "nmi", &pspID, oldActionAt),
		insertAction("nmi_vault_discard", "nmi", &pspID, oldActionAt),
	}
	keptActions := []uuid.UUID{
		insertAction("provider_cancel", "nmi", &pspID, recentActionAt),
		insertAction("provider_cancel", "nmi", &pspID, freshActionAt),
		insertAction("price_migration_push", "nmi", &pspID, oldActionAt),
		insertAction("nmi_recurring_confirmation", "nmi", &pspID, oldActionAt),
		insertAction("stripe_subscription_item", "nmi", &pspID, oldActionAt),
		insertAction("refund", "nmi", &pspID, oldActionAt),
	}

	// 2. payment_collections (abandoned interactive pages) and checkout_sessions
	// (Owner decision 2026-12-11: abandoned unpaid checkout sessions tightened to 90 days):
	// old expired unpaid stripe_checkout collections pruned (invoice.collection_id nulled);
	// fresh expired, waiting (requires_action), failed_terminal, and succeeded collections stay.
	// Abandoned unpaid checkout sessions >90d with no collection, action, or payment_attempt
	// are pruned, while <90d stay and >90d sessions referenced by a permanent action/payment_attempt stay.
	oldCollAt := now.Add(-retention.AbandonedCollections - 24*time.Hour)
	freshCollAt := now.Add(-10 * 24 * time.Hour)
	oldCheckoutAt := now.Add(-retention.AbandonedCheckouts - 24*time.Hour)
	recentCheckoutAt := now.Add(-retention.AbandonedCheckouts + 24*time.Hour)
	veryOldAt := now.Add(-800 * 24 * time.Hour)

	stripePSPID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("psps")+` (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'stripe-ret', 'stripe', 'test', 'acct_ret1')`,
		stripePSPID, mid.UUID())
	require.NoError(t, err)

	invID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("invoices")+`
		(merchant_id, id, customer_id, origin, status, payment_status, currency, subtotal, discount_amount, shipping_amount, shipping_provider,
		 tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total, number, finalized_at, collection_method)
		VALUES ($1, $2, $3, 'merchant', 'open', 'requires_payment_method', 'USD', 1000000, 0, 0, 'none', 0, 0, 'none', 'none', 1000000, 1, $4, 'send_invoice')`,
		mid.UUID(), invID, custID, oldCollAt)
	require.NoError(t, err)

	insertHostedCollection := func(status string, expiresAt time.Time, txID *string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		var execAt *time.Time
		if status == "succeeded" {
			execAt = &expiresAt
		}
		_, ierr := rawPool.Exec(ctx, `INSERT INTO `+tbl("payment_collections")+`
			(id, merchant_id, rail, collection_type, psp_id, customer_id, invoice_id, amount, currency, transaction_id, status, bound_at, expires_at, executed_at, created_at, updated_at)
			VALUES ($1, $2, 'stripe', 'stripe_checkout', $3, $4, $5, 1000000, 'USD', $6, $7, $8, $8, $9, $8, $8)`,
			id, mid.UUID(), stripePSPID, custID, invID, txID, status, expiresAt, execAt)
		require.NoError(t, ierr)
		return id
	}

	prunedHostedExpired := insertHostedCollection("expired", oldCollAt, nil)
	_, err = rawPool.Exec(ctx, `UPDATE `+tbl("invoices")+` SET collection_id = $3 WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), invID, prunedHostedExpired)
	require.NoError(t, err)

	txStr := "tx-settled-1"
	keptHostedFresh := insertHostedCollection("expired", freshCollAt, nil)
	keptHostedWaiting := insertHostedCollection("requires_action", oldCollAt, nil)
	keptHostedSucceeded := insertHostedCollection("succeeded", oldCollAt, &txStr)

	// Abandoned unpaid checkout sessions without any collection, action, or attempt:
	// >90d is pruned; <90d is kept.
	prunedCheckoutID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("checkout_sessions")+`
		(merchant_id, id, customer_id, origin, status, currency, subtotal, discount_amount, tax_amount, tax_inclusive_amount,
		 tax_provider, tax_exempt, total, payment_status, expires_at, expired_at, created_at, updated_at)
		VALUES ($1, $2, $3, 'customer', 'expired', 'USD', 1000000, 0, 0, 0, 'none', 'none', 1000000, 'requires_payment_method', $4, $4, $4, $4)`,
		mid.UUID(), prunedCheckoutID, custID, oldCheckoutAt)
	require.NoError(t, err)

	keptRecentCheckoutID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("checkout_sessions")+`
		(merchant_id, id, customer_id, origin, status, currency, subtotal, discount_amount, tax_amount, tax_inclusive_amount,
		 tax_provider, tax_exempt, total, payment_status, expires_at, expired_at, created_at, updated_at)
		VALUES ($1, $2, $3, 'customer', 'expired', 'USD', 1000000, 0, 0, 0, 'none', 'none', 1000000, 'requires_payment_method', $4, $4, $4, $4)`,
		mid.UUID(), keptRecentCheckoutID, custID, recentCheckoutAt)
	require.NoError(t, err)

	// Expired checkout session (>90d) with a declined direct card_sale action and a permanent payment_attempt.
	attemptedCheckoutID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("checkout_sessions")+`
		(merchant_id, id, customer_id, origin, status, currency, subtotal, discount_amount, tax_amount, tax_inclusive_amount,
		 tax_provider, tax_exempt, total, payment_status, expires_at, expired_at, created_at, updated_at)
		VALUES ($1, $2, $3, 'customer', 'expired', 'USD', 1000000, 0, 0, 0, 'none', 'none', 1000000, 'requires_payment_method', $4, $4, $4, $4)`,
		mid.UUID(), attemptedCheckoutID, custID, oldCheckoutAt)
	require.NoError(t, err)

	keptCheckoutCardAction := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("actions")+`
		(id, merchant_id, rail, intent_type, psp_id, customer_id, checkout_session_id, amount, currency, idempotency_key, status, next_attempt_at, origin, collection_bound_at, created_at, updated_at)
		VALUES ($1, $2, 'nmi', 'card_sale', $3, $4, $5, 1000000, 'USD', 'ret-card-sale-1', 'failed_terminal', $6, 'user', $6, $6, $6)`,
		keptCheckoutCardAction, mid.UUID(), pspID, custID, attemptedCheckoutID, oldCheckoutAt)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `UPDATE `+tbl("checkout_sessions")+` SET collection_action_id = $3 WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), attemptedCheckoutID, keptCheckoutCardAction)
	require.NoError(t, err)

	attemptID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("payment_attempts")+`
		(id, merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
		 amount, currency, attempted_at, step, checkout_session_id, outcome, decline_cause, reason, action)
		VALUES ($1, $2, $3, $4, 'nmi', 'initial', 'engine', 'new', 'openrails', 'response',
		        1000000, 'USD', $5, 'sale', $6, 'declined', 'issuer', 'insufficient_funds', 'retry')`,
		attemptID, mid.UUID(), custID, pspID, oldCheckoutAt, attemptedCheckoutID)
	require.NoError(t, err)

	// 2b. Permanent tables (Owner decision 2026-12-11): payment_attempts and
	// subscription_changes older than 761 days are NEVER pruned.
	prodID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("products")+` (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid.UUID())
	require.NoError(t, err)
	priceID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("prices")+` (id, merchant_id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits) VALUES ($1, $2, $3, 'pro-monthly', 'price_ret_pro', 'fixed', 1000000, 'USD', 1, false, 1, 0)`,
		priceID, mid.UUID(), prodID)
	require.NoError(t, err)
	subID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+` (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'active', 'engine', true, $7, $7, $8)`,
		subID, mid.UUID(), custID, prodID, priceID, pspID, veryOldAt, now.Add(30*24*time.Hour))
	require.NoError(t, err)

	oldAttemptID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("payment_attempts")+`
		(id, merchant_id, customer_id, subscription_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
		 amount, currency, attempted_at, renewal_due_at, step, outcome, decline_cause, reason, action)
		VALUES ($1, $2, $3, $4, $5, 'nmi', 'rebill', 'engine', 'saved', 'openrails', 'response',
		        1000000, 'USD', $6, $6, 'sale', 'declined', 'issuer', 'insufficient_funds', 'retry')`,
		oldAttemptID, mid.UUID(), custID, subID, pspID, veryOldAt)
	require.NoError(t, err)

	oldSubChangeCardID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscription_changes")+` (id, merchant_id, subscription_id, kind, occurred_at) VALUES ($1, $2, $3, 'card_selection', $4)`,
		oldSubChangeCardID, mid.UUID(), subID, veryOldAt)
	require.NoError(t, err)
	oldSubChangeStatusID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscription_changes")+` (id, merchant_id, subscription_id, kind, occurred_at, to_status) VALUES ($1, $2, $3, 'status', $4, 'active')`,
		oldSubChangeStatusID, mid.UUID(), subID, veryOldAt)
	require.NoError(t, err)

	// Open checkout session for testing that reserved active customer_discounts are not expired mid-checkout.
	openCheckoutID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("checkout_sessions")+`
		(merchant_id, id, customer_id, origin, status, currency, subtotal, discount_amount, tax_amount, tax_inclusive_amount,
		 tax_provider, tax_exempt, total, payment_status, expires_at, created_at, updated_at)
		VALUES ($1, $2, $3, 'customer', 'open', 'USD', 1000000, 0, 0, 0, 'none', 'none', 1000000, 'requires_payment_method', $4, $5, $5)`,
		mid.UUID(), openCheckoutID, custID, now.Add(time.Hour), now.Add(-time.Hour))
	require.NoError(t, err)

	// 3. usage_rating_failures: resolved rows older than 90d pruned; unresolved and fresh resolved stay.
	oldFailAt := now.Add(-retention.UsageRatingFailures - 24*time.Hour)
	freshFailAt := now.Add(-10 * 24 * time.Hour)
	prunedFailID := uuid.New()
	keptFailUnresolvedID := uuid.New()
	keptFailFreshID := uuid.New()

	for _, tc := range []struct {
		id         uuid.UUID
		resolvedAt *time.Time
	}{
		{prunedFailID, &oldFailAt},
		{keptFailUnresolvedID, nil},
		{keptFailFreshID, &freshFailAt},
	} {
		_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("usage_rating_failures")+`
			(merchant_id, event_id, event_type, customer_key, occurred_at, code, reason, first_failed_at, last_failed_at, resolved_at)
			VALUES ($1, $2, 'api.call', 'cust-1', $3, 'invalid_param', 'bad', $3, $3, $4)`,
			mid.UUID(), tc.id, oldFailAt, tc.resolvedAt)
		require.NoError(t, err)
	}

	// 4. usage_backfill_jobs: completed/failed older than 90d (including failed with NULL completed_at) pruned;
	// running/queued/fresh stay.
	oldJobAt := now.Add(-retention.UsageBackfillJobs - 24*time.Hour)
	freshJobAt := now.Add(-10 * 24 * time.Hour)
	prunedJobCompleted := uuid.New()
	prunedJobFailed := uuid.New()
	prunedJobFailedNullCompleted := uuid.New()
	keptJobRunning := uuid.New()
	keptJobFresh := uuid.New()

	for _, tc := range []struct {
		id          uuid.UUID
		status      string
		completedAt *time.Time
	}{
		{prunedJobCompleted, "completed", &oldJobAt},
		{prunedJobFailed, "failed", &oldJobAt},
		{prunedJobFailedNullCompleted, "failed", nil},
		{keptJobRunning, "running", nil},
		{keptJobFresh, "completed", &freshJobAt},
	} {
		_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("usage_backfill_jobs")+`
			(merchant_id, id, reason, status, total_events, created_at, completed_at)
			VALUES ($1, $2, 'backfill', $3, 1, $4, $5)`,
			mid.UUID(), tc.id, tc.status, oldJobAt, tc.completedAt)
		require.NoError(t, err)
	}

	// 5. customer_discounts: past-due unreserved active expires; past-due active reserved by an open checkout stays active;
	// old expired/revoked pruned; redeemed, active non-expired, and freshly expired/revoked stay.
	oldDiscAt := now.Add(-retention.CustomerDiscounts - 24*time.Hour)
	freshDiscAt := now.Add(-10 * 24 * time.Hour)
	pastDueExp := now.Add(-1 * time.Hour)
	futureExp := now.Add(24 * time.Hour)

	cdToExpire := uuid.New()
	cdActiveReservedPastDue := uuid.New()
	cdActiveFuture := uuid.New()
	cdPrunedExpired := uuid.New()
	cdPrunedRevoked := uuid.New()
	cdKeptFreshExpired := uuid.New()
	cdKeptRedeemed := uuid.New()

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customer_discounts")+`
		(merchant_id, id, customer_id, discount_id, status, source, expires_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'active', 'staff', $5, $6, $6)`,
		mid.UUID(), cdToExpire, custID, discID, pastDueExp, oldDiscAt)
	require.NoError(t, err)

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customer_discounts")+`
		(merchant_id, id, customer_id, discount_id, status, source, checkout_session_id, expires_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'active', 'staff', $5, $6, $7, $7)`,
		mid.UUID(), cdActiveReservedPastDue, custID, discID5, openCheckoutID, pastDueExp, oldDiscAt)
	require.NoError(t, err)

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customer_discounts")+`
		(merchant_id, id, customer_id, discount_id, status, source, expires_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'active', 'staff', $5, $6, $6)`,
		mid.UUID(), cdActiveFuture, custID, discID2, futureExp, oldDiscAt)
	require.NoError(t, err)

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customer_discounts")+`
		(merchant_id, id, customer_id, discount_id, status, source, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'expired', 'staff', $5, $5)`,
		mid.UUID(), cdPrunedExpired, custID, discID, oldDiscAt)
	require.NoError(t, err)

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customer_discounts")+`
		(merchant_id, id, customer_id, discount_id, status, source, revoked_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'revoked', 'staff', $5, $5, $5)`,
		mid.UUID(), cdPrunedRevoked, custID, discID2, oldDiscAt)
	require.NoError(t, err)

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customer_discounts")+`
		(merchant_id, id, customer_id, discount_id, status, source, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'expired', 'staff', $5, $5)`,
		mid.UUID(), cdKeptFreshExpired, custID, discID3, freshDiscAt)
	require.NoError(t, err)

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customer_discounts")+`
		(merchant_id, id, customer_id, discount_id, status, source, invoice_id, redeemed_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'redeemed', 'staff', $5, $6, $6, $6)`,
		mid.UUID(), cdKeptRedeemed, custID, discID4, invID, oldDiscAt)
	require.NoError(t, err)

	// 6. import_records: raw JSONB facts/data on settled non-subscription records
	// older than 180d are scrubbed while provenance columns stay intact; fresh
	// settled rows, unsettled rows, and subscription rows (including data->>'plan')
	// keep their facts/data untouched.
	oldImpAt := now.Add(-retention.ImportRecordPayloads - 24*time.Hour)
	freshImpAt := now.Add(-30 * 24 * time.Hour)
	impID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("imports")+`
		(merchant_id, id, kind, status, as_of, imported, updated, skipped, blocked, created_at, updated_at)
		VALUES ($1, $2, 'book', 'landed', $3, 1, 0, 0, 0, $3, $3)`,
		mid.UUID(), impID, oldImpAt)
	require.NoError(t, err)

	insertImportRecord := func(kind, state, sourceID string, customerID, objectID *uuid.UUID, reason *string, facts, data string, updatedAt time.Time) uuid.UUID {
		t.Helper()
		id := uuid.New()
		_, ierr := rawPool.Exec(ctx, `INSERT INTO `+tbl("import_records")+`
			(merchant_id, id, import_id, kind, source_id, psp_id, customer_id, object_id, state, reason, facts, data, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::jsonb, $12::jsonb, $13, $13)`,
			mid.UUID(), id, impID, kind, sourceID, pspID, customerID, objectID, state, reason, facts, data, updatedAt)
		require.NoError(t, ierr)
		return id
	}

	objCust := uuid.New()
	objGrant := uuid.New()
	objTxn := uuid.New()
	objPM := uuid.New()
	objPurch := uuid.New()
	objFreshCust := uuid.New()
	objSubLanded := uuid.New()
	objSubRead := uuid.New()
	conflictReason := "two candidates"

	scrubbedCustID := insertImportRecord("customer", "landed", "src:cust:old", &custID, &objCust, nil, `{"email":["a@example.com"]}`, `{"cards":[{"method_ref":"pm_1"}]}`, oldImpAt)
	scrubbedGrantID := insertImportRecord("grant", "ended", "src:grant:old", &custID, &objGrant, nil, `{"customer_ref":"c1"}`, `{"raw":"grant-blob"}`, oldImpAt)
	scrubbedTxnID := insertImportRecord("transaction", "landed", "src:txn:old", &custID, &objTxn, nil, `{"order_id":["o1"]}`, `{"decimal":"9.99"}`, oldImpAt)
	scrubbedPMID := insertImportRecord("payment_method", "landed", "src:pm:old", &custID, &objPM, nil, `{"billing_id":["b1"]}`, `{"raw":"pm-blob"}`, oldImpAt)
	scrubbedPurchID := insertImportRecord("purchase", "landed", "src:purch:old", &custID, &objPurch, nil, `{"order_id":["o2"]}`, `{"raw":"purch-blob"}`, oldImpAt)

	keptFreshCustID := insertImportRecord("customer", "landed", "src:cust:fresh", &custID, &objFreshCust, nil, `{"email":["fresh@example.com"]}`, `{"cards":[]}`, freshImpAt)
	keptUnmatchedID := insertImportRecord("customer", "unmatched", "src:cust:unmatched", nil, nil, nil, `{"email":["u@example.com"]}`, `{"raw":"keep"}`, oldImpAt)
	keptLinkedID := insertImportRecord("customer", "linked", "src:cust:linked", &custID, nil, nil, `{"email":["l@example.com"]}`, `{"raw":"keep"}`, oldImpAt)
	keptConflictID := insertImportRecord("transaction", "conflict", "src:txn:conflict", nil, nil, &conflictReason, `{"email":["c@example.com"]}`, `{"raw":"keep"}`, oldImpAt)
	keptSubLandedID := insertImportRecord("subscription", "landed", "src:sub:landed", &custID, &objSubLanded, nil, `{"email":["s@example.com"]}`, `{"plan":"plan_pro"}`, oldImpAt)
	keptSubReadID := insertImportRecord("subscription", "read", "src:sub:read", &custID, &objSubRead, nil, `{"email":["s2@example.com"]}`, `{"plan":"plan_vip"}`, oldImpAt)

	// Run cleanup worker!
	w := CleanupExpiredDataWorker{
		DB:     database,
		Clock:  clockwork.NewFakeClockAt(now),
		Config: DefaultCleanupConfig(),
		Log:    logger,
	}
	next, err := w.sweep(ctx, nil)
	require.NoError(t, err)
	require.Nil(t, next)

	existsByID := func(table, idCol string, id uuid.UUID) bool {
		t.Helper()
		var n int
		require.NoError(t, rawPool.QueryRow(ctx,
			"SELECT count(*) FROM "+tbl(table)+" WHERE merchant_id = $1 AND "+idCol+" = $2",
			mid.UUID(), id).Scan(&n))
		return n == 1
	}

	// Verify 1: actions
	for _, id := range prunedActions {
		require.False(t, existsByID("actions", "id", id), "stateless operational action %s should be pruned", id)
	}
	for _, id := range keptActions {
		require.True(t, existsByID("actions", "id", id), "permanent/fresh action %s should be kept", id)
	}

	// Verify 2: payment_collections (abandoned interactive) and checkout_session with retained card_sale action / payment_attempt
	require.False(t, existsByID("payment_collections", "id", prunedHostedExpired))
	require.True(t, existsByID("payment_collections", "id", keptHostedFresh))
	require.True(t, existsByID("payment_collections", "id", keptHostedWaiting))
	require.True(t, existsByID("payment_collections", "id", keptHostedSucceeded))
	require.True(t, existsByID("actions", "id", keptCheckoutCardAction), "direct card_sale action is permanent")

	var invCollID *uuid.UUID
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT collection_id FROM `+tbl("invoices")+` WHERE merchant_id = $1 AND id = $2`, mid.UUID(), invID).Scan(&invCollID))
	require.Nil(t, invCollID, "invoice collection_id must be nulled via ON DELETE SET NULL when expired interactive collection is pruned")

	var csCollActionID *uuid.UUID
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT collection_action_id FROM `+tbl("checkout_sessions")+` WHERE merchant_id = $1 AND id = $2`, mid.UUID(), attemptedCheckoutID).Scan(&csCollActionID))
	require.NotNil(t, csCollActionID)
	require.Equal(t, keptCheckoutCardAction, *csCollActionID)
	require.False(t, existsByID("checkout_sessions", "id", prunedCheckoutID), "abandoned unpaid checkout_session older than 90d must be pruned")
	require.True(t, existsByID("checkout_sessions", "id", keptRecentCheckoutID), "abandoned unpaid checkout_session younger than 90d must be kept")
	require.True(t, existsByID("checkout_sessions", "id", attemptedCheckoutID), "expired checkout_session referenced by permanent action/payment_attempt must not be deleted or cause FK failure")

	// Verify 2b: payment_attempts and subscription_changes are permanent (never pruned)
	require.True(t, existsByID("payment_attempts", "id", attemptID), "payment_attempt must never be pruned")
	require.True(t, existsByID("payment_attempts", "id", oldAttemptID), "payment_attempt older than 761d must never be pruned")
	require.True(t, existsByID("subscription_changes", "id", oldSubChangeCardID), "routine subscription_change older than 761d must never be pruned")
	require.True(t, existsByID("subscription_changes", "id", oldSubChangeStatusID), "status subscription_change older than 761d must never be pruned")

	// subscription_changes refuses DELETE and TRUNCATE unconditionally even if openrails.retention_table is set.
	tx, err := rawPool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT set_config('openrails.retention_table', 'subscription_changes', true)`)
	require.NoError(t, err)
	_, delErr := tx.Exec(ctx, `DELETE FROM `+tbl("subscription_changes")+` WHERE merchant_id = $1 AND id = $2`, mid.UUID(), oldSubChangeCardID)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, delErr, &pgErr)
	require.Equal(t, "23514", pgErr.Code, "immutable_subscription_changes must reject DELETE with 23514")
	require.NoError(t, tx.Rollback(ctx))

	tx, err = rawPool.Begin(ctx)
	require.NoError(t, err)
	_, truncErr := tx.Exec(ctx, `TRUNCATE `+tbl("subscription_changes"))
	pgErr = nil
	require.ErrorAs(t, truncErr, &pgErr)
	require.Equal(t, "23514", pgErr.Code, "immutable_subscription_changes_truncate must reject TRUNCATE with 23514")
	require.NoError(t, tx.Rollback(ctx))

	var guardFnCount int
	require.NoError(t, rawPool.QueryRow(ctx,
		`SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1 AND p.proname = 'guard_retention_delete'`,
		schema).Scan(&guardFnCount))
	require.Zero(t, guardFnCount, "guard_retention_delete must be dropped by 0008_update_retention_policy")

	// Verify 3: usage_rating_failures
	require.False(t, existsByID("usage_rating_failures", "event_id", prunedFailID))
	require.True(t, existsByID("usage_rating_failures", "event_id", keptFailUnresolvedID))
	require.True(t, existsByID("usage_rating_failures", "event_id", keptFailFreshID))

	// Verify 4: usage_backfill_jobs
	require.False(t, existsByID("usage_backfill_jobs", "id", prunedJobCompleted))
	require.False(t, existsByID("usage_backfill_jobs", "id", prunedJobFailed))
	require.False(t, existsByID("usage_backfill_jobs", "id", prunedJobFailedNullCompleted), "failed usage_backfill_jobs with NULL completed_at must be pruned via COALESCE(completed_at, created_at)")
	require.True(t, existsByID("usage_backfill_jobs", "id", keptJobRunning))
	require.True(t, existsByID("usage_backfill_jobs", "id", keptJobFresh))

	// Verify 5: customer_discounts
	var expiredStatus string
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT status FROM `+tbl("customer_discounts")+` WHERE merchant_id = $1 AND id = $2`, mid.UUID(), cdToExpire).Scan(&expiredStatus))
	require.Equal(t, "expired", expiredStatus, "past-due unreserved active customer discount must transition to expired")

	var reservedStatus string
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT status FROM `+tbl("customer_discounts")+` WHERE merchant_id = $1 AND id = $2`, mid.UUID(), cdActiveReservedPastDue).Scan(&reservedStatus))
	require.Equal(t, "active", reservedStatus, "past-due active customer discount reserved by an open checkout must not expire mid-checkout")

	require.True(t, existsByID("customer_discounts", "id", cdActiveFuture))
	require.False(t, existsByID("customer_discounts", "id", cdPrunedExpired))
	require.False(t, existsByID("customer_discounts", "id", cdPrunedRevoked))
	require.True(t, existsByID("customer_discounts", "id", cdKeptFreshExpired))
	require.True(t, existsByID("customer_discounts", "id", cdKeptRedeemed))

	// Verify 6: import_records payload scrubbing
	type importRecordCheck struct {
		importID   uuid.UUID
		sourceID   string
		state      string
		customerID *uuid.UUID
		objectID   *uuid.UUID
		facts      *string
		data       *string
	}
	readImportRecord := func(id uuid.UUID) importRecordCheck {
		t.Helper()
		var got importRecordCheck
		require.NoError(t, rawPool.QueryRow(ctx,
			`SELECT import_id, source_id, state, customer_id, object_id, facts::text, data::text
			 FROM `+tbl("import_records")+` WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), id).Scan(&got.importID, &got.sourceID, &got.state, &got.customerID, &got.objectID, &got.facts, &got.data))
		return got
	}

	for _, tc := range []struct {
		id       uuid.UUID
		sourceID string
		state    string
		objID    uuid.UUID
	}{
		{scrubbedCustID, "src:cust:old", "landed", objCust},
		{scrubbedGrantID, "src:grant:old", "ended", objGrant},
		{scrubbedTxnID, "src:txn:old", "landed", objTxn},
		{scrubbedPMID, "src:pm:old", "landed", objPM},
		{scrubbedPurchID, "src:purch:old", "landed", objPurch},
	} {
		got := readImportRecord(tc.id)
		require.Nil(t, got.facts, "settled non-subscription %s facts must be scrubbed", tc.sourceID)
		require.Nil(t, got.data, "settled non-subscription %s data must be scrubbed", tc.sourceID)
		require.Equal(t, impID, got.importID, "provenance import_id must remain")
		require.Equal(t, tc.sourceID, got.sourceID, "provenance source_id must remain")
		require.Equal(t, tc.state, got.state, "provenance state must remain")
		require.NotNil(t, got.customerID)
		require.Equal(t, custID, *got.customerID)
		require.NotNil(t, got.objectID)
		require.Equal(t, tc.objID, *got.objectID)
	}

	for _, id := range []uuid.UUID{keptFreshCustID, keptUnmatchedID, keptLinkedID, keptConflictID, keptSubLandedID, keptSubReadID} {
		got := readImportRecord(id)
		require.NotNil(t, got.facts, "record %s must keep facts", got.sourceID)
		require.NotNil(t, got.data, "record %s must keep data", got.sourceID)
	}

	var plan string
	require.NoError(t, rawPool.QueryRow(ctx,
		`SELECT data->>'plan' FROM `+tbl("import_records")+` WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), keptSubLandedID).Scan(&plan))
	require.Equal(t, "plan_pro", plan, "subscription data->>'plan' must stay intact")
}
