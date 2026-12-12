package converge

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

func TestDriftWinnerSelection(t *testing.T) {
	oct := time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC)
	nov := time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC)
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	monthly := int64(30 * 24)
	yearly := int64(12 * 30 * 24)

	t.Run("paying newer higher-priced schedule beats older cheaper dead schedule", func(t *testing.T) {
		oldCheapDead := driftScheduleCandidate{ID: uuid.New(), IsCanceled: true, HasRecentCharge: false, Amount: 19_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct}
		newExpensivePaying := driftScheduleCandidate{ID: uuid.New(), IsCanceled: false, HasRecentCharge: true, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: jan}
		require.True(t, driftWinnerLess(newExpensivePaying, oldCheapDead))
		require.False(t, driftWinnerLess(oldCheapDead, newExpensivePaying))
	})

	t.Run("both paying keeps older lower-priced grandfathered schedule", func(t *testing.T) {
		oldCheap := driftScheduleCandidate{ID: uuid.New(), IsCanceled: true, HasRecentCharge: true, Amount: 19_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct}
		newExpensive := driftScheduleCandidate{ID: uuid.New(), IsCanceled: false, HasRecentCharge: true, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: jan}
		require.True(t, driftWinnerLess(oldCheap, newExpensive))
		require.False(t, driftWinnerLess(newExpensive, oldCheap))
	})

	t.Run("neither paying keeps older lower-priced grandfathered schedule", func(t *testing.T) {
		oldCheap := driftScheduleCandidate{ID: uuid.New(), IsCanceled: true, HasRecentCharge: false, Amount: 19_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct}
		newExpensive := driftScheduleCandidate{ID: uuid.New(), IsCanceled: false, HasRecentCharge: false, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: jan}
		require.True(t, driftWinnerLess(oldCheap, newExpensive))
		require.False(t, driftWinnerLess(newExpensive, oldCheap))
	})

	t.Run("equal price among paying schedules breaks tie by oldest started_at", func(t *testing.T) {
		older := driftScheduleCandidate{ID: uuid.New(), IsCanceled: true, HasRecentCharge: true, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct}
		newer := driftScheduleCandidate{ID: uuid.New(), IsCanceled: false, HasRecentCharge: true, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: jan}
		require.True(t, driftWinnerLess(older, newer))
		require.False(t, driftWinnerLess(newer, older))
	})

	t.Run("neither paying with equal price prefers already-live local subscription over ended", func(t *testing.T) {
		olderEnded := driftScheduleCandidate{ID: uuid.New(), Status: string(models.StatusEnded), IsCanceled: true, HasRecentCharge: false, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct}
		newerLive := driftScheduleCandidate{ID: uuid.New(), Status: string(models.StatusActive), IsCanceled: false, HasRecentCharge: false, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: jan}
		require.True(t, driftWinnerLess(newerLive, olderEnded))
		require.False(t, driftWinnerLess(olderEnded, newerLive))

		pastDueLive := driftScheduleCandidate{ID: uuid.New(), Status: string(models.StatusPastDue), IsCanceled: false, HasRecentCharge: false, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: jan}
		require.True(t, driftWinnerLess(pastDueLive, olderEnded))
		require.False(t, driftWinnerLess(olderEnded, pastDueLive))
	})

	t.Run("normalized cadence rate compares yearly against monthly accurately", func(t *testing.T) {
		yearlyCheap := driftScheduleCandidate{ID: uuid.New(), Amount: 180_000_000, Currency: "USD", CadenceHours: yearly, StartedAt: jan} // $15/mo
		monthlyMore := driftScheduleCandidate{ID: uuid.New(), Amount: 19_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct} // $19/mo
		require.True(t, driftWinnerLess(yearlyCheap, monthlyMore))
		require.False(t, driftWinnerLess(monthlyMore, yearlyCheap))
	})

	t.Run("triple billing orders cheapest oldest first", func(t *testing.T) {
		s1 := driftScheduleCandidate{ID: uuid.New(), IsCanceled: true, Amount: 19_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: oct}
		s2 := driftScheduleCandidate{ID: uuid.New(), IsCanceled: true, Amount: 21_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: nov}
		s3 := driftScheduleCandidate{ID: uuid.New(), IsCanceled: false, Amount: 23_000_000, Currency: "USD", CadenceHours: monthly, StartedAt: jan}
		list := []driftScheduleCandidate{s3, s2, s1}
		slices.SortFunc(list, func(a, b driftScheduleCandidate) int {
			switch {
			case driftWinnerLess(a, b):
				return -1
			case driftWinnerLess(b, a):
				return 1
			default:
				return 0
			}
		})
		require.Equal(t, []uuid.UUID{s1.ID, s2.ID, s3.ID}, []uuid.UUID{list[0].ID, list[1].ID, list[2].ID})
	})
}

func TestDriftComponents(t *testing.T) {
	prodA, prodB, prodC := uuid.New(), uuid.New(), uuid.New()
	tier := "membership"

	a1 := driftScheduleCandidate{ID: uuid.New(), ProductID: prodA, TierGroup: &tier, Entitlements: []string{"member"}}
	a2 := driftScheduleCandidate{ID: uuid.New(), ProductID: prodB, TierGroup: &tier, Entitlements: []string{"member"}}
	other := driftScheduleCandidate{ID: uuid.New(), ProductID: prodC, Entitlements: []string{"addon"}}

	comps := driftComponents([]driftScheduleCandidate{a1, other, a2})
	require.Len(t, comps, 2)
	var sizes []int
	for _, c := range comps {
		sizes = append(sizes, len(c))
	}
	slices.Sort(sizes)
	require.Equal(t, []int{1, 2}, sizes)
}

func TestSoloStillBillingRecommendedAction(t *testing.T) {
	require.Equal(t, recommend.ActionAdoptOrRevive,
		soloStillBillingRecommendedAction(string(models.CancelTypeUnknown), true, 2),
		"unknown-cancel working schedule with recent settled charge recommends revive")
	require.Equal(t, recommend.ActionAdoptOrRevive,
		soloStillBillingRecommendedAction("", true, 0),
		"empty cancel_type with recent settled charge recommends revive")
	require.Equal(t, recommend.ActionCancelProviderSchedule,
		soloStillBillingRecommendedAction(string(models.CancelTypeUnknown), false, 0),
		"unknown-cancel schedule with no settled charge in 180d recommends deleting dead schedule")
	require.Equal(t, recommend.ActionCancelAndRefund,
		soloStillBillingRecommendedAction(string(models.CancelTypeUser), true, 1),
		"explicit user cancel with post-cancel charge recommends cancel_and_refund")
	require.Equal(t, recommend.ActionCancelProviderSchedule,
		soloStillBillingRecommendedAction(string(models.CancelTypeUser), false, 0),
		"explicit user cancel with zero post-cancel charges recommends delete schedule (no refund)")
}

func TestDuplicateRecommendedAction(t *testing.T) {
	require.Equal(t, recommend.ActionCancelAndRefund,
		duplicateRecommendedAction(1),
		"duplicate with refundable charge in last 31d recommends cancel_and_refund")
	require.Equal(t, recommend.ActionCancelAndRefund,
		duplicateRecommendedAction(3),
		"duplicate with multiple refundable charges recommends cancel_and_refund")
	require.Equal(t, recommend.ActionCancelProviderSchedule,
		duplicateRecommendedAction(0),
		"duplicate with zero refundable charges recommends cancel_provider_schedule")
}

func TestConvergeFindingIdentityHelpers(t *testing.T) {
	subID := uuid.New()
	f := ConvergeFinding{
		Kind:       KindStillBillingDuplicate,
		Detail:     ":" + subID.String(),
		SubjectKey: "duplicate:a:b",
	}
	require.Equal(t, "still_billing_canceled:"+subID.String(), f.incidentSubject())
	require.Equal(t, incidents.DriftDuplicateBilling+findingKeySep+"still_billing_canceled:"+subID.String()+findingKeySep+"duplicate:a:b", f.clearKeepKey())

	unlinked := ConvergeFinding{
		Kind:       KindDriftUnlinkedSchedule,
		Detail:     "nmi-sched-42",
		SubjectKey: "nmi-sched-42",
	}
	require.Equal(t, "nmi-sched-42", unlinked.incidentSubject())
	require.Equal(t, incidents.DriftUnlinkedSchedule+findingKeySep+"nmi-sched-42"+findingKeySep+"nmi-sched-42", unlinked.clearKeepKey())
}

func TestMirrorDriftFindingBuilders(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	subID, custID, prodID, pspID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	amt19 := int64(19_000_000)
	amt25 := int64(25_000_000)
	oneMonth := int32(1)

	t.Run("providerEndedFinding carries adopt_or_revive and has_active_access", func(t *testing.T) {
		f := providerEndedFinding(reconcile.ProviderEndedDrift{
			SubscriptionID:     subID,
			CustomerID:         custID,
			ProductID:          prodID,
			ProductKey:         "pro",
			PSPID:              pspID,
			Rail:               "nmi",
			RailSubscriptionID: "nmi-paused-1",
			LocalStatus:        "active",
			HasActiveAccess:    true,
			ProviderStatus:     reconcile.ProviderSchedulePaused,
			ProviderRawStatus:  "paused",
			ProviderObservedAt: now,
			ObservationSource:  string(reconcile.ObservationSourceRoster),
		})
		require.Equal(t, KindDriftProviderEnded, f.Kind)
		require.Equal(t, "subscription:"+subID.String(), f.incidentSubject())
		require.Equal(t, "subscription:"+subID.String(), f.SubjectKey)
		require.Equal(t, SeverityHigh, f.Severity)
		require.Equal(t, true, f.Evidence["has_active_access"])
		require.NotNil(t, f.Evidence["provider_schedule"])
		require.NotNil(t, f.Evidence["local_subscription"])
		offers, ok := recommend.FromEvidence(f.Evidence)
		require.True(t, ok)
		require.Equal(t, recommend.ActionAdoptOrRevive, offers.RecommendedAction)
		params, ok := offers.Params(recommend.ActionAdoptOrRevive)
		require.True(t, ok)
		require.Equal(t, billing.SubscriptionID(subID).String(), params["subscription_id"])
	})

	t.Run("unlinkedScheduleFinding offers adopt_or_revive and cancel_provider_schedule", func(t *testing.T) {
		f := unlinkedScheduleFinding(reconcile.UnlinkedScheduleDrift{
			PSPID:              pspID,
			Rail:               "nmi",
			RailSubscriptionID: "nmi-unlinked-7",
			Status:             reconcile.ProviderScheduleActive,
			RemoteCustomerRef:  "vault-7",
			RemotePlanID:       "monthly-19",
			RawAmount:          "19.00",
			IntervalMonths:     &oneMonth,
			ObservedAt:         now,
			ObservationSource:  string(reconcile.ObservationSourceRoster),
		})
		require.Equal(t, KindDriftUnlinkedSchedule, f.Kind)
		require.Equal(t, "nmi-unlinked-7", f.incidentSubject())
		require.Equal(t, "nmi-unlinked-7", f.SubjectKey)
		require.Equal(t, SeverityCritical, f.Severity)
		offers, ok := recommend.FromEvidence(f.Evidence)
		require.True(t, ok)
		require.Equal(t, recommend.ActionAdoptOrRevive, offers.RecommendedAction)
		_, hasAdopt := offers.Params(recommend.ActionAdoptOrRevive)
		_, hasCancel := offers.Params(recommend.ActionCancelProviderSchedule)
		require.True(t, hasAdopt)
		require.True(t, hasCancel)
	})

	t.Run("termsMismatchFinding offers adopt_or_revive and cancel_provider_schedule", func(t *testing.T) {
		f := termsMismatchFinding(reconcile.TermsMismatchDrift{
			SubscriptionID:     subID,
			CustomerID:         custID,
			ProductID:          prodID,
			ProductKey:         "pro",
			PSPID:              pspID,
			Rail:               "stripe",
			RailSubscriptionID: "sub_terms_1",
			LocalStatus:        "active",
			LocalAmount:        &amt19,
			LocalCurrency:      "USD",
			AmountMismatch:     true,
			Provider: reconcile.ProviderScheduleSnapshot{
				PSPID:              pspID,
				Rail:               "stripe",
				RailSubscriptionID: "sub_terms_1",
				Status:             "active",
				Amount:             &amt25,
				Currency:           "USD",
				ObservedAt:         &now,
			},
		})
		require.Equal(t, KindDriftTermsMismatch, f.Kind)
		require.Equal(t, "terms_mismatch:"+subID.String(), f.incidentSubject())
		require.Equal(t, "subscription:"+subID.String(), f.SubjectKey)
		require.Equal(t, SeverityHigh, f.Severity)
		require.Equal(t, []string{"amount"}, f.Evidence["mismatches"])
		offers, ok := recommend.FromEvidence(f.Evidence)
		require.True(t, ok)
		require.Equal(t, recommend.ActionAdoptOrRevive, offers.RecommendedAction)
		_, hasAdopt := offers.Params(recommend.ActionAdoptOrRevive)
		_, hasCancel := offers.Params(recommend.ActionCancelProviderSchedule)
		require.True(t, hasAdopt)
		require.True(t, hasCancel)
	})

	t.Run("activeSubMissingAccessFinding raises access.missing offering grant_access", func(t *testing.T) {
		f := activeSubMissingAccessFinding(reconcile.ActiveSubMissingAccessDrift{
			SubscriptionID:     subID,
			CustomerID:         custID,
			ProductID:          prodID,
			ProductKey:         "pro",
			PSPID:              pspID,
			Rail:               "ccbill",
			RailSubscriptionID: "cc-sub-1",
			LocalStatus:        "active",
			Provider: reconcile.ProviderScheduleSnapshot{
				PSPID:              pspID,
				Rail:               "ccbill",
				RailSubscriptionID: "cc-sub-1",
				Status:             "active",
				ObservedAt:         &now,
			},
		})
		require.Equal(t, KindActiveSubAccessMissing, f.Kind)
		require.Equal(t, incidents.AccessMissing, f.Kind.Type)
		require.Equal(t, "active_subscription:"+subID.String(), f.incidentSubject())
		require.Equal(t, "subscription:"+subID.String(), f.SubjectKey)
		require.Equal(t, SeverityCritical, f.Severity)
		offers, ok := recommend.FromEvidence(f.Evidence)
		require.True(t, ok)
		require.Equal(t, recommend.ActionGrantAccess, offers.RecommendedAction)
		params, ok := offers.Params(recommend.ActionGrantAccess)
		require.True(t, ok)
		require.Equal(t, billing.CustomerID(custID).String(), params["customer_id"])
		require.Equal(t, billing.ProductID(prodID).String(), params["product_id"])
	})

	t.Run("filterProviderEndedFindings skips paused schedules and keeps absent or canceled", func(t *testing.T) {
		subPaused, subAbsent, subCanceled := uuid.New(), uuid.New(), uuid.New()
		findings := filterProviderEndedFindings([]reconcile.ProviderEndedDrift{
			{
				SubscriptionID:     subPaused,
				CustomerID:         custID,
				ProductID:          prodID,
				ProductKey:         "pro",
				PSPID:              pspID,
				Rail:               "nmi",
				RailSubscriptionID: "nmi-paused-1",
				LocalStatus:        "active",
				HasActiveAccess:    true,
				ProviderStatus:     reconcile.ProviderSchedulePaused,
				ProviderObservedAt: now,
			},
			{
				SubscriptionID:     subAbsent,
				CustomerID:         custID,
				ProductID:          prodID,
				ProductKey:         "pro",
				PSPID:              pspID,
				Rail:               "nmi",
				RailSubscriptionID: "nmi-absent-1",
				LocalStatus:        "active",
				HasActiveAccess:    true,
				ProviderStatus:     reconcile.ProviderScheduleAbsent,
				ProviderObservedAt: now,
			},
			{
				SubscriptionID:     subCanceled,
				CustomerID:         custID,
				ProductID:          prodID,
				ProductKey:         "pro",
				PSPID:              pspID,
				Rail:               "nmi",
				RailSubscriptionID: "nmi-canceled-1",
				LocalStatus:        "active",
				HasActiveAccess:    true,
				ProviderStatus:     reconcile.ProviderScheduleCanceled,
				ProviderObservedAt: now,
			},
		})
		require.Len(t, findings, 2)
		require.Equal(t, "subscription:"+subAbsent.String(), findings[0].SubjectKey)
		require.Equal(t, "subscription:"+subCanceled.String(), findings[1].SubjectKey)
	})

	t.Run("soloPaidPeriodStillLive requires the post-cancel charge cycle to still cover now", func(t *testing.T) {
		monthly := int64(30 * 24)
		recent := driftScheduleCandidate{
			HasRecentCharge: true,
			LatestChargedAt: now.Add(-10 * 24 * time.Hour),
			CadenceHours:    monthly,
		}
		require.True(t, soloPaidPeriodStillLive(recent, now))

		expired := driftScheduleCandidate{
			HasRecentCharge: true,
			LatestChargedAt: now.Add(-45 * 24 * time.Hour),
			CadenceHours:    monthly,
		}
		require.False(t, soloPaidPeriodStillLive(expired, now))

		noCharge := driftScheduleCandidate{HasRecentCharge: false, CadenceHours: monthly}
		require.False(t, soloPaidPeriodStillLive(noCharge, now))
	})
}
