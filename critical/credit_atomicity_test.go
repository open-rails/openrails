//go:build integration

package critical_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

func TestCreditAtomicity(t *testing.T) {
	t.Run("OR-J22-S04/batch-conflict-rolls-back-ledger-and-events", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		existing := billing.CreateWalletGrantParams{CustomerID: customer, Currency: walletUnit, Amount: decCredits(50), Source: "critical", SourceID: "existing-receipt"}
		initial, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{existing})
		require.NoError(t, err)
		require.Len(t, initial, 1)
		before, err := invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{Limit: 100})
		require.NoError(t, err)
		first := billing.CreateWalletGrantParams{CustomerID: customer, Currency: walletUnit, Amount: decCredits(100), Source: "critical", SourceID: "new-receipt"}
		conflict := existing
		conflict.Amount = decCredits(51)
		_, err = w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{first, conflict})
		require.ErrorIs(t, err, billing.ErrIdempotencyKeyReused)
		walletBalance(t, w.alpha, customer, 50, 0, 50)
		grants, err := invoke[*billing.ListPage[billing.WalletGrant]](t.Context(), w.alpha, "ListWalletGrants", billing.WalletGrantListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, grants.Items, 1)
		require.Equal(t, initial[0].ID, grants.Items[0].ID)
		ledger, err := invoke[*billing.ListPage[billing.WalletTransaction]](t.Context(), w.alpha, "ListWalletTransactions", customer, billing.WalletTransactionListParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Len(t, ledger.Items, 1)
		require.Equal(t, decCredits(50), ledger.Items[0].Amount)
		after, err := invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{After: before.NextCursor, Limit: 100})
		require.NoError(t, err)
		require.Empty(t, after.Events)
		// The earlier item's valid receipt identity must have rolled back too.
		corrected, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{first, existing})
		require.NoError(t, err)
		require.Len(t, corrected, 2)
		require.False(t, corrected[0].Replayed)
		require.True(t, corrected[1].Replayed)
		walletBalance(t, w.alpha, customer, 150, 0, 150)
		ledger, err = invoke[*billing.ListPage[billing.WalletTransaction]](t.Context(), w.alpha, "ListWalletTransactions", customer, billing.WalletTransactionListParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Len(t, ledger.Items, 2)
	})
}
