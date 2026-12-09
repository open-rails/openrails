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
		"CREATE TABLE tenant_billing.invoice_counters",
		"CREATE FUNCTION tenant_billing.subscription_is_live_engine",
		"CREATE TABLE tenant_billing.subscription_items",
		"CREATE FUNCTION tenant_billing.guard_finalized_invoice_facts()",
		"SET search_path TO 'pg_catalog', 'tenant_billing', 'pg_temp'",
		"CREATE TABLE tenant_billing.actions",
		"CREATE TABLE tenant_billing.payment_collections",
		"CREATE TABLE tenant_billing.credit_notes",
		"CREATE TABLE tenant_billing.shipping_rates",
		"CREATE TABLE tenant_billing.customer_addresses",
		"CREATE TABLE tenant_billing.mrr_recompute_queue",
		"CREATE TABLE tenant_billing.mrr_item_intervals",
		"CREATE TABLE tenant_billing.mrr_movements",
		"CREATE TABLE tenant_billing.mrr_movement_lines",
		"CREATE TABLE tenant_billing.mrr_cancel_episodes",
		"CREATE TABLE tenant_billing.mrr_risk_cases",
		"CREATE TABLE tenant_billing.mrr_rollup_hourly",
		"CREATE TABLE tenant_billing.mrr_checkpoint_daily",
		"CREATE TABLE tenant_billing.mrr_checkpoint_watermark",
		"CREATE TABLE tenant_billing.mrr_cohort_monthly",
		"CREATE TABLE tenant_billing.mrr_retention_monthly",
		"COMMENT ON INDEX tenant_billing.customers_created_at_id_idx",
		"COMMENT ON INDEX tenant_billing.payment_attempts_merchant_renewal_due_at_idx",
		"COMMENT ON INDEX tenant_billing.subscription_changes_renewal_missed_due_idx",
		"COMMENT ON INDEX tenant_billing.subscription_changes_unverified_status_idx",
		"COMMENT ON INDEX tenant_billing.payments_psp_occurred_at_idx",
		"COMMENT ON INDEX tenant_billing.payments_overpayment_of_idx",
		"COMMENT ON INDEX tenant_billing.payments_reverses_payment_id_idx",
		"COMMENT ON INDEX tenant_billing.payments_dispute_reversal_receivable_change_at_idx",
		"COMMENT ON INDEX tenant_billing.invoices_usage_voided_at_idx",
		"COMMENT ON INDEX tenant_billing.mrr_log_imported_level_subscription_idx",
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
		"COMMENT ON INDEX tenant_billing.notifier_contacts_user_name_idx",
	} {
		require.Contains(t, relocated, want)
	}

	// Strip SQL line comments and single-quoted literals so only executable
	// identifiers are checked for surviving billing.* references.
	stripped := stripSQLCommentsAndStrings(relocated)
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
}

func TestMigration0003SchemaRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0003_storage_audit_mrr_and_indexes_contract.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	for _, want := range []string{
		"DROP TABLE tenant_billing.mrr_item_intervals;",
		"DROP TABLE tenant_billing.mrr_risk_cases;",
		"ALTER TABLE tenant_billing.signal_counts SET (fillfactor = 80);",
		"DROP INDEX tenant_billing.payment_methods_rail_rail_method_ref_idx;",
		"ON tenant_billing.payment_methods (merchant_id, psp_id, rail_method_ref)",
	} {
		require.Contains(t, relocated, want)
	}

	stripped := stripSQLCommentsAndStrings(relocated)
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
}

func TestMigration0004SchemaRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0004_storage_audit_table_consolidations_contract.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	for _, want := range []string{
		"ALTER TABLE tenant_billing.catalog_grants",
		"ON tenant_billing.catalog_grants (merchant_id)",
		"DROP TABLE tenant_billing.catalog_grant_versions;",
		"ALTER TABLE tenant_billing.merchant_document_sequences",
		"DROP TABLE tenant_billing.invoice_counters;",
		"ALTER TABLE tenant_billing.customers",
		"DROP TABLE tenant_billing.customer_limits;",
	} {
		require.Contains(t, relocated, want)
	}

	stripped := stripSQLCommentsAndStrings(relocated)
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
}

func TestMigration0005SchemaRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0005_align_table_names_contract.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	for _, want := range []string{
		"ALTER TABLE tenant_billing.custodians RENAME TO card_vaults;",
		"ALTER INDEX tenant_billing.custodians_key_key RENAME TO card_vaults_key_key;",
		"COMMENT ON TABLE tenant_billing.card_vaults",
		"ALTER TABLE tenant_billing.wallets RENAME TO credit_balances;",
		"ALTER FUNCTION tenant_billing.guard_wallet() RENAME TO guard_credit_balance;",
		"CREATE OR REPLACE FUNCTION tenant_billing.guard_credit_balance()",
		"SET search_path TO 'pg_catalog', 'tenant_billing', 'pg_temp'",
		"ALTER TRIGGER guard_wallet ON tenant_billing.credit_balances RENAME TO guard_credit_balance;",
		"ALTER TABLE tenant_billing.wallet_grants RENAME TO credit_grants;",
		"ALTER FUNCTION tenant_billing.guard_wallet_grant_facts() RENAME TO guard_credit_grant_facts;",
		"ALTER TABLE tenant_billing.wallet_transactions RENAME TO credit_transactions;",
		"ALTER TABLE tenant_billing.credit_notes RENAME COLUMN wallet_grant_id TO credit_grant_id;",
		"CREATE OR REPLACE FUNCTION tenant_billing.check_billing_restore_balances(p_merchant uuid)",
		"FROM tenant_billing.credit_grants g",
		"FROM tenant_billing.credit_transactions",
		"FROM tenant_billing.credit_balances",
		"ALTER TABLE tenant_billing.running_charges RENAME TO usage_sessions;",
		"ALTER TRIGGER immutable_running_charge_facts ON tenant_billing.usage_sessions RENAME TO immutable_usage_session_facts;",
		"ALTER TABLE tenant_billing.invoice_lines RENAME COLUMN running_charge_id TO usage_session_id;",
		"ALTER TABLE tenant_billing.charge_checkpoints RENAME TO allowance_charge_checkpoints;",
		"ALTER TABLE tenant_billing.notifier_contacts RENAME TO customer_contacts;",
		"COMMENT ON INDEX tenant_billing.customer_contacts_user_name_idx",
	} {
		require.Contains(t, relocated, want)
	}

	stripped := stripSQLCommentsAndStrings(relocated)
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
}

func TestMigration0006SchemaRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0006_storage_audit_retention_and_triggers_contract.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	for _, want := range []string{
		"DROP INDEX tenant_billing.actions_updated_at_idx;",
		"CREATE INDEX actions_updated_at_idx ON tenant_billing.actions (merchant_id, updated_at)",
		"COMMENT ON TABLE tenant_billing.actions",
		"ON tenant_billing.payment_collections (merchant_id, updated_at)",
		"COMMENT ON TABLE tenant_billing.payment_collections",
		"ON tenant_billing.usage_rating_failures (merchant_id, resolved_at)",
		"COMMENT ON TABLE tenant_billing.usage_rating_failures",
		"ON tenant_billing.usage_backfill_jobs (merchant_id, COALESCE(completed_at, created_at))",
		"COMMENT ON TABLE tenant_billing.usage_backfill_jobs",
		"ON tenant_billing.customer_discounts (merchant_id, expires_at)",
		"ON tenant_billing.customer_discounts (merchant_id, updated_at)",
		"COMMENT ON TABLE tenant_billing.customer_discounts",
		"ALTER TABLE tenant_billing.psp_sync_state",
		"COMMENT ON COLUMN tenant_billing.psp_sync_state.vault_hydration_state",
		"COMMENT ON COLUMN tenant_billing.psp_sync_state.residual_sweep_state",
		"INSERT INTO tenant_billing.psp_sync_state",
		"FROM tenant_billing.psp_refresh_watermarks w",
		"UPDATE tenant_billing.psp_refresh_watermarks",
		"ALTER TABLE tenant_billing.psp_refresh_watermarks",
		"CREATE OR REPLACE FUNCTION tenant_billing.guard_subscription_item()",
		"SET search_path TO 'pg_catalog', 'tenant_billing', 'pg_temp'",
		"FROM tenant_billing.subscriptions s",
		"tenant_billing.subscription_is_live_engine",
	} {
		require.Contains(t, relocated, want)
	}

	stripped := stripSQLCommentsAndStrings(relocated)
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
}

func TestMigration0007SchemaRewrite(t *testing.T) {
	upRaw, err := fs.ReadFile(postgresmigrations.FS, "0007_storage_audit_wire_locks_and_imports_contract.up.sql")
	require.NoError(t, err)
	downRaw, err := os.ReadFile("postgres/0007_storage_audit_wire_locks_and_imports_contract.down.sql")
	require.NoError(t, err)

	for _, tc := range []struct {
		isUp bool
		raw  []byte
	}{
		{isUp: true, raw: upRaw},
		{isUp: false, raw: downRaw},
	} {
		relocated, err := sqlschema.Rewrite(string(tc.raw), "tenant_billing")
		require.NoError(t, err)

		if tc.isUp {
			for _, want := range []string{
				"ALTER TABLE tenant_billing.invoice_lines",
				"UPDATE tenant_billing.invoice_lines",
				"COMMENT ON COLUMN tenant_billing.invoice_lines.source",
				"CREATE TABLE tenant_billing.merchant_cancel_windows",
				"REFERENCES tenant_billing.merchants (id) ON DELETE CASCADE",
				"COMMENT ON TABLE tenant_billing.merchant_cancel_windows",
				"COMMENT ON COLUMN tenant_billing.merchant_cancel_windows.cancel_window_started_at",
				"COMMENT ON COLUMN tenant_billing.merchant_cancel_windows.cancels_in_window",
				"INSERT INTO tenant_billing.merchant_cancel_windows",
				"FROM tenant_billing.merchants",
				"ALTER TABLE tenant_billing.merchants",
				"ON tenant_billing.import_records (merchant_id, updated_at)",
				"COMMENT ON TABLE tenant_billing.import_records",
			} {
				require.Contains(t, relocated, want)
			}
		} else {
			for _, want := range []string{
				"DROP INDEX tenant_billing.import_records_settled_payload_idx;",
				"COMMENT ON TABLE tenant_billing.import_records",
				"ALTER TABLE tenant_billing.merchants",
				"COMMENT ON COLUMN tenant_billing.merchants.cancel_window_started_at",
				"COMMENT ON COLUMN tenant_billing.merchants.cancels_in_window",
				"UPDATE tenant_billing.merchants m",
				"FROM tenant_billing.merchant_cancel_windows w",
				"DROP TABLE tenant_billing.merchant_cancel_windows;",
				"ALTER TABLE tenant_billing.invoice_lines",
				"UPDATE tenant_billing.invoice_lines",
				"COMMENT ON COLUMN tenant_billing.invoice_lines.source",
			} {
				require.Contains(t, relocated, want)
			}
		}

		stripped := stripSQLCommentsAndStrings(relocated)
		require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
	}
}

func TestMigration0008SchemaRewrite(t *testing.T) {
	upRaw, err := fs.ReadFile(postgresmigrations.FS, "0008_rename_card_vault_id_and_card_sale_contract.up.sql")
	require.NoError(t, err)
	downRaw, err := os.ReadFile("postgres/0008_rename_card_vault_id_and_card_sale_contract.down.sql")
	require.NoError(t, err)

	for _, tc := range []struct {
		isUp bool
		raw  []byte
	}{
		{isUp: true, raw: upRaw},
		{isUp: false, raw: downRaw},
	} {
		relocated, err := sqlschema.Rewrite(string(tc.raw), "tenant_billing")
		require.NoError(t, err)

		if tc.isUp {
			for _, want := range []string{
				"ALTER TABLE tenant_billing.psp_sync_state RENAME COLUMN custodian_id TO card_vault_id;",
				"ALTER TABLE tenant_billing.psp_sync_state RENAME CONSTRAINT psp_sync_state_custodian_id_fkey TO psp_sync_state_card_vault_id_fkey;",
				"ALTER TABLE tenant_billing.psp_sync_state RENAME CONSTRAINT psp_sync_state_custodian_check TO psp_sync_state_card_vault_check;",
				"ALTER TABLE tenant_billing.payment_methods RENAME COLUMN custodian_id TO card_vault_id;",
				"ALTER INDEX tenant_billing.payment_methods_custodian_instrument_key RENAME TO payment_methods_card_vault_instrument_key;",
				"ALTER INDEX tenant_billing.payment_methods_custodian_id_network_token_id_idx RENAME TO payment_methods_card_vault_id_network_token_id_idx;",
				"ALTER INDEX tenant_billing.payment_methods_custodian_id_rail_method_ref_idx RENAME TO payment_methods_card_vault_id_rail_method_ref_idx;",
				"ALTER TABLE tenant_billing.actions RENAME COLUMN custodian_id TO card_vault_id;",
				"ALTER INDEX tenant_billing.actions_custodian_method_delete_idx RENAME TO actions_card_vault_method_delete_idx;",
				"COMMENT ON COLUMN tenant_billing.actions.card_vault_id",
				"UPDATE tenant_billing.actions",
				"ALTER TABLE tenant_billing.actions DROP COLUMN category;",
				"ALTER TABLE tenant_billing.actions ADD COLUMN category",
				"COMMENT ON COLUMN tenant_billing.actions.category",
				"ALTER TABLE tenant_billing.webhook_events RENAME COLUMN custodian_id TO card_vault_id;",
				"ALTER TABLE tenant_billing.webhook_events RENAME CONSTRAINT webhook_events_psp_id_custodian_id_op_event_id_key TO webhook_events_psp_id_card_vault_id_op_event_id_key;",
			} {
				require.Contains(t, relocated, want)
			}
		} else {
			for _, want := range []string{
				"ALTER TABLE tenant_billing.webhook_events RENAME COLUMN card_vault_id TO custodian_id;",
				"ALTER TABLE tenant_billing.webhook_events RENAME CONSTRAINT webhook_events_psp_id_card_vault_id_op_event_id_key TO webhook_events_psp_id_custodian_id_op_event_id_key;",
				"UPDATE tenant_billing.actions",
				"ALTER TABLE tenant_billing.actions DROP COLUMN category;",
				"ALTER TABLE tenant_billing.actions ADD COLUMN category",
				"COMMENT ON COLUMN tenant_billing.actions.category",
				"ALTER INDEX tenant_billing.actions_card_vault_method_delete_idx RENAME TO actions_custodian_method_delete_idx;",
				"ALTER TABLE tenant_billing.actions RENAME COLUMN card_vault_id TO custodian_id;",
				"COMMENT ON COLUMN tenant_billing.actions.custodian_id",
				"ALTER INDEX tenant_billing.payment_methods_card_vault_instrument_key RENAME TO payment_methods_custodian_instrument_key;",
				"ALTER TABLE tenant_billing.payment_methods RENAME COLUMN card_vault_id TO custodian_id;",
				"ALTER TABLE tenant_billing.psp_sync_state RENAME COLUMN card_vault_id TO custodian_id;",
			} {
				require.Contains(t, relocated, want)
			}
		}

		stripped := stripSQLCommentsAndStrings(relocated)
		require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
	}
}

func TestMigration0009SchemaRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0009_provider_record_sync_status.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	for _, want := range []string{
		"ALTER TABLE tenant_billing.payment_methods",
		"COMMENT ON COLUMN tenant_billing.payment_methods.sync_status",
		"COMMENT ON COLUMN tenant_billing.payment_methods.sync_checked_at",
		"ON tenant_billing.payment_methods (merchant_id, psp_id, updated_at, id)",
		"COMMENT ON INDEX tenant_billing.payment_methods_unverified_idx",
	} {
		require.Contains(t, relocated, want)
	}

	stripped := stripSQLCommentsAndStrings(relocated)
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
}

func TestMigration0010SchemaRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0010_subscription_status_sub_status_sync_status_contract.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	for _, want := range []string{
		"ALTER TABLE tenant_billing.subscriptions",
		"UPDATE tenant_billing.subscriptions",
		"DROP INDEX tenant_billing.subscriptions_status_idx;",
		"ON tenant_billing.subscriptions (merchant_id, sync_status, updated_at)",
		"CREATE OR REPLACE FUNCTION tenant_billing.subscription_is_live_engine(",
		"ALTER TABLE tenant_billing.subscription_changes",
		"ALTER TABLE tenant_billing.subscription_changes DISABLE TRIGGER immutable_subscription_changes;",
		"UPDATE tenant_billing.subscription_changes",
		"ALTER TABLE tenant_billing.subscription_changes ENABLE TRIGGER immutable_subscription_changes;",
		"DROP INDEX tenant_billing.subscription_changes_unverified_status_idx;",
		"DROP INDEX tenant_billing.subscription_changes_customer_cancel_idx;",
	} {
		require.Contains(t, relocated, want)
	}

	stripped := stripSQLCommentsAndStrings(relocated)
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
}

func TestMigration0019SchemaRewrite(t *testing.T) {
	upRaw, err := fs.ReadFile(postgresmigrations.FS, "0019_drop_merchant_cancel_windows_contract.up.sql")
	require.NoError(t, err)
	downRaw, err := os.ReadFile("postgres/0019_drop_merchant_cancel_windows_contract.down.sql")
	require.NoError(t, err)

	for _, tc := range []struct {
		isUp bool
		raw  []byte
	}{
		{isUp: true, raw: upRaw},
		{isUp: false, raw: downRaw},
	} {
		relocated, err := sqlschema.Rewrite(string(tc.raw), "tenant_billing")
		require.NoError(t, err)

		if tc.isUp {
			for _, want := range []string{
				"DELETE FROM tenant_billing.incidents",
				"DROP TABLE tenant_billing.merchant_cancel_windows;",
			} {
				require.Contains(t, relocated, want)
			}
		} else {
			for _, want := range []string{
				"CREATE TABLE tenant_billing.merchant_cancel_windows",
				"REFERENCES tenant_billing.merchants (id) ON DELETE CASCADE",
				"COMMENT ON TABLE tenant_billing.merchant_cancel_windows",
				"COMMENT ON COLUMN tenant_billing.merchant_cancel_windows.cancel_window_started_at",
				"COMMENT ON COLUMN tenant_billing.merchant_cancel_windows.cancels_in_window",
			} {
				require.Contains(t, relocated, want)
			}
		}

		stripped := stripSQLCommentsAndStrings(relocated)
		require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
	}
}

func TestMigration0011SchemaRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0011_dispute_sync_status.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	for _, want := range []string{
		"ALTER TABLE tenant_billing.disputes",
		"COMMENT ON COLUMN tenant_billing.disputes.sync_status",
		"COMMENT ON COLUMN tenant_billing.disputes.sync_checked_at",
		"ON tenant_billing.disputes (merchant_id, psp_id, id)",
		"COMMENT ON INDEX tenant_billing.disputes_unverified_idx",
	} {
		require.Contains(t, relocated, want)
	}

	stripped := stripSQLCommentsAndStrings(relocated)
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
}

func TestMigration0012SchemaRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0012_merchant_environments.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	for _, want := range []string{
		"ALTER TABLE tenant_billing.merchants",
		"REFERENCES tenant_billing.merchants (id)",
		"COMMENT ON COLUMN tenant_billing.merchants.environment",
		"COMMENT ON COLUMN tenant_billing.merchants.paired_merchant_id",
		"ON tenant_billing.merchants (paired_merchant_id)",
		"DROP INDEX tenant_billing.merchants_slug_key",
		"ON tenant_billing.merchants (slug, environment)",
	} {
		require.Contains(t, relocated, want)
	}

	stripped := stripSQLCommentsAndStrings(relocated)
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
}

func TestMigration0017SchemaRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0017_backfill_approved_renewal_attempts.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	for _, want := range []string{
		"INSERT INTO tenant_billing.payment_attempts",
		"FROM tenant_billing.payments p",
		"JOIN tenant_billing.invoices i",
		"JOIN tenant_billing.subscriptions s",
		"LEFT JOIN tenant_billing.prices pr",
		"FROM tenant_billing.payment_attempts a",
		"FROM tenant_billing.payment_attempts ok",
		"FROM tenant_billing.payment_attempts existing",
	} {
		require.Contains(t, relocated, want)
	}

	stripped := stripSQLCommentsAndStrings(relocated)
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
}

func TestMigration0020SchemaRewrite(t *testing.T) {
	upRaw, err := fs.ReadFile(postgresmigrations.FS, "0020_provider_schedules.up.sql")
	require.NoError(t, err)
	downRaw, err := os.ReadFile("postgres/0020_provider_schedules.down.sql")
	require.NoError(t, err)

	for _, tc := range []struct {
		isUp bool
		raw  []byte
	}{
		{isUp: true, raw: upRaw},
		{isUp: false, raw: downRaw},
	} {
		relocated, err := sqlschema.Rewrite(string(tc.raw), "tenant_billing")
		require.NoError(t, err)

		if tc.isUp {
			for _, want := range []string{
				"CREATE TABLE tenant_billing.provider_schedules",
				"REFERENCES tenant_billing.merchants (id) ON DELETE RESTRICT",
				"tenant_billing.rail_subscription_key(rail, rail_subscription_id)",
				"REFERENCES tenant_billing.psps (merchant_id, id, rail) ON DELETE RESTRICT",
				"COMMENT ON TABLE tenant_billing.provider_schedules",
				"ON tenant_billing.provider_schedules (merchant_id, psp_id, status)",
				"ON tenant_billing.provider_schedules (merchant_id, psp_id, remote_customer_ref)",
				"ON tenant_billing.provider_schedules (merchant_id, psp_id, last_roster_seen_at)",
			} {
				require.Contains(t, relocated, want)
			}
		} else {
			require.Contains(t, relocated, "DROP TABLE IF EXISTS tenant_billing.provider_schedules;")
		}

		stripped := stripSQLCommentsAndStrings(relocated)
		require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
	}
}

func TestMigration0022SchemaRewrite(t *testing.T) {
	upRaw, err := fs.ReadFile(postgresmigrations.FS, "0022_reconcile_cutover_contract.up.sql")
	require.NoError(t, err)
	downRaw, err := os.ReadFile("postgres/0022_reconcile_cutover_contract.down.sql")
	require.NoError(t, err)

	for _, tc := range []struct {
		isUp bool
		raw  []byte
	}{
		{isUp: true, raw: upRaw},
		{isUp: false, raw: downRaw},
	} {
		relocated, err := sqlschema.Rewrite(string(tc.raw), "tenant_billing")
		require.NoError(t, err)

		for _, want := range []string{
			"ALTER TABLE tenant_billing.actions DROP COLUMN category;",
			"ALTER TABLE tenant_billing.actions ADD COLUMN category",
			"DROP INDEX tenant_billing.actions_updated_at_idx;",
			"CREATE INDEX actions_updated_at_idx ON tenant_billing.actions (merchant_id, updated_at)",
			"COMMENT ON TABLE tenant_billing.actions",
			"COMMENT ON COLUMN tenant_billing.actions.category",
		} {
			require.Contains(t, relocated, want)
		}
		if tc.isUp {
			require.Contains(t, relocated, "DELETE FROM tenant_billing.actions")
		}

		stripped := stripSQLCommentsAndStrings(relocated)
		require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
	}
}

func TestMigration0023SchemaRewrite(t *testing.T) {
	upRaw, err := fs.ReadFile(postgresmigrations.FS, "0023_drop_subscription_sync_status_contract.up.sql")
	require.NoError(t, err)
	downRaw, err := os.ReadFile("postgres/0023_drop_subscription_sync_status_contract.down.sql")
	require.NoError(t, err)

	for _, tc := range []struct {
		isUp bool
		raw  []byte
	}{
		{isUp: true, raw: upRaw},
		{isUp: false, raw: downRaw},
	} {
		relocated, err := sqlschema.Rewrite(string(tc.raw), "tenant_billing")
		require.NoError(t, err)

		if tc.isUp {
			for _, want := range []string{
				"UPDATE tenant_billing.subscriptions",
				"DROP INDEX tenant_billing.subscriptions_sync_status_unverified_idx;",
				"DROP INDEX tenant_billing.subscriptions_current_period_ends_at_period_overdue_idx;",
				"ON tenant_billing.subscriptions (current_period_ends_at)",
				"ALTER TABLE tenant_billing.subscriptions",
				"DROP INDEX tenant_billing.subscription_changes_unverified_status_idx;",
				"ALTER TABLE tenant_billing.subscription_changes",
				"DELETE FROM tenant_billing.subscription_changes",
			} {
				require.Contains(t, relocated, want)
			}
		} else {
			for _, want := range []string{
				"ALTER TABLE tenant_billing.subscription_changes",
				"ON tenant_billing.subscription_changes (merchant_id, subscription_id)",
				"COMMENT ON INDEX tenant_billing.subscription_changes_unverified_status_idx",
				"ALTER TABLE tenant_billing.subscriptions",
				"COMMENT ON COLUMN tenant_billing.subscriptions.sync_status",
				"COMMENT ON COLUMN tenant_billing.subscriptions.provider_ended_at",
				"DROP INDEX tenant_billing.subscriptions_current_period_ends_at_period_overdue_idx;",
				"ON tenant_billing.subscriptions (current_period_ends_at)",
				"ON tenant_billing.subscriptions (merchant_id, sync_status, updated_at)",
				"COMMENT ON INDEX tenant_billing.subscriptions_sync_status_unverified_idx",
			} {
				require.Contains(t, relocated, want)
			}
		}

		stripped := stripSQLCommentsAndStrings(relocated)
		require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
	}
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

	// Retired objects must not exist in the v0.293.0 baseline.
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

	// Migration 0006 constraints: psp_refresh_watermarks.rows_read domain check,
	// psp_sync_state hydration/sweep columns & custodian check, and guard_subscription_item.
	pspID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
		 VALUES ($1, $2, 'stripe-1', 'stripe', 'test', 'acct_test')`,
		merchantID, pspID,
	)
	require.NoError(t, err)

	// Non-transactions event_domain rejects non-NULL rows_read (23514).
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.psp_refresh_watermarks (merchant_id, psp_id, event_domain, watermark_at, rows_read)
		 VALUES ($1, $2, 'history', now(), 1)`,
		merchantID, pspID,
	)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

	// Transactions event_domain accepts rows_read.
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.psp_refresh_watermarks (merchant_id, psp_id, event_domain, watermark_at, rows_read)
		 VALUES ($1, $2, 'transactions', now(), 42)`,
		merchantID, pspID,
	)
	require.NoError(t, err)

	// Custodian rows in psp_sync_state reject vault_hydration_state/residual_sweep_state (23514).
	vaultID := uuid.New()
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.card_vaults (merchant_id, id, key, kind, environment, account_id)
		 VALUES ($1, $2, 'cv-1', 'basis_theory', 'test', 'acc-1')`,
		merchantID, vaultID,
	)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO billing.psp_sync_state (merchant_id, card_vault_id, vault_hydration_state)
		 VALUES ($1, $2, 'queued')`,
		merchantID, vaultID,
	)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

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
	_, err = pool.Exec(ctx, `UPDATE billing.subscriptions SET status = 'ended', sub_status = 'user_cancel', cancel_type = 'user', canceled_at = now(), ended_at = now() WHERE merchant_id = $1 AND id = $2`, merchantID, subID)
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

	// Migration 0010 constraints: reject retired status values and mismatched sub_status.
	for _, badStatus := range []string{"pending", "awaiting_method", "unverified", "canceled"} {
		_, err = pool.Exec(ctx, `UPDATE billing.subscriptions SET status = $3 WHERE merchant_id = $1 AND id = $2`, merchantID, subID, badStatus)
		require.Error(t, err)
		require.True(t, errors.As(err, &pgErr))
		require.Equal(t, "23514", pgErr.Code)
	}
	_, err = pool.Exec(ctx, `UPDATE billing.subscriptions SET status = 'active', sub_status = 'retrying', cancel_type = NULL, canceled_at = NULL, ended_at = NULL WHERE merchant_id = $1 AND id = $2`, merchantID, subID)
	require.Error(t, err)
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)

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
}
