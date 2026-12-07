package metrics

import (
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
