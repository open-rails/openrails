package metrics

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSubscriptionHistorySQL(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()

	t.Run("members query includes ended_at and treats pre-import unverified as active", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"members"},
			By:       []string{"time", "member_state"},
			Grain:    "day",
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)

		s, err := compileMembers(plan, mid, plan.Measures, delinquentSet{})
		require.NoError(t, err)
		require.Contains(t, s.sql, "x.ended_at")
		require.Contains(t, s.sql, "WHEN tr.status = 'unverified' THEN 'active'")
		require.Contains(t, s.sql, "COALESCE(s.canceled_at, s.ended_at) < tr.a")
		require.Contains(t, s.sql, "WHEN s.ended_at IS NOT NULL AND s.ended_at < tr.a THEN 'active'")
	})

	t.Run("unconfirmed_mrr query selects ended_at for shared subscriptionHistory CTE", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"unconfirmed_mrr"},
			By:       []string{"time"},
			Grain:    "day",
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)

		s, err := compileUnconfirmed(plan, mid, plan.Measures)
		require.NoError(t, err)
		require.True(t, strings.Contains(s.sql, "x.canceled_at, x.ended_at"), "CTE s must expose ended_at for subscriptionHistory")
		require.Contains(t, s.sql, "WHEN tr.status = 'unverified' THEN 'active'")
	})
}
