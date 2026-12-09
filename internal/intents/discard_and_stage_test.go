package intents

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

func TestDiscardableSemantics(t *testing.T) {
	sent := int32(1)
	pending := gen.BillingAction{
		ID:         uuid.New(),
		IntentType: TypeProviderCancel,
		Rail:       "nmi",
		Status:     StatusPending,
	}
	require.True(t, Discardable(pending))
	require.True(t, OperationTerminal(StatusDiscarded))

	retryable := pending
	retryable.Status = StatusFailedRetryable
	require.True(t, Discardable(retryable))

	// Any admitted/submitted attempt refuses discard.
	withSent := pending
	withSent.SentAttempt = &sent
	require.False(t, Discardable(withSent))

	retryableWithSent := retryable
	retryableWithSent.SentAttempt = &sent
	require.False(t, Discardable(retryableWithSent))

	// In-flight, unknown, or already terminal actions are never discardable.
	for _, st := range []string{StatusInFlight, StatusUnknownNeedsVerify, StatusSucceeded, StatusFailedTerminal, StatusSuperseded, StatusDiscarded, StatusExpired} {
		row := pending
		row.Status = st
		require.False(t, Discardable(row), "status %s must not be discardable", st)
	}

	// Actions past a write-ahead submission fence are never discardable.
	for _, key := range []string{"submitted_at", "sale_submitted", "initial_submitted", "refund_sent_at"} {
		row := pending
		row.ResultEvidence, _ = json.Marshal(map[string]any{key: "2026-12-05T00:00:00Z"})
		require.False(t, Discardable(row), "fence %s must refuse discard", key)
	}

	// Interactive checkout direct charge types are refused; unsubmitted staged
	// charges (subscription_collection, invoice_collection, manual_rebill) ARE
	// discardable while held (no active payment_collections lock).
	for _, typ := range []string{"card_sale", "initial_membership"} {
		row := pending
		row.IntentType = typ
		require.False(t, Discardable(row), "interactive charge type %s must not be discardable", typ)
	}
	invID := uuid.New()
	for _, typ := range []string{"subscription_collection", TypeInvoiceCollection, "manual_rebill"} {
		row := pending
		row.IntentType = typ
		row.InvoiceID = &invID
		require.True(t, Discardable(row), "unsubmitted staged charge %s must be discardable", typ)
	}

	// Signed solana_pull (result_evidence.transaction_id) is neither cancelable nor discardable.
	signedPull := gen.BillingAction{
		ID:         uuid.New(),
		IntentType: "solana_pull",
		Rail:       "solana",
		Status:     StatusPending,
	}
	require.True(t, Cancelable(signedPull))
	require.True(t, Discardable(signedPull))
	signedPull.ResultEvidence, _ = json.Marshal(map[string]any{"transaction_id": "5sigSignedSolanaPull"})
	require.False(t, Cancelable(signedPull), "signed solana_pull must not be cancelable")
	require.False(t, Discardable(signedPull), "signed solana_pull must not be discardable")
}
