package metrics

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRebillCyclesQueryPlanShape(t *testing.T) {
	mid := uuid.MustParse("11111111-1111-7111-8111-111111111111")
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	plan, verr := ValidateAt(&Query{
		Measures: []string{"rebills", "rebill_rate"},
		Range:    &QueryRange{Last: "30d"},
		By:       []string{"recovery_attempt"},
	}, now)
	require.Nil(t, verr)

	stmts, err := Statements(plan, mid)
	require.NoError(t, err)
	require.Len(t, stmts, 1)
	sql := stmts[0].SQL

	// Windowed single-pass CTEs with merchant and due-range predicates pushed down.
	require.True(t, strings.HasPrefix(sql, "WITH rebill_attempts AS ("))
	require.Contains(t, sql, "FROM billing.payment_attempts a\n\t\t\t\tWHERE a.merchant_id = $")
	require.Contains(t, sql, "AND a.renewal_due_at >= $")
	require.Contains(t, sql, "AND a.renewal_due_at < $")
	require.Contains(t, sql, "rebill_missed AS (")
	require.Contains(t, sql, "AND c.from_current_period_ends_at >= $")
	require.Contains(t, sql, "AND s.current_period_ends_at >= $")
	require.Contains(t, sql, "FULL JOIN rebill_missed m ON m.subscription_id = pa.subscription_id AND m.due_at = pa.due_at")
	require.Contains(t, sql, "min(x.won_rn)::bigint AS won_ordinal")
	require.Contains(t, sql, "WHERE pa.cur_currency IS NULL")

	// No nested correlated count(*) and no repeated payment_attempts LATERALs.
	require.NotContains(t, sql, "SELECT count(*) FROM")
	require.NotContains(t, sql, "LEFT JOIN LATERAL (SELECT a.")
}

func TestCompileCommittedQueryPlanShape(t *testing.T) {
	mid := uuid.MustParse("11111111-1111-7111-8111-111111111111")
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	plan, verr := ValidateAt(&Query{
		Measures: []string{"cmrr"},
		Range:    &QueryRange{Last: "30d"},
		By:       []string{"time", "currency"},
		Grain:    "day",
	}, now)
	require.Nil(t, verr)

	stmts, err := Statements(plan, mid)
	require.NoError(t, err)

	var committedSQL string
	for _, st := range stmts {
		if st.Family == FamCommitted {
			committedSQL = st.SQL
			break
		}
	}
	require.NotEmpty(t, committedSQL)
	require.Contains(t, committedSQL, "c AS MATERIALIZED (")
	require.Contains(t, committedSQL, "ch AS MATERIALIZED (")
	require.Contains(t, committedSQL, "AND l.subscription_id IN (SELECT subscription_id FROM c UNION SELECT subscription_id FROM ch)")
	require.Contains(t, committedSQL, "g AS MATERIALIZED (")
	require.Contains(t, committedSQL, "dl AS (")
	require.Contains(t, committedSQL, "width_bucket(l.occurred_at,")
	require.Contains(t, committedSQL, "AND dl.k < e.k")
	require.Contains(t, committedSQL, "d AS MATERIALIZED (")
	require.NotContains(t, committedSQL, "AND l.occurred_at < e.edge")
}
