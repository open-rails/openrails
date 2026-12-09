package service

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestPaymentMethodViewSyncStatus(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	base := func(syncStatus models.SyncStatus) *models.PaymentMethod {
		return &models.PaymentMethod{
			ID:         uuid.New(),
			CustomerID: uuid.New(),
			Rail:       models.RailNMI,
			Status:     "active",
			SyncStatus: syncStatus,
			CreatedAt:  now,
		}
	}

	require.Equal(t, billing.SyncStatusVerified, paymentMethodView(base(""), nil, false, now, false).SyncStatus)
	require.Equal(t, billing.SyncStatusVerified, paymentMethodView(base(models.SyncStatusVerified), nil, false, now, false).SyncStatus)
	require.Equal(t, billing.SyncStatusUnverified, paymentMethodView(base(models.SyncStatusUnverified), nil, false, now, false).SyncStatus)
	require.Equal(t, billing.SyncStatusUnconfirmed, paymentMethodView(base(models.SyncStatusUnconfirmed), nil, false, now, false).SyncStatus)

	erased := base(models.SyncStatusVerified)
	erased.Status = "removed"
	erased.ErasedAt = &now
	erased.ErasedBy = "retention"
	erased.ErasureReason = "expired"
	customerView := paymentMethodView(erased, nil, false, now, false)
	require.Nil(t, customerView.ErasedAt)
	require.Nil(t, customerView.ErasedBy)
	require.Nil(t, customerView.ErasureReason)
	adminView := paymentMethodView(erased, nil, false, now, true)
	require.NotNil(t, adminView.ErasedAt)
	require.NotNil(t, adminView.ErasedBy)
	require.Equal(t, billing.PaymentMethodErasedByRetention, *adminView.ErasedBy)
	require.NotNil(t, adminView.ErasureReason)
	require.Equal(t, billing.PaymentMethodErasureReasonExpired, *adminView.ErasureReason)
}
