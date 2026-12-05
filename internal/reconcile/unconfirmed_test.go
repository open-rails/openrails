package reconcile

import (
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A rule a provider's traits need its fetcher for, missing, holds what it
// would have confirmed: no evidence, no action.
func TestUnconfirmedProviderFactsAreHeld(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	caps := Capabilities{Transactions: true, Refunds: true}

	t.Run("a roster absence the fetcher cannot re-read ends nothing", func(t *testing.T) {
		absent := Finding{Provider: ProviderNMI, Type: FindingLocalActiveRemoteDead, SubjectKey: uuid.NewString(),
			RemoteEvidence: map[string]any{"absent_from_recurring_report": true, "rail_subscription_id": "s1"}}
		other := Finding{Provider: ProviderNMI, Type: FindingChargeMissingLocal, SubjectKey: "t1"}
		out := confirmRosterAbsences(t.Context(), slog.New(slog.DiscardHandler), ProviderNMI, stubFetcher{name: "nmi"}, []Finding{absent, other})
		require.Len(t, out, 1)
		require.Equal(t, other.SubjectKey, out[0].SubjectKey)
	})

	t.Run("an nmi refund without the rail's rule is reviewed, never recorded", func(t *testing.T) {
		original := LocalPayment{ID: uuid.New(), CustomerID: uuid.New(), Rail: "nmi", TransactionID: "100", AmountCents: 1000, AmountNative: 10_000_000, Currency: "USD", OccurredAt: now.Add(-48 * time.Hour)}
		refund := RemoteTransaction{TransactionID: "101", Type: TransactionTypeRefund, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: now.Add(-time.Hour),
			Raw: json.RawMessage(`{"charge":"100"}`)}
		snap := &RemoteSnapshot{Provider: ProviderNMI, Transactions: []RemoteTransaction{refund}, Capabilities: caps}
		findings := diffProvider(ProviderNMI, snap, &LocalState{}, []LocalPayment{original}, now, diffOptions{})
		require.Len(t, findings, 1)
		require.Equal(t, FindingRefundUnrecorded, findings[0].Type)
		require.Equal(t, FindingStatusRequiresReview, findings[0].Status)
		require.Nil(t, findings[0].Apply)
	})

	t.Run("a stripe charge whose payment intent is unresolved is reviewed", func(t *testing.T) {
		recorded := LocalPayment{ID: uuid.New(), CustomerID: uuid.New(), Rail: "stripe", TransactionID: "pi_1", AmountCents: 1000, AmountNative: 10_000_000, Currency: "USD", OccurredAt: now.Add(-time.Hour)}
		sale := RemoteTransaction{TransactionID: "ch_1", Type: TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: now.Add(-time.Hour),
			Raw: json.RawMessage(`{"payment_intent":"pi_1"}`)}
		snap := &RemoteSnapshot{Provider: ProviderStripe, Transactions: []RemoteTransaction{sale}, Capabilities: caps}
		findings := diffProvider(ProviderStripe, snap, &LocalState{}, []LocalPayment{recorded}, now, diffOptions{Materialize: true})
		require.Len(t, findings, 1)
		require.Equal(t, FindingChargeMissingLocal, findings[0].Type)
		require.Equal(t, FindingStatusRequiresReview, findings[0].Status)
		require.Nil(t, findings[0].Apply)
	})
}
