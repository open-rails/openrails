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
