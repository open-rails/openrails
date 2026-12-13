package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func readQuerySection(t *testing.T, file, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("queries", file))
	require.NoError(t, err)
	marker := "-- name: " + name + " "
	_, rest, ok := strings.Cut(string(raw), marker)
	require.True(t, ok, "query %s not found in %s", name, file)
	if before, _, hasNext := strings.Cut(rest, "\n-- name: "); hasNext {
		return before
	}
	return rest
}

func TestRemainingQueryPlanShapes(t *testing.T) {
	t.Run("ListRenewals pushes bounds and collapses payment_attempts laterals", func(t *testing.T) {
		q := readQuerySection(t, "renewals.sql", "ListRenewals")
		require.Contains(t, q, "a.renewal_due_at >= sqlc.narg(due_since)::timestamptz")
		require.Contains(t, q, "c.from_current_period_ends_at >= sqlc.narg(due_since)::timestamptz")
		require.Contains(t, q, "s.current_period_ends_at >= sqlc.narg(due_since)::timestamptz")
		require.Contains(t, q, "(a.renewal_due_at, a.subscription_id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid)")
		require.Contains(t, q, "(c.from_current_period_ends_at, c.subscription_id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid)")
		require.Contains(t, q, "(s.current_period_ends_at, s.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid)")
		require.Contains(t, q, "row_number() OVER (ORDER BY a.attempted_at, a.id) AS rn")
		require.Contains(t, q, "WHERE (pa.cur_amount IS NULL OR pa.cur_currency IS NULL)")
		require.Equal(t, 2, strings.Count(q, "LEFT JOIN LATERAL"))
	})

	t.Run("FleetMRRByCurrency avoids per-subscription LATERAL over mrr_movement_lines", func(t *testing.T) {
		q := readQuerySection(t, "fleet_analytics.sql", "FleetMRRByCurrency")
		require.NotContains(t, q, "LATERAL")
		require.Contains(t, q, "WITH active_subs AS (")
		require.Contains(t, q, "SELECT DISTINCT ON (l.merchant_id, l.subscription_id, l.subscription_item_id)")
		require.Contains(t, q, "JOIN billing.psps lp ON lp.merchant_id = s.merchant_id AND lp.id = s.psp_id AND lp.live")
	})

	t.Run("ListPriceCohortCredits uses set-based DISTINCT ON", func(t *testing.T) {
		q := readQuerySection(t, "price_migrations.sql", "ListPriceCohortCredits")
		require.NotContains(t, q, "LATERAL")
		require.Contains(t, q, "WITH cohort AS (")
		require.Contains(t, q, "SELECT DISTINCT ON (s.id) line.credit_grant")
	})

	t.Run("ConDuplicateChargesSamePeriod and ConOverlappingHistoryCharges avoid correlated refund probes", func(t *testing.T) {
		dup := readQuerySection(t, "consistency.sql", "ConDuplicateChargesSamePeriod")
		require.NotContains(t, dup, "COALESCE((SELECT SUM(r.amount)")
		require.Contains(t, dup, "WITH reversals AS (")
		require.Contains(t, dup, "excess_ids AS (")
		require.Contains(t, dup, "LEFT JOIN reversals r ON r.payment_id = p.id")

		ov := readQuerySection(t, "consistency.sql", "ConOverlappingHistoryCharges")
		require.NotContains(t, ov, "COALESCE((SELECT SUM(r.amount)")
		require.Contains(t, ov, "matched AS (")
		require.Contains(t, ov, "AND r.refunded_payment_id IN (SELECT id FROM matched)")
	})

	t.Run("ListSharedCards short-circuits customer_id through seed_cards", func(t *testing.T) {
		q := readQuerySection(t, "shared_cards.sql", "ListSharedCards")
		require.Contains(t, q, "WITH seed_cards AS MATERIALIZED (")
		require.Contains(t, q, "AND pm.fingerprint IN (SELECT sc.fingerprint FROM seed_cards sc WHERE sc.fingerprint IS NOT NULL)")
		require.Contains(t, q, "AND s.customer_id IN (SELECT pm.customer_id FROM candidate_pms pm)")
	})
}
