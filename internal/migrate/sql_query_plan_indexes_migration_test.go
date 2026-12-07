package migrate

import (
	"io/fs"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

func TestSQLQueryPlanIndexesMigrationRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0022_sql_query_plan_indexes.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	for _, want := range []string{
		"ON tenant_billing.customers",
		"COMMENT ON INDEX tenant_billing.customers_created_at_id_idx",
		"ON tenant_billing.payment_attempts",
		"COMMENT ON INDEX tenant_billing.payment_attempts_merchant_renewal_due_at_idx",
		"ON tenant_billing.subscription_changes",
		"COMMENT ON INDEX tenant_billing.subscription_changes_renewal_missed_due_idx",
		"COMMENT ON INDEX tenant_billing.subscription_changes_unverified_status_idx",
		"ON tenant_billing.payments",
		"COMMENT ON INDEX tenant_billing.payments_psp_occurred_at_idx",
		"COMMENT ON INDEX tenant_billing.payments_overpayment_of_idx",
		"COMMENT ON INDEX tenant_billing.payments_reverses_payment_id_idx",
		"COMMENT ON INDEX tenant_billing.payments_dispute_reversal_receivable_change_at_idx",
		"ON tenant_billing.invoices",
		"COMMENT ON INDEX tenant_billing.invoices_usage_voided_at_idx",
		"ON tenant_billing.mrr_log",
		"COMMENT ON INDEX tenant_billing.mrr_log_imported_level_subscription_idx",
		"DROP INDEX tenant_billing.import_records_psp_read_idx",
		"ON tenant_billing.import_records",
		"COMMENT ON INDEX tenant_billing.import_records_psp_read_idx",
		"COMMENT ON INDEX tenant_billing.import_records_import_customer_idx",
		"COMMENT ON INDEX tenant_billing.import_records_customer_id_idx",
		"COMMENT ON INDEX tenant_billing.import_records_manual_customer_id_idx",
		"COMMENT ON INDEX tenant_billing.import_records_unmatched_idx",
		"COMMENT ON INDEX tenant_billing.import_records_manual_price_id_idx",
		"ON tenant_billing.actions",
		"COMMENT ON INDEX tenant_billing.actions_merchant_created_at_id_idx",
		"ON tenant_billing.discount_redemptions",
		"COMMENT ON INDEX tenant_billing.discount_redemptions_checkout_session_idx",
		"DROP INDEX tenant_billing.psp_reads_due_idx",
		"ON tenant_billing.psp_reads",
		"COMMENT ON INDEX tenant_billing.psp_reads_psp_id_idx",
		"COMMENT ON INDEX tenant_billing.psp_reads_unblocked_due_idx",
		"COMMENT ON INDEX tenant_billing.psp_reads_preparatory_due_idx",
		"ON tenant_billing.notifier_contacts",
		"COMMENT ON INDEX tenant_billing.notifier_contacts_user_name_idx",
	} {
		require.Contains(t, relocated, want)
	}

	// Strip line comments so JSONB operators (e.g. ->>) are still checked for
	// any unqualified billing.* reference surviving schema relocation.
	stripped := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(relocated, "")
	require.NotRegexp(t, regexp.MustCompile(`\bbilling\.`), stripped)
}
