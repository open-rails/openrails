package reconcile

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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

func TestPSPFailureDetailAndStaleIncidentMessaging(t *testing.T) {
	now := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)
	pspID := uuid.New()
	row := gen.ListPSPFreshnessRow{
		PspID:      pspID,
		Key:        "ccbill",
		Rail:       "ccbill",
		StaleSince: &now,
	}

	require.Empty(t, pspFailureDetail(nil))
	require.Empty(t, pspFailureDetail(ErrPSPNotArmed))
	require.Empty(t, pspFailureDetail(ErrProviderUnread))

	detail := pspFailureDetail(errors.New("ccbill datalink authentication failed:\n\tError: IP address 203.0.113.5 is not allowed"))
	require.Equal(t, "ccbill datalink authentication failed: Error: IP address 203.0.113.5 is not allowed", detail)

	longDetail := pspFailureDetail(errors.New(strings.Repeat("x", 300)))
	require.Len(t, []rune(longDetail), maxPSPFailureDetailRunes)
	require.True(t, strings.HasSuffix(longDetail, "..."))

	credAction := pspStaleAction(row, billing.PSPFreshness{Cause: billing.PSPCredentialsRefused}, detail)
	require.Contains(t, credAction, "Error: IP address 203.0.113.5 is not allowed")
	require.Contains(t, credAction, "Settings › Payment providers")
	require.Contains(t, credAction, "allowlisted outbound IPs")

	unreachAction := pspStaleAction(row, billing.PSPFreshness{Cause: billing.PSPUnreachable}, "Error: DataLink scheduled maintenance")
	require.Contains(t, unreachAction, "Error: DataLink scheduled maintenance")
	require.Contains(t, unreachAction, "Catch-up is automatic")

	event := pspStaleEvent(row, billing.PSPFreshness{Cause: billing.PSPCredentialsRefused, Severity: billing.PSPSeverityCritical})
	evBytes, err := pspStaleIncidentEvidence(event, detail)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(evBytes, &decoded))
	require.Equal(t, detail, decoded["error"])
	require.Equal(t, "credentials_refused", decoded["cause"])
	require.Equal(t, "critical", decoded["severity"])

	plainBytes, err := pspStaleIncidentEvidence(event, "")
	require.NoError(t, err)
	var plainDecoded map[string]any
	require.NoError(t, json.Unmarshal(plainBytes, &plainDecoded))
	_, hasErr := plainDecoded["error"]
	require.False(t, hasErr)
}
