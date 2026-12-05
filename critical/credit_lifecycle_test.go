//go:build integration

package critical_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

func fundedCustomer(t *testing.T, w *world) (billing.CustomerID, billing.WalletGrant) {
	t.Helper()
	customer := billing.CustomerID(uuid.New())
	grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "funded"}})
	require.NoError(t, err)
	require.Len(t, grants, 1)
	return customer, grants[0]
}

func TestCreditLifecycleSurface(t *testing.T) {
	t.Run("OR-J22-S62/manual-grant-actions-are-absent-and-grants-stay-readable", func(t *testing.T) {
		a := newAuthorityWorld(t)
		_, grant := fundedCustomer(t, a.world)
		for _, action := range []string{"revoke", "reinstate"} {
			status, raw := a.request(t, "POST", "/v1/admin/wallet-grants/"+grant.ID.String()+"/"+action, a.alphaKey.Secret, map[string]string{"reason": "fixture"})
			require.Equal(t, http.StatusNotFound, status, string(raw))
		}
		current, err := invoke[*billing.WalletGrant](t.Context(), a.alphaRemote, "GetWalletGrant", grant.ID)
		require.NoError(t, err)
		require.Equal(t, billing.WalletGrantActive, current.State)
		require.Equal(t, grant.Amount, current.RemainingAmount)
	})
}
