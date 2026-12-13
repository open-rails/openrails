package mrrhistory

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

func TestSpanLinesBookImportedSubscriptions(t *testing.T) {
	productID := uuid.New()
	priceID := uuid.New()
	currency := "USD"
	amount := int64(15_000_000)
	months := int32(1)
	price := &gen.BillingPrice{
		ID:                    priceID,
		ProductID:             productID,
		Amount:                &amount,
		Currency:              &currency,
		BillingIntervalMonths: &months,
	}
	prices := map[uuid.UUID]*gen.BillingPrice{priceID: price}

	started := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	ended := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	asOf := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("canceled unread subscription with started_at and ended_at writes imported level", func(t *testing.T) {
		sub := &gen.BillingSubscription{
			ID:        uuid.New(),
			ProductID: productID,
			PriceID:   &priceID,
			Status:    "ended",
			StartedAt: &started,
			EndedAt:   &ended,
		}
		sp := &span{sub: sub, cutoff: asOf, ends: &ended}
		lines := spanLines(sp, nil, nil, prices)
		require.Len(t, lines, 1)
		require.True(t, lines[0].at.Equal(started))
		require.Equal(t, "USD", lines[0].currency)
		require.Equal(t, int64(0), lines[0].before)
		require.Equal(t, int64(15_000_000), lines[0].after)
		require.Equal(t, CauseSubscribed, lines[0].cause)
	})

	t.Run("canceled unread subscription with zero duration writes nothing", func(t *testing.T) {
		sub := &gen.BillingSubscription{
			ID:        uuid.New(),
			ProductID: productID,
			PriceID:   &priceID,
			Status:    "ended",
			StartedAt: &started,
			EndedAt:   &started,
		}
		sp := &span{sub: sub, cutoff: asOf, ends: &started}
		require.Empty(t, spanLines(sp, nil, nil, prices))
	})

	t.Run("live unread subscription with started_at writes imported level", func(t *testing.T) {
		sub := &gen.BillingSubscription{
			ID:        uuid.New(),
			ProductID: productID,
			PriceID:   &priceID,
			Status:    "active",
			StartedAt: &started,
		}
		sp := &span{
			sub:    sub,
			cutoff: asOf,
			cut:    level{currency: "USD", product: productID, price: priceID, mrr: 15_000_000},
		}
		lines := spanLines(sp, nil, nil, prices)
		require.Len(t, lines, 1)
		require.True(t, lines[0].at.Equal(started))
		require.Equal(t, int64(15_000_000), lines[0].after)
		require.Equal(t, CauseSubscribed, lines[0].cause)
	})

	t.Run("historical cancel decision is dated at its decision for point-in-time reads", func(t *testing.T) {
		endReason := "user"
		updatedAt := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
		decidedAt := time.Date(2025, 5, 15, 0, 0, 0, 0, time.UTC)
		sub := &gen.BillingSubscription{
			ID:         uuid.New(),
			CustomerID: uuid.New(),
			Status:     "ended",
			EndReason:  &endReason,
			CanceledAt: &decidedAt,
			EndedAt:    &ended,
			UpdatedAt:  updatedAt,
		}
		row := decision(sub, "decided", updatedAt, Who{}, nil)
		require.True(t, row.OccurredAt.Equal(decidedAt))
		require.NotNil(t, row.DecidedAt)
		require.True(t, row.DecidedAt.Equal(decidedAt))
		require.NotNil(t, row.EndsAt)
		require.True(t, row.EndsAt.Equal(ended))

		// Amendments keep s.UpdatedAt so they order after prior rows.
		amended := decision(sub, "amended", decidedAt, Who{}, nil)
		require.True(t, amended.OccurredAt.Equal(updatedAt))
	})

	t.Run("ended subscription with live cutoff at ended_at reconciles pre-cutoff history to zero", func(t *testing.T) {
		endReason := "provider_ended"
		sub := &gen.BillingSubscription{
			ID:        uuid.New(),
			ProductID: productID,
			PriceID:   &priceID,
			Status:    "ended",
			EndReason: &endReason,
			StartedAt: &started,
			EndedAt:   &ended,
		}
		liveLevel := level{currency: "USD", product: productID, price: priceID, mrr: 15_000_000}
		sp := &span{
			sub:             sub,
			cutoff:          ended,
			ends:            &ended,
			reconcileCutoff: &liveLevel,
		}
		lines := spanLines(sp, nil, nil, prices)
		require.Len(t, lines, 2)
		require.True(t, lines[0].at.Equal(started))
		require.Equal(t, int64(0), lines[0].before)
		require.Equal(t, int64(15_000_000), lines[0].after)
		require.True(t, lines[1].at.Equal(ended))
		require.True(t, lines[1].exactCutoff)
		require.Equal(t, int64(30_000_000), lines[1].before)
		require.Equal(t, int64(15_000_000), lines[1].after)
	})
}
