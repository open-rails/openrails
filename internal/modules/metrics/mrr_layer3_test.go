package metrics

import (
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
