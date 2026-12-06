package migrate

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

func TestSubscriptionCancelAtPeriodEndMigrationRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0011_subscription_cancel_at_period_end.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	require.Contains(t, relocated, "ALTER TABLE tenant_billing.subscriptions")
	require.Contains(t, relocated, "FROM tenant_billing.subscriptions s")
	require.Contains(t, relocated, "FROM tenant_billing.subscriptions o")
	require.Contains(t, relocated, "UPDATE tenant_billing.subscriptions s")
	require.Contains(t, relocated, "ON tenant_billing.subscriptions (current_period_ends_at, merchant_id, id)")
	require.Contains(t, relocated, "ALTER TABLE tenant_billing.subscription_changes")
	require.Contains(t, relocated, "COMMENT ON COLUMN tenant_billing.subscriptions.cancel_at_period_end")
	require.False(t, strings.Contains(relocated, "ALTER TABLE billing.subscriptions"))
	require.False(t, strings.Contains(relocated, "ALTER TABLE billing.subscription_changes"))
	require.False(t, strings.Contains(relocated, "FROM billing.subscriptions"))
	require.False(t, strings.Contains(relocated, "UPDATE billing.subscriptions"))
	require.False(t, strings.Contains(relocated, "ON billing.subscriptions"))
	require.False(t, strings.Contains(relocated, "COLUMN billing.subscriptions"))
}
