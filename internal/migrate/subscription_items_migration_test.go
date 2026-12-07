package migrate

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

func TestSubscriptionItemsMigrationRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0020_subscription_items.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	require.Contains(t, relocated, "CREATE FUNCTION tenant_billing.subscription_is_live_engine")
	require.Contains(t, relocated, "CREATE TABLE tenant_billing.subscription_items")
	require.Contains(t, relocated, "SET search_path TO 'pg_catalog', 'tenant_billing', 'pg_temp'")
	require.Contains(t, relocated, "FROM tenant_billing.subscriptions s")
	require.Contains(t, relocated, "UPDATE tenant_billing.subscription_items")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.invoice_lines")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.subscription_changes")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.mrr_log")
	require.Contains(t, relocated, "DROP INDEX tenant_billing.mrr_log_subscription_id_idx")

	require.False(t, strings.Contains(relocated, "CREATE TABLE billing.subscription_items"))
	require.False(t, strings.Contains(relocated, "CREATE FUNCTION billing."))
	require.False(t, strings.Contains(relocated, "ALTER TABLE billing."))
	require.False(t, strings.Contains(relocated, "FROM billing."))
	require.False(t, strings.Contains(relocated, "UPDATE billing."))
	require.False(t, strings.Contains(relocated, "ON billing."))
	require.False(t, strings.Contains(relocated, "DROP INDEX billing."))
}
