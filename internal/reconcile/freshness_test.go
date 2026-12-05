package reconcile

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

func TestPSPFreshnessOfBookAsOf(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	staleSince := now.Add(-48 * time.Hour)
	bookAsOf := now.Add(-24 * time.Hour)
	readAt := now.Add(-72 * time.Hour)
	webhookAt := now.Add(-36 * time.Hour)
	notConfigured := string(PSPNotConfigured)

	t.Run("book_as_of supplies known_through when no provider evidence exists", func(t *testing.T) {
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:       "nmi",
			StaleSince: &staleSince,
			Failure:    &notConfigured,
			HasData:    true,
			BookAsOf:   &bookAsOf,
		}, now)
		require.False(t, f.Current)
		require.Equal(t, billing.KnownThroughBook, f.Source)
		require.NotNil(t, f.KnownThrough)
		require.True(t, f.KnownThrough.Equal(bookAsOf))
	})

	t.Run("provider read overrides book_as_of even when older", func(t *testing.T) {
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:       "nmi",
			StaleSince: &staleSince,
			Failure:    &notConfigured,
			HasData:    true,
			ReadAt:     &readAt,
			BookAsOf:   &bookAsOf,
		}, now)
		require.Equal(t, billing.KnownThroughRead, f.Source)
		require.NotNil(t, f.KnownThrough)
		require.True(t, f.KnownThrough.Equal(readAt))
	})

	t.Run("provider webhook overrides book_as_of", func(t *testing.T) {
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:          "nmi",
			StaleSince:    &staleSince,
			Failure:       &notConfigured,
			HasData:       true,
			LastWebhookAt: &webhookAt,
			BookAsOf:      &bookAsOf,
		}, now)
		require.Equal(t, billing.KnownThroughWebhook, f.Source)
		require.NotNil(t, f.KnownThrough)
		require.True(t, f.KnownThrough.Equal(webhookAt))
	})

	t.Run("nil book_as_of stays KnownThroughNone when unread", func(t *testing.T) {
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:       "nmi",
			StaleSince: &staleSince,
			Failure:    &notConfigured,
			HasData:    true,
		}, now)
		require.Equal(t, billing.KnownThroughNone, f.Source)
		require.Nil(t, f.KnownThrough)
	})

	t.Run("current PSP ignores book_as_of", func(t *testing.T) {
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:     "nmi",
			HasData:  true,
			BookAsOf: &bookAsOf,
		}, now)
		require.True(t, f.Current)
		require.Equal(t, billing.KnownThroughNow, f.Source)
		require.NotNil(t, f.KnownThrough)
		require.True(t, f.KnownThrough.Equal(now))
	})
}
