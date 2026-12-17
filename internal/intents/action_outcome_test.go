package intents

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func TestParseActionOutcomeClassifiesProjection(t *testing.T) {
	t.Parallel()

	t.Run("pending empty evidence", func(t *testing.T) {
		out, err := ParseActionOutcome(gen.BillingAction{IntentType: payments.TypeCardSale})
		require.NoError(t, err)
		require.Equal(t, ActionOutcomePending, out.Kind)
		require.False(t, out.HasAnyRefusal())
		require.False(t, out.HasSubmittedAt)
	})

	t.Run("declined projection", func(t *testing.T) {
		raw, err := json.Marshal(map[string]any{
			"submitted_at":  "2026-12-16T10:00:00Z",
			"declined":      true,
			"response_code": 200,
		})
		require.NoError(t, err)
		out, err := ParseActionOutcome(gen.BillingAction{
			IntentType:     payments.TypeCardSale,
			ResultEvidence: raw,
		})
		require.NoError(t, err)
		require.Equal(t, ActionOutcomeDeclined, out.Kind)
		require.True(t, out.HasAnyRefusal())
		require.True(t, out.HasSubmittedAt)
		require.Equal(t, 200, out.ResponseCode)
	})

	t.Run("not_executed projection", func(t *testing.T) {
		raw, err := json.Marshal(map[string]any{
			"not_executed":      true,
			"not_executed_code": "instrument_changed",
		})
		require.NoError(t, err)
		out, err := ParseActionOutcome(gen.BillingAction{
			IntentType:     payments.TypeCardSale,
			ResultEvidence: raw,
		})
		require.NoError(t, err)
		require.Equal(t, ActionOutcomeNotExecuted, out.Kind)
		require.Equal(t, "instrument_changed", out.NotExecutedCode)
	})
}

func TestValidateCollectionCompletionRejectsUnprovenFencedNonexecution(t *testing.T) {
	t.Parallel()

	current := gen.BillingAction{
		ID:         uuid.New(),
		MerchantID: uuid.New(),
		Rail:       "nmi",
		IntentType: TypeInvoiceCollection,
	}
	parsed := ActionOutcome{
		Kind:           ActionOutcomePending,
		HasSubmittedAt: true,
		SubmittedAt:    "2026-12-16T10:00:00Z",
	}
	err := ValidateCollectionCompletion(current, parsed, Outcome{
		Class:    OutcomeTerminal,
		Reason:   "not executed",
		Evidence: map[string]any{"not_executed": true},
	}, false)
	require.ErrorIs(t, err, errCollectionNonexecutionUnproven)
}

func TestValidateCollectionCompletionRejectsSucceededWithoutReceipt(t *testing.T) {
	t.Parallel()

	current := gen.BillingAction{
		ID:         uuid.New(),
		MerchantID: uuid.New(),
		Rail:       "stripe",
		IntentType: subscriptions.TypeSubscriptionCollection,
	}
	err := ValidateCollectionCompletion(current, ActionOutcome{}, Outcome{
		Class: OutcomeSucceeded,
	}, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "qualified receipt custody")
}

func TestCompareTerminalReplayEvidenceIgnoresOperatorResolution(t *testing.T) {
	t.Parallel()

	existing := map[string]json.RawMessage{
		"transaction_id":      json.RawMessage(`"tx_123"`),
		"verified_existing":   json.RawMessage(`true`),
		"operator_resolution": json.RawMessage(`{"actor":"admin-1"}`),
	}
	evidence := map[string]any{
		"transaction_id":      "tx_123",
		"verified_existing":   true,
		"operator_resolution": map[string]any{"actor": "admin-2"},
	}
	require.NoError(t, compareTerminalReplayEvidence(evidence, existing))

	evidence["transaction_id"] = "tx_999"
	require.Error(t, compareTerminalReplayEvidence(evidence, existing))
}
