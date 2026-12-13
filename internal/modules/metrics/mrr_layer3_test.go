package metrics

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestLayer3SentinelAndEmptyFilterGuards(t *testing.T) {
	mid := uuid.New()
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	basePlan := func(filters map[string][]string, dims []string) *Plan {
		return &Plan{
			From:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			To:      time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
			AsOf:    now,
			HasTime: true,
			Grain:   "month",
			Buckets: []time.Time{
				time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
				time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
				time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
			},
			Dims:    dims,
			Filters: filters,
		}
	}

	mrrLeaf := []*Measure{measureByName["mrr"]}
	flowLeaf := []*Measure{measureByName["net_new_mrr"]}
	cohortLeaf := []*Measure{measureByName["cohort_value"]}
	baseLeaf := []*Measure{measureByName["churned_subscribers"]}

	// Empty-slice, unparseable, and uuid.Nil sentinel product/PSP filters must fall back (ok=false).
	badProductFilters := []map[string][]string{
		{"product_id": {}},
		{"product_id": {""}},
		{"product_id": {"prod_not_a_uuid"}},
		{"product_id": {"prod_" + uuid.Nil.String()}},
	}
	for _, f := range badProductFilters {
		p := basePlan(f, []string{"currency"})
		_, ok, err := compileMRRRollup(p, mid, mrrLeaf)
		require.NoError(t, err)
		require.False(t, ok, "compileMRRRollup must reject %v", f)

		_, ok, err = compileMRRFlowsRollup(p, mid, flowLeaf)
		require.NoError(t, err)
		require.False(t, ok, "compileMRRFlowsRollup must reject %v", f)

		_, ok, err = compileCohortRollup(p, mid, cohortLeaf)
		require.NoError(t, err)
		require.False(t, ok, "compileCohortRollup must reject %v", f)

		_, ok, err = compileMRRBaseRollup(p, mid, baseLeaf)
		require.NoError(t, err)
		require.False(t, ok, "compileMRRBaseRollup must reject %v", f)
	}

	badPSPFilters := []map[string][]string{
		{"psp": {}},
		{"psp": {""}},
		{"psp": {"psp_" + uuid.Nil.String()}},
	}
	for _, f := range badPSPFilters {
		p := basePlan(f, []string{"currency"})
		_, ok, err := compileMRRRollup(p, mid, mrrLeaf)
		require.NoError(t, err)
		require.False(t, ok, "compileMRRRollup must reject %v", f)
	}

	// Valid non-nil single product filter must still be eligible for Layer-3.
	validProd := billing.ProductID(uuid.New()).String()
	pValid := basePlan(map[string][]string{"product_id": {validProd}}, []string{"currency"})
	_, ok, err := compileMRRRollup(pValid, mid, mrrLeaf)
	require.NoError(t, err)
	require.True(t, ok)

	// Per-PSP subscriber counts must fall back from Layer-3 to Layer-2 so
	// multi-subscription customers on a single PSP count once (matching compileMRRBase).
	validPSP := billing.PSPID(uuid.New()).String()
	pPSPSubs := basePlan(map[string][]string{"psp": {validPSP}}, []string{"currency"})
	_, ok, err = compileMRRRollup(pPSPSubs, mid, []*Measure{measureByName["subscribers_at_period_start"]})
	require.NoError(t, err)
	require.False(t, ok, "by-PSP subscribers_at_period_start must fall back to customer-level Layer-2")

	// Multi-value churn_type filter without churn_type dim must fall back (ok=false).
	pMultiChurn := basePlan(map[string][]string{"churn_type": {"voluntary", "involuntary"}}, []string{"currency"})
	_, ok, err = compileMRRRollup(pMultiChurn, mid, []*Measure{measureByName["subscribers_at_period_start"]})
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = compileMRRBaseRollup(pMultiChurn, mid, baseLeaf)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestCanUseProjectionSkipsNonProjectedFamilies(t *testing.T) {
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for _, name := range []string{"mrr_at_risk", "net_new_mrr_at_risk", "scheduled_mrr", "renewals_due"} {
		plan, verr := ValidateAt(&Query{
			Measures: []string{name},
			By:       []string{"currency"},
			Range:    &QueryRange{From: "2026-04-01", To: "2026-05-01"},
		}, now)
		require.Nil(t, verr, name)
		require.False(t, canUseProjection(plan), "non-projected measure %s must skip projection checks", name)
	}
	for _, name := range []string{"mrr", "net_new_mrr", "nrr", "cohort_retention", "cancellations"} {
		plan, verr := ValidateAt(&Query{
			Measures: []string{name},
			By:       []string{"currency"},
			Range:    &QueryRange{From: "2026-04-01", To: "2026-05-01"},
		}, now)
		require.Nil(t, verr, name)
		require.True(t, canUseProjection(plan), "projected measure %s must use projection", name)
	}
}

func TestCohortRollupLast12mAlignsOpeningMonthAndKeepsHistoricalMidMonthFallback(t *testing.T) {
	mid := uuid.New()
	now := time.Date(2026, 12, 10, 17, 31, 44, 0, time.UTC)
	leaves := measureByName["cohort_retention"].components()

	// Relative 12m cohort query snaps From (2025-12-11 -> 2025-12-01) and hits Layer-3.
	plan12m, verr := ValidateAt(&Query{
		Measures: []string{"cohort_retention"},
		By:       []string{"cohort", "months_since_start", "basis"},
		Range:    &QueryRange{Last: "12m"},
	}, now)
	require.Nil(t, verr)
	st, ok, err := compileCohortRollup(alignCohortPlan(plan12m), mid, leaves)
	require.NoError(t, err)
	require.True(t, ok, "Last: 12m cohort_retention should use Layer-3 rollup")
	require.Contains(t, st.args, "2025-12-01")
	require.Contains(t, st.args, "2027-01-01")

	// Historical mid-month cut (To < AsOf) must still fall back to Layer-2 for exact parity.
	histCut, verr := ValidateAt(&Query{
		Measures: []string{"cohort_retention"},
		By:       []string{"cohort", "months_since_start", "basis"},
		Range:    &QueryRange{From: "2025-11-01", To: "2026-04-17"},
	}, now)
	require.Nil(t, verr)
	_, ok, err = compileCohortRollup(alignCohortPlan(histCut), mid, leaves)
	require.NoError(t, err)
	require.False(t, ok, "historical mid-month To < AsOf must fall back to Layer-2")
}

func TestCohortMRRUsesGrossStartingCohortMRR(t *testing.T) {
	mid := uuid.New()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	leaves := measureByName["cohort_retention"].components()

	// Both Layer-2 (compileCohort) and Layer-3 (compileCohortRollup) must use
	// gross starting MRR (occurred_at = cohort_at), never net end-of-Month-0 MRR.
	plan, verr := ValidateAt(&Query{
		Measures: []string{"cohort_retention"},
		By:       []string{"cohort", "months_since_start", "basis"},
		Range:    &QueryRange{From: "2026-01-01", To: "2026-11-30"},
	}, now)
	require.Nil(t, verr)

	l2, err := compileCohort(plan, mid, leaves)
	require.NoError(t, err)
	require.Contains(t, l2.sql, "FILTER (WHERE m.occurred_at = m.cohort_at)")
	require.Contains(t, l2.sql, "COALESCE(a.start_mrr, 0)::bigint AS mrr_size")
	require.NotContains(t, l2.sql, "MAX(f.amount) FILTER (WHERE g.n = 0)")

	l3, ok, err := compileCohortRollup(plan, mid, leaves)
	require.NoError(t, err)
	require.True(t, ok)
	require.Contains(t, l3.sql, "m.occurred_at = m.cohort_at")
	require.Contains(t, l3.sql, "COALESCE(sm.start_mrr, 0)::bigint AS mrr_size")
	require.NotContains(t, l3.sql, "MAX(f.amount) FILTER (WHERE g.n = 0)")

	// Per-product cohort_retention with basis=mrr falls back cleanly to Layer-2 for exact parity.
	prodMRRPlan, verr := ValidateAt(&Query{
		Measures: []string{"cohort_retention"},
		By:       []string{"cohort", "months_since_start", "basis", "product_id"},
		Range:    &QueryRange{From: "2026-01-01", To: "2026-11-30"},
	}, now)
	require.Nil(t, verr)
	_, ok, err = compileCohortRollup(prodMRRPlan, mid, leaves)
	require.NoError(t, err)
	require.False(t, ok, "per-product MRR cohort_retention must fall back to Layer-2")

	// Per-product subscribers-only cohort_retention and cohort_members stay on Layer-3.
	prodSubPlan, verr := ValidateAt(&Query{
		Measures: []string{"cohort_retention", "cohort_members"},
		By:       []string{"cohort", "months_since_start", "product_id"},
		Range:    &QueryRange{From: "2026-01-01", To: "2026-11-30"},
	}, now)
	require.Nil(t, verr)
	subLeaves := append(slices.Clone(leaves), measureByName["cohort_members"])
	l3Sub, ok, err := compileCohortRollup(prodSubPlan, mid, subLeaves)
	require.NoError(t, err)
	require.True(t, ok, "per-product subscribers cohort query should stay on Layer-3")
	require.Contains(t, l3Sub.sql, "g.sub_size AS m_cohort_members")
}

func TestNewSalesSubscriberMovementsRollupPlan(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	mid := uuid.New()
	leaves := []*Measure{measureByName["subscriber_movements"]}

	// 1. Headline total: movement IN ('new', 'reactivation'), not grouped by movement.
	totalPlan, verr := ValidateAt(&Query{
		Measures: []string{"subscriber_movements"},
		Filters:  map[string][]string{"movement": {"new", "reactivation"}},
		Range:    &QueryRange{From: "2026-11-13", To: "2026-12-13"},
	}, now)
	require.Nil(t, verr)
	totalStmt, ok, err := compileMRRFlowsRollup(totalPlan, mid, leaves)
	require.NoError(t, err)
	require.True(t, ok)
	require.Contains(t, totalStmt.sql, "(v.delta <> 0 OR v.logo_delta <> 0)")
	require.Contains(t, totalStmt.sql, "COALESCE(SUM(x.logo_delta), 0)::bigint AS m_subscriber_movements")
	require.NotContains(t, totalStmt.sql, "AS dim_movement")

	// 2. Brand-new vs returning split: grouped by movement.
	splitPlan, verr := ValidateAt(&Query{
		Measures: []string{"subscriber_movements"},
		By:       []string{"movement"},
		Filters:  map[string][]string{"movement": {"new", "reactivation"}},
		Range:    &QueryRange{From: "2026-11-13", To: "2026-12-13"},
	}, now)
	require.Nil(t, verr)
	splitStmt, ok, err := compileMRRFlowsRollup(splitPlan, mid, leaves)
	require.NoError(t, err)
	require.True(t, ok)
	require.Contains(t, splitStmt.sql, "x.kind AS dim_movement")
	require.Contains(t, splitStmt.sql, "COALESCE(SUM(x.logo_delta), 0)::bigint AS m_subscriber_movements")
}
