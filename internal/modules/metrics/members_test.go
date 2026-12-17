package metrics

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/modules/entitlements"
)

func TestSubscriptionHistorySQL(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()

	t.Run("members query includes ended_at and derives unverified_from from provider_read_at and psp_reads", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"members"},
			By:       []string{"time", "member_state"},
			Grain:    "day",
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)

		s, err := compileMembers(plan, mid, plan.Measures, delinquentSet{}, entitlements.DunningAccessPolicy{})
		require.NoError(t, err)
		require.Contains(t, s.sql, "x.ended_at")
		require.Contains(t, s.sql, "AS unverified_from")
		require.Contains(t, s.sql, "COALESCE(s.canceled_at, s.ended_at) < tr.a")
		require.Contains(t, s.sql, "WHEN s.ended_at IS NOT NULL AND s.ended_at < tr.a THEN 'active'")
	})

	t.Run("unconfirmed_mrr query derives unverified subscriptions from provider_read_at and psp_reads", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"unconfirmed_mrr"},
			By:       []string{"time"},
			Grain:    "day",
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)

		s, err := compileUnconfirmed(plan, mid, plan.Measures)
		require.NoError(t, err)
		require.True(t, strings.Contains(s.sql, "x.provider_read_at IS NULL"), "unconfirmed_mrr must check provider_read_at IS NULL")
		require.Contains(t, s.sql, "billing.psp_reads")
	})
}

func TestClampedBounds(t *testing.T) {
	asOf := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

	lo, hi := clampedBounds(nil, asOf)
	require.Nil(t, lo)
	require.Nil(t, hi)

	t1 := asOf.Add(-48 * time.Hour)
	t2 := asOf.Add(-24 * time.Hour)
	t3 := asOf.Add(24 * time.Hour)
	lo, hi = clampedBounds([]time.Time{t2, t3, t1}, asOf)
	require.NotNil(t, lo)
	require.NotNil(t, hi)
	require.True(t, lo.Equal(t1))
	require.True(t, hi.Equal(asOf))

	lo, hi = clampedBounds([]time.Time{t3}, asOf)
	require.True(t, lo.Equal(asOf))
	require.True(t, hi.Equal(asOf))
}

func TestCompileMembersFastPathAndSegmentsSQL(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()

	t.Run("plain members uses merged runs fast path and skips delinquency", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			q    *Query
		}{
			{
				name: "kpi",
				q:    &Query{Measures: []string{"members"}, Range: &QueryRange{Last: "30d"}},
			},
			{
				name: "daily",
				q:    &Query{Measures: []string{"members"}, By: []string{"time"}, Grain: "day", Range: &QueryRange{Last: "30d"}},
			},
			{
				name: "by_product_id",
				q:    &Query{Measures: []string{"members"}, By: []string{"time", "product_id"}, Grain: "day", Range: &QueryRange{Last: "30d"}},
			},
			{
				name: "by_product_group",
				q:    &Query{Measures: []string{"members"}, By: []string{"product_group"}, Range: &QueryRange{Last: "30d"}},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				plan, verr := ValidateAt(tc.q, now)
				require.Nil(t, verr)
				require.False(t, needsDelinquent(plan))

				s, err := compileMembers(plan, mid, plan.Measures, delinquentSet{}, entitlements.DunningAccessPolicy{})
				require.NoError(t, err)
				require.Contains(t, s.sql, "runs AS MATERIALIZED (")
				require.Contains(t, s.sql, "billing.product_access pa")
				require.Contains(t, s.sql, "billing.invoices o")
				require.Contains(t, s.sql, "billing.subscription_items si")
				require.NotContains(t, s.sql, "hist AS MATERIALIZED")
				require.NotContains(t, s.sql, "billing.payment_methods")
				require.NotContains(t, s.sql, "billing.customers")
				require.NotContains(t, s.sql, "FROM billing.product_access pa, g")
				require.Contains(t, s.sql, "x.product_id = ANY(ARRAY(SELECT p.id FROM billing.products p")
			})
		}
	})

	t.Run("members with member_state uses optimized segments SQL and reads delinquency", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			q    *Query
		}{
			{
				name: "dim_member_state",
				q:    &Query{Measures: []string{"members"}, By: []string{"time", "member_state"}, Grain: "day", Range: &QueryRange{Last: "30d"}},
			},
			{
				name: "filter_member_state",
				q:    &Query{Measures: []string{"members"}, Filters: map[string][]string{"member_state": {"at_risk"}}, Range: &QueryRange{Last: "30d"}},
			},
			{
				name: "dim_member_state_and_product_group",
				q:    &Query{Measures: []string{"members"}, By: []string{"member_state", "product_group"}, Range: &QueryRange{Last: "30d"}},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				plan, verr := ValidateAt(tc.q, now)
				require.Nil(t, verr)
				require.True(t, needsDelinquent(plan))

				s, err := compileMembers(plan, mid, plan.Measures, delinquentSet{}, entitlements.DunningAccessPolicy{})
				require.NoError(t, err)
				require.NotContains(t, s.sql, "CROSS JOIN LATERAL")
				require.NotContains(t, s.sql, "FROM billing.product_access pa, g")
				require.Contains(t, s.sql, "m AS MATERIALIZED (")
				require.Contains(t, s.sql, "w.subscription_id IS NOT NULL")
				require.Contains(t, s.sql, "s.method IS NOT NULL")
				require.Contains(t, s.sql, "pa.source_type NOT IN ('subscription', 'grace', 'book_history')")
				require.Contains(t, s.sql, "(SELECT cust.default_payment_method_id FROM billing.customers cust")
			})
		}
	})

	t.Run("net_new_members only needs delinquency when member_state is referenced", func(t *testing.T) {
		plainPlan, verr := ValidateAt(&Query{
			Measures: []string{"net_new_members"},
			By:       []string{"time"},
			Grain:    "day",
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		require.False(t, needsDelinquent(plainPlan))
		plainStmt, err := compileMemberMoves(plainPlan, mid, plainPlan.Measures, delinquentSet{}, entitlements.DunningAccessPolicy{})
		require.NoError(t, err)
		require.Contains(t, plainStmt.sql, "runs AS MATERIALIZED (")
		require.NotContains(t, plainStmt.sql, "hist AS MATERIALIZED")

		statePlan, verr := ValidateAt(&Query{
			Measures: []string{"net_new_members"},
			By:       []string{"time", "member_state"},
			Grain:    "day",
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		require.True(t, needsDelinquent(statePlan))
		stateStmt, err := compileMemberMoves(statePlan, mid, statePlan.Measures, delinquentSet{}, entitlements.DunningAccessPolicy{})
		require.NoError(t, err)
		require.Contains(t, stateStmt.sql, "m AS MATERIALIZED (")
		require.NotContains(t, stateStmt.sql, "CROSS JOIN LATERAL")
	})

	t.Run("members query uses indexed branch shapes and hash-joined card_ok", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"members"},
			By:       []string{"time", "member_state"},
			Grain:    "day",
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)

		s, err := compileMembers(plan, mid, plan.Measures, delinquentSet{}, entitlements.DunningAccessPolicy{})
		require.NoError(t, err)

		// Branch 3: lossless upper bound and post-filter superseded_at.
		require.NotContains(t, s.sql, "OR l.access_duration_hours IS NOT NULL OR s.access_duration_hours_snapshot IS NOT NULL")
		require.Contains(t, s.sql, "make_interval(hours => COALESCE(l.access_duration_hours, s.access_duration_hours_snapshot))")
		require.Contains(t, s.sql, ") sup ON true")

		// Branch 4: live vs unread-ended split with materialized book_access_as_of (zero import_records joins).
		require.Contains(t, s.sql, "AND s.status <> 'ended' AND s.status IN ('active', 'past_due')")
		require.Contains(t, s.sql, "s.book_access_as_of")
		require.Zero(t, strings.Count(s.sql, "billing.import_records"))

		// Branch 5: grace_start pushed before derive_sub_item_window_end / inf.
		require.Contains(t, s.sql, ") g1\n      LEFT JOIN billing.prices pr")
		require.Contains(t, s.sql, "WHERE g1.grace_start IS NOT NULL\n        AND g1.grace_start <=")

		// Branch 6: split index-backed NOT EXISTS instead of COALESCE predicate.
		require.NotContains(t, s.sql, "AND COALESCE(o.subscription_id, l.subscription_id) = s.id")
		require.Contains(t, s.sql, "AND o.subscription_id = s.id AND l.source IS NULL")
		require.Contains(t, s.sql, "AND l.subscription_id = s.id AND l.source IS NULL AND o.status = 'paid' AND o.subscription_id IS NULL")

		// card_ok: pre-aggregated hash-join over w instead of correlated subquery.
		require.NotContains(t, s.sql, "(SELECT max(w.renews) FROM w WHERE w.subscription_id = s.id")
		require.Contains(t, s.sql, ") wr ON wr.subscription_id = s.id")
		require.NotContains(t, s.sql, "CROSS JOIN LATERAL")
	})
}
