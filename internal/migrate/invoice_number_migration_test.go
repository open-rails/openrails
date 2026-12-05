package migrate

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

func TestInvoiceNumberOnOpenMigrationRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0010_invoice_number_on_open.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	require.Contains(t, relocated, "ALTER TABLE tenant_billing.invoices DROP CONSTRAINT invoices_paid_check;")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.invoices DROP CONSTRAINT invoices_number_check;")
	require.Contains(t, relocated, "'tenant_billing.invoice_number_seq'::regclass")
	require.Contains(t, relocated, "FROM tenant_billing.invoice_number_seq")
	require.Contains(t, relocated, "UPDATE tenant_billing.invoices i")
	require.Contains(t, relocated, "COMMENT ON SEQUENCE tenant_billing.invoice_number_seq")
	require.Contains(t, relocated, "COMMENT ON COLUMN tenant_billing.invoices.number")
	require.NotContains(t, relocated, "'billing.invoice_number_seq'::regclass")
	require.False(t, strings.Contains(relocated, "ALTER TABLE billing.invoices"))
}
