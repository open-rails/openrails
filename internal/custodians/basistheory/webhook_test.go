package basistheory

import (
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	btint "github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/rails"
)

func TestApplyWebhookRejectsStaleDeliveryAsReplay(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(now)
	cust := New(Deps{})
	d := &webhooks.WebhookDispatcher{
		Clock: clk,
		Log:   slog.Default(),
	}

	staleAt := now.Add(-webhooks.WebhookEventRetention - time.Minute)
	payload, err := json.Marshal(btint.Event{
		ID:          "evt_stale_replay",
		Type:        btint.EventTokenDeleted,
		DeliveredAt: &staleAt,
		Data:        json.RawMessage(`{"token":{"id":"tok_123"}}`),
	})
	require.NoError(t, err)

	sigValid := true
	err = cust.applyWebhook(t.Context(), d, rails.WebhookDispatchMessage{
		SignatureValid: &sigValid,
		Payload:        payload,
	})
	require.Error(t, err)
	require.True(t, webhooks.IsWebhookErrorNonRetryable(err), "stale replay must be non-retryable")
	require.Contains(t, err.Error(), "refused as a replay")
}
