package reconcile

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestShouldRecoverStart(t *testing.T) {
	earlier := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	later := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	endedAt := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	future := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	readAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	zero := time.Time{}

	t.Run("nil or zero inputs never recover", func(t *testing.T) {
		require.False(t, ShouldRecoverStart(nil, &earlier, now))
		require.False(t, ShouldRecoverStart(&models.Subscription{}, nil, now))
		require.False(t, ShouldRecoverStart(&models.Subscription{}, &zero, now))
	})

	t.Run("missing start recovers only when not future and not after ended_at", func(t *testing.T) {
		require.True(t, ShouldRecoverStart(&models.Subscription{}, &later, now))
		require.True(t, ShouldRecoverStart(&models.Subscription{ProviderReadAt: &readAt}, &later, now))
		require.False(t, ShouldRecoverStart(&models.Subscription{}, &future, now), "future start_date must never populate missing started_at")
		require.False(t, ShouldRecoverStart(&models.Subscription{EndedAt: &endedAt}, &later, now), "start after ended_at must never populate started_at")
		require.True(t, ShouldRecoverStart(&models.Subscription{EndedAt: &endedAt}, &earlier, now), "start before ended_at fills missing started_at")
	})

	t.Run("unread book start is never overwritten later, future, or past ended_at", func(t *testing.T) {
		bookSub := &models.Subscription{StartedAt: &earlier}
		require.False(t, ShouldRecoverStart(bookSub, &later, now), "later provider start must not overwrite earlier book start")
		require.False(t, ShouldRecoverStart(bookSub, &future, now), "future provider start must not overwrite book start")
		require.False(t, ShouldRecoverStart(bookSub, &earlier, now), "identical start is a no-op")

		bookLaterSub := &models.Subscription{StartedAt: &later}
		require.True(t, ShouldRecoverStart(bookLaterSub, &earlier, now), "earlier provider start still pulls book start earlier")

		endedBookSub := &models.Subscription{StartedAt: &earlier, EndedAt: &endedAt}
		require.False(t, ShouldRecoverStart(endedBookSub, &later, now), "start after ended_at never overwrites ended book row")
	})

	t.Run("provider-settled start preserves min semantics", func(t *testing.T) {
		settled := &models.Subscription{StartedAt: &earlier, ProviderReadAt: &readAt}
		require.False(t, ShouldRecoverStart(settled, &later, now), "settled provider start must not move later")
		require.False(t, ShouldRecoverStart(settled, &future, now), "settled provider start must not move to future")
		require.False(t, ShouldRecoverStart(settled, &earlier, now))

		settledLater := &models.Subscription{StartedAt: &later, ProviderReadAt: &readAt}
		require.True(t, ShouldRecoverStart(settledLater, &earlier, now), "settled start still moves earlier when earlier evidence arrives")
	})
}

func TestPSPFreshnessStaysProviderEvidenceOnly(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	staleSince := now.Add(-48 * time.Hour)
	notConfigured := string(PSPNotConfigured)

	f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
		Rail:       "nmi",
		StaleSince: &staleSince,
		Failure:    &notConfigured,
		HasData:    true,
	}, now)
	require.False(t, f.Current)
	require.Equal(t, billing.KnownThroughNone, f.Source)
	require.Nil(t, f.KnownThrough)
	require.Equal(t, billing.PSPNotConfigured, f.Cause)
}
