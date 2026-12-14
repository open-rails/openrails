package nmi

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

func TestVerifyReadsV5ForDelayedStartWithAcceptedTermsAndNoPeriodEnd(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	futureStart := now.Add(20 * 24 * time.Hour).Truncate(24 * time.Hour)
	pastStart := now.Add(-40 * 24 * time.Hour).Truncate(24 * time.Hour)
	datedPeriodEnd := now.Add(15 * 24 * time.Hour).Truncate(24 * time.Hour)

	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "19.00", Months: 1})
	vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})

	// Delayed-start schedule: start_date and next_billing_date are in the future,
	// so NMI has legitimately recorded zero recurring transactions.
	delayedSched := gateway.AddSchedule(nmimock.Schedule{
		Vault:       vault,
		Plan:        "monthly",
		Amount:      "19.00",
		Months:      1,
		Created:     futureStart,
		NextBilling: futureStart,
	})
	// Already-dated schedule with accepted terms and zero recent transactions
	// should stay on the fast XML recurring-report path without calling v5.
	datedSched := gateway.AddSchedule(nmimock.Schedule{
		Vault:       vault,
		Plan:        "monthly",
		Amount:      "19.00",
		Months:      1,
		Created:     pastStart,
		NextBilling: datedPeriodEnd,
	})

	priceID := uuid.New()
	delayedSub := &models.Subscription{
		ID:                 uuid.New(),
		PriceID:            priceID,
		Rail:               models.RailNMI,
		RailSubscriptionID: delayedSched,
		Status:             models.StatusActive,
		CollectionPolicy:   models.CollectionPolicyNMISchedule,
		ProviderTerms: &models.ProviderTerms{
			Source:   "nmi_subscription:" + delayedSched,
			PriceID:  priceID,
			Amount:   19_000_000,
			Currency: "USD",
			Months:   1,
		},
	}
	datedSub := &models.Subscription{
		ID:                  uuid.New(),
		PriceID:             priceID,
		Rail:                models.RailNMI,
		RailSubscriptionID:  datedSched,
		Status:              models.StatusActive,
		CollectionPolicy:    models.CollectionPolicyNMISchedule,
		CurrentPeriodEndsAt: &datedPeriodEnd,
		ProviderTerms: &models.ProviderTerms{
			Source:   "nmi_subscription:" + datedSched,
			PriceID:  priceID,
			Amount:   19_000_000,
			Currency: "USD",
			Months:   1,
		},
	}

	client := newMockNMIClient(t, gateway)
	reader := NewPSPReader(client, nil, nil, uuid.New(), uuid.New(), false, func() time.Time { return now }).(*nmiPSPReader)
	reader.vaultLookup = func(context.Context, []*models.Subscription) (map[uuid.UUID]string, error) {
		return map[uuid.UUID]string{delayedSub.ID: vault, datedSub.ID: vault}, nil
	}

	got, err := reader.Verify(t.Context(), []*models.Subscription{delayedSub, datedSub}, now)
	require.NoError(t, err)
	require.Len(t, got, 2)

	// Only the undated zero-transaction delayed-start schedule calls v5.
	require.Equal(t, 1, gateway.Reads()["v5:subscriptions/{id}"], "only the undated zero-txn schedule should read v5")
	require.NoError(t, got[datedSub.ID].Err)
	require.Nil(t, got[datedSub.ID].Terms)

	delayedRead := got[delayedSub.ID]
	require.NoError(t, delayedRead.Err)
	require.NotNil(t, delayedRead.Terms)
	require.NotNil(t, delayedRead.Snapshot)
	require.Len(t, delayedRead.Snapshot.Subscriptions, 1)
	require.NotNil(t, delayedRead.Snapshot.Subscriptions[0].StartedAt)
	require.True(t, delayedRead.Snapshot.Subscriptions[0].StartedAt.Equal(futureStart))

	// Passing the Verify snapshot observation to subscriptionderive.Derive settles
	// the delayed-start schedule's initial period to next_billing_at instead of
	// leaving it undated.
	rs := delayedRead.Snapshot.Subscriptions[0]
	derived := subscriptionderive.Derive(subscriptionderive.Input{
		SubscriptionID:     delayedSub.ID,
		CustomerID:         uuid.New(),
		Rail:               models.RailNMI,
		CollectionPolicy:   models.CollectionPolicyNMISchedule,
		RailSubscriptionID: delayedSched,
		CreatedAt:          now.Add(-time.Hour),
		Now:                now,
		Policy:             collection.DefaultPolicy,
		PriceCadence:       subscriptionderive.PriceCadence{CycleMonths: 1},
		Controls:           subscriptionderive.MerchantControls{TerminalCancelsArmed: true, EvidenceFloor: now},
		Facts: []subscriptionderive.Fact{
			{
				ID:          uuid.New(),
				Type:        subscriptionderive.FactOpeningAgreement,
				EffectiveAt: now.Add(-time.Hour),
				Opening: &subscriptionderive.OpeningAgreementPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: delayedSched,
				},
			},
			{
				ID:           uuid.New(),
				Type:         subscriptionderive.FactProviderReadSettled,
				EffectiveAt:  now,
				ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: now},
			},
		},
		Observations: []subscriptionderive.ObservationFact{{
			ID:                 uuid.New(),
			ObservedAt:         delayedRead.Snapshot.FetchedAt,
			Status:             subscriptionderive.ObsStatusActive,
			NextBillingAt:      rs.NextBillingAt,
			StartedAt:          rs.StartedAt,
			IntervalDays:       rs.IntervalDays,
			IntervalMonths:     rs.IntervalMonths,
			RailSubscriptionID: rs.RailSubscriptionID,
		}},
	})
	require.Equal(t, models.StatusActive, derived.Status)
	require.NotNil(t, derived.CurrentPeriodEndsAt)
	require.True(t, derived.CurrentPeriodEndsAt.Equal(futureStart), "got %s want %s", derived.CurrentPeriodEndsAt, futureStart)
}
