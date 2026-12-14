package migrate

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

func TestBaselineSchemaRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0001_schema.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	for _, want := range []string{
		"CREATE SCHEMA IF NOT EXISTS tenant_billing;",
		"CREATE TABLE tenant_billing.card_vaults",
		"CREATE TABLE tenant_billing.solana_plans",
		"CREATE TABLE tenant_billing.provider_schedules",
		"CREATE TABLE tenant_billing.customer_contacts",
		"CREATE TABLE tenant_billing.retired_credentials",
		"CREATE TABLE tenant_billing.credit_balances",
		"CREATE FUNCTION tenant_billing.guard_credit_balance()",
		"CREATE FUNCTION tenant_billing.subscription_is_live_engine",
		"CREATE TABLE tenant_billing.subscription_items",
		"CREATE FUNCTION tenant_billing.guard_subscription_item()",
		"CREATE FUNCTION tenant_billing.guard_finalized_invoice_facts()",
		"SET search_path TO 'pg_catalog', 'tenant_billing', 'pg_temp'",
		"CREATE TABLE tenant_billing.credit_grants",
		"CREATE FUNCTION tenant_billing.guard_credit_grant_facts()",
		"CREATE TABLE tenant_billing.credit_transactions",
		"CREATE FUNCTION tenant_billing.check_billing_restore_balances(p_merchant uuid)",
		"CREATE TABLE tenant_billing.actions",
		"CREATE TABLE tenant_billing.payment_collections",
		"CREATE TABLE tenant_billing.customer_discounts",
		"CREATE TABLE tenant_billing.merchant_document_sequences",
		"CREATE TABLE tenant_billing.credit_notes",
		"CREATE TABLE tenant_billing.shipping_rates",
		"CREATE TABLE tenant_billing.customer_addresses",
		"CREATE TABLE tenant_billing.usage_sessions",
		"CREATE TABLE tenant_billing.allowance_charge_checkpoints",
		"CREATE TABLE tenant_billing.mrr_recompute_queue",
		"CREATE TABLE tenant_billing.mrr_movements",
		"CREATE TABLE tenant_billing.mrr_movement_lines",
		"CREATE TABLE tenant_billing.mrr_cancel_episodes",
		"CREATE TABLE tenant_billing.mrr_rollup_hourly",
		"CREATE TABLE tenant_billing.mrr_checkpoint_daily",
		"CREATE TABLE tenant_billing.mrr_checkpoint_watermark",
		"CREATE TABLE tenant_billing.mrr_cohort_monthly",
		"CREATE TABLE tenant_billing.mrr_retention_monthly",
		"COMMENT ON INDEX tenant_billing.customers_created_at_id_idx",
		"COMMENT ON INDEX tenant_billing.payment_attempts_merchant_renewal_due_at_idx",
		"COMMENT ON INDEX tenant_billing.subscription_changes_renewal_missed_due_idx",
		"COMMENT ON INDEX tenant_billing.payments_psp_occurred_at_idx",
		"COMMENT ON INDEX tenant_billing.payments_overpayment_of_idx",
		"COMMENT ON INDEX tenant_billing.payments_reverses_payment_id_idx",
		"COMMENT ON INDEX tenant_billing.payments_dispute_reversal_receivable_change_at_idx",
		"COMMENT ON INDEX tenant_billing.invoices_usage_voided_at_idx",
		"COMMENT ON INDEX tenant_billing.import_records_psp_read_idx",
		"COMMENT ON INDEX tenant_billing.import_records_import_customer_idx",
		"COMMENT ON INDEX tenant_billing.import_records_customer_id_idx",
		"COMMENT ON INDEX tenant_billing.import_records_manual_customer_id_idx",
		"COMMENT ON INDEX tenant_billing.import_records_unmatched_idx",
		"COMMENT ON INDEX tenant_billing.import_records_manual_price_id_idx",
		"COMMENT ON INDEX tenant_billing.actions_merchant_created_at_id_idx",
		"COMMENT ON INDEX tenant_billing.discount_redemptions_checkout_session_idx",
		"COMMENT ON INDEX tenant_billing.psp_reads_psp_id_idx",
		"COMMENT ON INDEX tenant_billing.psp_reads_unblocked_due_idx",
		"COMMENT ON INDEX tenant_billing.psp_reads_preparatory_due_idx",
		"COMMENT ON INDEX tenant_billing.customer_contacts_user_name_idx",
		"COMMENT ON INDEX tenant_billing.payment_methods_unverified_idx",
		"COMMENT ON INDEX tenant_billing.payment_methods_retention_due_idx",
		"COMMENT ON INDEX tenant_billing.retired_credentials_retention_due_idx",
		"COMMENT ON INDEX tenant_billing.disputes_unverified_idx",
		"COMMENT ON INDEX tenant_billing.provider_schedules_psp_status_idx",
	} {
		require.Contains(t, relocated, want)
	}

	// Strip SQL line comments and single-quoted literals so only executable
	// identifiers are checked for surviving billing.* references.
	stripped := stripSQLCommentsAndStrings(relocated)
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)

	// Verify incremental migration 0002 relocates cleanly to another schema.
	raw0002, err := fs.ReadFile(postgresmigrations.FS, "0002_single_owner_dunning_state.up.sql")
	require.NoError(t, err)
	relocated0002, err := sqlschema.Rewrite(string(raw0002), "tenant_billing")
	require.NoError(t, err)
	require.Contains(t, relocated0002, "CREATE FUNCTION tenant_billing.derive_dunning_state(")
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripSQLCommentsAndStrings(relocated0002))

	// Verify incremental migration 0003 relocates cleanly to another schema.
	raw0003, err := fs.ReadFile(postgresmigrations.FS, "0003_fold_card_charge_collections.up.sql")
	require.NoError(t, err)
	relocated0003, err := sqlschema.Rewrite(string(raw0003), "tenant_billing")
	require.NoError(t, err)
	require.Contains(t, relocated0003, "ON tenant_billing.actions (merchant_id, invoice_id)")
	require.Contains(t, relocated0003, "DROP INDEX tenant_billing.payment_collections_action_id_idx;")
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripSQLCommentsAndStrings(relocated0003))

	// Verify incremental migration 0005 relocates cleanly to another schema.
	raw0005, err := fs.ReadFile(postgresmigrations.FS, "0005_collapse_mrr_projection.up.sql")
	require.NoError(t, err)
	relocated0005, err := sqlschema.Rewrite(string(raw0005), "tenant_billing")
	require.NoError(t, err)
	require.Contains(t, relocated0005, "ON tenant_billing.mrr_movements")
	require.Contains(t, relocated0005, "ON tenant_billing.mrr_movement_lines")
	require.Contains(t, relocated0005, "DROP TABLE tenant_billing.mrr_log,")
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripSQLCommentsAndStrings(relocated0005))

	// Verify incremental migration 0009 relocates cleanly to another schema.
	raw0009, err := fs.ReadFile(postgresmigrations.FS, "0009_subscription_facts.up.sql")
	require.NoError(t, err)
	relocated0009, err := sqlschema.Rewrite(string(raw0009), "tenant_billing")
	require.NoError(t, err)
	require.Contains(t, relocated0009, "CREATE TABLE tenant_billing.subscription_facts")
	require.Contains(t, relocated0009, "CREATE TABLE tenant_billing.provider_schedule_observations")
	require.Contains(t, relocated0009, "tenant_billing.rail_subscription_key(rail, rail_subscription_id)")
	require.Contains(t, relocated0009, "EXECUTE FUNCTION tenant_billing.reject_immutable_billing_fact();")
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripSQLCommentsAndStrings(relocated0009))
}

func stripSQLCommentsAndStrings(sql string) string {
	var out strings.Builder
	out.Grow(len(sql))
	for i := 0; i < len(sql); i++ {
		switch {
		case sql[i] == '\'':
			for i++; i < len(sql); i++ {
				if sql[i] == '\'' {
					if i+1 < len(sql) && sql[i+1] == '\'' {
						i++
						continue
					}
					break
				}
			}
			out.WriteByte(' ')
		case strings.HasPrefix(sql[i:], "--"):
			if j := strings.IndexByte(sql[i:], '\n'); j >= 0 {
				i += j
				out.WriteByte('\n')
			} else {
				return out.String()
			}
		default:
			out.WriteByte(sql[i])
		}
	}
	return out.String()
}

func TestBaselineSchemaConstraints(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	if adminDSN == "" {
		adminDSN = strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	}
	if adminDSN == "" {
		t.Skip("OPENRAILS_E2E_DSN and OPENRAILS_CRITICAL_DSN are not set")
	}

	ctx := t.Context()
	adminConn, err := pgx.Connect(ctx, adminDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

	dbName := "openrails_base0001_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	quotedDB := pgx.Identifier{dbName}.Sanitize()
	_, err = adminConn.Exec(ctx, "CREATE DATABASE "+quotedDB)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := adminConn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+quotedDB+" WITH (FORCE)")
		require.NoError(t, err)
	})

	targetURL, err := url.Parse(adminDSN)
	require.NoError(t, err)
	targetURL.Path = "/" + dbName

	pool, err := pgxpool.New(ctx, targetURL.String())
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, Apply(ctx, pool, Options{Logger: logger}))
	require.NoError(t, Apply(ctx, pool, Options{Schema: "alt_billing", Logger: logger}))

	// Retired objects must not exist in the v0.296.0 baseline.
	for _, rel := range []string{
		"billing.webhook_deliveries",
		"billing.webhook_endpoints",
		"billing.tax_rates",
		"billing.failed_usage_totals",
		"billing.tier_changes",
		"billing.provider_intents",
		"billing.invoice_number_seq",
	} {
		var reg *string
		require.NoError(t, pool.QueryRow(ctx, "SELECT to_regclass($1)::text", rel).Scan(&reg))
		require.Nil(t, reg, "%s must not exist in baseline", rel)
	}

	// Retired tax_rate_id columns must not exist on tax line tables.
	for _, tbl := range []string{"checkout_session_tax_lines", "invoice_tax_lines"} {
		var cnt int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			 WHERE table_schema = 'billing' AND table_name = $1 AND column_name = 'tax_rate_id'`, tbl,
		).Scan(&cnt))
		require.Equal(t, 0, cnt, "tax_rate_id must not exist on billing.%s", tbl)
	}

	merchantID := uuid.New()
	_, err = pool.Exec(ctx,
		"INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')",
		merchantID, "base-"+merchantID.String()[:8],
	)
	require.NoError(t, err)

	customerID := uuid.New()
	_, err = pool.Exec(ctx,
		"INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)",
		merchantID, customerID,
	)
	require.NoError(t, err)

	// Retired audit object types are rejected (23514); active ones succeed.
	var pgErr *pgconn.PgError
	for _, retired := range []string{"webhook_endpoint", "tax_rate"} {
		_, err = pool.Exec(ctx,
			`INSERT INTO billing.merchant_config_changes
				(merchant_id, actor, source, object_type, object_id, action, changes)
			VALUES ($1, 'staff:operator', 'api', $2, 'obj_1', 'create', '{"version":1,"fields":{}}'::jsonb)`,
			merchantID, retired,
		)
		require.Error(t, err)
		require.True(t, errors.As(err, &pgErr))
		require.Equal(t, "23514", pgErr.Code)
	}
	for _, allowed := range []string{"merchant", "tax_provider", "shipping_rate"} {
		_, err = pool.Exec(ctx,
			`INSERT INTO billing.merchant_config_changes
				(merchant_id, actor, source, object_type, object_id, action, changes)
			VALUES ($1, 'staff:operator', 'api', $2, 'obj_ok', 'create', '{"version":1,"fields":{}}'::jsonb)`,
			merchantID, allowed,
		)
		require.NoError(t, err)
	}

	// tax_provider = 'manual' is rejected on invoices (23514).
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.invoices
			(merchant_id, id, customer_id, origin, status, payment_status, currency,
			 subtotal, discount_amount, shipping_amount, shipping_provider,
			 tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total, number, finalized_at, collection_method)
		VALUES ($1, $2, $3, 'merchant', 'open', 'requires_payment_method', 'USD',
		        10000000, 0, 0, 'none', 0, 0, 'manual', 'none', 10000000, 1, now(), 'send_invoice')`,
		merchantID, uuid.New(), customerID,
	)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	// Finalized invoice tax snapshot columns are immutable via guard_finalized_invoice_facts (23514).
	extInvID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.invoices
			(merchant_id, id, customer_id, origin, status, payment_status, currency,
			 subtotal, discount_amount, shipping_amount, shipping_provider,
			 tax_amount, tax_inclusive_amount, tax_provider, tax_provider_key, tax_behavior, tax_valuation,
			 tax_exempt, total, number, finalized_at, collection_method)
		VALUES ($1, $2, $3, 'merchant', 'open', 'requires_payment_method', 'SOL',
		        100000000, 0, 0, 'none', 0, 8000000, 'external', 'primary-tax', 'inclusive',
		        '{"source_currency":"SOL","target_currency":"USD","rate":"180.50","source":"pyth"}'::jsonb,
		        'none', 100000000, 2, now(), 'send_invoice')`,
		merchantID, extInvID, customerID,
	)
	require.NoError(t, err)

	for _, colUpdate := range []string{
		"tax_provider_key = 'other-tax'",
		"tax_behavior = 'exclusive'",
		"tax_valuation = '{\"source_currency\":\"SOL\",\"target_currency\":\"USD\",\"rate\":\"200.00\",\"source\":\"pyth\"}'::jsonb",
	} {
		_, err = pool.Exec(ctx, "UPDATE billing.invoices SET "+colUpdate+" WHERE merchant_id = $1 AND id = $2", merchantID, extInvID)
		require.Error(t, err, "mutating %s on finalized invoice must fail", colUpdate)
		require.True(t, errors.As(err, &pgErr))
		require.Equal(t, "23514", pgErr.Code)
	}

	// Migration 0006 / 0015 constraints: psp_refresh_watermarks is consolidated into
	// psp_sync_state with psp_sync_state_transactions_rows_read_check and
	// psp_sync_state_card_vault_check covering watermark columns, plus guard_subscription_item.
	var watermarksTable *string
	require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('billing.psp_refresh_watermarks')::text`).Scan(&watermarksTable))
	require.Nil(t, watermarksTable, "billing.psp_refresh_watermarks must be dropped by migration 0015")

	pspID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
		 VALUES ($1, $2, 'stripe-1', 'stripe', 'test', 'acct_test')`,
		merchantID, pspID,
	)
	require.NoError(t, err)

	// transactions_rows_read without transactions_watermark_at is rejected (23514).
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.psp_sync_state (merchant_id, psp_id, history_watermark_at, transactions_rows_read)
		 VALUES ($1, $2, now(), 1)`,
		merchantID, pspID,
	)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	// Negative transactions_rows_read is rejected even when transactions_watermark_at is set (23514).
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.psp_sync_state (merchant_id, psp_id, transactions_watermark_at, transactions_rows_read)
		 VALUES ($1, $2, now(), -1)`,
		merchantID, pspID,
	)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	// transactions_watermark_at with non-negative transactions_rows_read is accepted.
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.psp_sync_state (merchant_id, psp_id, transactions_watermark_at, transactions_rows_read)
		 VALUES ($1, $2, now(), 42)`,
		merchantID, pspID,
	)
	require.NoError(t, err)

	// Custodian rows in psp_sync_state reject vault_hydration_state/residual_sweep_state
	// and all PSP watermark columns (23514).
	vaultID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.card_vaults (merchant_id, id, key, kind, environment, account_id)
		 VALUES ($1, $2, 'cv-1', 'basis_theory', 'test', 'acc-1')`,
		merchantID, vaultID,
	)
	require.NoError(t, err)
	for _, colVal := range []string{
		"vault_hydration_state = 'queued'",
		"events_watermark_at = now()",
		"applied_events_watermark_at = now()",
		"completed_events_watermark_at = now()",
		"history_watermark_at = now()",
		"history_rows_watermark_at = now()",
		"transactions_watermark_at = now()",
		"roster_watermark_at = now()",
	} {
		col, val, _ := strings.Cut(colVal, " = ")
		_, err = pool.Exec(ctx,
			`INSERT INTO billing.psp_sync_state (merchant_id, card_vault_id, `+col+`)
			 VALUES ($1, $2, `+val+`)`,
			merchantID, vaultID,
		)
		require.Error(t, err, "custodian row must reject %s", col)
		require.True(t, errors.As(err, &pgErr))
		require.Equal(t, "23514", pgErr.Code)
	}

	// guard_subscription_item propagates subscription_live_engine via sync trigger and still enforces
	// the parent invariant on direct UPDATE of subscription_items.
	prodID := uuid.New()
	priceID := uuid.New()
	subID := uuid.New()
	itemID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.products (merchant_id, id, key, display_name, tier_rank, archived)
		 VALUES ($1, $2, 'prod-1', 'Prod 1', 0, false)`,
		merchantID, prodID,
	)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.prices (merchant_id, id, product_id, key, kind, currency, amount, billing_interval_hours, archived, revision, public_id, edits)
		 VALUES ($1, $2, $3, 'price-1', 'fixed', 'USD', 1000000, 720, false, 1, 'prc_test_1', 0)`,
		merchantID, priceID, prodID,
	)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.subscriptions
		    (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, status, started_at, current_period_starts_at, current_period_ends_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'stripe', 'engine', true, 'active', now(), now(), now() + interval '30 days')`,
		merchantID, subID, customerID, prodID, priceID, pspID,
	)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.subscription_items (merchant_id, id, subscription_id, customer_id, "position", is_primary, product_id, price_id)
		 VALUES ($1, $2, $3, $4, 0, true, $5, $6)`,
		merchantID, itemID, subID, customerID, prodID, priceID,
	)
	require.NoError(t, err)

	var liveFlag bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT subscription_live_engine FROM billing.subscription_items WHERE merchant_id = $1 AND id = $2`, merchantID, itemID).Scan(&liveFlag))
	require.True(t, liveFlag)

	// Ending the subscription flips subscription_live_engine to false through the sync trigger.
	_, err = pool.Exec(ctx, `UPDATE billing.subscriptions SET status = 'ended', end_reason = 'user', canceled_at = now(), ended_at = now() WHERE merchant_id = $1 AND id = $2`, merchantID, subID)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT subscription_live_engine FROM billing.subscription_items WHERE merchant_id = $1 AND id = $2`, merchantID, itemID).Scan(&liveFlag))
	require.False(t, liveFlag)

	// Direct UPDATE trying to spoof subscription_live_engine = true on an ended subscription
	// does NOT short-circuit (pg_trigger_depth() = 1) and is corrected back to false.
	_, err = pool.Exec(ctx, `UPDATE billing.subscription_items SET subscription_live_engine = true WHERE merchant_id = $1 AND id = $2`, merchantID, itemID)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT subscription_live_engine FROM billing.subscription_items WHERE merchant_id = $1 AND id = $2`, merchantID, itemID).Scan(&liveFlag))
	require.False(t, liveFlag, "direct UPDATE must not bypass guard_subscription_item")

	// Migration 0007 / 0019 constraints: merchants drops cancel_window_* columns
	// and migration 0019 drops billing.merchant_cancel_windows altogether.
	for _, col := range []string{"cancel_window_started_at", "cancels_in_window"} {
		var cnt int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			 WHERE table_schema = 'billing' AND table_name = 'merchants' AND column_name = $1`, col,
		).Scan(&cnt))
		require.Equal(t, 0, cnt, "%s must be removed from billing.merchants", col)
	}

	var cancelWindowsTable *string
	require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('billing.merchant_cancel_windows')::text`).Scan(&cancelWindowsTable))
	require.Nil(t, cancelWindowsTable, "billing.merchant_cancel_windows must be dropped by migration 0019")

	sessionID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.usage_sessions (id, merchant_id, customer_id, reference, currency, rate_per_hour, overdraft_amount, started_at, posted_through_at, posted_amount)
		 VALUES ($1, $2, $3, 'sess-0007', 'USD', 360000, 0, now() - interval '1 hour', now() - interval '1 hour', 0)`,
		sessionID, merchantID, customerID,
	)
	require.NoError(t, err)

	usageInvID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.invoices
			(merchant_id, id, customer_id, origin, status, payment_status, currency,
			 subtotal, discount_amount, shipping_amount, shipping_provider,
			 tax_amount, tax_inclusive_amount, tax_provider, tax_exempt, total, amount_paid,
			 period_starts_at, period_ends_at, due_at, collection_method,
			 tax, billing_contacts, dunning_declines, dunning_transient_declines)
		VALUES ($1, $2, $3, 'usage', 'draft', 'requires_payment_method', 'USD',
		        0, 0, 0, 'none', 0, 0, 'none', 'none', 0, 0,
		        now() - interval '1 hour', now(), now(), 'send_invoice',
		        '{}'::jsonb, '[]'::jsonb, 0, 0)`,
		merchantID, usageInvID, customerID,
	)
	require.NoError(t, err)

	// Old source 'running_charge' is rejected by invoice_lines_usage_check (23514).
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.invoice_lines
			(merchant_id, id, invoice_id, customer_id, "position", description, unit_amount, amount, source,
			 usage_session_id, period_starts_at, period_ends_at, credit)
		VALUES ($1, $2, $3, $4, 0, 'sess-0007', 1000, 1000, 'running_charge',
		        $5, now() - interval '1 hour', now(), 0)`,
		merchantID, uuid.New(), usageInvID, customerID, sessionID,
	)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	// Aligned source 'usage_session' is accepted.
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.invoice_lines
			(merchant_id, id, invoice_id, customer_id, "position", description, unit_amount, amount, source,
			 usage_session_id, period_starts_at, period_ends_at, credit)
		VALUES ($1, $2, $3, $4, 0, 'sess-0007', 1000, 1000, 'usage_session',
		        $5, now() - interval '1 hour', now(), 0)`,
		merchantID, uuid.New(), usageInvID, customerID, sessionID,
	)
	require.NoError(t, err)

	// Migration 0008: actions.intent_type = 'card_sale' computes category = 'charge',
	// while legacy 'nmi_sale' falls into 'provider_write'.
	var cat string
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO billing.actions
			(merchant_id, rail, intent_type, idempotency_key, status, next_attempt_at, origin, psp_id)
		 VALUES ($1, 'stripe', 'card_sale', 'card_sale:test-0008', 'pending', now(), 'user', $2)
		 RETURNING category`,
		merchantID, pspID,
	).Scan(&cat))
	require.Equal(t, "charge", cat)

	// Migration 0010 / 0014 constraints: reject retired status values and
	// enforce orthogonal dunning_state / end_reason invariants; sub_status,
	// cancel_type, and provider_schedules.cancel_kind are dropped.
	for _, badStatus := range []string{"pending", "awaiting_method", "unverified", "canceled"} {
		_, err = pool.Exec(ctx, `UPDATE billing.subscriptions SET status = $3 WHERE merchant_id = $1 AND id = $2`, merchantID, subID, badStatus)
		require.Error(t, err)
		require.True(t, errors.As(err, &pgErr))
		require.Equal(t, "23514", pgErr.Code)
	}
	for _, col := range []string{"sub_status", "cancel_type", "dunning_state"} {
		var cnt int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			 WHERE table_schema = 'billing' AND table_name = 'subscriptions' AND column_name = $1`, col,
		).Scan(&cnt))
		require.Equal(t, 0, cnt, "%s must be dropped from billing.subscriptions", col)
	}
	var cancelKindCnt int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = 'billing' AND table_name = 'provider_schedules' AND column_name = 'cancel_kind'`,
	).Scan(&cancelKindCnt))
	require.Equal(t, 0, cancelKindCnt, "cancel_kind must be dropped from billing.provider_schedules")

	// Verify billing.derive_dunning_state matches every documented mapping.
	for _, tc := range []struct {
		status, policy string
		hasCase        bool
		wait           any
		resumedAt      any
		declines       any
		transient      any
		want           any
	}{
		{"active", "engine", true, "payment_method", nil, 0, 0, nil},
		{"past_due", "engine", false, nil, nil, nil, nil, "awaiting_method"},
		{"past_due", "nmi_schedule", false, nil, nil, nil, nil, "retrying"},
		{"past_due", "nmi_schedule", true, "payment_method", nil, 0, 0, "awaiting_method"},
		{"past_due", "engine", true, "advice", nil, 1, 0, "issuer_deferred"},
		{"past_due", "nmi_schedule", true, nil, "2026-12-01T00:00:00Z", 0, 0, "resumed_backlog"},
		{"past_due", "nmi_schedule", true, nil, "2026-12-01T00:00:00Z", 1, 0, "retrying"},
		{"past_due", "nmi_schedule", true, "provider", nil, 1, 0, "retrying"},
	} {
		var got *string
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT billing.derive_dunning_state($1, $2, $3, $4::text, $5::timestamptz, $6::int, $7::int)`,
			tc.status, tc.policy, tc.hasCase, tc.wait, tc.resumedAt, tc.declines, tc.transient,
		).Scan(&got))
		if tc.want == nil {
			require.Nil(t, got)
		} else {
			require.NotNil(t, got)
			require.Equal(t, tc.want, *got)
		}
	}

	// Reject end_reason on non-CAPE active or past_due subscriptions.
	_, err = pool.Exec(ctx, `UPDATE billing.subscriptions SET status = 'active', cancel_at_period_end = false, end_reason = 'user', canceled_at = NULL, ended_at = NULL WHERE merchant_id = $1 AND id = $2`, merchantID, subID)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	_, err = pool.Exec(ctx, `UPDATE billing.subscriptions SET status = 'past_due', cancel_at_period_end = false, end_reason = 'dunning_exhausted', canceled_at = NULL, ended_at = NULL WHERE merchant_id = $1 AND id = $2`, merchantID, subID)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	// Reject NULL end_reason on ended or cancel_at_period_end subscriptions.
	_, err = pool.Exec(ctx, `UPDATE billing.subscriptions SET status = 'ended', cancel_at_period_end = false, end_reason = NULL, canceled_at = now(), ended_at = now() WHERE merchant_id = $1 AND id = $2`, merchantID, subID)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	_, err = pool.Exec(ctx, `UPDATE billing.subscriptions SET status = 'active', cancel_at_period_end = true, end_reason = NULL, canceled_at = now(), ended_at = NULL WHERE merchant_id = $1 AND id = $2`, merchantID, subID)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	// Derived subscription and grace rows are forbidden in product_access (product_access_source_type_check).
	for _, forbidden := range []string{"subscription", "grace"} {
		_, err = pool.Exec(ctx,
			`INSERT INTO billing.product_access
				(id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at)
			 VALUES ($1, $2, $3, $4, $5, $6, now(), now() + interval '1 day')`,
			uuid.New(), merchantID, customerID, prodID, forbidden, subID.String(),
		)
		pgErr = nil
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "23514", pgErr.Code)
		require.Equal(t, "product_access_source_type_check", pgErr.ConstraintName)
	}

	// Engine-owned ended subscriptions require ended_at IS NOT NULL (subscriptions_ended_requires_ended_at_check).
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.subscriptions
			(merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
			 status, end_reason, ended_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, 'stripe', 'engine', true, 'ended', 'user', NULL, NULL)`,
		merchantID, uuid.New(), customerID, prodID, pspID,
	)
	pgErr = nil
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)
	require.Equal(t, "subscriptions_ended_requires_ended_at_check", pgErr.ConstraintName)

	// Unread imported provider subscriptions may still land with ended_at IS NULL until their first provider read.
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.subscriptions
			(merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription,
			 status, end_reason, ended_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, 'stripe', 'provider', false, 'ended', 'unknown', NULL, NULL)`,
		merchantID, uuid.New(), customerID, prodID, pspID,
	)
	require.NoError(t, err)

	// Migration 0012 constraints: merchant environment defaults to 'live',
	// rejects unknown environments and self-pairing, and allows one live + one
	// test row sharing a slug while rejecting duplicate (slug, environment).
	var env string
	require.NoError(t, pool.QueryRow(ctx, `SELECT environment FROM billing.merchants WHERE id = $1`, merchantID).Scan(&env))
	require.Equal(t, "live", env)

	_, err = pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, environment, status) VALUES ($1, 'bad-env', 'staging', 'active')`, uuid.New())
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	_, err = pool.Exec(ctx, `UPDATE billing.merchants SET paired_merchant_id = id WHERE id = $1`, merchantID)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	var slug string
	require.NoError(t, pool.QueryRow(ctx, `SELECT slug FROM billing.merchants WHERE id = $1`, merchantID).Scan(&slug))
	testMerchantID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, environment, status, paired_merchant_id) VALUES ($1, $2, 'test', 'active', $3)`, testMerchantID, slug, merchantID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE billing.merchants SET paired_merchant_id = $2 WHERE id = $1`, merchantID, testMerchantID)
	require.NoError(t, err)

	_, err = pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, environment, status) VALUES ($1, $2, 'test', 'active')`, uuid.New(), slug)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23505", pgErr.Code)

	// Migration 0003 constraints: payment_collections drops action_id, rejects
	// card_charge and processing; actions enforces actions_collection_bound_check;
	// invoices/checkout_sessions enforce mutual exclusion between collection_id
	// and collection_action_id.
	var actionIDColCnt int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = 'billing' AND table_name = 'payment_collections' AND column_name = 'action_id'`,
	).Scan(&actionIDColCnt))
	require.Equal(t, 0, actionIDColCnt, "action_id must be dropped from billing.payment_collections")

	_, err = pool.Exec(ctx,
		`INSERT INTO billing.payment_collections
			(merchant_id, rail, collection_type, psp_id, customer_id, invoice_id, amount, currency, status, expires_at)
		 VALUES ($1, 'stripe', 'card_charge', $2, $3, $4, 1000000, 'USD', 'requires_action', now() + interval '1 hour')`,
		merchantID, pspID, customerID, extInvID,
	)
	pgErr = nil
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)
	require.Equal(t, "payment_collections_collection_type_check", pgErr.ConstraintName)

	_, err = pool.Exec(ctx,
		`INSERT INTO billing.payment_collections
			(merchant_id, rail, collection_type, psp_id, customer_id, invoice_id, amount, currency, status)
		 VALUES ($1, 'stripe', 'stripe_checkout', $2, $3, $4, 1000000, 'USD', 'processing')`,
		merchantID, pspID, customerID, extInvID,
	)
	pgErr = nil
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)
	require.Equal(t, "payment_collections_status_check", pgErr.ConstraintName)

	_, err = pool.Exec(ctx,
		`INSERT INTO billing.actions
			(merchant_id, rail, intent_type, idempotency_key, status, next_attempt_at, origin, psp_id, collection_bound_at)
		 VALUES ($1, 'stripe', 'card_sale', 'card_sale:bound-no-payable', 'pending', now(), 'user', $2, now())`,
		merchantID, pspID,
	)
	pgErr = nil
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)
	require.Equal(t, "actions_collection_bound_check", pgErr.ConstraintName)
}
