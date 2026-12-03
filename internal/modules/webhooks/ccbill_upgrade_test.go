package webhooks

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/entitlements"
)

type spyUpgradeEntitlements struct {
	revokes   []entitlements.RevokeAccessParams
	pushes    []entitlements.PushAccessParams
	revokeErr error
	pushErr   error
}

func (s *spyUpgradeEntitlements) RevokeAccess(_ context.Context, p entitlements.RevokeAccessParams) error {
	s.revokes = append(s.revokes, p)
	return s.revokeErr
}

func (s *spyUpgradeEntitlements) PushAccess(_ context.Context, p entitlements.PushAccessParams) (*models.ProductAccess, error) {
	s.pushes = append(s.pushes, p)
	if s.pushErr != nil {
		return nil, s.pushErr
	}
	return &models.ProductAccess{}, nil
}

type mapPriceLookup map[uuid.UUID]*models.Price

func (m mapPriceLookup) GetByID(_ context.Context, id uuid.UUID) (*models.Price, error) {
	p, ok := m[id]
	if !ok {
		return nil, errors.New("price not found")
	}
	return p, nil
}

func TestCCBillUpdateAccessForUpgrade(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	svc := &CCBillWebhookService{Clock: clockwork.NewFakeClockAt(now)}

	prodA, prodB := uuid.New(), uuid.New()
	priceA, priceB := uuid.New(), uuid.New()
	prices := mapPriceLookup{
		priceA: {ID: priceA, ProductID: prodA},
		priceB: {ID: priceB, ProductID: prodB},
	}

	t.Run("delayed webhook past period end never grants indefinite access", func(t *testing.T) {
		pastEnd := now.Add(-time.Hour)
		sub := &models.Subscription{ID: uuid.New(), CustomerID: uuid.New(), CurrentPeriodEndsAt: &pastEnd}
		ents := &spyUpgradeEntitlements{}

		err := svc.updateAccessForUpgrade(t.Context(), ents, prices, sub, priceA, priceB)
		require.NoError(t, err)
		require.Len(t, ents.revokes, 2)
		require.Equal(t, models.AccessSourceSubscription, *ents.revokes[0].SourceType)
		require.Equal(t, models.AccessRevokeSuperseded, ents.revokes[0].Reason)
		require.Equal(t, prodA, ents.revokes[0].ProductID)
		require.Equal(t, models.AccessSourceGrace, *ents.revokes[1].SourceType)
		require.Equal(t, models.AccessRevokeSuperseded, ents.revokes[1].Reason)
		require.Equal(t, prodA, ents.revokes[1].ProductID)
		require.Empty(t, ents.pushes, "expired period must not grant indefinite access")
	})

	t.Run("active period revokes subscription and grace and grants bounded window", func(t *testing.T) {
		futureEnd := now.Add(30 * 24 * time.Hour)
		sub := &models.Subscription{ID: uuid.New(), CustomerID: uuid.New(), CurrentPeriodEndsAt: &futureEnd}
		ents := &spyUpgradeEntitlements{}

		err := svc.updateAccessForUpgrade(t.Context(), ents, prices, sub, priceA, priceB)
		require.NoError(t, err)
		require.Len(t, ents.revokes, 2)
		require.Len(t, ents.pushes, 1)
		got := ents.pushes[0]
		require.False(t, got.Indefinite)
		require.NotNil(t, got.EndsAt)
		require.Equal(t, futureEnd.UTC(), *got.EndsAt)
		require.Equal(t, prodB, got.ProductID)
		require.Equal(t, models.AccessSourceSubscription, got.SourceType)
		require.Equal(t, sub.ID.String(), got.SourceID)
	})

	t.Run("re-upgrade to previously held product pushes access without skipping", func(t *testing.T) {
		end1 := now.Add(15 * 24 * time.Hour)
		end2 := now.Add(45 * 24 * time.Hour)
		sub := &models.Subscription{ID: uuid.New(), CustomerID: uuid.New(), CurrentPeriodEndsAt: &end1}
		ents := &spyUpgradeEntitlements{}

		require.NoError(t, svc.updateAccessForUpgrade(t.Context(), ents, prices, sub, priceA, priceB))
		sub.CurrentPeriodEndsAt = &end2
		require.NoError(t, svc.updateAccessForUpgrade(t.Context(), ents, prices, sub, priceB, priceA))
		require.NoError(t, svc.updateAccessForUpgrade(t.Context(), ents, prices, sub, priceA, priceB))

		require.Len(t, ents.pushes, 3)
		require.Equal(t, prodB, ents.pushes[2].ProductID)
		require.Equal(t, end2.UTC(), *ents.pushes[2].EndsAt)
	})

	t.Run("propagates revoke and grant errors", func(t *testing.T) {
		futureEnd := now.Add(24 * time.Hour)
		sub := &models.Subscription{ID: uuid.New(), CustomerID: uuid.New(), CurrentPeriodEndsAt: &futureEnd}

		ents := &spyUpgradeEntitlements{revokeErr: errors.New("db dead")}
		require.ErrorContains(t, svc.updateAccessForUpgrade(t.Context(), ents, prices, sub, priceA, priceB), "db dead")

		ents = &spyUpgradeEntitlements{pushErr: errors.New("push failed")}
		require.ErrorContains(t, svc.updateAccessForUpgrade(t.Context(), ents, prices, sub, priceA, priceB), "push failed")
	})
}
