package manage

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
)

func TestBuildPriceSubscribersRecurringAndArchived(t *testing.T) {
	reg := currency.Registry{}
	month := 1
	hours720 := 720
	annualHours := 8760

	// Archived legacy monthly price ($19/mo) with 2,601 active + 421 past_due subs.
	archivedMonthly := &models.Price{
		PublicID:             billing.PriceID("pro:legacy-19:v1"),
		Key:                  "legacy-19",
		Archived:             true,
		Amount:               19_000_000,
		Currency:             "USD",
		BillingIntervalHours: &hours720,
	}
	unit19 := mrrhistory.UnitMRR(&gen.BillingPrice{
		Amount:               new(int64(19_000_000)),
		BillingIntervalHours: new(int32(720)),
	})
	require.Equal(t, int64(19_000_000), unit19)

	gotArchived, err := buildPriceSubscribers(archivedMonthly, priceSubscriberStats{
		active:  2601,
		pastDue: 421,
		mrr:     unit19 * (2601 + 421),
	}, reg)
	require.NoError(t, err)
	require.Equal(t, int64(2601), gotArchived.Active)
	require.Equal(t, int64(421), gotArchived.PastDue)
	require.NotNil(t, gotArchived.MRR)
	require.Equal(t, catalogwire.Decimal("57418"), *gotArchived.MRR)

	// Annual recurring price ($120/yr -> $10/mo per subscriber).
	annualPrice := &models.Price{
		PublicID:             billing.PriceID("pro:annual:v1"),
		Key:                  "annual",
		Amount:               120_000_000,
		Currency:             "USD",
		BillingIntervalHours: &annualHours,
	}
	unitAnnual := mrrhistory.UnitMRR(&gen.BillingPrice{
		Amount:               new(int64(120_000_000)),
		BillingIntervalHours: new(int32(8760)),
	})
	require.Equal(t, int64(10_000_000), unitAnnual)

	gotAnnual, err := buildPriceSubscribers(annualPrice, priceSubscriberStats{
		active:  5,
		pastDue: 1,
		mrr:     unitAnnual * 6,
	}, reg)
	require.NoError(t, err)
	require.Equal(t, int64(5), gotAnnual.Active)
	require.Equal(t, int64(1), gotAnnual.PastDue)
	require.NotNil(t, gotAnnual.MRR)
	require.Equal(t, catalogwire.Decimal("60"), *gotAnnual.MRR)

	// Calendar-month price with zero subscribers still reports "0" MRR.
	emptyMonthly := &models.Price{
		PublicID:              billing.PriceID("pro:monthly:v2"),
		Key:                   "monthly",
		Amount:                23_000_000,
		Currency:              "USD",
		BillingIntervalMonths: &month,
	}
	gotEmpty, err := buildPriceSubscribers(emptyMonthly, priceSubscriberStats{}, reg)
	require.NoError(t, err)
	require.Equal(t, int64(0), gotEmpty.Active)
	require.Equal(t, int64(0), gotEmpty.PastDue)
	require.NotNil(t, gotEmpty.MRR)
	require.Equal(t, catalogwire.Decimal("0"), *gotEmpty.MRR)

	// Provider-owned price whose recurrence lives in ProviderSnapshot still gets MRR.
	providerRecurring := &models.Price{
		PublicID:      billing.PriceID("pro:nmi-legacy:v1"),
		Key:           "nmi-legacy",
		Archived:      true,
		Amount:        23_000_000,
		Currency:      "USD",
		ProviderOwned: true,
		ProviderSnapshot: map[string]string{
			"psp_key":                         "mobius",
			"provider_billing_interval_hours": "720",
		},
	}
	require.True(t, priceHasRecurringMRR(providerRecurring))
	gotProvider, err := buildPriceSubscribers(providerRecurring, priceSubscriberStats{
		active:  10,
		pastDue: 2,
		mrr:     23_000_000 * 12,
	}, reg)
	require.NoError(t, err)
	require.NotNil(t, gotProvider.MRR)
	require.Equal(t, catalogwire.Decimal("276"), *gotProvider.MRR)
}

func TestBuildPriceSubscribersOmitsMRRForNonRecurringAndMetered(t *testing.T) {
	reg := currency.Registry{}

	oneTime := &models.Price{
		PublicID: billing.PriceID("credits:pack:v1"),
		Key:      "pack",
		Amount:   25_000_000,
		Currency: "USD",
	}
	require.False(t, priceHasRecurringMRR(oneTime))
	gotOneTime, err := buildPriceSubscribers(oneTime, priceSubscriberStats{}, reg)
	require.NoError(t, err)
	require.Nil(t, gotOneTime.MRR)

	metered := &models.Price{
		PublicID: billing.PriceID("api:calls:v1"),
		Key:      "calls",
		Currency: "USD",
		Metered:  &models.MeteredPrice{Meter: "api_calls"},
	}
	require.False(t, priceHasRecurringMRR(metered))
	gotMetered, err := buildPriceSubscribers(metered, priceSubscriberStats{}, reg)
	require.NoError(t, err)
	require.Nil(t, gotMetered.MRR)
}
