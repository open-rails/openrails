//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

func TestCheckoutConsole(t *testing.T) {
	t.Run("OR-J08-S88/an-open-checkout-is-visible-separately-from-invoices", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		price := hostProduct(t, a.alpha, "console-checkout")
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken,
			billing.CreateMyCheckoutSessionParams{Lines: []billing.InvoiceLineParams{{PriceID: price.ID}}},
			map[string]string{"Idempotency-Key": "console-checkout"})
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
		var checkout billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &checkout))
		require.Len(t, checkout.Lines, 1)
		require.Nil(t, checkout.InvoiceID)
		staff := consoleStaff(t, a, "checkout-reviewer", billing.MerchantCustomerRead)
		counts := consoleBrowser(t, a, map[string]any{
			"tokens":      map[string]string{"staff": staff},
			"checkoutID":  checkout.ID.String(),
			"description": checkout.Lines[0].Description,
		}, nil, "console-checkout-is-separate-from-invoices")
		require.NotZero(t, counts["GET /v1/admin/checkout-sessions"])
		require.NotZero(t, counts["GET /v1/admin/checkout-sessions/"+checkout.ID.String()])
		require.Empty(t, writes(counts))
		require.Empty(t, p.effects(t))
	})
}
