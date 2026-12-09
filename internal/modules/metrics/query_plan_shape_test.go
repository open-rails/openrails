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
	require.NotContains(t, sql, ") rnum ON true")
}

func TestRebillCyclesRebillNumberQueryPlanShape(t *testing.T) {
	mid := uuid.MustParse("11111111-1111-7111-8111-111111111111")
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name    string
		by      []string
		filters map[string][]string
	}{
		{name: "grouped", by: []string{"rebill_number"}},
		{name: "filtered", filters: map[string][]string{"rebill_number": {"1", "2"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, verr := ValidateAt(&Query{
				Measures: []string{"rebills", "rebill_rate", "first_try_rebill_approval_rate", "dunning_recovery_rate"},
				Range:    &QueryRange{Last: "30d"},
				By:       tc.by,
				Filters:  tc.filters,
			}, now)
			require.Nil(t, verr)

			stmts, err := Statements(plan, mid)
			require.NoError(t, err)
			require.Len(t, stmts, 1)
			sql := stmts[0].SQL

			require.Contains(t, sql, ") rnum ON true")
			require.Contains(t, sql, "a.merchant_id = cy.merchant_id")
			require.Contains(t, sql, "a.subscription_id = cy.subscription_id")
			require.Contains(t, sql, "a.renewal_due_at < cy.due_at")
			require.Contains(t, sql, "c.kind = 'renewal_missed'")
			require.Contains(t, sql, "c.from_current_period_ends_at < cy.due_at")
			require.Contains(t, sql, "LIMIT 4")
			require.Contains(t, sql, "CASE WHEN rnum.rebill_number >= 5 THEN '5+' ELSE rnum.rebill_number::text END")
		})
	}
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
