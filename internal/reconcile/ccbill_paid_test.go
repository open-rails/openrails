package reconcile_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

// A CCBill cancellation naming no paid-through keeps the period a rebill
// read with it paid, unless a refund or chargeback reverses it.
func TestCCBillCancellationKeepsOnlyUnreversedRebills(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	start, end := now.Add(-30*24*time.Hour), now.Add(-12*time.Hour)

	derive := func(reversed bool) subscriptionderive.DerivedSubscription {
		return subscriptionderive.Derive(subscriptionderive.Input{
			SubscriptionID:     uuid.New(),
			CustomerID:         uuid.New(),
			Rail:               models.RailCCBill,
			CollectionPolicy:   models.CollectionPolicyProvider,
			RailSubscriptionID: "0223344556600000001",
			CreatedAt:          start,
			Now:                now,
			Policy:             collection.DefaultPolicy,
			PriceCadence:       subscriptionderive.PriceCadence{CycleHours: 720},
			Controls:           subscriptionderive.MerchantControls{TerminalCancelsArmed: true, EvidenceFloor: start},
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: start,
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy:   models.CollectionPolicyProvider,
						Rail:               models.RailCCBill,
						RailSubscriptionID: "0223344556600000001",
						PeriodStart:        &start,
						PeriodEnd:          &end,
					},
				},
				{
					ID:           uuid.New(),
					Type:         subscriptionderive.FactProviderReadSettled,
					EffectiveAt:  now,
					ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: now, StartedAt: &start},
				},
			},
			Observations: []subscriptionderive.ObservationFact{{
				ID:                 uuid.New(),
				ObservedAt:         now,
				Status:             subscriptionderive.ObsStatusCanceled,
				KeepsPaidTime:      true,
				RailSubscriptionID: "0223344556600000001",
			}},
			Payments: []subscriptionderive.PaymentFact{{
				ID:            uuid.New(),
				TransactionID: "0912233445500000001",
				OccurredAt:    end,
				AmountCents:   1000,
				Currency:      "USD",
				Succeeded:     true,
				Reversed:      reversed,
			}},
		})
	}

	gotPaid := derive(false)
	require.Equal(t, models.StatusEnded, gotPaid.Status)
	require.NotNil(t, gotPaid.EndedAt)
	require.True(t, gotPaid.EndedAt.After(now), "unreversed rebill must keep paid-through > now, got %v", gotPaid.EndedAt)

	gotReversed := derive(true)
	require.Equal(t, models.StatusEnded, gotReversed.Status)
	require.NotNil(t, gotReversed.EndedAt)
	require.False(t, gotReversed.EndedAt.After(now), "reversed rebill must not extend ended_at past now, got %v", gotReversed.EndedAt)
}
