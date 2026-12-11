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

	require.Equal(t, billing.SyncStatusVerified, paymentMethodView(base(""), nil, nil, false, now, false).SyncStatus)
	require.Equal(t, billing.SyncStatusVerified, paymentMethodView(base(models.SyncStatusVerified), nil, nil, false, now, false).SyncStatus)
	require.Equal(t, billing.SyncStatusUnverified, paymentMethodView(base(models.SyncStatusUnverified), nil, nil, false, now, false).SyncStatus)
	require.Equal(t, billing.SyncStatusUnconfirmed, paymentMethodView(base(models.SyncStatusUnconfirmed), nil, nil, false, now, false).SyncStatus)

	erased := base(models.SyncStatusVerified)
	erased.Status = "removed"
	erased.ErasedAt = &now
	erased.ErasedBy = "retention"
	erased.ErasureReason = "expired"
	customerView := paymentMethodView(erased, nil, nil, false, now, false)
	require.Nil(t, customerView.ErasedAt)
	require.Nil(t, customerView.ErasedBy)
	require.Nil(t, customerView.ErasureReason)
	adminView := paymentMethodView(erased, nil, nil, false, now, true)
	require.NotNil(t, adminView.ErasedAt)
	require.NotNil(t, adminView.ErasedBy)
	require.Equal(t, billing.PaymentMethodErasedByRetention, *adminView.ErasedBy)
	require.NotNil(t, adminView.ErasureReason)
	require.Equal(t, billing.PaymentMethodErasureReasonExpired, *adminView.ErasureReason)
}

func TestPaymentMethodHealth_AutoUpdatedCardSuppressesExpiredBadge(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	expiredCard := models.Card{
		Brand:    "visa",
		Last4:    "4242",
		ExpMonth: 7,
		ExpYear:  2024, // expires 2024-08-01T00:00:00Z
	}

	// No post-expiry charge -> expired.
	preExpiry := time.Date(2024, 7, 15, 0, 0, 0, 0, time.UTC)
	h := paymentMethodHealth(expiredCard, &models.PaymentMethodCharge{
		LastChargedAt: preExpiry,
		Status:        "succeeded",
	}, nil, now)
	require.False(t, h.Active)
	require.NotNil(t, h.ExpiryStatus)
	require.Equal(t, billing.CardExpiryExpired, *h.ExpiryStatus)

	// Newer approved charge attempt after stored expiry -> auto-updated, suppress expired badge.
	postExpiry := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	h = paymentMethodHealth(expiredCard, &models.PaymentMethodCharge{
		LastChargedAt: postExpiry,
		Status:        "succeeded",
	}, nil, now)
	require.True(t, h.Active)
	require.NotNil(t, h.ExpiryStatus)
	require.Equal(t, billing.CardExpiryValid, *h.ExpiryStatus)

	// Newer settled payment (from latestApprovedAt) after stored expiry -> suppress expired badge.
	h = paymentMethodHealth(expiredCard, nil, &postExpiry, now)
	require.True(t, h.Active)
	require.NotNil(t, h.ExpiryStatus)
	require.Equal(t, billing.CardExpiryValid, *h.ExpiryStatus)

	// Failed charge after expiry does NOT suppress expired badge.
	h = paymentMethodHealth(expiredCard, &models.PaymentMethodCharge{
		LastChargedAt: postExpiry,
		Status:        "failed",
	}, nil, now)
	require.False(t, h.Active)
	require.NotNil(t, h.ExpiryStatus)
	require.Equal(t, billing.CardExpiryExpired, *h.ExpiryStatus)
}
