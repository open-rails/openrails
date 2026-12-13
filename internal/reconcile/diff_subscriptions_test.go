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
}
