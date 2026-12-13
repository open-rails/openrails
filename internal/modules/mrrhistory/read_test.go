package mrrhistory

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReferencedTablesWordBoundaries(t *testing.T) {
	require.Equal(t, []string{"mrr_now_items"}, ReferencedTables("SELECT * FROM mrr_now_items ni"))
	require.Equal(t, []string{"mrr_now"}, ReferencedTables("SELECT * FROM mrr_now n"))
	require.Equal(t, []string{"mrr_now", "mrr_now_items"}, ReferencedTables("SELECT * FROM mrr_now n JOIN mrr_now_items ni ON true"))
	require.Equal(t, []string{"mrr_ep_items"}, ReferencedTables("SELECT * FROM mrr_ep_items sc"))
	require.Equal(t, []string{"mrr_ep"}, ReferencedTables("SELECT * FROM mrr_ep sc"))
	require.Equal(t, []string{"mrr_ln", "mrr_mv"}, ReferencedTables("SELECT * FROM mrr_mv m JOIN mrr_ln l ON l.movement_id = m.id"))
	require.Empty(t, ReferencedTables("SELECT * FROM billing.payments p WHERE p.status = 'succeeded'"))
	require.Empty(t, ReferencedTables("SELECT custom_mrr_mv_col, mrr_mv_extra FROM billing.payments"))
}

func TestWithProjectionMinimalCTEs(t *testing.T) {
	mvOnly := WithProjection("SELECT * FROM mrr_mv", "$1::uuid", "$2::timestamptz")
	require.Contains(t, mvOnly, "mrr_mv AS NOT MATERIALIZED")
	require.NotContains(t, mvOnly, "mrr_ln AS NOT MATERIALIZED")
	require.NotContains(t, mvOnly, "mrr_ep AS (")

	epOnly := WithProjection("WITH g AS (SELECT 1) SELECT * FROM g, mrr_ep", "$1::uuid", "$2::timestamptz")
	require.Contains(t, epOnly, "mrr_ep AS (")
	require.Contains(t, epOnly, "g AS (SELECT 1)")
	require.Contains(t, epOnly, "any_value(c.end_reason)")
	require.NotContains(t, epOnly, "array_agg(c.end_reason")

	require.Equal(t, "SELECT 1", WithProjection("SELECT 1", "$1::uuid", "$2::timestamptz"))
}

func TestNowSQLQueriesMovementLinesAndSubscriptionChanges(t *testing.T) {
	nowSQL := NowSQL("$1::uuid", "", "$2::timestamptz")
	require.Contains(t, nowSQL, "FROM billing.mrr_movement_lines l")
	require.Contains(t, nowSQL, "FROM billing.subscription_changes c")
	require.Contains(t, nowSQL, "GROUP BY y.subscription_id, y.merchant_id, y.customer_id")

	itemsSQL := NowItemsSQL("$1::uuid", "$3::uuid[]", "$2::timestamptz")
	require.Contains(t, itemsSQL, "l.subscription_id = ANY($3::uuid[])")
	require.Contains(t, itemsSQL, "c.subscription_id = ANY($3::uuid[])")
}

func TestRiskNowSQLSuppressesAutoUpdatedExpiredCards(t *testing.T) {
	riskSQL := RiskNowSQL("mrr_now", "$1", "$2", "$3")
	require.Contains(t, riskSQL, "AS card_expires_at")
	require.Contains(t, riskSQL, "FROM billing.payments pay")
	require.Contains(t, riskSQL, "AND pay.subscription_id = s.id")
	require.Contains(t, riskSQL, "AND pay.payment_method_id = pm.id")
	require.Contains(t, riskSQL, "AND pay.reversal_kind IS NULL")
	require.Contains(t, riskSQL, "FROM billing.payment_attempts pa")
	require.Contains(t, riskSQL, "AND pa.subscription_id = s.id")
	require.Contains(t, riskSQL, "AND pa.payment_method_id = pm.id")
	require.Contains(t, riskSQL, "AND pa.outcome = 'approved'")
	require.Contains(t, riskSQL, "AND pa.kind <> 'verify'")
	require.Contains(t, riskSQL, "AND pa.attempted_at >= exp.card_expires_at")
	require.Contains(t, riskSQL, "LEFT JOIN billing.provider_schedules ps")
	require.Contains(t, riskSQL, "ps.last_billed_at >= exp.card_expires_at")
	require.Contains(t, riskSQL, "exp.card_expires_at <= GREATEST(COALESCE(s.current_period_ends_at, ps.next_billing_at), now())")
	require.Contains(t, riskSQL, "exp.card_expires_at + cad.cadence")
}
