package metrics

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
)

func TestGroupDashboardProducts(t *testing.T) {
	if got := GroupDashboardProducts(nil); got == nil || len(got) != 0 {
		t.Fatalf("empty input = %#v, want non-nil empty slice", got)
	}
	tg := "membership"
	id1, id2, id3, id4 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	rows := []gen.ListDashboardProductsRow{
		{ID: id1, DisplayName: "Legacy", Archived: true},
		{ID: id2, DisplayName: "Silver", Archived: true, TierGroup: &tg},
		{ID: id3, DisplayName: "Gold", Archived: false, TierGroup: &tg},
		{ID: id4, DisplayName: "Add-on", Archived: false},
	}
	got := GroupDashboardProducts(rows)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(got), got)
	}
	if got[0].ID != billing.ProductID(id4).String() || got[0].Name != "Add-on" || got[0].Archived {
		t.Errorf("[0] = %+v", got[0])
	}
	if got[1].ID != "tier_group:membership" || got[1].Name != "membership" || got[1].Archived {
		t.Errorf("[1] = %+v (mixed archived tier group must stay active)", got[1])
	}
	if !slices.Equal(got[1].ProductIDs, []billing.ProductID{billing.ProductID(id2), billing.ProductID(id3)}) {
		t.Errorf("[1].ProductIDs = %v", got[1].ProductIDs)
	}
	if got[2].ID != billing.ProductID(id1).String() || got[2].Name != "Legacy" || !got[2].Archived {
		t.Errorf("[2] = %+v (archived must sort after active)", got[2])
	}
}

func TestAllLogStatementsReferenceKnownTempTables(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()
	rng := &billing.MetricsRange{Last: "90d"}
	next := &billing.MetricsRange{Next: "12w"}
	for _, m := range Measures {
		if m.Internal {
			continue
		}
		q := billing.QueryMetricsParams{Measures: []string{m.Name}, Range: rng}
		if m.Name == "scheduled_mrr" || m.Name == "renewals_due" || m.Name == "expected_renewal_revenue" || m.Name == "expected_renewals" ||
			m.Name == "expected_new_sales" || m.Name == "expected_new_sales_count" || m.Name == "expected_new_sales_daily_rate" || m.Name == "expected_new_sales_trend" {
			q.Range = next
		}
		if m.Name == "cohort_retention" {
			q.By = []string{"cohort", "months_since_start"}
		} else if m.Per != "" {
			q.By = []string{m.Per}
		}
		plan, invalid := ValidateIn(&q, now, time.UTC)
		if invalid != nil {
			t.Fatalf("%s: unexpected validation error: %+v", m.Name, invalid)
		}
		stmts, err := compileRaw(plan, mid, nil, delinquentSet{})
		if err != nil {
			t.Fatalf("%s: compileRaw: %v", m.Name, err)
		}
		for _, st := range stmts {
			if !st.usesLog {
				continue
			}
			refs := mrrhistory.ReferencedTables(st.sql)
			if len(refs) == 0 {
				t.Errorf("%s (%s): usesLog statement references no known derived MRR temp table", m.Name, st.family)
			}
		}
	}
}

func TestNeedsUnprojectedMRRLogClassification(t *testing.T) {
	now := time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC)
	rng := &billing.MetricsRange{Last: "90d"}
	next := &billing.MetricsRange{Next: "12w"}

	mustPlan := func(q billing.QueryMetricsParams) *Plan {
		t.Helper()
		p, invalid := ValidateIn(&q, now, time.UTC)
		if invalid != nil {
			t.Fatalf("%+v: unexpected validation error: %+v", q.Measures, invalid)
		}
		return p
	}

	// Purely projected MRR measures can run in parallel on the worker pool once caught up.
	for _, q := range []billing.QueryMetricsParams{
		{Measures: []string{"mrr"}, Range: rng, Compare: "previous_period"},
		{Measures: []string{"mrr", "subscribers"}, By: []string{"time"}, Grain: "day", Range: rng},
		{Measures: []string{"mrr_movements"}, By: []string{"time", "movement"}, Grain: "day", Range: rng},
		{Measures: []string{"nrr", "grr"}, By: []string{"time"}, Grain: "month", Range: rng},
		{Measures: []string{"net_expansion_mrr"}, Range: rng},
		{Measures: []string{"cohort_retention"}, By: []string{"cohort", "months_since_start"}, Range: rng},
		{Measures: []string{"cancellations"}, Range: rng},
		{Measures: []string{"cmrr"}, Range: rng},
		{Measures: []string{"unconfirmed_mrr"}, Range: rng},
	} {
		p := mustPlan(q)
		if !canUseProjection(p) {
			t.Errorf("%v: expected canUseProjection=true", q.Measures)
		}
		if needsUnprojectedMRRLog(p) {
			t.Errorf("%v: expected needsUnprojectedMRRLog=false", q.Measures)
		}
	}

	// Non-projected MRR measures need live mrr_rk/mrr_now state and stay eligible for shared temp tables.
	for _, q := range []billing.QueryMetricsParams{
		{Measures: []string{"mrr_at_risk"}, Range: rng},
		{Measures: []string{"net_new_mrr_at_risk"}, Range: rng},
		{Measures: []string{"scheduled_mrr"}, Range: next},
		{Measures: []string{"renewals_due"}, Range: next},
		{Measures: []string{"expected_renewal_revenue"}, Range: next},
	} {
		p := mustPlan(q)
		if !needsMRRLog(p) {
			t.Errorf("%v: expected needsMRRLog=true", q.Measures)
		}
		if !needsUnprojectedMRRLog(p) {
			t.Errorf("%v: expected needsUnprojectedMRRLog=true", q.Measures)
		}
	}

	// Mixed plans combining projected and unprojected measures stay in the unprojected group.
	mixed := mustPlan(billing.QueryMetricsParams{Measures: []string{"mrr", "mrr_at_risk"}, Range: rng})
	if !canUseProjection(mixed) || !needsUnprojectedMRRLog(mixed) {
		t.Errorf("mixed plan: canUseProjection=%v needsUnprojectedMRRLog=%v, want true/true", canUseProjection(mixed), needsUnprojectedMRRLog(mixed))
	}
}

func TestRankPageCurrenciesWarmCacheDecimalAndMultiScale(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	svc := &Service{}
	svc.Cache(nil, func() time.Time { return now }, nil, nil)

	live := &Result{
		Columns: []Column{{Name: "currency"}, {Name: "cash"}, {Name: "mrr"}},
		Rows: [][]any{
			{"EUR", MoneyCell{Amount: 50_000_000_000, Scale: 6}, MoneyCell{Amount: 0, Scale: 6}},
			{"JPY", MoneyCell{Amount: 600_000_000, Scale: 4}, MoneyCell{Amount: 0, Scale: 4}},
			{"GBP", MoneyCell{Amount: 72_892_000_000, Scale: 6}, MoneyCell{Amount: 0, Scale: 6}},
			{"USD", MoneyCell{Amount: 73_080_600_000, Scale: 6}, MoneyCell{Amount: 0, Scale: 6}},
			{"CAD", nil, MoneyCell{Amount: 1_000_000, Scale: 6}},
		},
	}

	wantOrder := []string{"USD", "GBP", "JPY", "EUR", "CAD"}
	gotLive, err := rankPageCurrencies(live)
	require.NoError(t, err)
	require.Equal(t, wantOrder, gotLive)

	svc.cache.putTTL(ctx, "page-activity-key", live, CacheTTL)
	cached, ok := svc.cache.getTTL(ctx, "page-activity-key", CacheTTL)
	require.True(t, ok)
	require.Equal(t, "73080.6", cached.Rows[3][1])
	require.Equal(t, "72892", cached.Rows[2][1])

	gotCached, err := rankPageCurrencies(cached)
	require.NoError(t, err)
	require.Equal(t, wantOrder, gotCached, "warm-cache decimal and whole-dollar strings must sort identically to live MoneyCell values")

	_, err = cellMajorAmount("not-a-decimal", "USD")
	require.Error(t, err)
}
