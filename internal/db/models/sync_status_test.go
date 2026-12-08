package models

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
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
