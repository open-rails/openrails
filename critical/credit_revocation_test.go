//go:build integration

package critical_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

func fundedCustomer(t *testing.T, w *world) (billing.CustomerID, billing.CreditGrant) {
	t.Helper()
	customer := billing.CustomerID(uuid.New())
	grants, err := w.alpha.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "funded"}})
	require.NoError(t, err)
	require.Len(t, grants, 1)
	return customer, grants[0]
}

func TestCreditRevocation(t *testing.T) {
	t.Run("OR-J22-S02/a-revocation-posts-settled-usage-first-and-conserves-funds", func(t *testing.T) {
		w := newWorld(t)
		meterForCapture(t, w)
		customer, grant := fundedCustomer(t, w)
		g := newGate(t, w.alpha, openrails.GateDeps{})
		ticket := gateAdmit(t, g, computeSpend(customer, "held-credit", 450))
		// An open ticket holds nothing on the server.
		balance(t, w.alpha, customer, 1000, 0, 1000)
		require.NoError(t, ticket.Capture(t.Context(), billing.CaptureUsage{Dimensions: map[string]int64{"units": 1}}))
		gateFlush(t, g)
		balance(t, w.alpha, customer, 550, 450, 1000)
		// The revocation posts the settled usage first: the lot funds it, and
		// only what is left is revoked.
		revoked, err := w.alpha.RevokeCreditGrant(t.Context(), "", grant.ID, billing.RevokeCreditGrantParams{Reason: "Revoke only unused credit"})
		require.NoError(t, err)
		require.EqualValues(t, 550, revoked.RevokedAmount)
		final, err := w.alpha.GetCreditGrant(t.Context(), grant.ID)
		require.NoError(t, err)
		require.EqualValues(t, 450, final.SpentAmount)
		require.Zero(t, final.RemainingAmount)
		require.EqualValues(t, 1000, final.SpentAmount+final.RemainingAmount+final.RevokedAmount+final.ExpiredAmount)
		balance(t, w.alpha, customer, 0, 0, 0)
	})
	t.Run("OR-J22-S58/a-reinstatement-posts-the-usage-of-the-revoked-time-first", func(t *testing.T) {
		a := unitWorld(t)
		w := a.world
		meterForCapture(t, w)
		customer, grant := fundedCustomer(t, w)
		_, err := w.alpha.RevokeCreditGrant(t.Context(), "", grant.ID, billing.RevokeCreditGrantParams{Reason: "grant under review"})
		require.NoError(t, err)
		// Usage while the lot is revoked is pending; the lot funded none of it.
		spend(t, w.alpha, customer, "while-revoked", 300)
		reinstated, err := w.alpha.ReinstateCreditGrant(t.Context(), "", grant.ID, billing.ReinstateCreditGrantParams{Reason: "appeal upheld"})
		require.NoError(t, err)
		require.Zero(t, reinstated.SpentAmount, "the usage of the revoked time posted before the lot came back")
		require.EqualValues(t, 1000, reinstated.RemainingAmount)
		b, err := w.alpha.GetBalance(t.Context(), customer, billing.GetBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.EqualValues(t, 300, b.OwedAmount, "the usage of the revoked time is owed, as a posting during the revocation leaves it")
		require.EqualValues(t, 1000, b.BalanceAmount)
		// A later posting finds nothing of it left to draw from the lot.
		revoked, err := w.alpha.RevokeCreditGrant(t.Context(), "", grant.ID, billing.RevokeCreditGrantParams{Reason: "grant under review again"})
		require.NoError(t, err)
		require.Zero(t, revoked.SpentAmount)
		require.EqualValues(t, 1000, revoked.RevokedAmount)

		// Nothing is owed in a merchant's unit: the revoked time's usage is
		// forgiven, and the reinstated lot still funds none of it.
		imageMeter(t, a)
		units := billing.CustomerID(uuid.New())
		gold, err := w.alpha.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: units, Currency: "GOLD", Amount: 1000, Source: "critical", SourceID: "gold"}})
		require.NoError(t, err)
		_, err = w.alpha.RevokeCreditGrant(t.Context(), "", gold[0].ID, billing.RevokeCreditGrantParams{Reason: "grant under review"})
		require.NoError(t, err)
		useImages(t, a, units, "while-revoked", 75)
		reinstated, err = w.alpha.ReinstateCreditGrant(t.Context(), "", gold[0].ID, billing.ReinstateCreditGrantParams{Reason: "appeal upheld"})
		require.NoError(t, err)
		require.Zero(t, reinstated.SpentAmount)
		require.EqualValues(t, 1000, reinstated.RemainingAmount)
		unitBalance(t, w.alpha, units, "GOLD", 1000, 0, 1000)
		receipts := usageReceiptRows(t, w, units)
		require.Len(t, receipts, 1)
		require.Equal(t, [3]any{"credit", int64(300), int64(300)}, [3]any{receipts[0].reason, receipts[0].amount, receipts[0].forgiven},
			"the reinstatement posted the 300 GOLD and forgave all of it")
	})
}
