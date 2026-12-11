package reconcile

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

func TestPSPFreshnessLastReadAtAndCatchUp(t *testing.T) {
	now := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
	staleSince := now.Add(-6 * time.Hour)
	readAt := now.Add(-3 * time.Hour)
	pullAt := now.Add(-1 * time.Hour)
	caughtUpAt := now.Add(-30 * time.Minute)

	t.Run("uses LastPullAt when ReadAt is nil during catch-up", func(t *testing.T) {
		f := pspFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "ccbill",
			StaleSince:        &staleSince,
			LastPullAt:        &pullAt,
			LiveSubscriptions: true,
			HasData:           true,
		}, 23, now)

		require.False(t, f.Current)
		require.Equal(t, billing.PSPCatchingUp, f.Cause)
		require.NotNil(t, f.LastReadAt)
		require.True(t, f.LastReadAt.Equal(pullAt))
		require.NotNil(t, f.KnownThrough)
		require.True(t, f.KnownThrough.Equal(pullAt))
		require.Equal(t, billing.KnownThroughRead, f.Source)
	})

	t.Run("picks latest timestamp across ReadAt, LastPullAt, and CaughtUpAt", func(t *testing.T) {
		f := pspFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "nmi",
			ReadAt:            &readAt,
			LastPullAt:        &pullAt,
			CaughtUpAt:        &caughtUpAt,
			LiveSubscriptions: true,
			HasData:           true,
		}, 0, now)

		require.True(t, f.Current)
		require.NotNil(t, f.LastReadAt)
		require.True(t, f.LastReadAt.Equal(caughtUpAt))
	})

	t.Run("keeps KnownThrough and LastReadAt nil when no read timestamp exists yet", func(t *testing.T) {
		f := pspFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "ccbill",
			StaleSince:        &staleSince,
			LiveSubscriptions: true,
			HasData:           true,
		}, 23, now)

		require.False(t, f.Current)
		require.Equal(t, billing.PSPCatchingUp, f.Cause)
		require.Equal(t, billing.PSPSeverityInfo, f.Severity)
		require.Nil(t, f.LastReadAt)
		require.Nil(t, f.KnownThrough)
		require.Equal(t, billing.KnownThroughNone, f.Source)
	})
}
