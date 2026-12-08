package subscriptions

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/stretchr/testify/require"
)

func TestValidateMigrationProductsCreditGuard(t *testing.T) {
	days90 := 90
	creditA := &models.Product{
		ID:  uuid.New(),
		Key: "credit-a",
		CreditGrant: &models.CreditGrant{
			Currency:         "USD",
			Amount:           new(int64(25_000_000)),
			ExpiresAfterDays: &days90,
		},
	}
	creditB := &models.Product{
		ID:  uuid.New(),
		Key: "credit-b",
		CreditGrant: &models.CreditGrant{
			Currency:         "USD",
			Amount:           new(int64(50_000_000)),
			ExpiresAfterDays: &days90,
		},
	}
	accessA := &models.Product{ID: uuid.New(), Key: "access-a"}
	accessB := &models.Product{ID: uuid.New(), Key: "access-b"}

	require.NoError(t, validateMigrationProducts(creditA, creditA), "same-product migration on a credit product is allowed")
	require.NoError(t, validateMigrationProducts(accessA, accessB), "cross-product migration between access products is allowed")

	require.ErrorContains(t, validateMigrationProducts(creditA, accessA), "credit subscriptions cannot migrate across products")
	require.ErrorContains(t, validateMigrationProducts(accessA, creditA), "credit subscriptions cannot migrate across products")
	require.ErrorContains(t, validateMigrationProducts(creditA, creditB), "credit subscriptions cannot migrate across products")
}

func TestMoveOfRefusesNonEngineCreditProductMigrations(t *testing.T) {
	hours720 := 720
	days90 := 90
	creditProduct := &models.Product{
		ID:  uuid.New(),
		Key: "monthly-credits",
		CreditGrant: &models.CreditGrant{
			Currency:         "USD",
			Amount:           new(int64(25_000_000)),
			ExpiresAfterDays: &days90,
		},
	}
	source := &models.Price{
		ID:                   uuid.New(),
		ProductID:            creditProduct.ID,
		Currency:             "USD",
		Amount:               20_000_000,
		BillingIntervalHours: &hours720,
		PSPLinks:             map[string]map[string]string{"stripe": {models.RailKeyRail: string(models.RailStripe), models.RailKeyStripePriceID: "price_old"}},
	}
	target := &models.Price{
		ID:                   uuid.New(),
		ProductID:            creditProduct.ID,
		Product:              creditProduct,
		Currency:             "USD",
		Amount:               25_000_000,
		BillingIntervalHours: &hours720,
		PSPLinks:             map[string]map[string]string{"stripe": {models.RailKeyRail: string(models.RailStripe), models.RailKeyStripePriceID: "price_new"}},
	}

	// Engine-owned subscriptions on Stripe and NMI renew at the target price and deliver its credit lot.
	class, blocked := moveOf(source, target, models.RailStripe, models.CollectionPolicyEngine, false, "")
	require.Equal(t, moveRenewal, class)
	require.Empty(t, blocked)

	class, blocked = moveOf(source, target, models.RailNMI, models.CollectionPolicyEngine, false, "")
	require.Equal(t, moveRenewal, class)
	require.Empty(t, blocked)

	// Legacy NMI gateway schedules cannot deliver engine credit lots and are blocked.
	class, blocked = moveOf(source, target, models.RailNMI, models.CollectionPolicyNMISchedule, true, "")
	require.Equal(t, moveBlocked, class)
	require.Equal(t, migrationBlockedRailUserAction, blocked)

	// Provider-owned Stripe schedules also cannot migrate onto a credit product.
	class, blocked = moveOf(source, target, models.RailStripe, models.CollectionPolicyProvider, true, "")
	require.Equal(t, moveBlocked, class)
	require.Equal(t, migrationBlockedRailUserAction, blocked)
}

func TestNoticeEndsBoundsNoticeWindowDays(t *testing.T) {
	hours := 720
	srcID := uuid.New()
	src := &models.Price{ID: srcID, Currency: "USD", Amount: 10_000_000, BillingIntervalHours: &hours}
	dst := &models.Price{ID: uuid.New(), Currency: "USD", Amount: 20_000_000, BillingIntervalHours: &hours}
	plan := &migrationPlan{
		sources: map[uuid.UUID]*models.Price{srcID: src},
		target:  dst,
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	end, err := plan.noticeEnds(t.Context(), nil, uuid.New(), at, MaxPriceIncreaseNoticeDays)
	require.NoError(t, err)
	require.NotNil(t, end)
	require.True(t, end.Equal(at.Add(time.Duration(MaxPriceIncreaseNoticeDays)*24*time.Hour)))

	for _, bad := range []int{-1, MaxPriceIncreaseNoticeDays + 1, 106752} {
		_, err := plan.noticeEnds(t.Context(), nil, uuid.New(), at, bad)
		require.Error(t, err, "days=%d", bad)
	}
}
