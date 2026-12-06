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
	readAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("nil inputs never recover", func(t *testing.T) {
		require.False(t, ShouldRecoverStart(nil, &earlier))
		require.False(t, ShouldRecoverStart(&models.Subscription{}, nil))
	})

	t.Run("missing start always recovers", func(t *testing.T) {
		require.True(t, ShouldRecoverStart(&models.Subscription{}, &later))
		require.True(t, ShouldRecoverStart(&models.Subscription{ProviderReadAt: &readAt}, &later))
	})

	t.Run("unread book start is authoritatively overwritten by provider even when provider is later", func(t *testing.T) {
		bookSub := &models.Subscription{StartedAt: &earlier}
		require.True(t, ShouldRecoverStart(bookSub, &later), "provider start must beat earlier book start before provider_read_at is stamped")
		require.False(t, ShouldRecoverStart(bookSub, &earlier), "identical start is a no-op")

		bookLaterSub := &models.Subscription{StartedAt: &later}
		require.True(t, ShouldRecoverStart(bookLaterSub, &earlier), "provider start earlier than book start also overwrites")
	})

	t.Run("provider-settled start preserves min semantics", func(t *testing.T) {
		settled := &models.Subscription{StartedAt: &earlier, ProviderReadAt: &readAt}
		require.False(t, ShouldRecoverStart(settled, &later), "settled provider start must not move later")
		require.False(t, ShouldRecoverStart(settled, &earlier))

		settledLater := &models.Subscription{StartedAt: &later, ProviderReadAt: &readAt}
		require.True(t, ShouldRecoverStart(settledLater, &earlier), "settled start still moves earlier when earlier evidence arrives")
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
