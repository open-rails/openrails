package reconcile

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/collection"
)

func TestDecidePausedScheduleReconciliation(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	rollingNext := now.Add(90 * day)
	priorSale := now.Add(-60 * day)
	recentSale := now.Add(-10 * day)
	priorDecline := now.Add(-10 * day)

	pausedSnap := func(txns ...RemoteTransaction) *RemoteSnapshot {
		return &RemoteSnapshot{
			Provider:     ProviderNMI,
			FetchedAt:    now,
			Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
			Capabilities: Capabilities{Subscriptions: true, Transactions: true},
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "sub_paused",
				Status:             SubscriptionStatusUnknown,
				RawStatus:          "paused",
				Paused:             true,
				NextBillingAt:      &rollingNext,
				Amount:             "23.00",
				IntervalDays:       30,
			}},
			Transactions: txns,
		}
	}

	t.Run("past_due_awaiting_method_paused_schedule_stays_untouched", func(t *testing.T) {
		start := now.Add(-40 * day)
		end := now.Add(-10 * day)
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusPastDue),
			DunningState:       string(models.DunningStateAwaitingMethod),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
			PeriodStart:        &start,
			PeriodEnd:          &end,
		}
		d := Decide(sub, EvidenceBundle{Snapshot: pausedSnap(RemoteTransaction{
			TransactionID:  "t_declined",
			SubscriptionID: "sub_paused",
			Type:           TransactionTypeDecline,
			Success:        false,
			AmountCents:    2300,
			Currency:       "USD",
			OccurredAt:     priorDecline,
		})}, now, DefaultDunningWindow)
		require.Equal(t, TransitionNone, d.Kind, "OpenRails dunning pause must stay untouched (reason=%s)", d.Reason)
		require.Equal(t, reasonProviderSchedulePaused, d.Reason)
	})

	t.Run("advised_card_paused_schedule_waits_then_enters_awaiting_method", func(t *testing.T) {
		start := now.Add(-15 * day)
		futureEnd := now.Add(15 * day)
		subBefore := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
			PeriodStart:        &start,
			PeriodEnd:          &futureEnd,
			CardAdvice:         billing.DeclineInvalidAccount,
		}
		d := Decide(subBefore, EvidenceBundle{Snapshot: pausedSnap()}, now, DefaultDunningWindow)
		require.Equal(t, TransitionNone, d.Kind)
		require.Equal(t, reasonProviderSchedulePaused, d.Reason)

		pastStart := now.Add(-32 * day)
		pastEnd := now.Add(-2 * day)
		subAfter := subBefore
		subAfter.PeriodStart = &pastStart
		subAfter.PeriodEnd = &pastEnd
		d = Decide(subAfter, EvidenceBundle{Snapshot: pausedSnap()}, now, DefaultDunningWindow)
		require.Equal(t, TransitionAwaitMethod, d.Kind, "advised card past rebill deadline must enter awaiting_method, not cancel")
		require.Equal(t, billing.DeclineInvalidAccount, d.CardAdvice)
	})

	t.Run("externally_paused_undated_with_paid_through_gt_now_schedules_period_end_cancel", func(t *testing.T) {
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
		}
		snap := pausedSnap(RemoteTransaction{
			TransactionID:  "t_recent",
			SubscriptionID: "sub_paused",
			Type:           TransactionTypeSale,
			Success:        true,
			AmountCents:    2300,
			Currency:       "USD",
			OccurredAt:     recentSale,
		})
		d := Decide(sub, EvidenceBundle{Snapshot: snap, EvidenceFloor: now.Add(-day)}, now, DefaultDunningWindow)
		require.Equal(t, TransitionCancel, d.Kind, "reason=%s", d.Reason)
		require.Equal(t, collection.CertaintyProviderPaused, d.Certainty)
		require.False(t, d.RemoteGone, "dead paused schedule still exists on NMI so provider_cancel is queued")
		require.True(t, d.KeepsPaidTime)
		require.Equal(t, lifecycle.EndProviderEnded, d.ProviderReason)
		require.NotNil(t, d.NewPeriodStart)
		require.True(t, d.NewPeriodStart.Equal(recentSale))
		require.NotNil(t, d.PaidThrough)
		wantPaidThrough := recentSale.Add(30 * day)
		require.True(t, d.PaidThrough.Equal(wantPaidThrough), "must use paid_through %v, not rolling next_billing_at %v (got %v)", wantPaidThrough, rollingNext, d.PaidThrough)
		require.Equal(t, reasonProviderSchedulePausedPeriodEnd, d.Reason)

		row := &models.Subscription{
			Status:              models.StatusActive,
			CancelAtPeriodEnd:   true,
			CurrentPeriodEndsAt: &wantPaidThrough,
		}
		require.True(t, decisionConclusive(row, SubscriptionConvergence{Decision: d}))
	})

	t.Run("externally_paused_dated_with_future_period_end_keeps_local_paid_through", func(t *testing.T) {
		start := now.Add(-15 * day)
		end := now.Add(15 * day)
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
		require.Equal(t, TransitionCancel, d.Kind)
		require.Equal(t, collection.CertaintyProviderPaused, d.Certainty)
		require.False(t, d.RemoteGone)
		require.True(t, d.KeepsPaidTime)
		require.NotNil(t, d.PaidThrough)
		require.True(t, d.PaidThrough.Equal(end), "must keep local paid_through %v, never rolling %v", end, rollingNext)
		require.Equal(t, reasonProviderSchedulePausedPeriodEnd, d.Reason)
	})

	t.Run("externally_paused_already_cancel_at_period_end_waits_for_period_end", func(t *testing.T) {
		start := now.Add(-15 * day)
		end := now.Add(15 * day)
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			CancelAtPeriodEnd:  true,
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
			PeriodStart:        &start,
			PeriodEnd:          &end,
		}
		d := Decide(sub, EvidenceBundle{Snapshot: pausedSnap()}, now, DefaultDunningWindow)
		require.Equal(t, TransitionNone, d.Kind)
		require.Equal(t, "cancel_at_period_end_scheduled", d.Reason)
	})

	t.Run("externally_paused_undated_with_paid_through_lte_now_ends", func(t *testing.T) {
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
		d := Decide(sub, EvidenceBundle{Snapshot: snap, EvidenceFloor: now.Add(-day)}, now, DefaultDunningWindow)
		require.Equal(t, TransitionCancel, d.Kind, "reason=%s", d.Reason)
		require.Equal(t, collection.CertaintyProviderPaused, d.Certainty)
		require.False(t, d.RemoteGone)
		require.False(t, d.KeepsPaidTime)
		require.Equal(t, lifecycle.EndProviderEnded, d.ProviderReason)
		require.NotNil(t, d.PaidThrough)
		require.True(t, d.PaidThrough.Equal(priorSale.Add(30*day)))
		require.True(t, d.EvidenceAt.Equal(now), "roster read this pass proves paused status now")
		require.Equal(t, reasonProviderSchedulePausedExpired, d.Reason)
	})

	t.Run("externally_paused_with_old_sale_and_decline_ends_without_dunning_or_resume", func(t *testing.T) {
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
		}
		snap := pausedSnap(
			RemoteTransaction{
				TransactionID:  "t_approved",
				SubscriptionID: "sub_paused",
				Type:           TransactionTypeSale,
				Success:        true,
				AmountCents:    2300,
				Currency:       "USD",
				OccurredAt:     priorSale,
			},
			RemoteTransaction{
				TransactionID:  "t_declined",
				SubscriptionID: "sub_paused",
				Type:           TransactionTypeDecline,
				Success:        false,
				AmountCents:    2300,
				Currency:       "USD",
				OccurredAt:     priorDecline,
			},
		)
		d := Decide(sub, EvidenceBundle{Snapshot: snap}, now, DefaultDunningWindow)
		require.Equal(t, TransitionCancel, d.Kind)
		require.Equal(t, collection.CertaintyProviderPaused, d.Certainty)
		require.False(t, d.KeepsPaidTime)
		require.NotNil(t, d.PaidThrough)
		require.True(t, d.PaidThrough.Equal(priorSale.Add(30*day)))
	})

	t.Run("externally_paused_dated_past_period_end_ends", func(t *testing.T) {
		start := now.Add(-40 * day)
		end := now.Add(-10 * day)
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
		require.Equal(t, TransitionCancel, d.Kind)
		require.Equal(t, collection.CertaintyProviderPaused, d.Certainty)
		require.False(t, d.RemoteGone)
		require.False(t, d.KeepsPaidTime)
		require.NotNil(t, d.PaidThrough)
		require.True(t, d.PaidThrough.Equal(end))
		require.Equal(t, reasonProviderSchedulePausedExpired, d.Reason)
	})

	t.Run("externally_paused_never_paid_with_txn_coverage_ends", func(t *testing.T) {
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
		}
		d := Decide(sub, EvidenceBundle{Snapshot: pausedSnap()}, now, DefaultDunningWindow)
		require.Equal(t, TransitionCancel, d.Kind)
		require.Equal(t, collection.CertaintyProviderPaused, d.Certainty)
		require.False(t, d.RemoteGone)
		require.False(t, d.KeepsPaidTime)
		require.Nil(t, d.PaidThrough)
		require.Equal(t, reasonProviderSchedulePausedExpired, d.Reason)
	})

	t.Run("externally_paused_refunded_recent_sale_does_not_keep_paid_time", func(t *testing.T) {
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
		}
		snap := pausedSnap(
			RemoteTransaction{
				TransactionID:  "t_sale",
				SubscriptionID: "sub_paused",
				Type:           TransactionTypeSale,
				Success:        true,
				AmountCents:    2300,
				Currency:       "USD",
				OccurredAt:     recentSale,
			},
			RemoteTransaction{
				TransactionID:  "t_refund",
				SubscriptionID: "sub_paused",
				Type:           TransactionTypeRefund,
				Success:        true,
				AmountCents:    2300,
				Currency:       "USD",
				OccurredAt:     recentSale.Add(time.Hour),
			},
		)
		d := Decide(sub, EvidenceBundle{Snapshot: snap}, now, DefaultDunningWindow)
		require.Equal(t, TransitionCancel, d.Kind)
		require.Equal(t, collection.CertaintyProviderPaused, d.Certainty)
		require.False(t, d.KeepsPaidTime)
		require.Nil(t, d.PaidThrough)
	})

	t.Run("externally_paused_without_txn_coverage_waits_for_history_or_verify", func(t *testing.T) {
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
		}
		noTxns := pausedSnap()
		noTxns.Capabilities.Transactions = false
		d := Decide(sub, EvidenceBundle{Snapshot: noTxns}, now, DefaultDunningWindow)
		require.Equal(t, TransitionNone, d.Kind)
		require.Equal(t, reasonProviderSchedulePaused, d.Reason)

		narrowSince := now.Add(-day)
		narrow := pausedSnap()
		narrow.Coverage.TransactionWindowSince = &narrowSince
		d = Decide(sub, EvidenceBundle{Snapshot: narrow}, now, DefaultDunningWindow)
		require.Equal(t, TransitionNone, d.Kind, "24h window cannot rule out a 30d paid period")
		require.Equal(t, reasonProviderSchedulePaused, d.Reason)

		wideSince := now.Add(-35 * day)
		wide := pausedSnap()
		wide.Coverage.TransactionWindowSince = &wideSince
		d = Decide(sub, EvidenceBundle{Snapshot: wide}, now, DefaultDunningWindow)
		require.Equal(t, TransitionCancel, d.Kind, "35d window covers full 30d cycle")
		require.Equal(t, collection.CertaintyProviderPaused, d.Certainty)
	})

	t.Run("stripe_paused_schedule_stays_paused_untouched", func(t *testing.T) {
		snap := &RemoteSnapshot{
			Provider:     ProviderStripe,
			FetchedAt:    now,
			Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
			Capabilities: Capabilities{Subscriptions: true, Transactions: true},
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "sub_stripe_paused",
				Status:             SubscriptionStatusActive,
				RawStatus:          "paused",
				Paused:             true,
			}},
		}
		sub := SubscriptionState{
			CollectionPolicy:   models.CollectionPolicyProvider,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailStripe),
			RailSubscriptionID: "sub_stripe_paused",
		}
		d := Decide(sub, EvidenceBundle{Snapshot: snap}, now, DefaultDunningWindow)
		require.Equal(t, TransitionNone, d.Kind)
		require.Equal(t, reasonProviderSchedulePaused, d.Reason)
	})

	t.Run("paused_schedule_never_resumes_or_supplies_paid_period_next_billing", func(t *testing.T) {
		start := now.Add(-40 * day)
		end := now.Add(-10 * day)
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sub_paused",
			PeriodStart:        &start,
			PeriodEnd:          &end,
		}
		_, ok := ResumeDecision(sub, pausedSnap(), now)
		require.False(t, ok, "ResumeDecision must never fire for a paused schedule")

		pausedRemote := &RemoteSubscription{
			RailSubscriptionID: "sub_paused",
			Status:             SubscriptionStatusUnknown,
			Paused:             true,
			NextBillingAt:      &rollingNext,
		}
		require.Nil(t, remoteNextEnd(pausedRemote), "remoteNextEnd must ignore next_billing_at on paused schedule")

		txns := []RemoteTransaction{{
			TransactionID:  "t_sale",
			SubscriptionID: "sub_paused",
			Type:           TransactionTypeSale,
			Success:        true,
			OccurredAt:     end,
		}}
		_, to := paidPeriod(txns, end.Add(-day), &end, billingCycle{hours: 720}, pausedRemote)
		require.NotNil(t, to)
		require.True(t, to.Equal(end.Add(720*time.Hour)), "paidPeriod must derive end from cycle, not paused next_billing_at %v (got %v)", rollingNext, to)
	})
}
