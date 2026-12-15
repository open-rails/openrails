//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestDisputeSyncStatus(t *testing.T) {
	t.Run("OR-J46-S303/dirty-dispute-re-pulls-from-psp-and-transitions-to-verified", func(t *testing.T) {
		iw, sub := pulledChargeback(t)

		initial, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), iw.alpha, "ListDisputes", billing.DisputeListParams{})
		require.NoError(t, err)
		require.Len(t, initial.Items, 1)
		dispute := initial.Items[0]
		require.Equal(t, "dp_pulled", dispute.ProviderRef)
		require.Equal(t, billing.DisputeChargeback, dispute.Kind)
		require.Equal(t, billing.DisputeOpen, dispute.Status)
		require.Equal(t, billing.SyncStatusVerified, dispute.SyncStatus)
		require.NotNil(t, dispute.ReversalPaymentID, "the full pull booked the withdrawal")

		// Advance past the dispute's creation window so the next refresh does
		// not see it via /v1/disputes?created[gte]=... and must verify it via
		// the dirty-dispute index + GET /v1/disputes/{id}.
		iw.clock.Advance(10 * 24 * time.Hour)

		// Simulate a missed charge.dispute.closed (won) webhook at Stripe and
		// flag the local dispute dirty (unverified).
		iw.stripe.Dispute("dp_pulled", sub, "won", "chargeback", "fraudulent")
		_, err = iw.pool.Exec(t.Context(),
			"UPDATE "+pgx.Identifier{iw.schema, "disputes"}.Sanitize()+
				" SET sync_status = 'unverified' WHERE merchant_id = $1 AND id = $2",
			iw.alpha.MerchantID().UUID(), dispute.ID.UUID())
		require.NoError(t, err)

		// Also seed a dirty dispute whose provider_ref does not exist at Stripe
		// (404 resource_missing) so it transitions unverified -> unconfirmed.
		var missingID billing.DisputeID
		require.NoError(t, iw.pool.QueryRow(t.Context(),
			"INSERT INTO "+pgx.Identifier{iw.schema, "disputes"}.Sanitize()+
				" (merchant_id, psp_id, rail, provider_ref, kind, network, reason, status, disputed_at, chargeback_at, observed_via, sync_status)"+
				" VALUES ($1, $2, 'stripe', 'dp_missing_at_psp', 'chargeback', 'visa', 'fraud', 'open', $3, $3, 'pull', 'unverified') RETURNING id",
			iw.alpha.MerchantID().UUID(), dispute.PSPID.UUID(), iw.clock.Now().Add(-5*24*time.Hour)).Scan(&missingID))

		before, err := invoke[*billing.Dispute](t.Context(), iw.alpha, "GetDispute", dispute.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusUnverified, before.SyncStatus)
		require.Equal(t, billing.DisputeOpen, before.Status)

		// Run a provider refresh pull; dirty disputes re-pull from Stripe.
		iw.manual(t, "stripe")

		after, err := invoke[*billing.Dispute](t.Context(), iw.alpha, "GetDispute", dispute.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusVerified, after.SyncStatus, "dirty dispute transitions unverified -> verified after PSP re-pull")
		require.Equal(t, billing.DisputeWon, after.Status, "re-pull restores ground-truth won status from Stripe")
		require.NotNil(t, after.ClosedAt, "won dispute records closed_at")
		require.NotNil(t, after.RecoveryPaymentID, "the targeted read booked the issuer credit")
		credit, err := iw.alpha.Payments().Get(t.Context(), *after.RecoveryPaymentID)
		require.NoError(t, err)
		require.Equal(t, after.PaymentID, credit.RefundedPaymentID)
		require.Equal(t, dispute.ReversalPaymentID, credit.ChargebackPaymentID)
		require.Equal(t, decUSD(9_990_000), credit.Amount)

		missingAfter, err := invoke[*billing.Dispute](t.Context(), iw.alpha, "GetDispute", missingID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusUnconfirmed, missingAfter.SyncStatus, "dispute missing at Stripe transitions unverified -> unconfirmed")
	})
}
