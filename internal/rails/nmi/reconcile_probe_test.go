package nmi

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestSubscriptionProberPreservesPausedAndIgnoresNextBillingAt(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	start := now.Add(-30 * 24 * time.Hour).Truncate(24 * time.Hour)
	rollingNext := now.Add(20 * 24 * time.Hour).Truncate(24 * time.Hour)

	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
	gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "15.00", Days: 30})
	vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	pausedSched := gateway.AddSchedule(nmimock.Schedule{
		Vault:       vault,
		Plan:        "monthly",
		Amount:      "15.00",
		Days:        30,
		Created:     start,
		NextBilling: rollingNext,
		Paused:      true,
	})
	gateway.AddScheduleSale(pausedSched, start)

	prober := &SubscriptionProber{Client: newMockNMIClient(t, gateway)}
	snap, err := prober.ProbeSubscription(t.Context(), reconcile.ProbeSubject{
		LocalID:            uuid.New(),
		RailSubscriptionID: pausedSched,
		PeriodStart:        &start,
		PeriodEnd:          &now,
		ObservedAt:         now,
	})
	require.NoError(t, err)
	require.Len(t, snap.Subscriptions, 1)

	got := snap.Subscriptions[0]
	require.True(t, got.Paused, "ProbeSubscription must preserve Paused=true from v5")
	require.Equal(t, reconcile.SubscriptionStatusUnknown, got.Status, "paused schedule must stay status=unknown")
	require.Equal(t, "paused", got.RawStatus, "paused schedule must record RawStatus=paused")
	require.Nil(t, got.NextBillingAt, "ProbeSubscription must never treat paused rolling next_billing_at as a paid period end")
	for _, txn := range snap.Transactions {
		require.Nil(t, txn.NextBillingAt, "transactions on paused schedule must not carry paused next_billing_at")
	}
}
