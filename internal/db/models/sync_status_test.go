package models

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

func TestNormalizeSyncStatus(t *testing.T) {
	require.Equal(t, SyncStatusVerified, NormalizeSyncStatus(""))
	require.Equal(t, SyncStatusVerified, NormalizeSyncStatus("verified"))
	require.Equal(t, SyncStatusUnverified, NormalizeSyncStatus("unverified"))
	require.Equal(t, SyncStatusUnconfirmed, NormalizeSyncStatus("unconfirmed"))
	require.Equal(t, SyncStatusVerified, NormalizeSyncStatus("unknown"))
	require.Equal(t, []billing.RecordSyncStatus{
		billing.SyncStatusVerified,
		billing.SyncStatusUnverified,
		billing.SyncStatusUnconfirmed,
	}, billing.RecordSyncStatuses())
}

func TestDisputeFromGenSyncStatus(t *testing.T) {
	checkedAt := time.Date(2026, 12, 8, 12, 30, 0, 0, time.UTC)
	row := gen.BillingDispute{
		MerchantID:    uuid.New(),
		ID:            uuid.New(),
		PspID:         uuid.New(),
		Rail:          string(RailStripe),
		ProviderRef:   "dp_sync_1",
		Kind:          string(billing.DisputeChargeback),
		Network:       string(billing.NetworkVisa),
		Reason:        string(billing.DisputeFraud),
		Status:        string(billing.DisputeOpen),
		SyncStatus:    "unverified",
		SyncCheckedAt: &checkedAt,
		DisputedAt:    checkedAt,
		ObservedVia:   "pull",
	}
	got := DisputeFromGen(row)
	require.Equal(t, SyncStatusUnverified, got.SyncStatus)
	require.NotNil(t, got.SyncCheckedAt)
	require.True(t, got.SyncCheckedAt.Equal(checkedAt))
	require.Equal(t, "dp_sync_1", got.ProviderRef)
	require.Len(t, DisputesFromGen([]gen.BillingDispute{row}), 1)
}
