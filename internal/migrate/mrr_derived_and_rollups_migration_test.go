package migrate

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

func TestMRRDerivedAndRollupsMigrationRewrite(t *testing.T) {
	raw, err := fs.ReadFile(postgresmigrations.FS, "0023_mrr_derived_and_rollups.up.sql")
	require.NoError(t, err)

	relocated, err := sqlschema.Rewrite(string(raw), "tenant_billing")
	require.NoError(t, err)

	expectedTables := []string{
		"mrr_recompute_queue",
		"mrr_item_intervals",
		"mrr_movements",
		"mrr_movement_lines",
		"mrr_cancel_episodes",
		"mrr_risk_cases",
		"mrr_rollup_hourly",
		"mrr_checkpoint_daily",
		"mrr_checkpoint_watermark",
		"mrr_cohort_monthly",
		"mrr_retention_monthly",
	}
	for _, tbl := range expectedTables {
		require.Contains(t, relocated, "CREATE TABLE tenant_billing."+tbl)
		require.Contains(t, relocated, "COMMENT ON TABLE tenant_billing."+tbl)
	}
	require.Contains(t, relocated, "ON tenant_billing.mrr_log")
	require.Contains(t, relocated, "REFERENCES tenant_billing.merchants")

	require.False(t, strings.Contains(relocated, "CREATE TABLE billing."))
	require.False(t, strings.Contains(relocated, "COMMENT ON TABLE billing."))
	require.False(t, strings.Contains(relocated, "ON billing."))
	require.False(t, strings.Contains(relocated, "REFERENCES billing."))
}
