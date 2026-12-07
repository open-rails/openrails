//go:build integration

package migrate

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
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

func chainUpTo(t *testing.T, maxPrefix string) fs.FS {
	t.Helper()
	names, err := fs.Glob(postgresmigrations.FS, "*.up.sql")
	require.NoError(t, err)
	out := fstest.MapFS{}
	for _, name := range names {
		if name <= maxPrefix {
			body, err := fs.ReadFile(postgresmigrations.FS, name)
			require.NoError(t, err)
			out[name] = &fstest.MapFile{Data: body}
		}
	}
	require.NotEmpty(t, out)
	return out
}

func TestSQLQueryPlanIndexesUpgradeAndPlans(t *testing.T) {
	pool := testMigrationPostgres(t)
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	upgraded := "mig0022_up_" + suffix
	fresh := "mig0022_fr_" + suffix
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, s := range []string{upgraded, fresh} {
			_, _ = pool.Exec(cleanup, "DROP SCHEMA IF EXISTS "+pgx.Identifier{s}.Sanitize()+" CASCADE")
		}
	})

	// 1. Install 0001..0021, then upgrade in place to 0022 and verify parity with a fresh install.
	pre0022 := chainUpTo(t, "0021_zzzz")
	require.NoError(t, Apply(ctx, pool, Options{Schema: upgraded, Chain: pre0022, Logger: logger}))
	require.NoError(t, Apply(ctx, pool, Options{Schema: upgraded, Logger: logger}))
	require.NoError(t, Validate(ctx, pool, Options{Schema: upgraded, Logger: logger}))
	require.NoError(t, Apply(ctx, pool, Options{Schema: fresh, Logger: logger}))

	// Verify index catalog parity between an in-place upgrade (0001..0021 -> 0022) and a fresh install.
	listIndexes := func(schema string) []string {
		t.Helper()
		rows, err := pool.Query(ctx, `
			SELECT c.relname || ':' || pg_get_indexdef(x.indexrelid)
			FROM pg_index x
			JOIN pg_class c ON c.oid = x.indrelid
			JOIN pg_class i ON i.oid = x.indexrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND NOT c.relispartition
			ORDER BY c.relname, i.relname`, schema)
		require.NoError(t, err)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			out = append(out, strings.ReplaceAll(line, schema+".", "billing."))
		}
		require.NoError(t, rows.Err())
		return out
	}
	require.Equal(t, listIndexes(fresh), listIndexes(upgraded), "upgrading 0001..0021 -> 0022 must produce identical indexes to a fresh install")

	// 2. Verify every index created or upgraded by 0022 exists, is valid, and is ready,
	//    and that retired psp_reads_due_idx was dropped.
	var retiredCount int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_index x
		JOIN pg_class c ON c.oid = x.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = 'psp_reads_due_idx'`, upgraded).Scan(&retiredCount))
	require.Zero(t, retiredCount, "psp_reads_due_idx must be replaced by psp_reads_psp_id_idx")

	expectedIndexes := []string{
		"customers_created_at_id_idx",
		"payment_attempts_merchant_renewal_due_at_idx",
		"subscription_changes_renewal_missed_due_idx",
		"subscription_changes_unverified_status_idx",
		"payments_psp_occurred_at_idx",
		"payments_overpayment_of_idx",
		"payments_reverses_payment_id_idx",
		"payments_dispute_reversal_receivable_change_at_idx",
		"invoices_usage_voided_at_idx",
		"mrr_log_imported_level_subscription_idx",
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
		"notifier_contacts_user_name_idx",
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

	must(`INSERT INTO billing.customers (id, merchant_id, created_at)
		SELECT uuidv7(), $1, $2::timestamptz - (g * interval '1 minute')
		FROM generate_series(1, 5000) g`, m1, now)
	must(`INSERT INTO billing.notifier_contacts (merchant_id, customer_id, email, user_name, display_name)
		SELECT merchant_id, id, 'u' || row_number() OVER () || '@example.com', 'user_' || row_number() OVER (), 'User ' || row_number() OVER ()
		FROM billing.customers WHERE merchant_id = $1`, m1)

	batchCustRows, err := pool.Query(ctx, "SELECT id FROM "+upgraded+".customers WHERE merchant_id = $1 ORDER BY id LIMIT 20", m1)
	require.NoError(t, err)
	batchCusts, err := pgx.CollectRows(batchCustRows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	require.Len(t, batchCusts, 20)
	sampleCust := batchCusts[0]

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
			CASE WHEN g <= 50 THEN NULL ELSE 'pending' END,
			CASE WHEN g <= 50 THEN NULL WHEN g <= 70 THEN 'unverified' ELSE 'active' END,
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
	basePay, unrecoveredPay := samplePays[0], samplePays[1]

	// Seed 10 dispute_reversal rows with distinct reverses_payment_id values (1 matching basePay,
	// 1 matching unrecoveredPay with NULL receivable_change for MarkChargebackRecoveries, and 8 distinct others).
	must(`INSERT INTO billing.payments (id, merchant_id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, status, reversal_kind, refunded_payment_id, receivable_change, receivable_change_at, metadata, occurred_at, created_at)
		SELECT uuidv7(), $1, $2, $3, $4, 'rail', 'stripe', 'dr_' || g, 1000, 'USD', 'succeeded', 'dispute_reversal', $5,
			CASE WHEN g = 2 THEN NULL ELSE -1000 END,
			CASE WHEN g = 2 THEN NULL ELSE $7::timestamptz - (g * interval '1 day') END,
			jsonb_build_object('reverses_payment_id', CASE WHEN g = 1 THEN $5::uuid::text WHEN g = 2 THEN $6::uuid::text ELSE uuidv7()::text END),
			$7::timestamptz - interval '100 days', $7::timestamptz - interval '100 days'
		FROM generate_series(1, 10) g`, m1, sampleCust, psp1, sampleInv, basePay, unrecoveredPay, now)
	must(`INSERT INTO billing.payments (id, merchant_id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, status, reversal_kind, refunded_payment_id, refund_reason, metadata, occurred_at, created_at)
		SELECT uuidv7(), $1, $2, $3, $4, 'rail', 'stripe', 'ov_' || g, -50, 'USD', 'succeeded', 'refund', $5, 'overpayment',
			jsonb_build_object('overpayment_of', CASE WHEN g = 1 THEN $5::uuid::text ELSE uuidv7()::text END, 'overpayment_excess', 50),
			$6::timestamptz - (g * interval '1 hour'), $6::timestamptz - (g * interval '1 hour')
		FROM generate_series(1, 10) g`, m1, sampleCust, psp1, sampleInv, basePay, now)

	must(`INSERT INTO billing.subscription_items (id, merchant_id, subscription_id, customer_id, product_id, price_id, quantity, is_primary, position)
		SELECT uuidv7(), merchant_id, id, customer_id, product_id, price_id, 1, true, 0
		FROM billing.subscriptions WHERE merchant_id = $1`, m1)
	must(`INSERT INTO billing.mrr_log (id, merchant_id, subscription_id, subscription_item_id, customer_id, change_id, kind, currency, product_id, price_id, mrr_before, mrr, cause, imported, returned, occurred_at)
		SELECT uuidv7(), $1, si.subscription_id, si.id, si.customer_id, uuidv7(), 'level', 'USD', si.product_id, si.price_id, 0, 1000, 'subscribed', (rn <= 20), false, $2::timestamptz - (rn * interval '1 hour')
		FROM (SELECT si.*, row_number() OVER () AS rn FROM billing.subscription_items si WHERE si.merchant_id = $1) si`, m1, now)

	// Seed 6,000 import_records across two imports (imp1, imp2) and two PSPs:
	// - g <= 20: unmatched (customer_id IS NULL, manual_customer_id IS NULL)
	// - 21..35: manual_customer_id populated (15 rows)
	// - 36..50: manual_price_id populated (15 rows)
	// - 51..100: linked (waiting to land)
	// - 201..400: psp2 (~3.3% selectivity so ProviderReadProgress picks import_records_psp_read_idx even when relallvisible = 0)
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
	must(`INSERT INTO billing.discount_redemptions (id, merchant_id, discount_id, customer_id, checkout_session_id, status, currency, discount_amount, reserved_at, released_at, release_reason)
		SELECT uuidv7(), $1, $2, $3, cs.id, 'released', 'USD', 100, cs.expired_at - interval '1 hour', cs.expired_at, 'session_expired'
		FROM billing.checkout_sessions cs WHERE cs.merchant_id = $1`, m1, disc1, sampleCust)

	inc1 := uuid.New()
	must(`INSERT INTO billing.incidents (id, merchant_id, type, subject, severity, state, needs_person, psp_id, rail) VALUES ($1, $2, 'hold.psp', 'auth', 'high', 'open', true, $3, 'stripe')`, inc1, m1, psp1)
	must(`INSERT INTO billing.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at, blocked_by)
		SELECT $1, id, CASE WHEN rn > 2950 THEN $3::uuid ELSE $2::uuid END,
			CASE WHEN rn <= 20 THEN ARRAY['import']::text[] ELSE ARRAY['unverified']::text[] END,
			$4::timestamptz - (rn * interval '1 minute'),
			CASE WHEN rn <= 20 THEN NULL ELSE $5::uuid END
		FROM (SELECT id, row_number() OVER () AS rn FROM billing.subscriptions WHERE merchant_id = $1) s`, m1, psp1, psp2, now, inc1)

	must(`VACUUM ANALYZE billing.customers, billing.notifier_contacts, billing.subscriptions, billing.payment_attempts, billing.subscription_changes, billing.invoices, billing.payments, billing.mrr_log, billing.import_records, billing.actions, billing.discount_redemptions, billing.checkout_sessions, billing.psp_reads`)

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
			name:        "subscription_changes compileUnconfirmed",
			wantIndexes: []string{"subscription_changes_unverified_status_idx"},
			sql:         `SELECT DISTINCT t.subscription_id FROM billing.subscription_changes t WHERE t.merchant_id = $1 AND t.kind = 'status' AND t.to_status = 'unverified'`,
			args:        []any{m1},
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
			name:        "payments MarkChargebackRecoveries reverses_payment_id",
			wantIndexes: []string{"payments_reverses_payment_id_idx"},
			sql:         `SELECT id FROM billing.payments WHERE merchant_id = $1 AND reversal_kind = 'dispute_reversal' AND receivable_change IS NULL AND metadata ->> 'reverses_payment_id' = $2`,
			args:        []any{m1, unrecoveredPay.String()},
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
			name:        "mrr_log bookThroughSQL",
			wantIndexes: []string{"mrr_log_imported_level_subscription_idx"},
			sql:         `SELECT 1 FROM billing.mrr_log ml JOIN billing.subscriptions s ON s.merchant_id = ml.merchant_id AND s.id = ml.subscription_id WHERE ml.merchant_id = $1 AND ml.kind = 'level' AND ml.imported IS TRUE AND s.psp_id = $2 AND s.deleted_at IS NULL`,
			args:        []any{m1, psp2},
		},
		{
			name:        "import_records ProviderReadProgress",
			wantIndexes: []string{"import_records_psp_read_idx"},
			sql:         `SELECT r.psp_id, count(DISTINCT r.object_id) FILTER (WHERE r.state IN ('awaiting_schedule', 'awaiting_read')), count(DISTINCT r.object_id) FILTER (WHERE r.state IN ('read', 'unresolved')), count(DISTINCT r.object_id) FILTER (WHERE r.state IN ('read', 'unresolved') AND r.updated_at >= now() - interval '1 hour') FROM billing.import_records r WHERE r.merchant_id = $1 AND r.psp_id = ANY($2::uuid[]) AND r.kind = 'subscription' AND r.state IN ('awaiting_schedule', 'awaiting_read', 'read', 'unresolved') GROUP BY r.psp_id`,
			args:        []any{m1, []uuid.UUID{psp2}},
		},
		{
			name:        "import_records ListPSPImportCustomerRecords",
			wantIndexes: []string{"import_records_import_customer_idx"},
			sql:         `SELECT * FROM billing.import_records WHERE merchant_id = $1 AND import_id = $2 AND customer_id = ANY($3::uuid[]) AND state NOT IN ('unmatched', 'conflict', 'blocked') ORDER BY customer_id, kind, id`,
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
				SELECT lower(n.email) AS email FROM billing.notifier_contacts n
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
			name:        "actions ListProviderIntents",
			wantIndexes: []string{"actions_merchant_created_at_id_idx"},
			sql:         `SELECT * FROM billing.actions WHERE merchant_id = $1 ORDER BY created_at DESC, id LIMIT 50 OFFSET 0`,
			args:        []any{m1},
		},
		{
			name:        "discount_redemptions retention NOT EXISTS",
			wantIndexes: []string{"discount_redemptions_checkout_session_idx"},
			sql:         `SELECT 1 FROM billing.checkout_sessions c WHERE c.merchant_id = $1 AND c.status = 'expired' AND c.payment_id IS NULL AND c.collection_id IS NULL AND c.expired_at < $2 AND NOT EXISTS (SELECT 1 FROM billing.discount_redemptions dr WHERE dr.merchant_id = c.merchant_id AND dr.checkout_session_id = c.id) LIMIT 1`,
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
				(r.reasons <> '{unverified}')::boolean AS preparatory
			FROM billing.psp_reads r
			JOIN billing.subscriptions s ON s.merchant_id = r.merchant_id AND s.id = r.subscription_id
			WHERE r.merchant_id = $1 AND r.psp_id = $2 AND r.due_at <= $3 AND r.blocked_by IS NULL
			ORDER BY (s.status = 'canceled' OR s.deleted_at IS NOT NULL),
				('unverified' = ANY(r.reasons) AND r.attempts = 0 AND NOT r.reasons && '{import,resolve_schedule,roster}') DESC,
				CASE WHEN s.status = 'canceled' OR s.deleted_at IS NOT NULL THEN COALESCE(s.ended_at, s.canceled_at) END DESC NULLS LAST,
				r.due_at,
				CASE WHEN s.status = 'canceled' OR s.deleted_at IS NOT NULL THEN r.subscription_id END DESC NULLS LAST,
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
			name:        "notifier_contacts LandBookContacts username",
			wantIndexes: []string{"notifier_contacts_user_name_idx"},
			sql:         `SELECT o.customer_id FROM billing.notifier_contacts o WHERE o.merchant_id = $1 AND lower(o.user_name) = lower($2) AND o.customer_id <> $3`,
			args:        []any{m1, "user_42", uuid.Nil},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := explainPlan(tc.sql, tc.args...)
			for _, want := range tc.wantIndexes {
				require.Contains(t, plan, want, "expected index %s in plan:\n%s", want, plan)
			}
			if len(tc.wantIndexes) == 1 && tc.wantIndexes[0] == "import_records_psp_read_idx" {
				require.NotContains(t, plan, "Seq Scan", "expected index-backed plan for ProviderReadProgress:\n%s", plan)
				require.NotContains(t, plan, "Sort", "expected sort-free plan for ProviderReadProgress:\n%s", plan)
			}
		})
	}
}
