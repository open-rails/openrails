package metrics

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
)

func TestFromBookMRRClassification(t *testing.T) {
	for _, name := range []string{
		"mrr",
		"subscribers",
		"net_new_mrr",
		"mrr_movements",
		"subscriber_churn_rate",
		"nrr",
		"grr",
		"cancellations",
		"arpa",
		"cmrr",
		"ltv",
		"entries",
		"entry_mrr",
		"net_expansion_mrr",
		"plan_moves",
		"cohort_retention",
	} {
		m := measureByName[name]
		require.NotNil(t, m, "measure %s must exist", name)
		require.True(t, fromBookMRR(m), "measure %s should be eligible for book MRR history", name)
	}

	for _, name := range []string{
		"cash",
		"payments",
		"attempts",
		"authorization_rate",
		"vamp_ratio",
		"rebill_rate",
		"members",
		"unconfirmed_mrr",
		"scheduled_mrr",
	} {
		m := measureByName[name]
		require.NotNil(t, m, "measure %s must exist", name)
		require.False(t, fromBookMRR(m), "measure %s must NOT use book MRR history fallback", name)
	}
}

func TestBookMRRFreshnessScoping(t *testing.T) {
	now := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	bookAsOf := time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC)
	providerReadAt := time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC)
	pspID := billing.PSPID(uuid.New())

	unreadPSP := billing.PSPKnownThrough{
		PSPID: pspID,
		Key:   "nmi-legacy",
		Rail:  billing.RailNMI,
		PSPFreshness: billing.PSPFreshness{
			Current:      false,
			KnownThrough: nil,
			Source:       billing.KnownThroughNone,
			Cause:        billing.PSPNotConfigured,
			HasData:      true,
		},
	}

	b1 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	b2 := time.Date(2026, 6, 4, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	b3 := time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	b4 := time.Date(2026, 6, 8, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)

	t.Run("MRR series renders up to bookThrough and nulls after it while Freshness stays undated", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"mrr"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "10d"},
		}, now)
		require.Nil(t, verr)

		k := &known{
			list:        []billing.PSPKnownThrough{unreadPSP},
			held:        []billing.PSPKnownThrough{unreadPSP},
			bookThrough: map[billing.PSPID]time.Time{pspID: bookAsOf},
		}
		rows := [][]any{
			{b1, "USD", MoneyCell{Amount: 1000}},
			{b2, "USD", MoneyCell{Amount: 1200}},
			{b3, "USD", MoneyCell{Amount: 1200}},
			{b4, "USD", MoneyCell{Amount: 1200}},
		}
		k.markSeries(plan, rows)

		require.Equal(t, MoneyCell{Amount: 1000}, rows[0][2])
		require.Equal(t, MoneyCell{Amount: 1200}, rows[1][2])
		require.Nil(t, rows[2][2], "bucket at bookAsOf must be nulled")
		require.Nil(t, rows[3][2], "bucket after bookAsOf must be nulled")

		kt := k.knownThrough(plan)
		require.NotNil(t, kt)
		require.True(t, kt.Equal(bookAsOf))

		// result.Freshness (k.list) remains untouched provider evidence.
		require.Nil(t, k.list[0].KnownThrough)
		require.Equal(t, billing.KnownThroughNone, k.list[0].Source)
		require.Equal(t, billing.PSPNotConfigured, k.list[0].Cause)
	})

	t.Run("MRR stays null when PSP has no imported MRR rows", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"mrr"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "10d"},
		}, now)
		require.Nil(t, verr)

		k := &known{
			list: []billing.PSPKnownThrough{unreadPSP},
			held: []billing.PSPKnownThrough{unreadPSP},
		}
		rows := [][]any{
			{b1, "USD", MoneyCell{Amount: 1000}},
			{b2, "USD", MoneyCell{Amount: 1200}},
		}
		k.markSeries(plan, rows)
		require.Nil(t, rows[0][2])
		require.Nil(t, rows[1][2])
		require.Nil(t, k.knownThrough(plan))
	})

	t.Run("non-MRR PSP measures stay null even when bookThrough is present", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"cash", "authorization_rate"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "10d"},
		}, now)
		require.Nil(t, verr)

		k := &known{
			list:        []billing.PSPKnownThrough{unreadPSP},
			held:        []billing.PSPKnownThrough{unreadPSP},
			bookThrough: map[billing.PSPID]time.Time{pspID: bookAsOf},
		}
		rows := [][]any{
			{b1, "USD", MoneyCell{Amount: 500}, 0.95},
			{b2, "USD", MoneyCell{Amount: 600}, 0.96},
		}
		k.markSeries(plan, rows)
		require.Nil(t, rows[0][2])
		require.Nil(t, rows[0][3])
		require.Nil(t, rows[1][2])
		require.Nil(t, rows[1][3])
		require.Nil(t, k.knownThrough(plan))
	})

	t.Run("mixed MRR and cash query keeps MRR through bookThrough while nulling cash", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"mrr", "cash"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "10d"},
		}, now)
		require.Nil(t, verr)

		k := &known{
			list:        []billing.PSPKnownThrough{unreadPSP},
			held:        []billing.PSPKnownThrough{unreadPSP},
			bookThrough: map[billing.PSPID]time.Time{pspID: bookAsOf},
		}
		rows := [][]any{
			{b1, "USD", MoneyCell{Amount: 1000}, MoneyCell{Amount: 500}},
			{b3, "USD", MoneyCell{Amount: 1200}, MoneyCell{Amount: 600}},
		}
		k.markSeries(plan, rows)
		require.Equal(t, MoneyCell{Amount: 1000}, rows[0][2], "MRR before bookAsOf kept")
		require.Nil(t, rows[0][3], "cash stays null without provider evidence")
		require.Nil(t, rows[1][2], "MRR at bookAsOf nulled")
		require.Nil(t, rows[1][3], "cash stays null")
		require.Nil(t, k.knownThrough(plan), "mixed query with undated non-MRR measure reports nil known_through")
	})

	t.Run("provider KnownThrough always outranks bookThrough even when older", func(t *testing.T) {
		readPSP := unreadPSP
		readPSP.KnownThrough = &providerReadAt
		readPSP.Source = billing.KnownThroughRead

		plan, verr := ValidateAt(&Query{
			Measures: []string{"mrr"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "10d"},
		}, now)
		require.Nil(t, verr)

		k := &known{
			list:        []billing.PSPKnownThrough{readPSP},
			held:        []billing.PSPKnownThrough{readPSP},
			bookThrough: map[billing.PSPID]time.Time{pspID: bookAsOf},
		}
		rows := [][]any{
			{b1, "USD", MoneyCell{Amount: 1000}},
			{b2, "USD", MoneyCell{Amount: 1200}},
		}
		k.markSeries(plan, rows)
		require.Equal(t, MoneyCell{Amount: 1000}, rows[0][2], "before provider read_at kept")
		require.Nil(t, rows[1][2], "after provider read_at nulled even though before bookAsOf")

		kt := k.knownThrough(plan)
		require.NotNil(t, kt)
		require.True(t, kt.Equal(providerReadAt))
	})
}

func TestCohortRetentionFreshnessGating(t *testing.T) {
	now := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	bookAsOf := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
	pspID := billing.PSPID(uuid.New())

	unreadPSP := billing.PSPKnownThrough{
		PSPID: pspID,
		Key:   "nmi-legacy",
		Rail:  billing.RailNMI,
		PSPFreshness: billing.PSPFreshness{
			Current:      false,
			KnownThrough: nil,
			Source:       billing.KnownThroughNone,
			Cause:        billing.PSPCatchingUp,
			HasData:      true,
		},
	}

	plan, verr := ValidateAt(&Query{
		Measures: []string{"cohort_retention"},
		By:       []string{"cohort", "months_since_start", "basis"},
		Range:    &QueryRange{Last: "12m"},
	}, now)
	require.Nil(t, verr)

	var svc Service

	t.Run("undated held PSP without complete bookThrough nulls all cohort retention cells", func(t *testing.T) {
		k := &known{
			list: []billing.PSPKnownThrough{unreadPSP},
			held: []billing.PSPKnownThrough{unreadPSP},
		}
		res := &Result{
			Columns: columns(plan),
			Rows: [][]any{
				{"2026-01", "0", "subscribers", "USD", 1.0},
				{"2026-01", "1", "subscribers", "USD", 0.99},
				{"2026-02", "0", "subscribers", "USD", 1.0},
			},
		}
		out, err := svc.lastKnownWith(t.Context(), plan, k, res, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("undated PSP with no bookThrough must not issue cut query")
			return nil, nil
		})
		require.NoError(t, err)
		require.Len(t, out.Rows, 3)
		for i, row := range out.Rows {
			require.Nil(t, row[len(row)-1], "row %d cohort_retention must be nulled while unread subs remain", i)
		}
		require.Nil(t, k.knownThrough(plan))
	})

	t.Run("undated held PSP with complete bookThrough cuts cohort retention at bookThrough", func(t *testing.T) {
		k := &known{
			list:        []billing.PSPKnownThrough{unreadPSP},
			held:        []billing.PSPKnownThrough{unreadPSP},
			bookThrough: map[billing.PSPID]time.Time{pspID: bookAsOf},
		}
		res := &Result{
			Columns: columns(plan),
			Rows: [][]any{
				{"2026-01", "0", "subscribers", "USD", 1.0},
				{"2026-01", "1", "subscribers", "USD", 0.85},
				{"2026-05", "0", "subscribers", "USD", 1.0},
			},
		}
		var cutTo time.Time
		out, err := svc.lastKnownWith(t.Context(), plan, k, res, func(_ context.Context, cutPlan *Plan) (*Result, error) {
			cutTo = cutPlan.To
			return &Result{
				Columns: columns(cutPlan),
				Rows: [][]any{
					{"2026-01", "0", "subscribers", "USD", 1.0},
					{"2026-01", "1", "subscribers", "USD", 0.82},
				},
			}, nil
		})
		require.NoError(t, err)
		require.True(t, cutTo.Equal(bookAsOf), "cut query must end at bookThrough")
		require.Len(t, out.Rows, 2, "cohorts past bookThrough must be dropped")
		require.Equal(t, 0.82, out.Rows[1][4])
		kt := k.knownThrough(plan)
		require.NotNil(t, kt)
		require.True(t, kt.Equal(bookAsOf))
	})

	t.Run("knownThrough at or before plan.From nulls in-range cohort rows without emitting out-of-range cohorts", func(t *testing.T) {
		staleAt := plan.From.Add(-24 * time.Hour)
		datedPSP := unreadPSP
		datedPSP.KnownThrough = &staleAt
		datedPSP.Source = billing.KnownThroughRead

		k := &known{
			list: []billing.PSPKnownThrough{datedPSP},
			held: []billing.PSPKnownThrough{datedPSP},
		}
		require.Empty(t, plannedCutPlans(plan, k), "pure-flow cohort query with knownThrough <= plan.From must not pre-plan cutAt")

		res := &Result{
			Columns: columns(plan),
			Rows: [][]any{
				{"2026-01", "0", "subscribers", "USD", 1.0},
				{"2026-01", "1", "subscribers", "USD", 0.9},
			},
		}
		out, err := svc.lastKnownWith(t.Context(), plan, k, res, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("must not call cutAt when knownThrough <= plan.From for pure-flow cohort query")
			return nil, nil
		})
		require.NoError(t, err)
		require.Len(t, out.Rows, 2)
		for i, row := range out.Rows {
			require.Equal(t, "2026-01", row[0], "must keep only in-range cohorts")
			require.Nil(t, row[len(row)-1], "row %d cohort_retention must be nulled", i)
		}
		kt := k.knownThrough(plan)
		require.NotNil(t, kt)
		require.True(t, kt.Equal(staleAt))
	})

	t.Run("bookIncomplete blocks cohort_retention while allowing stale MRR through bookAsOf", func(t *testing.T) {
		k := &known{
			list:           []billing.PSPKnownThrough{unreadPSP},
			held:           []billing.PSPKnownThrough{unreadPSP},
			bookThrough:    map[billing.PSPID]time.Time{pspID: bookAsOf},
			bookIncomplete: map[billing.PSPID]bool{pspID: true},
		}
		cohortRes := &Result{
			Columns: columns(plan),
			Rows: [][]any{
				{"2026-01", "0", "subscribers", "USD", 1.0},
				{"2026-01", "1", "subscribers", "USD", 0.9},
			},
		}
		out, err := svc.lastKnownWith(t.Context(), plan, k, cohortRes, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("incomplete book must not issue cohort cut query")
			return nil, nil
		})
		require.NoError(t, err)
		for _, row := range out.Rows {
			require.Nil(t, row[len(row)-1], "cohort_retention stays null when bookIncomplete is set")
		}
		require.Nil(t, k.knownThrough(plan))

		mrrPlan, verr := ValidateAt(&Query{
			Measures: []string{"mrr"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "60d"},
		}, now)
		require.Nil(t, verr)
		kt := k.knownThrough(mrrPlan)
		require.NotNil(t, kt)
		require.True(t, kt.Equal(bookAsOf), "MRR displays through bookAsOf even when bookIncomplete is true")
	})
}

func TestUnpricedSecondPSPAndMembersKnownThrough(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	bookAsOf := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	mobiusID := billing.PSPID(uuid.New())
	ccbillID := billing.PSPID(uuid.New())

	mobius := billing.PSPKnownThrough{
		PSPID: mobiusID,
		Key:   "mobius",
		Rail:  billing.RailNMI,
		PSPFreshness: billing.PSPFreshness{
			Current:      false,
			KnownThrough: nil,
			Source:       billing.KnownThroughNone,
			Cause:        billing.PSPNotConfigured,
			HasData:      true,
		},
	}
	ccbill := billing.PSPKnownThrough{
		PSPID: ccbillID,
		Key:   "ccbill",
		Rail:  billing.RailCCBill,
		PSPFreshness: billing.PSPFreshness{
			Current:      false,
			KnownThrough: nil,
			Source:       billing.KnownThroughNone,
			Cause:        billing.PSPNotConfigured,
			HasData:      true,
		},
	}

	k := &known{
		list:           []billing.PSPKnownThrough{mobius, ccbill},
		held:           []billing.PSPKnownThrough{mobius, ccbill},
		bookThrough:    map[billing.PSPID]time.Time{mobiusID: bookAsOf},
		bookUnpriced:   map[billing.PSPID]time.Time{ccbillID: bookAsOf},
		bookAsOf:       map[billing.PSPID]time.Time{mobiusID: bookAsOf, ccbillID: bookAsOf},
		bookIncomplete: map[billing.PSPID]bool{mobiusID: true, ccbillID: true},
	}

	d4 := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	d5 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	d6 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)

	t.Run("unpriced ccbill does not blank mobius MRR on all-PSP query", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"mrr"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "7d"},
		}, now)
		require.Nil(t, verr)

		rows := [][]any{
			{d4, "USD", MoneyCell{Amount: 7012000}},
			{d5, "USD", MoneyCell{Amount: 7012000}},
			{d6, "USD", MoneyCell{Amount: 7012000}},
		}
		k.markSeries(plan, rows)
		require.Equal(t, MoneyCell{Amount: 7012000}, rows[0][2], "MRR before bookAsOf kept")
		require.Nil(t, rows[1][2], "MRR at bookAsOf nulled")
		require.Nil(t, rows[2][2], "MRR after bookAsOf nulled")

		kt := k.knownThrough(plan)
		require.NotNil(t, kt)
		require.True(t, kt.Equal(bookAsOf))
	})

	t.Run("unpriced ccbill alone still returns nil MRR and nil cancellations", func(t *testing.T) {
		cancelPlan, verr := ValidateAt(&Query{
			Measures: []string{"cancellations"},
			By:       []string{"time"},
			Grain:    "day",
			Filters:  map[string][]string{"psp": {ccbillID.String()}},
			Range:    &QueryRange{Last: "7d"},
		}, now)
		require.Nil(t, verr)

		cancelRows := [][]any{{d4, int64(0)}}
		k.markSeries(cancelPlan, cancelRows)
		require.Nil(t, cancelRows[0][1], "unpriced PSP filtered alone must stay nil")
		require.Nil(t, k.knownThrough(cancelPlan))

		onlyCCBill := &known{
			list:           []billing.PSPKnownThrough{ccbill},
			held:           []billing.PSPKnownThrough{ccbill},
			bookUnpriced:   map[billing.PSPID]time.Time{ccbillID: bookAsOf},
			bookAsOf:       map[billing.PSPID]time.Time{ccbillID: bookAsOf},
			bookIncomplete: map[billing.PSPID]bool{ccbillID: true},
		}
		mrrPlan, verr := ValidateAt(&Query{
			Measures: []string{"mrr"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "7d"},
		}, now)
		require.Nil(t, verr)
		mrrRows := [][]any{{d4, "USD", MoneyCell{Amount: 0}}}
		onlyCCBill.markSeries(mrrPlan, mrrRows)
		require.Nil(t, mrrRows[0][2], "merchant with only an unpriced PSP must stay nil, never fake $0")
		require.Nil(t, onlyCCBill.knownThrough(mrrPlan))
	})

	t.Run("members exposes bookAsOf known_through without nulling projected trailing points", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"members"},
			By:       []string{"time"},
			Grain:    "day",
			Range:    &QueryRange{Last: "7d"},
		}, now)
		require.Nil(t, verr)

		rows := [][]any{
			{d4, int64(1500)},
			{d5, int64(1498)},
			{d6, int64(1495)},
		}
		k.markSeries(plan, rows)
		require.Equal(t, int64(1500), rows[0][1])
		require.Equal(t, int64(1498), rows[1][1], "projected members at bookAsOf must not be nulled")
		require.Equal(t, int64(1495), rows[2][1], "projected members after bookAsOf must not be nulled")

		kt := k.knownThrough(plan)
		require.NotNil(t, kt)
		require.True(t, kt.Equal(bookAsOf), "members exposes bookAsOf so UI paints the grey projected band")
	})

	t.Run("forward-looking and non-PSP measures never report stale knownThrough", func(t *testing.T) {
		dated := mobius
		dated.KnownThrough = &bookAsOf
		dated.Source = billing.KnownThroughRead
		kDated := &known{
			list: []billing.PSPKnownThrough{dated},
			held: []billing.PSPKnownThrough{dated},
		}
		for _, q := range []*Query{
			{Measures: []string{"scheduled_mrr"}, Range: &QueryRange{Next: "30d"}},
			{Measures: []string{"expected_renewal_revenue"}, Range: &QueryRange{Next: "30d"}},
			{Measures: []string{"expected_new_sales"}, Range: &QueryRange{Next: "30d"}},
			{Measures: []string{"expected_new_sales_daily_rate"}, Range: &QueryRange{Next: "30d"}},
			{Measures: []string{"expected_new_sales_trend"}, Range: &QueryRange{Next: "30d"}},
			{Measures: []string{"unconfirmed_mrr"}, Range: &QueryRange{Last: "30d"}},
		} {
			plan, verr := ValidateAt(q, now)
			require.Nil(t, verr)
			require.Nil(t, kDated.knownThrough(plan), "non-PSP/forward-looking measure %v must never get stale knownThrough", q.Measures)
		}
	})
}

func TestFromLiveMoneyClassification(t *testing.T) {
	for _, name := range []string{
		"mrr",
		"subscribers",
		"net_new_mrr",
		"cancellations",
		"cohort_retention",
		"mrr_at_risk",
		"net_new_mrr_at_risk",
		"cash",
		"payments",
		"refund_rate",
		"chargeback_rate",
		"disputes",
		"recognized_revenue",
		"balance",
		"credits_sold",
	} {
		m := measureByName[name]
		require.NotNil(t, m, "measure %s must exist", name)
		require.True(t, fromLiveMoney(m), "measure %s excludes moneyutil.ExcludedTestPSP and must be classified as live-money", name)
	}

	for _, name := range []string{
		"attempts",
		"authorization_rate",
		"rebills",
		"rebill_rate",
		"vamp_ratio",
		"ecm_ratio",
		"fraud_warnings",
		"sales",
		"verification_pressure",
		"members",
		"net_new_members",
		"unconfirmed_mrr",
		"scheduled_mrr",
		"expected_renewal_revenue",
		"expected_new_sales",
		"expected_new_sales_daily_rate",
		"expected_new_sales_trend",
	} {
		m := measureByName[name]
		require.NotNil(t, m, "measure %s must exist", name)
		require.False(t, fromLiveMoney(m), "measure %s must NOT be classified as live-money", name)
	}
}

func TestExcludedTestPSPs(t *testing.T) {
	liveID := uuid.New()
	testID := uuid.New()
	archivedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	t.Run("sandbox merchant with only non-live PSPs excludes none", func(t *testing.T) {
		excluded := excludedTestPSPs([]gen.ListPSPFreshnessRow{
			{PspID: testID, Key: "nmi-test", Rail: "nmi", Live: false},
		})
		require.Empty(t, excluded)
	})

	t.Run("merchant with live PSP excludes non-live PSP", func(t *testing.T) {
		excluded := excludedTestPSPs([]gen.ListPSPFreshnessRow{
			{PspID: liveID, Key: "mobius", Rail: "nmi", Live: true},
			{PspID: testID, Key: "ccbill", Rail: "ccbill", Live: false},
		})
		require.True(t, excluded[billing.PSPID(testID)])
		require.False(t, excluded[billing.PSPID(liveID)])
	})

	t.Run("merchant with superseded empty live PSP still excludes non-live PSP", func(t *testing.T) {
		excluded := excludedTestPSPs([]gen.ListPSPFreshnessRow{
			{PspID: liveID, Key: "ccbill-live", Rail: "ccbill", Live: true, SupersededAt: &archivedAt, HasData: false},
			{PspID: testID, Key: "stripe-test", Rail: "stripe", Live: false, HasData: true},
		})
		require.True(t, excluded[billing.PSPID(testID)])
		require.False(t, excluded[billing.PSPID(liveID)])
	})
}

func TestTestPSPFreshnessGating(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	bookAsOf := time.Date(2026, 12, 5, 20, 34, 33, 0, time.UTC)
	mobiusID := billing.PSPID(uuid.New())
	ccbillID := billing.PSPID(uuid.New())

	mobius := billing.PSPKnownThrough{
		PSPID: mobiusID,
		Key:   "mobius",
		Rail:  billing.RailNMI,
		PSPFreshness: billing.PSPFreshness{
			Current:      true,
			KnownThrough: &now,
			Source:       billing.KnownThroughNow,
			HasData:      true,
		},
	}
	ccbill := billing.PSPKnownThrough{
		PSPID: ccbillID,
		Key:   "ccbill",
		Rail:  billing.RailCCBill,
		PSPFreshness: billing.PSPFreshness{
			Current:      false,
			KnownThrough: nil,
			Source:       billing.KnownThroughNone,
			Cause:        billing.PSPNotConfigured,
			HasData:      true,
		},
	}

	k := &known{
		list:           []billing.PSPKnownThrough{mobius, ccbill},
		held:           []billing.PSPKnownThrough{ccbill},
		bookUnpriced:   map[billing.PSPID]time.Time{ccbillID: bookAsOf},
		bookAsOf:       map[billing.PSPID]time.Time{ccbillID: bookAsOf},
		bookIncomplete: map[billing.PSPID]bool{ccbillID: true},
		testExcluded:   map[billing.PSPID]bool{ccbillID: true},
	}

	d4 := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	d6 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	d8 := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)

	var svc Service

	t.Run("unconfigured non-live PSP does not drag live MRR known_through back or null trailing buckets", func(t *testing.T) {
		seriesPlan, verr := ValidateAt(&Query{
			Measures: []string{"mrr"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "7d"},
		}, now)
		require.Nil(t, verr)
		require.False(t, needsFreshnessCut(seriesPlan, k))
		require.Empty(t, plannedCutPlans(seriesPlan, k))

		rows := [][]any{
			{d4, "USD", MoneyCell{Amount: 7000000}},
			{d6, "USD", MoneyCell{Amount: 7100000}},
			{d8, "USD", MoneyCell{Amount: 7200000}},
		}
		k.markSeries(seriesPlan, rows)
		require.Equal(t, MoneyCell{Amount: 7000000}, rows[0][2])
		require.Equal(t, MoneyCell{Amount: 7100000}, rows[1][2])
		require.Equal(t, MoneyCell{Amount: 7200000}, rows[2][2])
		require.Nil(t, k.knownThrough(seriesPlan))

		figPlan, verr := ValidateAt(&Query{
			Measures: []string{"mrr"},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		res := &Result{
			Columns: columns(figPlan),
			Rows:    [][]any{{"USD", MoneyCell{Amount: 7200000}}},
		}
		out, err := svc.lastKnownWith(t.Context(), figPlan, k, res, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("excluded test PSP must not trigger cutAt query for live MRR")
			return nil, nil
		})
		require.NoError(t, err)
		require.Equal(t, MoneyCell{Amount: 7200000}, out.Rows[0][1])
		require.Nil(t, k.knownThrough(figPlan))
	})

	t.Run("unconfigured non-live PSP does not null live cash, payments, revenue, or cohort retention", func(t *testing.T) {
		cashPlan, verr := ValidateAt(&Query{
			Measures: []string{"cash", "payments"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "7d"},
		}, now)
		require.Nil(t, verr)
		require.False(t, needsFreshnessCut(cashPlan, k))

		cashRows := [][]any{
			{d4, "USD", MoneyCell{Amount: 500000}, int64(5)},
			{d8, "USD", MoneyCell{Amount: 600000}, int64(6)},
		}
		k.markSeries(cashPlan, cashRows)
		require.Equal(t, MoneyCell{Amount: 500000}, cashRows[0][2])
		require.Equal(t, int64(5), cashRows[0][3])
		require.Equal(t, MoneyCell{Amount: 600000}, cashRows[1][2])
		require.Equal(t, int64(6), cashRows[1][3])
		require.Nil(t, k.knownThrough(cashPlan))

		cohortPlan, verr := ValidateAt(&Query{
			Measures: []string{"cohort_retention"},
			By:       []string{"cohort", "months_since_start", "basis"},
			Range:    &QueryRange{Last: "12m"},
		}, now)
		require.Nil(t, verr)
		cohortRes := &Result{
			Columns: columns(cohortPlan),
			Rows: [][]any{
				{"2026-10", "0", "subscribers", "USD", 1.0},
				{"2026-10", "1", "subscribers", "USD", 0.85},
			},
		}
		out, err := svc.lastKnownWith(t.Context(), cohortPlan, k, cohortRes, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("excluded test PSP must not trigger cutAt query for cohort_retention")
			return nil, nil
		})
		require.NoError(t, err)
		require.Equal(t, 0.85, out.Rows[1][4])
		require.Nil(t, k.knownThrough(cohortPlan))
	})

	t.Run("members still exposes bookAsOf; mixed synced+undated operational queries keep synced data while undated PSP alone stays nil", func(t *testing.T) {
		memPlan, verr := ValidateAt(&Query{
			Measures: []string{"members"},
			By:       []string{"time"},
			Grain:    "day",
			Range:    &QueryRange{Last: "7d"},
		}, now)
		require.Nil(t, verr)
		kt := k.knownThrough(memPlan)
		require.NotNil(t, kt)
		require.True(t, kt.Equal(bookAsOf), "members includes product_access from non-live PSPs and keeps bookAsOf projection cutoff")

		// Owner decision (2026-12-11): when at least one PSP is synced (mobius)
		// and another is undated (ccbill), combined All-PSPs operational queries
		// keep the synced PSP's values while Freshness reports ccbill as undated.
		attemptsPlan, verr := ValidateAt(&Query{
			Measures: []string{"attempts", "authorization_rate"},
			By:       []string{"time"},
			Grain:    "day",
			Range:    &QueryRange{Last: "7d"},
		}, now)
		require.Nil(t, verr)
		attemptRows := [][]any{
			{d4, int64(10), 0.9},
			{d8, int64(12), 0.92},
		}
		k.markSeries(attemptsPlan, attemptRows)
		require.Equal(t, int64(10), attemptRows[0][1])
		require.Equal(t, 0.9, attemptRows[0][2])
		require.Equal(t, int64(12), attemptRows[1][1])
		require.Equal(t, 0.92, attemptRows[1][2])

		// Filtering specifically to the undated PSP alone (0 synced PSPs) still blanks to nil.
		ccbillOnlyPlan, verr := ValidateAt(&Query{
			Measures: []string{"attempts", "authorization_rate"},
			By:       []string{"time"},
			Grain:    "day",
			Filters:  map[string][]string{"psp": {ccbillID.String()}},
			Range:    &QueryRange{Last: "7d"},
		}, now)
		require.Nil(t, verr)
		ccbillRows := [][]any{
			{d4, int64(10), 0.9},
			{d8, int64(12), 0.92},
		}
		k.markSeries(ccbillOnlyPlan, ccbillRows)
		require.Nil(t, ccbillRows[0][1])
		require.Nil(t, ccbillRows[0][2])
		require.Nil(t, ccbillRows[1][1])
		require.Nil(t, ccbillRows[1][2])
	})

	t.Run("stale second live PSP still gates live MRR and cash while excluded test PSP does not blank them", func(t *testing.T) {
		stripeID := billing.PSPID(uuid.New())
		stripeKT := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
		stripeLive := billing.PSPKnownThrough{
			PSPID: stripeID,
			Key:   "stripe-live",
			Rail:  billing.RailStripe,
			PSPFreshness: billing.PSPFreshness{
				Current:      false,
				KnownThrough: &stripeKT,
				Source:       billing.KnownThroughRead,
				Cause:        billing.PSPUnreachable,
				HasData:      true,
			},
		}
		kMulti := &known{
			list:           []billing.PSPKnownThrough{mobius, stripeLive, ccbill},
			held:           []billing.PSPKnownThrough{stripeLive, ccbill},
			bookUnpriced:   map[billing.PSPID]time.Time{ccbillID: bookAsOf},
			bookIncomplete: map[billing.PSPID]bool{ccbillID: true},
			testExcluded:   map[billing.PSPID]bool{ccbillID: true},
		}
		cashPlan, verr := ValidateAt(&Query{
			Measures: []string{"cash"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "7d"},
		}, now)
		require.Nil(t, verr)
		cashRows := [][]any{
			{d4, "USD", MoneyCell{Amount: 500000}},
			{d6, "USD", MoneyCell{Amount: 600000}},
			{d8, "USD", MoneyCell{Amount: 700000}},
		}
		kMulti.markSeries(cashPlan, cashRows)
		require.Equal(t, MoneyCell{Amount: 500000}, cashRows[0][2], "before stale live PSP cutoff kept")
		require.Nil(t, cashRows[1][2], "at stale live PSP cutoff nulled")
		require.Nil(t, cashRows[2][2], "after stale live PSP cutoff nulled")
		kt := kMulti.knownThrough(cashPlan)
		require.NotNil(t, kt)
		require.True(t, kt.Equal(stripeKT))
	})

	t.Run("current non-live PSP does not satisfy hasOtherMRR for an unpriced stale live PSP", func(t *testing.T) {
		liveCCBillID := billing.PSPID(uuid.New())
		testStripeID := billing.PSPID(uuid.New())
		liveCCBill := billing.PSPKnownThrough{
			PSPID: liveCCBillID,
			Key:   "ccbill-live",
			Rail:  billing.RailCCBill,
			PSPFreshness: billing.PSPFreshness{
				Current:      false,
				KnownThrough: nil,
				Source:       billing.KnownThroughNone,
				Cause:        billing.PSPNotConfigured,
				HasData:      true,
			},
		}
		testStripe := billing.PSPKnownThrough{
			PSPID: testStripeID,
			Key:   "stripe-test",
			Rail:  billing.RailStripe,
			PSPFreshness: billing.PSPFreshness{
				Current:      true,
				KnownThrough: &now,
				Source:       billing.KnownThroughNow,
				HasData:      true,
			},
		}
		kOnlyLiveUnpriced := &known{
			list:         []billing.PSPKnownThrough{liveCCBill, testStripe},
			held:         []billing.PSPKnownThrough{liveCCBill},
			bookUnpriced: map[billing.PSPID]time.Time{liveCCBillID: bookAsOf},
			testExcluded: map[billing.PSPID]bool{testStripeID: true},
		}
		mrrPlan, verr := ValidateAt(&Query{
			Measures: []string{"mrr"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "7d"},
		}, now)
		require.Nil(t, verr)
		rows := [][]any{{d4, "USD", MoneyCell{Amount: 0}}}
		kOnlyLiveUnpriced.markSeries(mrrPlan, rows)
		require.Nil(t, rows[0][2], "unpriced live PSP must stay nil rather than counting test PSP as another live MRR source")
		require.Nil(t, kOnlyLiveUnpriced.knownThrough(mrrPlan))
	})
}

func TestFromLiveRiskClassification(t *testing.T) {
	for _, name := range []string{"mrr_at_risk", "net_new_mrr_at_risk"} {
		m := measureByName[name]
		require.NotNil(t, m, "measure %s must exist", name)
		require.True(t, fromLiveRisk(m), "measure %s must be classified as live risk", name)
		require.True(t, fromLiveMoney(m), "measure %s must remain live-money", name)
		require.False(t, fromBookMRR(m), "measure %s must NOT use bookThrough when a priced PSP is undated", name)
	}
	for _, name := range []string{"mrr", "cash", "payments", "cohort_retention", "unconfirmed_mrr", "attempts"} {
		m := measureByName[name]
		require.NotNil(t, m, "measure %s must exist", name)
		require.False(t, fromLiveRisk(m), "measure %s must NOT be classified as live risk", name)
	}
}

func TestUnpricedLivePSPDoesNotBlankAtRiskOrCohort(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	bookAsOf := time.Date(2026, 12, 5, 20, 34, 33, 0, time.UTC)
	mobiusID := billing.PSPID(uuid.New())
	ccbillID := billing.PSPID(uuid.New())

	mobiusCurrent := billing.PSPKnownThrough{
		PSPID: mobiusID,
		Key:   "mobius",
		Rail:  billing.RailNMI,
		PSPFreshness: billing.PSPFreshness{
			Current:      true,
			KnownThrough: &now,
			Source:       billing.KnownThroughNow,
			HasData:      true,
		},
	}
	ccbillUnpriced := billing.PSPKnownThrough{
		PSPID: ccbillID,
		Key:   "ccbill",
		Rail:  billing.RailCCBill,
		PSPFreshness: billing.PSPFreshness{
			Current:      false,
			KnownThrough: nil,
			Source:       billing.KnownThroughNone,
			Cause:        billing.PSPNotConfigured,
			HasData:      true,
		},
	}

	kLiveAndUnpriced := &known{
		list:           []billing.PSPKnownThrough{mobiusCurrent, ccbillUnpriced},
		held:           []billing.PSPKnownThrough{ccbillUnpriced},
		bookUnpriced:   map[billing.PSPID]time.Time{ccbillID: bookAsOf},
		bookAsOf:       map[billing.PSPID]time.Time{ccbillID: bookAsOf},
		bookIncomplete: map[billing.PSPID]bool{ccbillID: true},
	}

	kOnlyUnpriced := &known{
		list:           []billing.PSPKnownThrough{ccbillUnpriced},
		held:           []billing.PSPKnownThrough{ccbillUnpriced},
		bookUnpriced:   map[billing.PSPID]time.Time{ccbillID: bookAsOf},
		bookAsOf:       map[billing.PSPID]time.Time{ccbillID: bookAsOf},
		bookIncomplete: map[billing.PSPID]bool{ccbillID: true},
	}

	d4 := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	d6 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	d8 := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)

	var svc Service

	t.Run("unpriced live PSP does not blank or rewind live mrr_at_risk and net_new_mrr_at_risk", func(t *testing.T) {
		figPlan, verr := ValidateAt(&Query{
			Measures: []string{"mrr_at_risk", "net_new_mrr_at_risk"},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		require.False(t, needsFreshnessCut(figPlan, kLiveAndUnpriced))
		require.Empty(t, plannedCutPlans(figPlan, kLiveAndUnpriced))

		res := &Result{
			Columns: columns(figPlan),
			Rows:    [][]any{{"USD", MoneyCell{Amount: 9597000000}, MoneyCell{Amount: 500000000}}},
		}
		out, err := svc.lastKnownWith(t.Context(), figPlan, kLiveAndUnpriced, res, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("unpriced zero-MRR PSP must not trigger cutAt for live mrr_at_risk")
			return nil, nil
		})
		require.NoError(t, err)
		require.Equal(t, MoneyCell{Amount: 9597000000}, out.Rows[0][1])
		require.Equal(t, MoneyCell{Amount: 500000000}, out.Rows[0][2])
		require.Nil(t, kLiveAndUnpriced.knownThrough(figPlan))

		seriesPlan, verr := ValidateAt(&Query{
			Measures: []string{"mrr_at_risk"},
			By:       []string{"time", "currency"},
			Grain:    "day",
			Range:    &QueryRange{Last: "7d"},
		}, now)
		require.Nil(t, verr)
		seriesRows := [][]any{
			{d4, "USD", MoneyCell{Amount: 9000000000}},
			{d6, "USD", MoneyCell{Amount: 9200000000}},
			{d8, "USD", MoneyCell{Amount: 9597000000}},
		}
		kLiveAndUnpriced.markSeries(seriesPlan, seriesRows)
		require.Equal(t, MoneyCell{Amount: 9000000000}, seriesRows[0][2])
		require.Equal(t, MoneyCell{Amount: 9200000000}, seriesRows[1][2])
		require.Equal(t, MoneyCell{Amount: 9597000000}, seriesRows[2][2])
		require.Nil(t, kLiveAndUnpriced.knownThrough(seriesPlan))
	})

	t.Run("unpriced live PSP alone still returns nil for mrr_at_risk and net_new_mrr_at_risk", func(t *testing.T) {
		figPlan, verr := ValidateAt(&Query{
			Measures: []string{"mrr_at_risk", "net_new_mrr_at_risk"},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		res := &Result{
			Columns: columns(figPlan),
			Rows:    [][]any{{"USD", MoneyCell{Amount: 0}, MoneyCell{Amount: 0}}},
		}
		out, err := svc.lastKnownWith(t.Context(), figPlan, kOnlyUnpriced, res, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("undated unpriced PSP alone must not issue cutAt")
			return nil, nil
		})
		require.NoError(t, err)
		require.Nil(t, out.Rows[0][1])
		require.Nil(t, out.Rows[0][2])
		require.Nil(t, kOnlyUnpriced.knownThrough(figPlan))
	})

	t.Run("stale priced PSP still gates mrr_at_risk by provider freshness", func(t *testing.T) {
		// Undated priced PSP with bookThrough must still null mrr_at_risk.
		mobiusUndated := billing.PSPKnownThrough{
			PSPID: mobiusID,
			Key:   "mobius",
			Rail:  billing.RailNMI,
			PSPFreshness: billing.PSPFreshness{
				Current:      false,
				KnownThrough: nil,
				Source:       billing.KnownThroughNone,
				Cause:        billing.PSPNotConfigured,
				HasData:      true,
			},
		}
		kUndatedPriced := &known{
			list:         []billing.PSPKnownThrough{mobiusUndated, ccbillUnpriced},
			held:         []billing.PSPKnownThrough{mobiusUndated, ccbillUnpriced},
			bookThrough:  map[billing.PSPID]time.Time{mobiusID: bookAsOf},
			bookUnpriced: map[billing.PSPID]time.Time{ccbillID: bookAsOf},
		}
		figPlan, verr := ValidateAt(&Query{
			Measures: []string{"mrr_at_risk"},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		res := &Result{
			Columns: columns(figPlan),
			Rows:    [][]any{{"USD", MoneyCell{Amount: 9597000000}}},
		}
		out, err := svc.lastKnownWith(t.Context(), figPlan, kUndatedPriced, res, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("undated priced PSP must not issue cutAt for mrr_at_risk")
			return nil, nil
		})
		require.NoError(t, err)
		require.Nil(t, out.Rows[0][1])
		require.Nil(t, kUndatedPriced.knownThrough(figPlan))

		// Dated stale priced PSP cuts mrr_at_risk at its provider KnownThrough (dec6), not ccbill's bookAsOf (dec5).
		dec6 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
		mobiusDated := mobiusUndated
		mobiusDated.KnownThrough = &dec6
		mobiusDated.Source = billing.KnownThroughRead
		mobiusDated.Cause = billing.PSPUnreachable
		kDatedPriced := &known{
			list:         []billing.PSPKnownThrough{mobiusDated, ccbillUnpriced},
			held:         []billing.PSPKnownThrough{mobiusDated, ccbillUnpriced},
			bookUnpriced: map[billing.PSPID]time.Time{ccbillID: bookAsOf},
		}
		cuts := plannedCutPlans(figPlan, kDatedPriced)
		require.Len(t, cuts, 1)
		require.True(t, cuts[0].To.Equal(dec6))
		kt := kDatedPriced.knownThrough(figPlan)
		require.NotNil(t, kt)
		require.True(t, kt.Equal(dec6))
	})

	t.Run("unpriced live PSP does not blank or rewind cohort_retention or live MRR when another live PSP is current", func(t *testing.T) {
		cohortPlan, verr := ValidateAt(&Query{
			Measures: []string{"cohort_retention"},
			By:       []string{"cohort", "months_since_start", "basis"},
			Range:    &QueryRange{Last: "12m"},
		}, now)
		require.Nil(t, verr)

		require.False(t, needsFreshnessCut(cohortPlan, kLiveAndUnpriced))
		require.Empty(t, plannedCutPlans(cohortPlan, kLiveAndUnpriced))

		res := &Result{
			Columns: columns(cohortPlan),
			Rows: [][]any{
				{"2026-09", "0", "subscribers", "USD", 1.0},
				{"2026-09", "1", "subscribers", "USD", 0.85},
				{"2026-12", "0", "subscribers", "USD", 1.0},
			},
		}
		out, err := svc.lastKnownWith(t.Context(), cohortPlan, kLiveAndUnpriced, res, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("unpriced zero-MRR PSP must not rewind current cohort_retention back to bookAsOf")
			return nil, nil
		})
		require.NoError(t, err)
		require.Len(t, out.Rows, 3)
		require.Equal(t, 0.85, out.Rows[1][4])
		require.Nil(t, kLiveAndUnpriced.knownThrough(cohortPlan))

		// Live MRR, churn, cancellations, and subscribers are also not truncated by ccbill's older bookAsOf.
		for _, m := range []string{"mrr", "subscribers", "subscriber_churn_rate", "cancellations"} {
			p, verr := ValidateAt(&Query{
				Measures: []string{m},
				Range:    &QueryRange{Last: "30d"},
			}, now)
			require.Nil(t, verr, m)
			require.False(t, needsFreshnessCut(p, kLiveAndUnpriced), "unpriced zero-MRR PSP must not trigger cut for %s", m)
			require.Nil(t, kLiveAndUnpriced.knownThrough(p), "unpriced zero-MRR PSP must not truncate %s at bookAsOf", m)
		}
	})

	t.Run("unpriced live PSP alone still nulls cohort_retention and priced bookIncomplete still blocks cohort_retention", func(t *testing.T) {
		cohortPlan, verr := ValidateAt(&Query{
			Measures: []string{"cohort_retention"},
			By:       []string{"cohort", "months_since_start", "basis"},
			Range:    &QueryRange{Last: "12m"},
		}, now)
		require.Nil(t, verr)

		res := &Result{
			Columns: columns(cohortPlan),
			Rows:    [][]any{{"2026-09", "0", "subscribers", "USD", 1.0}},
		}
		out, err := svc.lastKnownWith(t.Context(), cohortPlan, kOnlyUnpriced, res, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("unpriced PSP alone must not issue cohort cut query")
			return nil, nil
		})
		require.NoError(t, err)
		require.Nil(t, out.Rows[0][4])
		require.Nil(t, kOnlyUnpriced.knownThrough(cohortPlan))

		// Priced PSP with bookIncomplete still blocks cohort_retention even when another live PSP is current.
		stripeID := billing.PSPID(uuid.New())
		stripeIncomplete := billing.PSPKnownThrough{
			PSPID: stripeID,
			Key:   "stripe-legacy",
			Rail:  billing.RailStripe,
			PSPFreshness: billing.PSPFreshness{
				Current:      false,
				KnownThrough: nil,
				Source:       billing.KnownThroughNone,
				Cause:        billing.PSPCatchingUp,
				HasData:      true,
			},
		}
		kPricedIncomplete := &known{
			list:           []billing.PSPKnownThrough{mobiusCurrent, stripeIncomplete, ccbillUnpriced},
			held:           []billing.PSPKnownThrough{stripeIncomplete, ccbillUnpriced},
			bookThrough:    map[billing.PSPID]time.Time{stripeID: bookAsOf},
			bookUnpriced:   map[billing.PSPID]time.Time{ccbillID: bookAsOf},
			bookIncomplete: map[billing.PSPID]bool{stripeID: true, ccbillID: true},
		}
		res2 := &Result{
			Columns: columns(cohortPlan),
			Rows:    [][]any{{"2026-09", "0", "subscribers", "USD", 1.0}},
		}
		out2, err := svc.lastKnownWith(t.Context(), cohortPlan, kPricedIncomplete, res2, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("priced bookIncomplete PSP must still block cohort_retention")
			return nil, nil
		})
		require.NoError(t, err)
		require.Nil(t, out2.Rows[0][4])
		require.Nil(t, kPricedIncomplete.knownThrough(cohortPlan))
	})

	t.Run("mixed mrr and mrr_at_risk query reports earliest knownThrough across active modes", func(t *testing.T) {
		dec6 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
		mobiusDated := mobiusCurrent
		mobiusDated.Current = false
		mobiusDated.KnownThrough = &dec6
		mobiusDated.Source = billing.KnownThroughRead
		mobiusDated.Cause = billing.PSPUnreachable
		kDatedAndUnpriced := &known{
			list:           []billing.PSPKnownThrough{mobiusDated, ccbillUnpriced},
			held:           []billing.PSPKnownThrough{mobiusDated, ccbillUnpriced},
			bookUnpriced:   map[billing.PSPID]time.Time{ccbillID: bookAsOf},
			bookAsOf:       map[billing.PSPID]time.Time{ccbillID: bookAsOf},
			bookIncomplete: map[billing.PSPID]bool{ccbillID: true},
		}
		mixedPlan, verr := ValidateAt(&Query{
			Measures: []string{"mrr", "mrr_at_risk"},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		kt := kDatedAndUnpriced.knownThrough(mixedPlan)
		require.NotNil(t, kt)
		require.True(t, kt.Equal(dec6), "mixed mrr + mrr_at_risk cuts at dated priced PSP (dec6), not unpriced bookAsOf (dec5)")
		require.Nil(t, kLiveAndUnpriced.knownThrough(mixedPlan), "current priced PSP + unpriced zero-MRR PSP stays current")
	})
}

func TestFreshnessCutPreservesFullMonthMTDChurnRate(t *testing.T) {
	now := time.Date(2026, 12, 10, 21, 0, 0, 0, time.UTC)
	knownThrough := time.Date(2026, 12, 10, 17, 31, 44, 0, time.UTC)
	pspID := billing.PSPID(uuid.New())
	stalePSP := billing.PSPKnownThrough{
		PSPID: pspID,
		Key:   "mobius",
		Rail:  billing.RailNMI,
		PSPFreshness: billing.PSPFreshness{
			Current:      false,
			KnownThrough: &knownThrough,
			Source:       billing.KnownThroughRead,
			Cause:        billing.PSPCatchingUp,
			HasData:      true,
		},
	}
	k := &known{
		list: []billing.PSPKnownThrough{stalePSP},
		held: []billing.PSPKnownThrough{stalePSP},
	}
	var svc Service

	// 148 churned out of 1905 opening subscribers = 7.769% raw MTD churn.
	const churned, opening int64 = 148, 1905
	wantRaw := float64(churned) / float64(opening)

	t.Run("freshness-cut KPI figure keeps symmetric monthly-normalized rate and updates CompareRange", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"subscriber_churn_rate"},
			Filters:  map[string][]string{"currency": {"USD"}},
			Range:    &QueryRange{Last: "30d"},
			Compare:  "previous_period",
		}, time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC))
		require.Nil(t, verr)

		cutAt := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
		kCut := &known{
			list: []billing.PSPKnownThrough{{
				PSPID: pspID, Key: "mobius", Rail: billing.RailNMI,
				PSPFreshness: billing.PSPFreshness{
					Current: false, KnownThrough: &cutAt, Source: billing.KnownThroughRead, Cause: billing.PSPCatchingUp, HasData: true,
				},
			}},
			held: []billing.PSPKnownThrough{{
				PSPID: pspID, Key: "mobius", Rail: billing.RailNMI,
				PSPFreshness: billing.PSPFreshness{
					Current: false, KnownThrough: &cutAt, Source: billing.KnownThroughRead, Cause: billing.PSPCatchingUp, HasData: true,
				},
			}},
		}
		origPrevFrom := plan.From.Add(-plan.To.Sub(plan.From))
		res := &Result{
			Columns:      columns(plan),
			Rows:         [][]any{{0.05}},
			CompareRange: &RangeOut{From: origPrevFrom.UTC(), To: plan.From.UTC()},
			CompareRows:  [][]any{{0.05}},
		}
		// Primary has slightly higher churn (51/1000) than compare (50/1000) over the matched 28d cut window.
		// Deflating primary by 28/30 previously flipped true +0.11 pp worse churn into fake negative green!
		var wantPrimary, wantCompare float64
		var wantCutCmpRange RangeOut
		out, err := svc.lastKnownWith(t.Context(), plan, kCut, res, func(_ context.Context, cutPlan *Plan) (*Result, error) {
			require.True(t, cutPlan.To.Equal(cutAt))
			pRows, err := assemble(cutPlan, map[string]*group{
				groupKey(time.Time{}, nil): {
					vals: map[string]leaf{
						"churned_subscribers":         {n: 51},
						"subscribers_at_period_start": {n: 1000},
					},
				},
			}, currency.Registry{})
			require.NoError(t, err)
			prevPlan := *cutPlan
			prevPlan.From = cutPlan.From.Add(-cutPlan.To.Sub(cutPlan.From))
			prevPlan.To = cutPlan.From
			cRows, err := assemble(&prevPlan, map[string]*group{
				groupKey(time.Time{}, nil): {
					vals: map[string]leaf{
						"churned_subscribers":         {n: 50},
						"subscribers_at_period_start": {n: 1000},
					},
				},
			}, currency.Registry{})
			require.NoError(t, err)
			wantPrimary = pRows[0][0].(float64)
			wantCompare = cRows[0][0].(float64)
			wantCutCmpRange = RangeOut{From: prevPlan.From.UTC(), To: prevPlan.To.UTC()}
			return &Result{
				Columns:      columns(cutPlan),
				Rows:         pRows,
				CompareRange: &wantCutCmpRange,
				CompareRows:  cRows,
			}, nil
		})
		require.NoError(t, err)
		require.Len(t, out.Rows, 1)
		require.Len(t, out.CompareRows, 1)
		gotPrimary := out.Rows[0][0].(float64)
		gotCompare := out.CompareRows[0][0].(float64)
		require.InDelta(t, wantPrimary, gotPrimary, 1e-12, "primary must keep true monthly-normalized rate")
		require.InDelta(t, wantCompare, gotCompare, 1e-12, "compare must keep true monthly-normalized rate")
		require.Greater(t, gotPrimary, gotCompare, "delta sign must stay positive when primary churn is worse")
		require.NotNil(t, out.CompareRange)
		require.True(t, out.CompareRange.From.Equal(wantCutCmpRange.From), "CompareRange.From must match cut compare window")
		require.True(t, out.CompareRange.To.Equal(wantCutCmpRange.To), "CompareRange.To must match cut compare window")
	})

	t.Run("monthly series bucket cut mid-month keeps raw MTD churn", func(t *testing.T) {
		plan, verr := ValidateAt(&Query{
			Measures: []string{"subscriber_churn_rate"},
			By:       []string{"time"},
			Grain:    "month",
			Filters:  map[string][]string{"currency": {"USD"}},
			Range:    &QueryRange{From: "2026-11-01", To: "2026-12-31"},
		}, now)
		require.Nil(t, verr)

		nov := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		dec := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		rows := [][]any{
			{nov.Format(time.RFC3339), 0.05},
			{dec.Format(time.RFC3339), wantRaw},
		}
		err := svc.heldBucketsWith(t.Context(), plan, k, rows, func(_ context.Context, cutPlan *Plan) (*Result, error) {
			g := map[string]*group{
				groupKey(nov, nil): {
					bucket: nov,
					vals: map[string]leaf{
						"churned_subscribers":         {n: 50},
						"subscribers_at_period_start": {n: 1000},
					},
				},
				groupKey(dec, nil): {
					bucket: dec,
					vals: map[string]leaf{
						"churned_subscribers":         {n: churned},
						"subscribers_at_period_start": {n: opening},
					},
				},
			}
			cutRows, err := assemble(cutPlan, g, currency.Registry{})
			require.NoError(t, err)
			return &Result{Columns: columns(cutPlan), Rows: cutRows}, nil
		})
		require.NoError(t, err)
		require.InDelta(t, 0.05, rows[0][1].(float64), 1e-12)
		require.InDelta(t, wantRaw, rows[1][1].(float64), 1e-12, "in-progress month bucket must stay at raw MTD churn")
	})

	t.Run("warm resultCache json.Number cut cells preserve monthly rate without deflating", func(t *testing.T) {
		var cachedSvc Service
		cachedSvc.Cache(nil, func() time.Time { return now }, nil, nil)
		plan, verr := ValidateAt(&Query{
			Measures: []string{"subscriber_churn_rate"},
			Filters:  map[string][]string{"currency": {"USD"}},
			Range:    &QueryRange{From: "2026-12-01", To: "2026-12-31"},
		}, now)
		require.Nil(t, verr)

		res := &Result{
			Columns: columns(plan),
			Rows:    [][]any{{wantRaw}},
		}
		var wantMonthly float64
		out, err := cachedSvc.lastKnownWith(t.Context(), plan, k, res, func(ctx context.Context, cutPlan *Plan) (*Result, error) {
			g := map[string]*group{
				groupKey(time.Time{}, nil): {
					vals: map[string]leaf{
						"churned_subscribers":         {n: churned},
						"subscribers_at_period_start": {n: opening},
					},
				},
			}
			rows, err := assemble(cutPlan, g, currency.Registry{})
			require.NoError(t, err)
			wantMonthly = rows[0][0].(float64)
			cachedSvc.cache.put(ctx, "cut-key", &Result{Columns: columns(cutPlan), Rows: rows})
			cached, ok := cachedSvc.cache.get(ctx, "cut-key")
			require.True(t, ok)
			_, isNum := cached.Rows[0][0].(json.Number)
			require.True(t, isNum, "expected json.Number from resultCache.get, got %T", cached.Rows[0][0])
			return cached, nil
		})
		require.NoError(t, err)
		require.Len(t, out.Rows, 1)
		got, err := out.Rows[0][0].(json.Number).Float64()
		require.NoError(t, err)
		require.InDelta(t, wantMonthly, got, 1e-12, "warm-cache cut figure must keep true monthly-normalized rate")
	})

	t.Run("buyers and card_testers filtered to current PSP are not held back by undated PSP", func(t *testing.T) {
		mobiusID := billing.PSPID(uuid.New())
		ccbillID := billing.PSPID(uuid.New())
		mobius := billing.PSPKnownThrough{
			PSPID: mobiusID, Key: "mobius", Rail: billing.RailNMI,
			PSPFreshness: billing.PSPFreshness{Current: true, KnownThrough: &now, Source: billing.KnownThroughNow, HasData: true},
		}
		ccbill := billing.PSPKnownThrough{
			PSPID: ccbillID, Key: "ccbill", Rail: billing.RailCCBill,
			PSPFreshness: billing.PSPFreshness{Current: false, KnownThrough: nil, Source: billing.KnownThroughNone, Cause: billing.PSPNotConfigured, HasData: true},
		}
		km := &known{
			list: []billing.PSPKnownThrough{mobius, ccbill},
			held: []billing.PSPKnownThrough{ccbill},
		}
		for _, measure := range []string{"buyers", "checkout_loss_rate", "card_testers"} {
			plan, verr := ValidateAt(&Query{
				Measures: []string{measure},
				Filters:  map[string][]string{"psp": {mobiusID.String()}},
				Range:    &QueryRange{Last: "30d"},
			}, now)
			require.Nil(t, verr, measure)
			res := &Result{Columns: columns(plan), Rows: [][]any{{int64(42)}}}
			out, err := svc.lastKnownWith(t.Context(), plan, km, res, func(context.Context, *Plan) (*Result, error) {
				t.Fatalf("%s filtered to current PSP must not cut", measure)
				return nil, nil
			})
			require.NoError(t, err)
			require.Equal(t, int64(42), out.Rows[0][0], "%s must not be nulled by undated ccbill", measure)
			require.Nil(t, km.knownThrough(plan))
		}
	})
}

func TestPlanCutAtPreservesAsOf(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	from := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	cut := time.Date(2026, 12, 10, 23, 29, 37, 0, time.UTC)

	p := &Plan{From: from, To: now, AsOf: now}
	c := p.cutAt(cut)
	require.True(t, c.To.Equal(cut), "cutAt must clamp To to cut instant")
	require.True(t, c.AsOf.Equal(now), "cutAt must preserve p.AsOf so backdated rows and Layer-3 rollups remain eligible")
	require.True(t, c.From.Equal(from), "cutAt keeps From when cut > From")

	earlier := from.Add(-24 * time.Hour)
	c2 := p.cutAt(earlier)
	require.True(t, c2.To.Equal(earlier))
	require.True(t, c2.AsOf.Equal(now), "cutAt must preserve p.AsOf even when cut <= From")
	require.True(t, c2.From.Equal(earlier.Add(-now.Sub(from))))
}

func TestPartialPSPFreshnessBounds(t *testing.T) {
	// Owner decision (2026-12-11): when at least one active PSP is synced and
	// another active PSP is undated, combined All-PSPs queries compute from
	// synced PSPs rather than blanking to null while result.Freshness reports
	// the undated PSP(s). Filtering to an undated PSP alone still blanks to nil.
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	dec6 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	mobiusID := billing.PSPID(uuid.New())
	ccbillID := billing.PSPID(uuid.New())

	mobiusCurrent := billing.PSPKnownThrough{
		PSPID: mobiusID, Key: "mobius", Rail: billing.RailNMI,
		PSPFreshness: billing.PSPFreshness{Current: true, KnownThrough: &now, Source: billing.KnownThroughNow, HasData: true},
	}
	mobiusStale := billing.PSPKnownThrough{
		PSPID: mobiusID, Key: "mobius", Rail: billing.RailNMI,
		PSPFreshness: billing.PSPFreshness{Current: false, KnownThrough: &dec6, Source: billing.KnownThroughRead, Cause: billing.PSPUnreachable, HasData: true},
	}
	ccbillUndated := billing.PSPKnownThrough{
		PSPID: ccbillID, Key: "ccbill", Rail: billing.RailCCBill,
		PSPFreshness: billing.PSPFreshness{Current: false, KnownThrough: nil, Source: billing.KnownThroughNone, Cause: billing.PSPNotConfigured, HasData: true},
	}

	var svc Service

	t.Run("all-PSPs cash and authorization_rate keep synced mobius figures while undated ccbill stays in Freshness", func(t *testing.T) {
		k := &known{
			list: []billing.PSPKnownThrough{mobiusCurrent, ccbillUndated},
			held: []billing.PSPKnownThrough{ccbillUndated},
		}
		for _, tc := range []struct {
			measure string
			row     []any
		}{
			{"cash", []any{"USD", MoneyCell{Amount: 72720_000_000}}},
			{"authorization_rate", []any{0.7707}},
			{"rebills", []any{int64(410)}},
			{"rebill_rate", []any{0.84}},
		} {
			plan, verr := ValidateAt(&Query{
				Measures: []string{tc.measure},
				Range:    &QueryRange{Last: "30d"},
			}, now)
			require.Nil(t, verr, tc.measure)
			require.False(t, needsFreshnessCut(plan, k), "%s with synced+undated PSPs needs no cut", tc.measure)
			res := &Result{Columns: columns(plan), Rows: [][]any{append([]any(nil), tc.row...)}}
			out, err := svc.lastKnownWith(t.Context(), plan, k, res, func(context.Context, *Plan) (*Result, error) {
				t.Fatalf("%s must not issue cut query when synced PSP is current", tc.measure)
				return nil, nil
			})
			require.NoError(t, err)
			require.Equal(t, tc.row[len(tc.row)-1], out.Rows[0][len(tc.row)-1], "%s must preserve synced PSP value", tc.measure)
			require.Nil(t, k.knownThrough(plan))
		}
		// Freshness list preserves undated ccbill for UI partial-bound badges.
		require.Nil(t, k.list[1].KnownThrough)
		require.True(t, k.list[1].HasData)
		require.False(t, k.list[1].Current)
	})

	t.Run("stale-dated synced PSP plus undated PSP cuts at synced PSP known_through instead of blanking", func(t *testing.T) {
		k := &known{
			list: []billing.PSPKnownThrough{mobiusStale, ccbillUndated},
			held: []billing.PSPKnownThrough{mobiusStale, ccbillUndated},
		}
		plan, verr := ValidateAt(&Query{
			Measures: []string{"cash"},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		require.True(t, needsFreshnessCut(plan, k))
		kt := k.knownThrough(plan)
		require.NotNil(t, kt)
		require.True(t, kt.Equal(dec6), "must cut at mobius known_through (dec6) rather than blanking to nil")
	})

	t.Run("filtering to undated PSP alone or having zero synced PSPs still blanks to nil", func(t *testing.T) {
		kMixed := &known{
			list: []billing.PSPKnownThrough{mobiusCurrent, ccbillUndated},
			held: []billing.PSPKnownThrough{ccbillUndated},
		}
		planCCBill, verr := ValidateAt(&Query{
			Measures: []string{"authorization_rate"},
			Filters:  map[string][]string{"psp": {ccbillID.String()}},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		res := &Result{Columns: columns(planCCBill), Rows: [][]any{{0.77}}}
		out, err := svc.lastKnownWith(t.Context(), planCCBill, kMixed, res, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("undated PSP alone must not issue cut query")
			return nil, nil
		})
		require.NoError(t, err)
		require.Nil(t, out.Rows[0][0], "filtering to undated ccbill alone must still return nil")

		// Grouped by PSP: synced mobius row stays intact, undated ccbill row is nulled.
		planByPSP, verr := ValidateAt(&Query{
			Measures: []string{"authorization_rate"},
			By:       []string{"psp"},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		resByPSP := &Result{
			Columns: columns(planByPSP),
			Rows: [][]any{
				{mobiusID.String(), 0.77},
				{ccbillID.String(), 0.50},
			},
		}
		outByPSP, err := svc.lastKnownWith(t.Context(), planByPSP, kMixed, resByPSP, func(context.Context, *Plan) (*Result, error) {
			t.Fatal("by-psp query with current mobius and undated ccbill must not cut")
			return nil, nil
		})
		require.NoError(t, err)
		require.Equal(t, 0.77, outByPSP.Rows[0][1])
		require.Nil(t, outByPSP.Rows[1][1])
	})
}

func TestSubscribersAtRiskAndForecastCountClassification(t *testing.T) {
	subRisk := measureByName["subscribers_at_risk"]
	require.NotNil(t, subRisk)
	require.True(t, fromLiveRisk(subRisk))
	require.True(t, fromLiveMoney(subRisk))
	require.False(t, fromBookMRR(subRisk))

	for _, name := range []string{"expected_renewals", "expected_new_sales_count"} {
		m := measureByName[name]
		require.NotNil(t, m, name)
		require.False(t, fromPSPs(m), "%s is forward-looking and must not be PSP-gated", name)
		require.False(t, fromLiveMoney(m))
		require.False(t, fromBookMRR(m))
	}
}

func TestHasUndatedHeld(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	plan, verr := ValidateAt(&Query{
		Measures: []string{"cancellations"},
		By:       []string{"time"},
		Grain:    "day",
		Range:    &QueryRange{Last: "30d"},
	}, now)
	require.Nil(t, verr)

	nmiID := billing.PSPID(uuid.New())
	unread := billing.PSPKnownThrough{
		PSPID: nmiID,
		Key:   "nmi",
		Rail:  billing.RailNMI,
		PSPFreshness: billing.PSPFreshness{
			Current:      false,
			KnownThrough: nil,
			Source:       billing.KnownThroughNone,
			Cause:        billing.PSPCatchingUp,
			HasData:      true,
		},
	}
	dated := unread
	datedAt := now.Add(-24 * time.Hour)
	dated.KnownThrough = &datedAt
	dated.Source = billing.KnownThroughRead

	require.True(t, (&known{list: []billing.PSPKnownThrough{unread}, held: []billing.PSPKnownThrough{unread}}).hasUndatedHeld(plan),
		"unread PSP must bypass result cache until first sync")
	require.False(t, (&known{list: []billing.PSPKnownThrough{dated}, held: []billing.PSPKnownThrough{dated}}).hasUndatedHeld(plan),
		"dated stale PSP does not bypass result cache")
	require.False(t, (&known{}).hasUndatedHeld(plan),
		"fresh PSPs use result cache")
}
