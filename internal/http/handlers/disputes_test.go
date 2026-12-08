package handlers

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

func TestDisputeToAPISyncStatus(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	base := func(syncStatus string) gen.BillingDispute {
		return gen.BillingDispute{
			ID:          uuid.New(),
			PspID:       uuid.New(),
			Rail:        string(billing.RailStripe),
			ProviderRef: "dp_test_1",
			Kind:        string(billing.DisputeChargeback),
			Status:      string(billing.DisputeOpen),
			SyncStatus:  syncStatus,
			Network:     string(billing.NetworkVisa),
			Reason:      string(billing.DisputeFraud),
			DisputedAt:  now,
		}
	}

	got, err := disputeToAPI(base(""))
	require.NoError(t, err)
	require.Equal(t, billing.SyncStatusVerified, got.SyncStatus)

	got, err = disputeToAPI(base("verified"))
	require.NoError(t, err)
	require.Equal(t, billing.SyncStatusVerified, got.SyncStatus)

	got, err = disputeToAPI(base("unverified"))
	require.NoError(t, err)
	require.Equal(t, billing.SyncStatusUnverified, got.SyncStatus)

	got, err = disputeToAPI(base("unconfirmed"))
	require.NoError(t, err)
	require.Equal(t, billing.SyncStatusUnconfirmed, got.SyncStatus)

	got, err = disputeToAPI(base("unknown"))
	require.NoError(t, err)
	require.Equal(t, billing.SyncStatusVerified, got.SyncStatus)
}
