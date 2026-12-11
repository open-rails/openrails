package metrics

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestCohortLTVCompileAndLayer3Fallback(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()

	plan, verr := ValidateIn(&Query{
		Measures: []string{"cohort_ltv"},
		By:       []string{"cohort", "months_since_start"},
		Range:    &QueryRange{Last: "12m"},
	}, now, time.UTC)
	require.Nil(t, verr)

	// Layer-3 rollup must decline cohort_ltv and fall back to compileCohortLTV.
	_, ok, err := compileCohortRollup(plan, mid, measureByName["cohort_ltv"].components())
	require.NoError(t, err)
	require.False(t, ok, "compileCohortRollup must fall back for cohort_ltv")

	stmts, err := compileRaw(plan, mid, nil, delinquentSet{})
	require.NoError(t, err)
	require.Len(t, stmts, 1)
	require.True(t, stmts[0].usesLog)
	require.Contains(t, stmts[0].sql, "billing.payments p")
	require.Contains(t, stmts[0].sql, "AS m_cohort_cash")
	require.Contains(t, stmts[0].sql, "AS m_cohort_size")
	require.Contains(t, stmts[0].sql, "mrr_mv m")

	// By product_group compiles with lineMovements and paymentPriceJoin.
	prodPlan, verr := ValidateIn(&Query{
		Measures: []string{"cohort_ltv"},
		By:       []string{"cohort", "months_since_start", "product_group"},
		Range:    &QueryRange{Last: "6m"},
	}, now, time.UTC)
	require.Nil(t, verr)
	prodStmts, err := compileRaw(prodPlan, mid, nil, delinquentSet{})
	require.NoError(t, err)
	require.Len(t, prodStmts, 1)
	require.Contains(t, prodStmts[0].sql, "lm AS MATERIALIZED")
	require.Contains(t, prodStmts[0].sql, "LEFT JOIN billing.prices pr")
	require.Contains(t, prodStmts[0].sql, "AS dim_product_group")

	// Rejects time grouping on untimed cohort_ltv.
	_, timeErr := ValidateIn(&Query{
		Measures: []string{"cohort_ltv"},
		By:       []string{"time", "cohort"},
		Grain:    "month",
		Range:    &QueryRange{Last: "6m"},
	}, now, time.UTC)
	require.NotNil(t, timeErr)
}

func TestAlignCohortPlanSnapsOpeningMonthStart(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()

	for _, measure := range []string{"cohort_retention", "cohort_ltv"} {
		plan, verr := ValidateIn(&Query{
			Measures: []string{measure},
			By:       []string{"cohort", "months_since_start"},
			Range:    &QueryRange{Last: "12m"},
		}, now, time.UTC)
		require.Nil(t, verr)
		require.True(t, plan.From.Equal(time.Date(2025, 12, 11, 0, 0, 0, 0, time.UTC)), "got %v", plan.From)

		aligned := alignCohortPlan(plan)
		require.True(t, aligned.From.Equal(time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)), "%s must align opening month to Dec 1, got %v", measure, aligned.From)
		require.True(t, aligned.To.Equal(plan.To), "got %v want %v", aligned.To, plan.To)
	}

	// compileCohortLTV itself snaps its bound From even if called before alignCohortPlan.
	ltvPlan, verr := ValidateIn(&Query{
		Measures: []string{"cohort_ltv"},
		By:       []string{"cohort", "months_since_start"},
		Range:    &QueryRange{Last: "12m"},
	}, now, time.UTC)
	require.Nil(t, verr)
	st, err := compileCohortLTV(ltvPlan, mid, measureByName["cohort_ltv"].components())
	require.NoError(t, err)
	boundFrom, ok := st.args[2].(time.Time)
	require.True(t, ok, "expected time.Time arg at index 2")
	require.True(t, boundFrom.Equal(time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)), "cohort_ltv SQL must bind 1st of opening month, got %v", boundFrom)

	// Non-cohort queries are never modified by alignCohortPlan.
	mrrPlan, verr := ValidateIn(&Query{
		Measures: []string{"mrr"},
		Range:    &QueryRange{Last: "12m"},
	}, now, time.UTC)
	require.Nil(t, verr)
	require.Same(t, mrrPlan, alignCohortPlan(mrrPlan))
}

func TestAtRiskLevelChangesBlanksStateOnlyComparison(t *testing.T) {
	asOf := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	from := asOf.Add(-30 * 24 * time.Hour)
	svc := &Service{}

	for _, tc := range []struct {
		name    string
		reasons []string
	}{
		{name: "overview mixed reasons", reasons: []string{"past_due", "needs_payment_method", "delinquent", "card_expiring"}},
		{name: "unfiltered live risk", reasons: nil},
		{name: "card_expiring only", reasons: []string{"card_expiring"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filters := map[string][]string{}
			if tc.reasons != nil {
				filters["risk_reason"] = tc.reasons
			}
			plan := &Plan{
				From:     from,
				To:       asOf,
				AsOf:     asOf,
				Dims:     []string{"currency"},
				Filters:  filters,
				Measures: []*Measure{measureByName["mrr_at_risk"]},
			}
			res := &Result{
				Rows:        [][]any{{"USD", MoneyCell{Amount: 15502_000_000, Scale: 6}}},
				CompareRows: [][]any{{"USD", MoneyCell{Amount: 0, Scale: 6}}},
			}
			err := svc.levelChangesInSession(context.Background(), nil, plan, from, res)
			require.NoError(t, err)
			require.Len(t, res.CompareRows, 1)
			require.Equal(t, "USD", res.CompareRows[0][0])
			require.Nil(t, res.CompareRows[0][1], "state-only risk comparison must be blanked instead of showing a fake jump from $0.00")
		})
	}
}

func TestBusinessMeasureDescriptionsAvoidRawInternalIdentifiers(t *testing.T) {
	forbidden := []string{
		"cash_kind",
		"dispute_won",
		"recognized_revenue",
		"payment_kind",
		"product_id",
		"product_group",
		"churn_type",
		"risk_reason",
		"from_plan",
		"to_plan",
		"plan_move",
		"decline_cause",
		"first_outcome",
		"miss_reason",
		"recovered_by",
		"deferred_revenue_credit",
		"customer_units",
	}
	for _, m := range Measures {
		if m.Internal || m.Group == billing.MetricsGroup("ops") {
			continue
		}
		for _, tok := range forbidden {
			if strings.Contains(m.Description, tok) {
				t.Errorf("business measure %s description contains raw internal identifier %q: %s", m.Name, tok, m.Description)
			}
		}
	}
}

func TestCohortLTVHistoryKnownFromGating(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	midApr := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mobiusID := billing.PSPID(uuid.New())
	testID := billing.PSPID(uuid.New())

	k := &known{
		list: []billing.PSPKnownThrough{
			{
				PSPID: mobiusID, Key: "mobius", Rail: billing.RailNMI,
				PSPFreshness: billing.PSPFreshness{
					Current:          true,
					KnownThrough:     &now,
					HistoryKnownFrom: &midApr,
					HasData:          true,
				},
			},
			{
				PSPID: testID, Key: "sandbox", Rail: billing.RailStripe,
				PSPFreshness: billing.PSPFreshness{
					Current:          true,
					KnownThrough:     &now,
					HistoryKnownFrom: &now,
					HasData:          true,
				},
			},
		},
		testExcluded: map[billing.PSPID]bool{testID: true},
	}

	plan, verr := ValidateIn(&Query{
		Measures: []string{"cohort_ltv", "cohort_members"},
		By:       []string{"cohort", "months_since_start"},
		Range:    &QueryRange{Last: "12m"},
	}, now, time.UTC)
	require.Nil(t, verr)

	// Compile check: cohort_ltv + cohort_members compiles together via compileCohortLTV.
	stmts, err := compileRaw(plan, uuid.New(), nil, delinquentSet{})
	require.NoError(t, err)
	require.Len(t, stmts, 1)
	require.Contains(t, stmts[0].sql, "AS m_cohort_cash")
	require.Contains(t, stmts[0].sql, "AS m_cohort_members")

	res := &Result{
		Columns: columns(plan),
		Rows: [][]any{
			{"2026-03", "0", "USD", MoneyCell{Amount: 1_200_000, Scale: 6}, int64(50)},
			{"2026-04", "0", "USD", MoneyCell{Amount: 4_500_000, Scale: 6}, int64(60)},
			{"2026-05", "0", "USD", MoneyCell{Amount: 19_990_000, Scale: 6}, int64(70)},
		},
	}
	var svc Service
	out, err := svc.finalizeFreshness(t.Context(), plan, k, res, nil)
	require.NoError(t, err)
	require.Len(t, out.Rows, 3)
	// March and April start before Apr 15 HistoryKnownFrom -> LTV nulled, cohort_members kept.
	require.Nil(t, out.Rows[0][3], "2026-03 cohort_ltv must be nulled before HistoryKnownFrom")
	require.Equal(t, int64(50), out.Rows[0][4])
	require.Nil(t, out.Rows[1][3], "2026-04 cohort_ltv starts Apr 1 < Apr 15 HistoryKnownFrom and must be nulled")
	require.Equal(t, int64(60), out.Rows[1][4])
	// May starts May 1 >= Apr 15 -> kept (and excluded test PSP with HistoryKnownFrom=now ignored).
	require.Equal(t, MoneyCell{Amount: 19_990_000, Scale: 6}, out.Rows[2][3])
	require.Equal(t, int64(70), out.Rows[2][4])

	// cohort_retention is NOT gated by payment HistoryKnownFrom.
	retPlan, verr := ValidateIn(&Query{
		Measures: []string{"cohort_retention"},
		By:       []string{"cohort", "months_since_start"},
		Range:    &QueryRange{Last: "12m"},
	}, now, time.UTC)
	require.Nil(t, verr)
	retRes := &Result{
		Columns: columns(retPlan),
		Rows:    [][]any{{"2026-03", "0", "USD", 0.95}},
	}
	k.gateCohortLTV(retPlan, retRes)
	require.Equal(t, 0.95, retRes.Rows[0][3])

	// HistoryKnownFrom = Jan 1 keeps Jan cohort (start == HistoryKnownFrom).
	kJan := &known{
		list: []billing.PSPKnownThrough{{
			PSPID: mobiusID, Key: "mobius", Rail: billing.RailNMI,
			PSPFreshness: billing.PSPFreshness{Current: true, KnownThrough: &now, HistoryKnownFrom: &jan1, HasData: true},
		}},
	}
	resJan := &Result{
		Columns: columns(plan),
		Rows:    [][]any{{"2026-01", "0", "USD", MoneyCell{Amount: 19_990_000, Scale: 6}, int64(40)}},
	}
	kJan.gateCohortLTV(plan, resJan)
	require.Equal(t, MoneyCell{Amount: 19_990_000, Scale: 6}, resJan.Rows[0][3])
}
