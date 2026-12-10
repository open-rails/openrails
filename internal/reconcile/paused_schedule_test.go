package reconcile

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
)

func TestDecidePausedScheduleNeverActivatesOrAdopts(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	nextBill := now.Add(20 * 24 * time.Hour)
	priorSale := now.Add(-60 * 24 * time.Hour)
	priorDecline := now.Add(-10 * 24 * time.Hour)

	pausedSnap := func(txns ...RemoteTransaction) *RemoteSnapshot {
		return &RemoteSnapshot{
			Provider:     ProviderNMI,
			FetchedAt:    now,
			Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
			Capabilities: Capabilities{Subscriptions: true, Transactions: true},
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "sub_paused",
				Status:             SubscriptionStatusActive,
				Paused:             true,
				NextBillingAt:      &nextBill,
				Amount:             "23.00",
				IntervalDays:       30,
			}},
			Transactions: txns,
		}
	}

	t.Run("unverified_without_period_end_with_approved_sale_stays_unverified", func(t *testing.T) {
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
		}
		snap := pausedSnap(RemoteTransaction{
			TransactionID:  "t_approved",
			SubscriptionID: "sub_paused",
			Type:           TransactionTypeSale,
			Success:        true,
			AmountCents:    2300,
			Currency:       "USD",
			OccurredAt:     priorSale,
		})
		d := Decide(sub, EvidenceBundle{Snapshot: snap}, now, DefaultDunningWindow)
		require.Equal(t, TransitionNone, d.Kind, "paused schedule must never activate or adopt a future boundary (reason=%s)", d.Reason)
	})

	t.Run("unverified_without_period_end_with_decline_never_resumes_or_cancels", func(t *testing.T) {
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
		}
		snap := pausedSnap(RemoteTransaction{
			TransactionID:  "t_declined",
			SubscriptionID: "sub_paused",
			Type:           TransactionTypeDecline,
			Success:        false,
			AmountCents:    2300,
			Currency:       "USD",
			OccurredAt:     priorDecline,
		})
		d := Decide(sub, EvidenceBundle{Snapshot: snap}, now, DefaultDunningWindow)
		require.NotEqual(t, TransitionResume, d.Kind, "paused schedule must not resume collection")
		require.NotEqual(t, TransitionFirstPeriod, d.Kind, "paused schedule must not activate")
		require.NotEqual(t, TransitionAdoptPeriodEnd, d.Kind, "paused schedule must not adopt period end")
	})

	t.Run("unverified_with_existing_period_end_does_not_adopt_paused_boundary", func(t *testing.T) {
		start := now.Add(-15 * 24 * time.Hour)
		end := now.Add(15 * 24 * time.Hour)
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
			PeriodStart:        &start,
			PeriodEnd:          &end,
		}
		d := Decide(sub, EvidenceBundle{Snapshot: pausedSnap()}, now, DefaultDunningWindow)
		require.Equal(t, TransitionNone, d.Kind, "paused schedule must not adopt a future boundary (reason=%s)", d.Reason)
		require.Equal(t, reasonProviderSchedulePaused, d.Reason)
	})

	t.Run("dated_past_grace_paused_schedule_stays_paused_without_parking", func(t *testing.T) {
		start := now.Add(-40 * 24 * time.Hour)
		end := now.Add(-10 * 24 * time.Hour)
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
			PeriodStart:        &start,
			PeriodEnd:          &end,
		}
		d := Decide(sub, EvidenceBundle{Snapshot: pausedSnap()}, now, DefaultDunningWindow)
		require.Equal(t, TransitionNone, d.Kind, "paused schedule past grace must not fall through to TransitionParkUnknown")
		require.Equal(t, reasonProviderSchedulePaused, d.Reason)
	})

	t.Run("undated_paused_schedule_without_terms_settles_conclusively", func(t *testing.T) {
		snap := &RemoteSnapshot{
			Provider:     ProviderNMI,
			FetchedAt:    now,
			Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
			Capabilities: Capabilities{Subscriptions: true, Transactions: true},
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "sub_paused_noterms",
				Status:             SubscriptionStatusActive,
				Paused:             true,
			}},
		}
		subState := SubscriptionState{
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused_noterms",
		}
		d := Decide(subState, EvidenceBundle{Snapshot: snap}, now, DefaultDunningWindow)
		require.Equal(t, TransitionNone, d.Kind)
		require.Equal(t, reasonProviderSchedulePaused, d.Reason)
		require.True(t, d.ReadAt.Equal(now))

		undatedRow := &models.Subscription{
			Status:              models.StatusActive,
			CurrentPeriodEndsAt: nil,
			ProviderTerms:       nil,
		}
		require.True(t, decisionConclusive(undatedRow, SubscriptionConvergence{Decision: d}),
			"confirmed paused schedule without terms or period end must settle conclusively instead of looping in psp_reads {unverified}")

		datedEnd := now.Add(15 * 24 * time.Hour)
		datedRow := &models.Subscription{
			Status:              models.StatusActive,
			CurrentPeriodEndsAt: &datedEnd,
		}
		require.True(t, decisionConclusive(datedRow, SubscriptionConvergence{Decision: d}))
	})
}
