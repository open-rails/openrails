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

	require.Equal(t, billing.SyncStatusVerified, paymentMethodView(base(""), nil, false, now).SyncStatus)
	require.Equal(t, billing.SyncStatusVerified, paymentMethodView(base(models.SyncStatusVerified), nil, false, now).SyncStatus)
	require.Equal(t, billing.SyncStatusUnverified, paymentMethodView(base(models.SyncStatusUnverified), nil, false, now).SyncStatus)
	require.Equal(t, billing.SyncStatusUnconfirmed, paymentMethodView(base(models.SyncStatusUnconfirmed), nil, false, now).SyncStatus)
}
