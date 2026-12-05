package migrate

import (
	"io/fs"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

func TestInvoiceNumberOnOpenMigrationRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0010_invoice_number_on_open_contract.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	require.Contains(t, relocated, "CREATE TABLE tenant_billing.invoice_counters (")
	require.Contains(t, relocated, "LOCK TABLE tenant_billing.invoices IN SHARE ROW EXCLUSIVE MODE;")
	require.Contains(t, relocated, "INSERT INTO tenant_billing.invoice_counters (merchant_id, last_number)")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.invoices\n")
	require.Contains(t, relocated, "DROP SEQUENCE tenant_billing.invoice_number_seq;")
	require.NotRegexp(t, regexp.MustCompile(`(^|[^_])billing\.`), relocated)
}
