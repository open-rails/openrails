//go:build integration

package migrate

import (
	"context"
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
)

func testMigrationPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	}
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN / OPENRAILS_E2E_DSN is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func TestSQLQueryPlanIndexesAndPlans(t *testing.T) {
	pool := testMigrationPostgres(t)
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	upgraded := "mig_plan_" + suffix
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, "DROP SCHEMA IF EXISTS "+pgx.Identifier{upgraded}.Sanitize()+" CASCADE")
	})

	// 1. Apply the squashed baseline into a fresh schema and validate the ledger.
	require.NoError(t, Apply(ctx, pool, Options{Schema: upgraded, Logger: logger}))
	require.NoError(t, Validate(ctx, pool, Options{Schema: upgraded, Logger: logger}))

	// 2. Verify every query-plan index exists, is valid, and is ready,
	//    and that retired indexes (psp_reads_due_idx + migration 0015 drops) are absent.
	retiredIndexes := []string{
		"psp_reads_due_idx",
		"mrr_log_imported_level_subscription_idx",
		"mrr_log_customer_id_idx",
		"product_access_customer_idx",
		"mrr_rollup_hourly_scope_bucket_idx",
		"mrr_checkpoint_daily_scope_day_idx",
		"eventlog_expired_merchants",
		"eventlog_merchant_type_position",
		"invoice_lines_subscription_item_id_idx",
		"invoices_customer_purchases_idx",
		"payments_customer_id_currency_id_key",
		"destructive_actions_completion_sequence_idx",
		"credit_grants_usage_reversal_idx",
		"psp_customers_customer_id_psp_id_key",
	}
	for _, retired := range retiredIndexes {
		var retiredCount int
		require.NoError(t, pool.QueryRow(ctx, `
			SELECT count(*)
			FROM pg_index x
			JOIN pg_class c ON c.oid = x.indexrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2`, upgraded, retired).Scan(&retiredCount))
		require.Zero(t, retiredCount, "retired index %s must be absent", retired)
	}

	expectedIndexes := []string{
		"customers_created_at_id_idx",
		"customers_id_idx",
		"payment_attempts_merchant_renewal_due_at_idx",
		"subscription_changes_renewal_missed_due_idx",
		"payments_psp_occurred_at_idx",
		"payments_overpayment_of_idx",
		"payments_chargeback_payment_id_idx",
		"payments_dispute_reversal_receivable_change_at_idx",
		"invoices_usage_voided_at_idx",
		"invoices_id_idx",
		"mrr_movements_occurred_idx",
		"mrr_movements_cohort_idx",
		"mrr_movements_customer_idx",
		"mrr_movement_lines_occurred_idx",
		"mrr_movement_lines_product_idx",
		"mrr_movement_lines_sub_idx",
		"mrr_movement_lines_psp_idx",
		"mrr_movement_lines_customer_idx",
		"subscription_changes_cancel_episodes_idx",
		"subscription_changes_risk_idx",
		"product_access_customer_windows_idx",
		"eventlog_merchant_subject",
		"eventlog_merchant_retention",
		"import_records_psp_read_idx",
		"import_records_import_customer_idx",
		"import_records_customer_id_idx",
		"import_records_manual_customer_id_idx",
		"import_records_unmatched_idx",
		"import_records_manual_price_id_idx",
		"actions_merchant_created_at_id_idx",
		"discount_redemptions_checkout_session_idx",
		"psp_reads_psp_id_idx",
		"psp_reads_unblocked_due_idx",
		"psp_reads_preparatory_due_idx",
		"customer_contacts_user_name_idx",
		"provider_schedules_tombstone_retention_idx",
		"subscription_items_customer_product_live_idx",
		"subscription_items_product_customer_live_idx",
		"invoice_lines_customer_product_sub_idx",
		"invoice_lines_product_customer_sub_idx",
		"invoices_paid_sub_period_ends_idx",
	}
	for _, idx := range expectedIndexes {
		var valid, ready bool
		var def string
		err := pool.QueryRow(ctx, `
			SELECT x.indisvalid, x.indisready, pg_get_indexdef(x.indexrelid)
			FROM pg_index x
			JOIN pg_class c ON c.oid = x.indexrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2`, upgraded, idx).Scan(&valid, &ready, &def)
		require.NoError(t, err, "index %s must exist in schema %s", idx, upgraded)
		require.True(t, valid, "index %s must be indisvalid", idx)
		require.True(t, ready, "index %s must be indisready", idx)
		switch idx {
		case "import_records_psp_read_idx":
			require.Contains(t, def, "INCLUDE (state, updated_at)")
		case "import_records_import_customer_idx":
			require.NotContains(t, def, "INCLUDE")
		case "payments_psp_occurred_at_idx":
			require.Contains(t, def, "psp_id IS NOT NULL")
		}
	}

	// 3. Seed realistic row counts and selectivities so plans are deterministic even
	//    under concurrent -p 2 CI test runs where relallvisible may lag.
	must := func(sql string, args ...any) {
		t.Helper()
		q := strings.ReplaceAll(sql, "billing.", upgraded+".")
		_, err := pool.Exec(ctx, q, args...)
		require.NoError(t, err, "seed SQL failed: %s", q)
	}

	m1 := uuid.New()
	m2 := uuid.New()
	psp1 := uuid.New()
	psp2 := uuid.New()
	prod1 := uuid.New()
	price1 := uuid.New()
	imp1 := uuid.New()
	imp2 := uuid.New()
	now := time.Now().UTC().Truncate(time.Second)

	must(`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, 'm1', 'active'), ($2, 'm2', 'active')`, m1, m2)
	must(`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'stripe1', 'stripe', 'sandbox', 'acct_1'), ($3, $2, 'stripe2', 'stripe', 'sandbox', 'acct_2')`, psp1, m1, psp2)
	must(`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`, prod1, m1)
	must(`INSERT INTO billing.prices (id, merchant_id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits) VALUES ($1, $2, $3, 'pro_monthly', 'price_pro_monthly', 'fixed', 1000, 'USD', 1, false, 1, 0)`, price1, m1, prod1)
	must(`INSERT INTO billing.imports (id, merchant_id, kind, status, as_of, imported, updated, skipped, blocked) VALUES ($1, $2, 'book', 'landed', $3, 0, 0, 0, 0)`, imp1, m1, now)
	must(`INSERT INTO billing.imports (id, merchant_id, kind, psp_id, rail, status, as_of, rules, imported, updated, skipped, blocked) VALUES ($1, $2, 'roster', $3, 'stripe', 'applied', $4, '[]'::jsonb, 0, 0, 0, 0)`, imp2, m1, psp2, now)

	must(`INSERT INTO billing.customers (id, merchant_id, signed_in_at, created_at)
		SELECT uuidv7(), $1,
			CASE WHEN g <= 10 THEN $2::timestamptz ELSE NULL END,
			$2::timestamptz - (g * interval '1 minute')
		FROM generate_series(1, 5000) g`, m1, now)
	must(`INSERT INTO billing.customer_contacts (merchant_id, customer_id, email, user_name, display_name)
		SELECT merchant_id, id, 'u' || row_number() OVER () || '@example.com', 'user_' || row_number() OVER (), 'User ' || row_number() OVER ()
		FROM billing.customers WHERE merchant_id = $1`, m1)

	batchCustRows, err := pool.Query(ctx, "SELECT id FROM "+upgraded+".customers WHERE merchant_id = $1 ORDER BY id LIMIT 20", m1)
	require.NoError(t, err)
	batchCusts, err := pgx.CollectRows(batchCustRows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	require.Len(t, batchCusts, 20)
	sampleCust := batchCusts[0]

	var signedInCust uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "SELECT id FROM "+upgraded+".customers WHERE merchant_id = $1 AND issuer IS NULL AND signed_in_at IS NOT NULL LIMIT 1", m1).Scan(&signedInCust))

	must(`INSERT INTO billing.subscriptions (id, merchant_id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
		SELECT uuidv7(), $1, c.id, $2, $3, CASE WHEN rn % 10 = 0 THEN $4::uuid ELSE $5::uuid END, 'stripe', 'active', 'engine', true,
			$6::timestamptz - interval '60 days', $6::timestamptz - interval '10 days', $6::timestamptz + interval '20 days'
		FROM (SELECT id, row_number() OVER () AS rn FROM billing.customers WHERE merchant_id = $1 LIMIT 3000) c`, m1, prod1, price1, psp2, psp1, now)

	var sampleSub uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "SELECT id FROM "+upgraded+".subscriptions WHERE merchant_id = $1 LIMIT 1", m1).Scan(&sampleSub))

	must(`INSERT INTO billing.payment_attempts (id, merchant_id, customer_id, subscription_id, psp_id, rail, kind, owner, card_entry, source, observed_via, step, outcome, attempted_at, renewal_due_at, amount, currency)
		SELECT uuidv7(), $1, s.customer_id, s.id, $2, 'stripe',
			CASE WHEN g % 2 = 0 THEN 'rebill' ELSE 'initial' END,
			'engine', 'saved', 'openrails', 'response', 'charge', 'approved',
			$3::timestamptz - (g * interval '2 hours'),
			CASE WHEN g % 2 = 0 THEN $3::timestamptz - (g * interval '2 hours') ELSE NULL END,
			1000, 'USD'
		FROM generate_series(1, 5000) g
		JOIN LATERAL (SELECT id, customer_id FROM billing.subscriptions WHERE merchant_id = $1 OFFSET (g % 3000) LIMIT 1) s ON true`, m1, psp1, now)

	must(`INSERT INTO billing.subscription_changes (id, merchant_id, subscription_id, kind, from_status, to_status, occurred_at, from_current_period_ends_at, decision)
		SELECT uuidv7(), $1, s.id,
			CASE WHEN g <= 50 THEN 'renewal_missed' ELSE 'status' END,
			CASE WHEN g <= 50 THEN NULL ELSE 'past_due' END,
			CASE WHEN g <= 50 THEN NULL ELSE 'active' END,
			$2::timestamptz - (g * interval '1 hour'),
			CASE WHEN g <= 50 THEN $2::timestamptz - (g * interval '1 day') ELSE NULL END,
			CASE WHEN g <= 50 THEN 'provider_skipped' ELSE NULL END
		FROM generate_series(1, 5000) g
		JOIN LATERAL (SELECT id FROM billing.subscriptions WHERE merchant_id = $1 OFFSET (g % 3000) LIMIT 1) s ON true`, m1, now)

	must(`INSERT INTO billing.invoices (id, merchant_id, customer_id, subscription_id, origin, status, payment_status, collection_method, currency, subtotal, total, amount_paid, credited_amount, finalized_at, voided_at, period_starts_at, period_ends_at, due_at, tax, billing_contacts, dunning_declines, dunning_transient_declines, number)
		SELECT uuidv7(), $1, $2,
			CASE WHEN g <= 20 THEN NULL ELSE $3::uuid END,
			CASE WHEN g <= 20 THEN 'usage' ELSE 'subscription' END,
			CASE WHEN g <= 20 THEN 'void' ELSE 'open' END,
			'requires_payment_method', 'charge_automatically',
			'USD', 1000, 1000,
			CASE WHEN g <= 20 THEN 0 ELSE NULL END,
			0,
			$4::timestamptz - (g * interval '1 day'),
			CASE WHEN g <= 20 THEN $4::timestamptz - (g * interval '1 day') ELSE NULL END,
			$4::timestamptz - ((g+30) * interval '1 day'), $4::timestamptz - (g * interval '1 day'), $4::timestamptz - (g * interval '1 day'),
			CASE WHEN g <= 20 THEN '{}'::jsonb ELSE NULL END,
			CASE WHEN g <= 20 THEN '[]'::jsonb ELSE NULL END,
			CASE WHEN g <= 20 THEN 0 ELSE NULL END,
			CASE WHEN g <= 20 THEN 0 ELSE NULL END,
			CASE WHEN g <= 20 THEN NULL ELSE g END
		FROM generate_series(1, 5000) g`, m1, sampleCust, sampleSub, now)

	var sampleInv uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "SELECT id FROM "+upgraded+".invoices WHERE merchant_id = $1 AND status = 'open' LIMIT 1", m1).Scan(&sampleInv))

	must(`INSERT INTO billing.payments (id, merchant_id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at, created_at)
		SELECT uuidv7(), $1, $2, CASE WHEN g <= 50 THEN $3::uuid ELSE $4::uuid END, $5, 'rail', 'stripe', 'tx_' || g, 1000, 'USD',
			$6::timestamptz - (g * interval '1 hour'), $6::timestamptz - (g * interval '1 hour')
		FROM generate_series(1, 5000) g`, m1, sampleCust, psp2, psp1, sampleInv, now)

	payRows, err := pool.Query(ctx, "SELECT id FROM "+upgraded+".payments WHERE merchant_id = $1 ORDER BY id LIMIT 2", m1)
	require.NoError(t, err)
	samplePays, err := pgx.CollectRows(payRows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	require.Len(t, samplePays, 2)
	basePay := samplePays[0]

	// Seed debits and typed issuer credits against the sample charge.
	must(`WITH debits AS (
		INSERT INTO billing.payments (id, merchant_id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency,
			status, reversal_kind, refunded_payment_id, occurred_at, created_at)
		SELECT uuidv7(), $1, $2, $3, $4, 'rail', 'stripe', 'cb_' || g, -1000, 'USD', 'succeeded', 'chargeback', $5, $6, $6
		FROM generate_series(1, 10) g RETURNING id, transaction_id
	)
	INSERT INTO billing.payments (id, merchant_id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency,
		status, reversal_kind, refunded_payment_id, receivable_change, receivable_change_at, chargeback_payment_id, occurred_at, created_at)
	SELECT uuidv7(), $1, $2, $3, $4, 'rail', 'stripe', 'dr_' || transaction_id, 1000, 'USD', 'succeeded', 'dispute_reversal', $5,
		-1000, $6::timestamptz - interval '1 day', id, $6::timestamptz - interval '100 days', $6::timestamptz - interval '100 days'
	FROM debits`, m1, sampleCust, psp1, sampleInv, basePay, now)
	var sampleDebit uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "SELECT id FROM "+upgraded+".payments WHERE merchant_id = $1 AND transaction_id = 'cb_2'", m1).Scan(&sampleDebit))
	must(`INSERT INTO billing.payments (id, merchant_id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, status, reversal_kind, refunded_payment_id, refund_reason, metadata, occurred_at, created_at)
		SELECT uuidv7(), $1, $2, $3, $4, 'rail', 'stripe', 'ov_' || g, -50, 'USD', 'succeeded', 'refund', $5, 'overpayment',
			jsonb_build_object('overpayment_of', CASE WHEN g = 1 THEN $5::uuid::text ELSE uuidv7()::text END, 'overpayment_excess', 50),
			$6::timestamptz - (g * interval '1 hour'), $6::timestamptz - (g * interval '1 hour')
		FROM generate_series(1, 10) g`, m1, sampleCust, psp1, sampleInv, basePay, now)

	must(`INSERT INTO billing.subscription_items (id, merchant_id, subscription_id, customer_id, product_id, price_id, quantity, is_primary, position)
		SELECT uuidv7(), merchant_id, id, customer_id, product_id, price_id, 1, true, 0
		FROM billing.subscriptions WHERE merchant_id = $1`, m1)
	must(`INSERT INTO billing.mrr_movement_lines (id, merchant_id, subscription_id, subscription_item_id, customer_id, psp_id, currency, product_id, price_id, occurred_at, mrr_before, mrr_after, delta, subscriber_delta, cause, scheduled, stated_at, seq)
		SELECT uuidv7(), $1, si.subscription_id, si.id, si.customer_id, s.psp_id, 'USD', si.product_id, si.price_id, $2::timestamptz - (rn * interval '1 hour'), 0, 1000, 1000, 1, 'subscribed', false, $2::timestamptz - (rn * interval '1 hour'), 1
		FROM (SELECT si.*, row_number() OVER () AS rn FROM billing.subscription_items si WHERE si.merchant_id = $1) si
		JOIN billing.subscriptions s ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id`, m1, now)

	// Seed 6,000 import_records across two imports (imp1, imp2) and two PSPs:
	// - g <= 20: unmatched (customer_id IS NULL, manual_customer_id IS NULL)
	// - 21..35: manual_customer_id populated (15 rows)
	// - 36..50: manual_price_id populated (15 rows)
	// - 51..100: linked (waiting to land)
	// - 201..400: psp2 (~3.3% selectivity so LiveProviderReadProgress picks import_records_psp_read_idx even when relallvisible = 0)
	// - remaining: psp1 read / awaiting_read split evenly across imp1 and imp2
	must(`INSERT INTO billing.import_records (id, merchant_id, import_id, kind, source_id, psp_id, customer_id, manual_customer_id, manual_price_id, object_id, state, data, updated_at)
		SELECT uuidv7(), $1,
			CASE WHEN g % 2 = 0 THEN $2::uuid ELSE $3::uuid END,
			'subscription', 'src_' || g,
			CASE WHEN g BETWEEN 201 AND 400 THEN $5::uuid ELSE $4::uuid END,
			CASE WHEN g <= 20 THEN NULL ELSE s.customer_id END,
			CASE WHEN g BETWEEN 21 AND 35 THEN $6::uuid ELSE NULL END,
			CASE WHEN g BETWEEN 36 AND 50 THEN $7::uuid ELSE NULL END,
			CASE WHEN g <= 100 THEN NULL ELSE s.id END,
			CASE WHEN g <= 20 THEN 'unmatched' WHEN g <= 100 THEN 'linked' WHEN g <= 3000 THEN 'read' ELSE 'awaiting_read' END,
			jsonb_build_object('raw', repeat('x', 400)),
			$8::timestamptz - (g * interval '1 minute')
		FROM generate_series(1, 6000) g
		JOIN LATERAL (SELECT id, customer_id FROM billing.subscriptions WHERE merchant_id = $1 ORDER BY id OFFSET (g % 3000) LIMIT 1) s ON true`,
		m1, imp1, imp2, psp1, psp2, sampleCust, price1, now)

	must(`INSERT INTO billing.actions (id, merchant_id, rail, psp_id, intent_type, idempotency_key, status, next_attempt_at, executed_at, origin, created_at)
		SELECT uuidv7(), $1, 'stripe', $2, 'provider_cancel', 'idem_' || g, 'succeeded', $3, $3, 'system', $3::timestamptz - (g * interval '1 minute')
		FROM generate_series(1, 4000) g`, m1, psp1, now)

	disc1 := uuid.New()
	must(`INSERT INTO billing.discounts (id, merchant_id, name, kind, percent_bps, duration) VALUES ($1, $2, 'D1', 'percent', 1000, 'once')`, disc1, m1)
	must(`INSERT INTO billing.checkout_sessions (id, merchant_id, customer_id, origin, status, payment_status, currency, subtotal, discount_amount, tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total, expires_at, expired_at)
		SELECT uuidv7(), $1, $2, 'customer', 'expired', 'requires_payment_method', 'USD', 1000, 0, 0, 0, 'none', 'none', 1000,
			CASE WHEN g <= 20 THEN $3::timestamptz - interval '120 days' ELSE $3::timestamptz - interval '5 days' END,
			CASE WHEN g <= 20 THEN $3::timestamptz - interval '120 days' ELSE $3::timestamptz - interval '5 days' END
		FROM generate_series(1, 3000) g`, m1, sampleCust, now)
	must(`INSERT INTO billing.discount_redemptions (id, merchant_id, discount_id, customer_id, checkout_session_id, status)
		SELECT uuidv7(), $1, $2, $3, cs.id, 'released'
		FROM billing.checkout_sessions cs WHERE cs.merchant_id = $1`, m1, disc1, sampleCust)

	must(`INSERT INTO billing.eventlog_streams (merchant_id, position, recorded_at) VALUES ($1, 5000, $3), ($2, 0, NULL)`, m1, m2, now)
	must(`INSERT INTO billing.eventlog_events (merchant_id, "position", id, source, event_type, occurred_at, recorded_at, subject_type, subject_id, data)
		SELECT $1, g, 'evt_' || g,
			CASE WHEN g <= 20 THEN 'notification' ELSE 'host' END,
			CASE WHEN g <= 20 THEN 'subscription_ended' WHEN g = 21 THEN 'customer.erased' ELSE 'payment.settled' END,
			CASE WHEN g <= 20 THEN $3::timestamptz - interval '100 days' ELSE $3::timestamptz - (g * interval '1 minute') END,
			CASE WHEN g <= 20 THEN $3::timestamptz - interval '100 days' ELSE $3::timestamptz - (g * interval '1 minute') END,
			CASE WHEN g <= 21 THEN 'customer' ELSE 'payment' END,
			CASE WHEN g IN (1, 21) THEN $2::uuid::text ELSE 'sub_' || g END,
			CASE WHEN g = 1 THEN jsonb_build_object('product_id', $4::uuid::text) ELSE '{}'::jsonb END
		FROM generate_series(1, 5000) g`, m1, sampleCust, now, prod1)

	inc1 := uuid.New()
	must(`INSERT INTO billing.incidents (id, merchant_id, type, subject, severity, state, needs_person, psp_id, rail) VALUES ($1, $2, 'hold.psp', 'auth', 'high', 'open', true, $3, 'stripe')`, inc1, m1, psp1)
	must(`INSERT INTO billing.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at, blocked_by)
		SELECT $1, id, CASE WHEN rn > 2950 THEN $3::uuid ELSE $2::uuid END,
			CASE WHEN rn <= 20 THEN ARRAY['import']::text[] ELSE ARRAY['unverified']::text[] END,
			$4::timestamptz - (rn * interval '1 minute'),
			CASE WHEN rn <= 20 THEN NULL ELSE $5::uuid END
		FROM (SELECT id, row_number() OVER () AS rn FROM billing.subscriptions WHERE merchant_id = $1) s`, m1, psp1, psp2, now, inc1)

	must(`VACUUM ANALYZE billing.customers, billing.customer_contacts, billing.subscriptions, billing.payment_attempts, billing.subscription_changes, billing.invoices, billing.payments, billing.mrr_movements, billing.mrr_movement_lines, billing.import_records, billing.actions, billing.discount_redemptions, billing.checkout_sessions, billing.psp_reads, billing.eventlog_streams, billing.eventlog_events`)

	explainPlan := func(query string, args ...any) string {
		t.Helper()
		q := strings.ReplaceAll(query, "billing.", upgraded+".")
		rows, err := pool.Query(ctx, "EXPLAIN (COSTS OFF) "+q, args...)
		require.NoError(t, err)
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			lines = append(lines, line)
		}
		require.NoError(t, rows.Err())
		return strings.Join(lines, "\n")
	}

	// 4. Verify every new/upgraded index is chosen by PostgreSQL 18 for its target query.
	cases := []struct {
		name        string
		wantIndexes []string
		sql         string
		args        []any
	}{
		{
			name:        "customers ListCustomers",
			wantIndexes: []string{"customers_created_at_id_idx"},
			sql:         `SELECT * FROM billing.customers c WHERE c.merchant_id = $1 ORDER BY c.created_at DESC, c.id DESC LIMIT 50`,
			args:        []any{m1},
		},
		{
			name:        "payment_attempts rebillCycles",
			wantIndexes: []string{"payment_attempts_merchant_renewal_due_at_idx"},
			sql:         `SELECT a.merchant_id, a.subscription_id, a.renewal_due_at FROM billing.payment_attempts a WHERE a.merchant_id = $1 AND a.renewal_due_at IS NOT NULL AND a.renewal_due_at >= $2 AND a.renewal_due_at < $3`,
			args:        []any{m1, now.Add(-7 * 24 * time.Hour), now},
		},
		{
			name:        "subscription_changes renewal_missed",
			wantIndexes: []string{"subscription_changes_renewal_missed_due_idx"},
			sql:         `SELECT c.merchant_id, c.subscription_id, c.from_current_period_ends_at FROM billing.subscription_changes c WHERE c.merchant_id = $1 AND c.kind = 'renewal_missed' AND c.from_current_period_ends_at >= $2 AND c.from_current_period_ends_at < $3`,
			args:        []any{m1, now.Add(-7 * 24 * time.Hour), now},
		},
		{
			name:        "payments heldSQL",
			wantIndexes: []string{"payments_psp_occurred_at_idx"},
			sql:         `SELECT p.id FROM billing.psps p WHERE p.merchant_id = $1 AND p.id = ANY($2::uuid[]) AND EXISTS (SELECT 1 FROM billing.payments y WHERE y.merchant_id = p.merchant_id AND y.psp_id = p.id AND y.deleted_at IS NULL AND y.occurred_at >= $3 AND y.occurred_at < $4)`,
			args:        []any{m1, []uuid.UUID{psp2}, now.Add(-12 * time.Hour), now},
		},
		{
			name:        "payments overpayment_of",
			wantIndexes: []string{"payments_overpayment_of_idx"},
			sql:         `SELECT COALESCE(sum((o.metadata ->> 'overpayment_excess')::bigint), 0) FROM billing.payments o WHERE o.merchant_id = $1 AND o.refund_reason = 'overpayment' AND o.metadata ->> 'overpayment_of' = $2 AND o.status IS DISTINCT FROM 'failed' AND o.deleted_at IS NULL`,
			args:        []any{m1, basePay.String()},
		},
		{
			name:        "payments issuer credits by chargeback payment",
			wantIndexes: []string{"payments_chargeback_payment_id_idx"},
			sql:         `SELECT id FROM billing.payments WHERE merchant_id = $1 AND reversal_kind = 'dispute_reversal' AND status = 'succeeded' AND chargeback_payment_id = $2`,
			args:        []any{m1, sampleDebit},
		},
		{
			name:        "payments dispute_reversal receivable_change_at",
			wantIndexes: []string{"payments_dispute_reversal_receivable_change_at_idx"},
			sql:         `SELECT r.refunded_payment_id FROM billing.payments r WHERE r.merchant_id = $1 AND r.refunded_payment_id IS NOT NULL AND r.reversal_kind = 'dispute_reversal' AND r.occurred_at < $2 AND r.receivable_change_at >= $2 AND r.receivable_change_at < $3`,
			args:        []any{m1, now.Add(-7 * 24 * time.Hour), now},
		},
		{
			name:        "invoices revenueUsageVoidsSQL",
			wantIndexes: []string{"invoices_usage_voided_at_idx"},
			sql:         `SELECT i.currency, i.total - i.amount_paid - i.credited_amount, i.voided_at FROM billing.invoices i WHERE i.merchant_id = $1 AND i.origin = 'usage' AND i.status = 'void' AND i.total > i.amount_paid + i.credited_amount AND i.voided_at >= $2 AND i.voided_at < $3`,
			args:        []any{m1, now.Add(-7 * 24 * time.Hour), now},
		},
		{
			name:        "mrr_movement_lines bookThroughSQL",
			wantIndexes: []string{"mrr_movement_lines_psp_idx"},
			sql:         `SELECT 1 FROM billing.mrr_movement_lines l WHERE l.merchant_id = $1 AND l.psp_id = $2 LIMIT 1`,
			args:        []any{m1, psp2},
		},
		{
			name:        "import_records LiveProviderReadProgress",
			wantIndexes: []string{"import_records_psp_read_idx"},
			sql:         `SELECT r.psp_id, count(DISTINCT r.object_id) FILTER (WHERE r.state IN ('awaiting_schedule', 'awaiting_read')), count(DISTINCT r.object_id) FILTER (WHERE r.state = 'read'), count(DISTINCT r.object_id) FILTER (WHERE r.state = 'read' AND r.updated_at >= now() - interval '1 hour') FROM billing.import_records r WHERE r.merchant_id = $1 AND r.psp_id = ANY($2::uuid[]) AND r.kind = 'subscription' AND r.state IN ('awaiting_schedule', 'awaiting_read', 'read', 'unresolved') GROUP BY r.psp_id`,
			args:        []any{m1, []uuid.UUID{psp2}},
		},
		{
			name:        "import_records ListPSPImportCustomerRecords",
			wantIndexes: []string{"import_records_import_customer_idx"},
			sql:         `SELECT * FROM billing.import_records WHERE merchant_id = $1 AND import_id = $2 AND customer_id = ANY($3::uuid[]) AND (facts IS NOT NULL OR data IS NOT NULL) AND state NOT IN ('unmatched', 'conflict', 'blocked') ORDER BY customer_id, kind, id`,
			args:        []any{m1, imp2, batchCusts},
		},
		{
			name: "import_records EraseCustomerImportRecordContacts 3-way CTE OR",
			wantIndexes: []string{
				"import_records_customer_id_idx",
				"import_records_manual_customer_id_idx",
				"import_records_unmatched_idx",
			},
			sql: `WITH erased AS (
				SELECT c.id FROM billing.customers c
				WHERE c.merchant_id = $1::uuid AND c.id = $2::uuid
			), emails AS (
				SELECT lower(n.email) AS email FROM billing.customer_contacts n
				WHERE n.merchant_id = $1::uuid AND n.customer_id = $2::uuid AND n.email IS NOT NULL
			)
			SELECT r.id
			FROM billing.import_records r, erased
			WHERE r.merchant_id = $1::uuid
			  AND (r.customer_id = erased.id OR r.manual_customer_id = erased.id
			    OR (r.customer_id IS NULL AND r.manual_customer_id IS NULL
			      AND (r.id = ANY($3::uuid[])
			        OR EXISTS (SELECT 1 FROM jsonb_array_elements_text(CASE jsonb_typeof(r.facts->'email') WHEN 'array' THEN r.facts->'email' END) AS e(v)
			          JOIN emails ON emails.email = lower(e.v)))))`,
			args: []any{m1, sampleCust, []uuid.UUID{}},
		},
		{
			name:        "import_records ListErasureImportRecords",
			wantIndexes: []string{"import_records_unmatched_idx"},
			sql:         `SELECT r.id FROM billing.import_records r WHERE r.merchant_id = $1 AND r.customer_id IS NULL AND r.manual_customer_id IS NULL ORDER BY r.id`,
			args:        []any{m1},
		},
		{
			name:        "import_records PricesHoldReferences manual_price_id",
			wantIndexes: []string{"import_records_manual_price_id_idx"},
			sql:         `SELECT EXISTS (SELECT 1 FROM billing.import_records WHERE merchant_id = $1::uuid AND manual_price_id = ANY($2::uuid[]))`,
			args:        []any{m1, []uuid.UUID{price1}},
		},
		{
			name:        "actions ListActions",
			wantIndexes: []string{"actions_merchant_created_at_id_idx"},
			sql:         `SELECT * FROM billing.actions WHERE merchant_id = $1 ORDER BY created_at DESC, id LIMIT 50 OFFSET 0`,
			args:        []any{m1},
		},
		{
			name:        "discount_redemptions retention NOT EXISTS",
			wantIndexes: []string{"discount_redemptions_checkout_session_idx"},
			sql:         `SELECT 1 FROM billing.checkout_sessions c WHERE c.merchant_id = $1 AND c.status = 'expired' AND c.payment_id IS NULL AND c.collection_id IS NULL AND c.collection_action_id IS NULL AND c.expired_at < $2 AND NOT EXISTS (SELECT 1 FROM billing.discount_redemptions dr WHERE dr.merchant_id = c.merchant_id AND dr.checkout_session_id = c.id) LIMIT 1`,
			args:        []any{m1, now.Add(-30 * 24 * time.Hour)},
		},
		{
			name:        "psp_reads queued count by PSP",
			wantIndexes: []string{"psp_reads_psp_id_idx"},
			sql:         `SELECT count(*) FROM billing.psp_reads r WHERE r.merchant_id = $1 AND r.psp_id = $2`,
			args:        []any{m1, psp2},
		},
		{
			name:        "psp_reads ListDuePSPReads",
			wantIndexes: []string{"psp_reads_unblocked_due_idx"},
			sql: `SELECT r.subscription_id, r.attempts,
				(r.reasons && '{import,resolve_schedule}')::boolean AS imported,
				(r.reasons <> '{unverified}')::boolean AS preparatory,
				('unverified' = ANY(r.reasons))::boolean AS verifying,
				(s.status = 'ended' OR s.deleted_at IS NOT NULL)::boolean AS ended
			FROM billing.psp_reads r
			JOIN billing.subscriptions s ON s.merchant_id = r.merchant_id AND s.id = r.subscription_id
			WHERE r.merchant_id = $1 AND r.psp_id = $2 AND r.due_at <= $3 AND r.blocked_by IS NULL
			ORDER BY (s.status = 'ended' OR s.deleted_at IS NOT NULL),
				('unverified' = ANY(r.reasons) AND r.attempts = 0 AND NOT r.reasons && '{import,resolve_schedule,roster}') DESC,
				CASE WHEN s.status = 'ended' OR s.deleted_at IS NOT NULL THEN COALESCE(s.ended_at, s.canceled_at) END DESC NULLS LAST,
				r.due_at,
				CASE WHEN s.status = 'ended' OR s.deleted_at IS NOT NULL THEN r.subscription_id END DESC NULLS LAST,
				r.subscription_id
			LIMIT 100`,
			args: []any{m1, psp1, now},
		},
		{
			name:        "psp_reads NextPSPReadDue",
			wantIndexes: []string{"psp_reads_unblocked_due_idx"},
			sql:         `SELECT due_at FROM billing.psp_reads WHERE merchant_id = $1 AND psp_id = $2 AND blocked_by IS NULL ORDER BY due_at LIMIT 1`,
			args:        []any{m1, psp1},
		},
		{
			name:        "psp_reads NextPreparatoryPSPReadDue",
			wantIndexes: []string{"psp_reads_preparatory_due_idx"},
			sql:         `SELECT due_at FROM billing.psp_reads WHERE merchant_id = $1 AND psp_id = $2 AND reasons <> '{unverified}' ORDER BY due_at LIMIT 1`,
			args:        []any{m1, psp1},
		},
		{
			name:        "customer_contacts LandBookContacts username",
			wantIndexes: []string{"customer_contacts_user_name_idx"},
			sql:         `SELECT o.customer_id FROM billing.customer_contacts o WHERE o.merchant_id = $1 AND lower(o.user_name) = lower($2) AND o.customer_id <> $3`,
			args:        []any{m1, "user_42", uuid.Nil},
		},
		{
			name:        "eventlog_events notification subject lookup",
			wantIndexes: []string{"eventlog_merchant_subject"},
			sql:         `SELECT EXISTS(SELECT 1 FROM billing.eventlog_events WHERE merchant_id = $1 AND subject_id = $2 AND event_type = 'subscription_ended' AND source = 'notification' AND data->>'product_id' = $3 AND occurred_at >= $4)`,
			args:        []any{m1, sampleCust.String(), prod1.String(), now.Add(-120 * 24 * time.Hour)},
		},
		{
			name:        "eventlog_events customer.erased subject lookup",
			wantIndexes: []string{"eventlog_merchant_subject"},
			sql:         `SELECT EXISTS(SELECT 1 FROM billing.eventlog_events WHERE merchant_id = $1 AND subject_id = $2 AND event_type = 'customer.erased' AND source = 'host' AND subject_type = 'customer')`,
			args:        []any{m1, sampleCust.String()},
		},
		{
			name:        "eventlog_events ListExpiredEventLogMerchants",
			wantIndexes: []string{"eventlog_merchant_retention"},
			sql:         `SELECT s.merchant_id FROM billing.eventlog_streams s JOIN LATERAL (SELECT e.recorded_at FROM billing.eventlog_events e WHERE e.merchant_id = s.merchant_id AND e.recorded_at < $1 ORDER BY e.recorded_at, e."position" LIMIT 1) expired ON true ORDER BY expired.recorded_at, s.merchant_id LIMIT 100`,
			args:        []any{now.Add(-90 * 24 * time.Hour)},
		},
		{
			name:        "invoices GetInvoiceMerchant",
			wantIndexes: []string{"invoices_id_idx"},
			sql:         `SELECT o.merchant_id FROM billing.invoices o JOIN billing.merchants m ON m.id = o.merchant_id WHERE o.id = $1 AND (o.status = 'open' OR o.collection_id IS NOT NULL OR o.collection_action_id IS NOT NULL OR o.embedded IS TRUE OR o.pay_url_secret_hash IS NOT NULL) AND m.deleted_at IS NULL AND m.status = 'active' LIMIT 2`,
			args:        []any{sampleInv},
		},
		{
			name:        "customers ListMerchantsForCustomerSubject",
			wantIndexes: []string{"customers_id_idx"},
			sql:         `SELECT m.id, m.slug, m.environment, m.paired_merchant_id FROM billing.merchants m WHERE m.deleted_at IS NULL AND m.status = 'active' AND m.id IN (SELECT c.merchant_id FROM billing.customers c WHERE c.id = $1 AND c.issuer IS NULL AND c.signed_in_at IS NOT NULL) ORDER BY m.slug, m.environment`,
			args:        []any{signedInCust},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := explainPlan(tc.sql, tc.args...)
			for _, want := range tc.wantIndexes {
				require.Contains(t, plan, want, "expected index %s in plan:\n%s", want, plan)
			}
			if len(tc.wantIndexes) == 1 && tc.wantIndexes[0] == "import_records_psp_read_idx" {
				require.NotContains(t, plan, "Seq Scan", "expected index-backed plan for LiveProviderReadProgress:\n%s", plan)
				require.NotContains(t, plan, "Sort", "expected sort-free plan for LiveProviderReadProgress:\n%s", plan)
			}
		})
	}
}
