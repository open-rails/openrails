package reconcile

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
)

func TestCompareStatusesStillBillingCanceledSeverity(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	endedAt := now.Add(-10 * time.Hour)
	sub := &LocalSubscription{
		ID:                 uuid.New(),
		CustomerID:         uuid.New(),
		Status:             string(models.StatusEnded),
		CollectionPolicy:   models.CollectionPolicyProvider,
		RailSubscriptionID: "sched-1",
		EndedAt:            &endedAt,
		EndReason:          string(models.EndReasonUser),
	}
	remote := &RemoteSubscription{
		RailSubscriptionID: "sched-1",
		Status:             SubscriptionStatusActive,
	}
	snap := &RemoteSnapshot{FetchedAt: now}

	findings := compareStatuses(ProviderNMI, snap, sub, remote, now, diffOptions{})
	require.Len(t, findings, 1)
	require.Equal(t, FindingOrphanedSchedule, findings[0].Type)
	require.Equal(t, SeverityHigh, findings[0].Severity)

	// CCBill lapse-in-doubt still overrides severity to Critical.
	oldEnd := now.Add(-72 * time.Hour)
	subCCBill := *sub
	subCCBill.EndedAt = &oldEnd
	ccbillFindings := compareStatuses(ProviderCCBill, snap, &subCCBill, remote, now, diffOptions{})
	require.Len(t, ccbillFindings, 1)
	require.Equal(t, FindingOrphanedSchedule, ccbillFindings[0].Type)
	require.Equal(t, SeverityCritical, ccbillFindings[0].Severity)

	// A failed rebill cancel can truncate the projected period to the end.
	paidThrough := now.Add(24 * time.Hour)
	subCCBill.EndedAt = &endedAt
	subCCBill.CurrentPeriodEndsAt = &endedAt
	subCCBill.EndReason = string(models.EndReasonDunningExhausted)
	subCCBill.PaidPeriodEndsAt = &paidThrough
	ccbillFindings = compareStatuses(ProviderCCBill, snap, &subCCBill, remote, now, diffOptions{})
	require.Len(t, ccbillFindings, 1)
	require.Equal(t, SeverityCritical, ccbillFindings[0].Severity)

	subCCBill.PaidPeriodEndsAt = &endedAt
	subCCBill.CurrentPeriodEndsAt = &paidThrough // The projected boundary alone does not establish payment.
	ccbillFindings = compareStatuses(ProviderCCBill, snap, &subCCBill, remote, now, diffOptions{})
	require.Len(t, ccbillFindings, 1)
	require.Equal(t, SeverityHigh, ccbillFindings[0].Severity)
}

func TestMakePS1DerivesPeriodStartWhenLastBilledAtNil(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	nextBill := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	started := time.Date(2026, 6, 20, 0, 0, 0, 0, time.UTC)
	custID := uuid.New()
	priceID := uuid.New()
	prodID := uuid.New()
	days30 := 30

	idx := &localIndex{
		pmByRailCustomerRef: map[string]*LocalPaymentMethod{
			"vault_1": {ID: uuid.New(), CustomerID: custID, RailCustomerRef: "vault_1"},
		},
		byEmail: map[string][]*LocalSubscription{},
	}
	planIdx := map[string][]planLink{
		"plan_30d": {{
			railName: "nmi",
			price: &LocalPrice{
				ID:               priceID,
				ProductID:        prodID,
				Currency:         "USD",
				BillingCycleDays: &days30,
			},
		}},
	}

	t.Run("falls back to latestChargeForRemoteSub", func(t *testing.T) {
		chargeAt := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
		r := &RemoteSubscription{
			RailSubscriptionID: "sched_1",
			Status:             SubscriptionStatusActive,
			CustomerID:         "vault_1",
			PlanID:             "plan_30d",
			StartedAt:          &started,
			NextBillingAt:      &nextBill,
			IntervalDays:       30,
		}
		snap := &RemoteSnapshot{
			Provider:  ProviderNMI,
			FetchedAt: now,
			Transactions: []RemoteTransaction{{
				TransactionID:  "txn_1",
				SubscriptionID: "sched_1",
				Type:           TransactionTypeSale,
				Success:        true,
				Amount:         "23.00",
				Currency:       "USD",
				OccurredAt:     chargeAt,
			}},
		}
		f := makePS1(ProviderNMI, r, idx, planIdx, snap, diffOptions{Materialize: true})
		require.NotNil(t, f.Apply)
		require.NotNil(t, f.Apply.Materialize)
		require.NotNil(t, f.Apply.Materialize.PeriodStartsAt)
		require.True(t, f.Apply.Materialize.PeriodStartsAt.Equal(chargeAt))
	})

	t.Run("falls back to NextBillingAt minus cycle when no charge exists", func(t *testing.T) {
		r := &RemoteSubscription{
			RailSubscriptionID: "sched_2",
			Status:             SubscriptionStatusActive,
			CustomerID:         "vault_1",
			PlanID:             "plan_30d",
			StartedAt:          &started,
			NextBillingAt:      &nextBill,
			IntervalDays:       30,
		}
		snap := &RemoteSnapshot{Provider: ProviderNMI, FetchedAt: now}
		f := makePS1(ProviderNMI, r, idx, planIdx, snap, diffOptions{Materialize: true})
		require.NotNil(t, f.Apply)
		require.NotNil(t, f.Apply.Materialize)
		require.NotNil(t, f.Apply.Materialize.PeriodStartsAt)
		want := nextBill.Add(-30 * 24 * time.Hour)
		require.True(t, f.Apply.Materialize.PeriodStartsAt.Equal(want))
	})

	t.Run("leaves PeriodStartsAt nil when neither charge nor cycle is known", func(t *testing.T) {
		noCyclePlan := map[string][]planLink{
			"plan_nocycle": {{
				railName: "nmi",
				price:    &LocalPrice{ID: priceID, ProductID: prodID, Currency: "USD"},
			}},
		}
		r := &RemoteSubscription{
			RailSubscriptionID: "sched_3",
			Status:             SubscriptionStatusActive,
			CustomerID:         "vault_1",
			PlanID:             "plan_nocycle",
			StartedAt:          &started,
			NextBillingAt:      &nextBill,
		}
		snap := &RemoteSnapshot{Provider: ProviderNMI, FetchedAt: now}
		f := makePS1(ProviderNMI, r, idx, noCyclePlan, snap, diffOptions{Materialize: true})
		require.NotNil(t, f.Apply)
		require.NotNil(t, f.Apply.Materialize)
		require.Nil(t, f.Apply.Materialize.PeriodStartsAt)
	})
}
