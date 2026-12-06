package migrate

import (
	"io/fs"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

func TestRetireRebillsHeldMigrationRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0021_retire_rebills_held.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	require.Contains(t, relocated, "UPDATE tenant_billing.merchants")
	require.Contains(t, relocated, "UPDATE tenant_billing.actions")
	require.Contains(t, relocated, "UPDATE tenant_billing.psp_reads")
	require.Contains(t, relocated, "UPDATE tenant_billing.incident_items")
	require.Contains(t, relocated, "UPDATE tenant_billing.incidents")
	require.Contains(t, relocated, "FROM tenant_billing.incidents")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.merchants")
	require.Contains(t, relocated, "COMMENT ON TABLE tenant_billing.merchants")
	require.Contains(t, relocated, "COMMENT ON COLUMN tenant_billing.merchants.writes")

	// Ignore SQL comments when checking that no unqualified billing.* table
	// references survived schema relocation.
	require.NotRegexp(t, regexp.MustCompile(`(?m)^[^-\n]*\bbilling\.`), relocated)
}
