package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestRedactPSPWebhookSecretValues(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	exp := now.Add(24 * time.Hour)
	orig := billing.PSP{
		Key:  "ccbill-main",
		Rail: billing.RailCCBill,
		WebhookSecretRing: &billing.SecretRing{
			Current: &billing.SecretEntry{
				ID:        "sec_cur",
				Value:     "secret-current-token-value-1234567890",
				Hint:      "…7890",
				CreatedAt: now,
			},
			Retiring: []billing.SecretEntry{
				{
					ID:        "sec_prev",
					Value:     "secret-retiring-token-value-0987654321",
					Hint:      "…4321",
					CreatedAt: now.Add(-time.Hour),
					ExpiresAt: &exp,
				},
			},
		},
	}

	redacted := redactPSPWebhookSecretValues(orig)
	require.NotNil(t, redacted.WebhookSecretRing)
	require.NotNil(t, redacted.WebhookSecretRing.Current)
	require.Equal(t, "sec_cur", redacted.WebhookSecretRing.Current.ID)
	require.Equal(t, "…7890", redacted.WebhookSecretRing.Current.Hint)
	require.Empty(t, redacted.WebhookSecretRing.Current.Value)
	require.Len(t, redacted.WebhookSecretRing.Retiring, 1)
	require.Equal(t, "sec_prev", redacted.WebhookSecretRing.Retiring[0].ID)
	require.Equal(t, "…4321", redacted.WebhookSecretRing.Retiring[0].Hint)
	require.Empty(t, redacted.WebhookSecretRing.Retiring[0].Value)

	// Must not mutate the input PSP's ring or retiring slice.
	require.Equal(t, "secret-current-token-value-1234567890", orig.WebhookSecretRing.Current.Value)
	require.Equal(t, "secret-retiring-token-value-0987654321", orig.WebhookSecretRing.Retiring[0].Value)

	// Nil ring passes through untouched.
	noRing := billing.PSP{Key: "solana-main", Rail: billing.RailSolana}
	require.Nil(t, redactPSPWebhookSecretValues(noRing).WebhookSecretRing)
}

type fakeHistoryRail struct {
	rails.StaticRail
}

func (fakeHistoryRail) StepHistory(context.Context, reconcile.HistoryStepRequest) (time.Duration, error) {
	return 0, nil
}

func TestReadableSupportsHistoryProvider(t *testing.T) {
	reg := rails.NewRegistry(
		fakeHistoryRail{StaticRail: rails.StaticRailFor(models.RailCCBill)},
		rails.StaticRailFor(models.RailSolana),
	)

	require.True(t, readable(reg, billing.RailCCBill))
	require.False(t, transactionsReadable(reg, billing.RailCCBill))
	require.False(t, readable(reg, billing.RailSolana))
}

func TestProviderCatchUpETA(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nextAt := now.Add(5 * time.Minute)

	// CCBill: 380 of 418 live subscriptions read in the last hour -> ~6 min left.
	ccbill := providerCatchUp(gen.LiveProviderReadProgressRow{
		Done:         380,
		Waiting:      38,
		DoneRecently: 380,
		Queued:       38,
	}, &nextAt, now)
	require.Equal(t, int64(380), ccbill.Read)
	require.Equal(t, int64(418), ccbill.Total)
	require.Equal(t, int64(38), ccbill.Queued)
	require.NotNil(t, ccbill.NextAt)
	require.True(t, ccbill.NextAt.Equal(nextAt))
	require.NotNil(t, ccbill.FinishesAt)
	require.True(t, ccbill.FinishesAt.Equal(now.Add(6*time.Minute)))

	// Mobius: 750 of 3,100 live subscriptions read in the last hour -> ~3 h 8 min left.
	mobius := providerCatchUp(gen.LiveProviderReadProgressRow{
		Done:         750,
		Waiting:      2350,
		DoneRecently: 750,
		Queued:       2350,
	}, nil, now)
	require.Equal(t, int64(750), mobius.Read)
	require.Equal(t, int64(3100), mobius.Total)
	require.Equal(t, int64(2350), mobius.Queued)
	require.NotNil(t, mobius.FinishesAt)
	require.True(t, mobius.FinishesAt.Equal(now.Add(3*time.Hour+8*time.Minute)))

	// Caught up: waiting == 0 clears FinishesAt.
	caughtUp := providerCatchUp(gen.LiveProviderReadProgressRow{
		Done:         418,
		Waiting:      0,
		DoneRecently: 38,
		Queued:       0,
	}, nil, now)
	require.Equal(t, int64(418), caughtUp.Read)
	require.Equal(t, int64(418), caughtUp.Total)
	require.Nil(t, caughtUp.FinishesAt)

	// Stalled: waiting > 0 with DoneRecently == 0 clears FinishesAt.
	stalled := providerCatchUp(gen.LiveProviderReadProgressRow{
		Done:         100,
		Waiting:      50,
		DoneRecently: 0,
		Queued:       50,
	}, nil, now)
	require.Equal(t, int64(150), stalled.Total)
	require.Nil(t, stalled.FinishesAt)
}
