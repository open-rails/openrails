package reconcile

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestBatchProviderSettled(t *testing.T) {
	subA := uuid.New()
	subB := uuid.New()
	goneSub := uuid.New()
	resolvedSub := uuid.New()
	localOnlySub := uuid.New()
	malformedSub := uuid.New()

	subs := []*models.Subscription{{ID: subA}, {ID: subB}}

	t.Run("deleted-only rows do not count as provider answers", func(t *testing.T) {
		settled := map[uuid.UUID]bool{goneSub: true}
		require.Zero(t, batchProviderSettled(subs, settled, nil, nil))
	})

	t.Run("counts settled provider subscriptions and valid provider-queried charges", func(t *testing.T) {
		settled := map[uuid.UUID]bool{goneSub: true, subA: true}
		charges := map[uuid.UUID]string{resolvedSub: "txn_12345"}
		require.Equal(t, 1, batchProviderSettled(subs, settled, nil, nil))
		require.Equal(t, 2, batchProviderSettled(subs, settled, []uuid.UUID{resolvedSub}, charges))
	})

	t.Run("local-only empty or malformed charge resolutions do not count as provider answers", func(t *testing.T) {
		charges := map[uuid.UUID]string{
			localOnlySub: "   ",
			malformedSub: "txn_1,txn_2",
		}
		require.Zero(t, batchProviderSettled(nil, map[uuid.UUID]bool{}, []uuid.UUID{localOnlySub, malformedSub, uuid.New()}, charges))
	})

	t.Run("zero when every subscription failed", func(t *testing.T) {
		require.Zero(t, batchProviderSettled(subs, map[uuid.UUID]bool{}, nil, nil))
	})
}

func TestPSPFreshnessOfTransitionsAfterFailureCleared(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	staleSince := now.Add(-2 * time.Hour)
	notConfigured := string(PSPNotConfigured)

	before := PSPFreshnessOf(gen.ListPSPFreshnessRow{
		Rail:         "nmi",
		StaleSince:   &staleSince,
		FailingSince: &staleSince,
		FailedAt:     &staleSince,
		Failure:      &notConfigured,
		HasData:      true,
	}, now)
	require.False(t, before.Current)
	require.Equal(t, billing.PSPNotConfigured, before.Cause)
	require.Nil(t, before.KnownThrough)

	after := PSPFreshnessOf(gen.ListPSPFreshnessRow{
		Rail:       "nmi",
		StaleSince: &staleSince,
		HasData:    true,
	}, now)
	require.False(t, after.Current)
	require.Equal(t, billing.PSPCatchingUp, after.Cause)
	require.Nil(t, after.KnownThrough)
	require.Nil(t, after.LastReadAt)
}

func TestPSPFreshnessOfDetectsQuietPSPAfter24Hours(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	older := now.Add(-25 * time.Hour)
	exact24h := now.Add(-24 * time.Hour)
	recent := now.Add(-2 * time.Hour)
	superseded := now.Add(-72 * time.Hour)

	t.Run("active PSP with live subscriptions and >24h since last read surfaces non-blanking warning", func(t *testing.T) {
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "nmi",
			ReadAt:            &older,
			LiveSubscriptions: true,
			HasData:           true,
		}, now)
		require.True(t, f.Current, "advisory warning must keep Current=true to avoid split-brain with stale_since and false metric blanking")
		require.Nil(t, f.StaleSince, "no persisted stale episode was opened")
		require.NotNil(t, f.KnownThrough)
		require.True(t, f.KnownThrough.Equal(older))
		require.Equal(t, billing.KnownThroughRead, f.Source)
		require.Equal(t, billing.PSPNoRecentUpdates, f.Cause)
		require.Equal(t, billing.PSPSeverityWarning, f.Severity)
	})

	t.Run("active PSP with live subscriptions and >24h since last webhook surfaces non-blanking warning", func(t *testing.T) {
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "stripe",
			LastWebhookAt:     &older,
			LiveSubscriptions: true,
			HasData:           true,
		}, now)
		require.True(t, f.Current)
		require.Nil(t, f.StaleSince)
		require.NotNil(t, f.KnownThrough)
		require.True(t, f.KnownThrough.Equal(older))
		require.Equal(t, billing.KnownThroughWebhook, f.Source)
		require.Equal(t, billing.PSPNoRecentUpdates, f.Cause)
		require.Equal(t, billing.PSPSeverityWarning, f.Severity)
	})

	t.Run("active PSP with live subscriptions and >24h since last pull surfaces non-blanking warning", func(t *testing.T) {
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "ccbill",
			LastPullAt:        &older,
			LiveSubscriptions: true,
			HasData:           true,
		}, now)
		require.True(t, f.Current)
		require.Nil(t, f.StaleSince)
		require.NotNil(t, f.KnownThrough)
		require.True(t, f.KnownThrough.Equal(older))
		require.Equal(t, billing.KnownThroughRead, f.Source)
		require.Equal(t, billing.PSPNoRecentUpdates, f.Cause)
		require.Equal(t, billing.PSPSeverityWarning, f.Severity)
	})

	t.Run("webhooks_silent takes precedence over no_recent_updates when webhooks are explicitly flagged silent", func(t *testing.T) {
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "stripe",
			ReadAt:            &older,
			LiveSubscriptions: true,
			WebhooksSilent:    true,
			HasData:           true,
		}, now)
		require.True(t, f.Current)
		require.Equal(t, billing.PSPWebhooksSilent, f.Cause)
		require.Equal(t, billing.PSPSeverityWarning, f.Severity)
	})

	t.Run("recent webhook keeps PSP current even when read_at is >24h old", func(t *testing.T) {
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "stripe",
			ReadAt:            &older,
			LastWebhookAt:     &recent,
			LiveSubscriptions: true,
			HasData:           true,
		}, now)
		require.True(t, f.Current)
		require.Equal(t, billing.KnownThroughNow, f.Source)
		require.Empty(t, f.Cause)
	})

	t.Run("exactly 24h stays current (strictly >24h)", func(t *testing.T) {
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "nmi",
			ReadAt:            &exact24h,
			LiveSubscriptions: true,
			HasData:           true,
		}, now)
		require.True(t, f.Current)
		require.Empty(t, f.Cause)
	})

	t.Run("brand-new PSP with no timestamps yet stays current without fabricating KnownThrough", func(t *testing.T) {
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "nmi",
			LiveSubscriptions: true,
			HasData:           true,
		}, now)
		require.True(t, f.Current)
		require.Nil(t, f.KnownThrough)
		require.Equal(t, billing.KnownThroughNone, f.Source)
		require.Empty(t, f.Cause)
	})

	t.Run("failing PSP without stale_since is not marked current", func(t *testing.T) {
		unreach := string(PSPUnreachable)
		f := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:         "ccbill",
			ReadAt:       &recent,
			FailingSince: &recent,
			Failure:      &unreach,
			HasData:      true,
		}, now)
		require.False(t, f.Current)
		require.Equal(t, billing.PSPUnreachable, f.Cause)
		require.NotNil(t, f.KnownThrough)
		require.True(t, f.KnownThrough.Equal(recent))
	})

	t.Run("PSP without live subscriptions or superseded stays current", func(t *testing.T) {
		noLive := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "nmi",
			ReadAt:            &older,
			LiveSubscriptions: false,
			HasData:           true,
		}, now)
		require.True(t, noLive.Current)

		sup := PSPFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "nmi",
			ReadAt:            &older,
			LiveSubscriptions: true,
			SupersededAt:      &superseded,
			HasData:           true,
		}, now)
		require.True(t, sup.Current)
	})

	t.Run("unread awaiting_read imports keep PSP catching_up instead of falsely current", func(t *testing.T) {
		withPull := pspFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "ccbill",
			LastPullAt:        &recent,
			LiveSubscriptions: true,
			HasData:           true,
		}, 18208, now)
		require.False(t, withPull.Current)
		require.Equal(t, billing.PSPCatchingUp, withPull.Cause)
		require.Equal(t, billing.PSPSeverityInfo, withPull.Severity)
		require.NotNil(t, withPull.KnownThrough)
		require.True(t, withPull.KnownThrough.Equal(recent))
		require.Equal(t, billing.KnownThroughRead, withPull.Source)

		withoutEvidence := pspFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "ccbill",
			LiveSubscriptions: true,
			HasData:           true,
		}, 42, now)
		require.False(t, withoutEvidence.Current)
		require.Equal(t, billing.PSPCatchingUp, withoutEvidence.Cause)
		require.Equal(t, billing.PSPSeverityInfo, withoutEvidence.Severity)
		require.Nil(t, withoutEvidence.KnownThrough)
		require.Equal(t, billing.KnownThroughNone, withoutEvidence.Source)

		// Once awaiting_read drains to 0, freshness returns to current.
		caughtUp := pspFreshnessOf(gen.ListPSPFreshnessRow{
			Rail:              "ccbill",
			LastPullAt:        &recent,
			LiveSubscriptions: true,
			HasData:           true,
		}, 0, now)
		require.True(t, caughtUp.Current)
		require.Empty(t, caughtUp.Cause)
		require.Equal(t, billing.KnownThroughNow, caughtUp.Source)
	})
}
