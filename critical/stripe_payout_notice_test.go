//go:build integration

package critical_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/stripemock"
)

// TestStripePayoutNotice is a Stripe payout notice: payouts and fees are the
// merchant's accounting, so the notice reads nothing and the schema keeps no
// payout or fee state.
func TestStripePayoutNotice(t *testing.T) {
	t.Run("OR-J40-S66/a-payout-notice-needs-no-read-and-the-schema-keeps-no-payouts-or-fees", func(t *testing.T) {
		m := newDisputedMembership(t)
		w := m.a.world
		m.notice(t, "evt_payout_ignored", "payout.paid", stripemock.Object{"id": "po_ignored", "object": "payout", "status": "paid"})
		require.False(t, runPass(t, quietFleet(t, w)))
		require.Zero(t, m.p.core.Reads("/v1/payouts/po_ignored"))
		var removed bool
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT to_regclass($1) IS NULL AND to_regclass($2) IS NULL AND to_regclass($3) IS NULL AND to_regclass($4) IS NULL",
			booksTable(w, "bank_accounts"), booksTable(w, "stripe_payout_reads"), booksTable(w, "processor_fees"), booksTable(w, "stripe_fee_reads")).Scan(&removed))
		require.True(t, removed, "a fresh schema has no payout queue, bank accounts, processor fees or fee reads")
	})
}
