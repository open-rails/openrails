package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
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
