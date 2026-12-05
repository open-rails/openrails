package billingimport

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestDeclaredSubscriptionDatesValidation(t *testing.T) {
	asOf := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	before := asOf.Add(-30 * 24 * time.Hour)
	mid := asOf.Add(-15 * 24 * time.Hour)
	after := asOf.Add(time.Hour)
	zero := time.Time{}

	t.Run("started_at validation", func(t *testing.T) {
		require.Empty(t, invalidStartedAt(nil, nil, asOf))
		require.Empty(t, invalidStartedAt(&before, nil, asOf))
		require.Empty(t, invalidStartedAt(&asOf, nil, asOf))
		require.Empty(t, invalidStartedAt(&before, &billing.DeclaredEnd{At: mid}, asOf))
		require.Empty(t, invalidStartedAt(&mid, &billing.DeclaredEnd{At: mid}, asOf))
		require.Empty(t, invalidStartedAt(&before, &billing.DeclaredEnd{}, asOf))

		require.Contains(t, invalidStartedAt(&zero, nil, asOf), "zero")
		require.Contains(t, invalidStartedAt(&after, nil, asOf), "after as_of")
		require.Contains(t, invalidStartedAt(&mid, &billing.DeclaredEnd{At: before}, asOf), "after end.at")
	})

	t.Run("history validation", func(t *testing.T) {
		require.Empty(t, invalidHistory(nil, asOf))
		require.Empty(t, invalidHistory([]billing.DeclaredAccessWindow{
			{StartsAt: before, EndsAt: mid},
			{StartsAt: mid, EndsAt: asOf},
		}, asOf))

		require.Contains(t, invalidHistory([]billing.DeclaredAccessWindow{{StartsAt: zero, EndsAt: mid}}, asOf), "required")
		require.Contains(t, invalidHistory([]billing.DeclaredAccessWindow{{StartsAt: before, EndsAt: zero}}, asOf), "required")
		require.Contains(t, invalidHistory([]billing.DeclaredAccessWindow{{StartsAt: mid, EndsAt: mid}}, asOf), "before ends_at")
		require.Contains(t, invalidHistory([]billing.DeclaredAccessWindow{{StartsAt: mid, EndsAt: before}}, asOf), "before ends_at")
		require.Contains(t, invalidHistory([]billing.DeclaredAccessWindow{{StartsAt: mid, EndsAt: after}}, asOf), "after as_of")
	})

	t.Run("group equivalence for started_at and history", func(t *testing.T) {
		loc := time.FixedZone("UTC-5", -5*3600)
		beforeLocal := before.In(loc)
		midLocal := mid.In(loc)
		asOfLocal := asOf.In(loc)

		require.True(t, sameTimePtr(nil, nil))
		require.False(t, sameTimePtr(&before, nil))
		require.True(t, sameTimePtr(&before, &beforeLocal))
		require.False(t, sameTimePtr(&before, &mid))

		w1 := []billing.DeclaredAccessWindow{
			{StartsAt: before, EndsAt: mid},
			{StartsAt: mid, EndsAt: asOf},
		}
		w2 := []billing.DeclaredAccessWindow{
			{StartsAt: midLocal, EndsAt: asOfLocal},
			{StartsAt: beforeLocal, EndsAt: midLocal},
		}
		w3 := []billing.DeclaredAccessWindow{
			{StartsAt: before, EndsAt: asOf},
		}
		require.True(t, sameDeclaredHistory(nil, nil))
		require.True(t, sameDeclaredHistory(w1, w2))
		require.False(t, sameDeclaredHistory(w1, w3))
		require.False(t, sameDeclaredHistory(w1, nil))
	})

	t.Run("newLandRow preserves started_at in UTC", func(t *testing.T) {
		loc := time.FixedZone("UTC+2", 2*3600)
		startedLocal := before.In(loc)
		row := newLandRow(0, subFact{
			d: billing.DeclaredSubscription{
				SourceID:           "sub-1",
				Customer:           billing.CustomerID(uuid.New()),
				Rail:               billing.RailStripe,
				RailSubscriptionID: "sub_123",
				StartedAt:          &startedLocal,
			},
			psp:     uuid.New(),
			product: uuid.New(),
		})
		require.NotNil(t, row.StartedAt)
		require.Equal(t, time.UTC, row.StartedAt.Location())
		require.True(t, row.StartedAt.Equal(before))

		undated := newLandRow(1, subFact{
			d: billing.DeclaredSubscription{
				SourceID:           "sub-2",
				Customer:           billing.CustomerID(uuid.New()),
				Rail:               billing.RailStripe,
				RailSubscriptionID: "sub_456",
			},
			psp:     uuid.New(),
			product: uuid.New(),
		})
		require.Nil(t, undated.StartedAt)
	})
}
