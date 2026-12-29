package entitlements

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

func TestRenewalGraceHelpers(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	past := now.Add(-48 * time.Hour)
	grace := now.Add(14 * 24 * time.Hour)
	shorter := now.Add(3 * 24 * time.Hour)
	longer := now.Add(60 * 24 * time.Hour)
	futureBeforeGrace := now.Add(2 * 24 * time.Hour)
	futureAfterGrace := grace.Add(24 * time.Hour)
	futureAfterGraceEnd := grace.Add(10 * 24 * time.Hour)

	idIndef := uuid.New()
	idShort := uuid.New()
	idExact := uuid.New()
	idLong := uuid.New()
	idFutureMid := uuid.New()
	idFuturePast := uuid.New()

	t.Run("indefinite grant is counted and covers grace after bounding", func(t *testing.T) {
		live := []gen.BillingProductAccess{{ID: idIndef, StartsAt: past, EndsAt: nil}}
		require.Equal(t, 1, countGrantsExtendingPast(live, grace))
		id, ok := coveringGrantIDAfterBounding(live, now, grace)
		require.True(t, ok)
		require.Equal(t, idIndef, id)
		_, okNow := coveringGrantID(live, now, grace)
		require.False(t, okNow)
	})

	t.Run("shorter grant is not shortened and does not cover grace", func(t *testing.T) {
		live := []gen.BillingProductAccess{{ID: idShort, StartsAt: past, EndsAt: &shorter}}
		require.Equal(t, 0, countGrantsExtendingPast(live, grace))
		_, ok := coveringGrantIDAfterBounding(live, now, grace)
		require.False(t, ok)
	})

	t.Run("exact matching grant is not shortened and covers grace", func(t *testing.T) {
		live := []gen.BillingProductAccess{{ID: idExact, StartsAt: past, EndsAt: &grace}}
		require.Equal(t, 0, countGrantsExtendingPast(live, grace))
		id, ok := coveringGrantID(live, now, grace)
		require.True(t, ok)
		require.Equal(t, idExact, id)
	})

	t.Run("future grants are shortened or removed but do not cover now", func(t *testing.T) {
		live := []gen.BillingProductAccess{
			{ID: idFutureMid, StartsAt: futureBeforeGrace, EndsAt: &longer},
			{ID: idFuturePast, StartsAt: futureAfterGrace, EndsAt: &futureAfterGraceEnd},
		}
		require.Equal(t, 2, countGrantsExtendingPast(live, grace))
		_, ok := coveringGrantIDAfterBounding(live, now, grace)
		require.False(t, ok)
	})

	t.Run("longer started grant plus future grant both shorten and started grant covers grace", func(t *testing.T) {
		live := []gen.BillingProductAccess{
			{ID: idLong, StartsAt: past, EndsAt: &longer},
			{ID: idFuturePast, StartsAt: futureAfterGrace, EndsAt: &futureAfterGraceEnd},
		}
		require.Equal(t, 2, countGrantsExtendingPast(live, grace))
		id, ok := coveringGrantIDAfterBounding(live, now, grace)
		require.True(t, ok)
		require.Equal(t, idLong, id)
	})

	t.Run("staff grants are never counted as shortened", func(t *testing.T) {
		staff := "staff"
		live := []gen.BillingProductAccess{
			{ID: idIndef, StartsAt: past, EndsAt: nil, GrantReason: &staff},
		}
		require.Equal(t, 0, countGrantsExtendingPast(live, grace))
	})
}
