package metrics

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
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
}
