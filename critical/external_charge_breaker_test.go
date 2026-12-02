//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func TestExternalChargeBreaker(t *testing.T) {
	t.Run("OR-J34-S55/the-next-new-charge-waits-before-reaching-the-gateway", func(t *testing.T) {
		a, gateway := newPaymentWorld(t)
		a.setLimits(func(l *destructive.Limits) { l.ChargeMerchant.Hour = 1 })
		input := saleInput(t, a, gateway)
		submit := func(key string, request billing.CreateMyInvoiceParams) billing.Invoice {
			t.Helper()
			status, raw := a.request(t, http.MethodPost, "/v1/me/invoices", a.aliceToken, request, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var invoice billing.Invoice
			require.NoError(t, json.Unmarshal(raw, &invoice))
			return invoice
		}
		first := submit("first-charge", input)
		require.Equal(t, billing.InvoicePaid, first.Status)
		require.NotNil(t, first.Payment.PaymentID)
		replayed := submit("first-charge", input)
		require.Equal(t, first.ID, replayed.ID)
		require.Equal(t, first.Payment.PaymentID, replayed.Payment.PaymentID)
		require.Len(t, gateway.effects(t), 1)

		next := input
		next.Payment = &billing.InvoicePaymentParams{Token: gateway.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "5454"})}
		second := submit("second-charge", next)
		require.NotEqual(t, first.ID, second.ID)
		require.Equal(t, billing.InvoiceOpen, second.Status)
		require.Equal(t, billing.InvoicePaymentProcessing, second.Payment.Status)
		require.Len(t, gateway.core.Submitted("/v1/payment_intents"), 1)
		require.Len(t, gateway.effects(t), 1)

		hold := onlyTrip(t, a.alpha)
		require.Equal(t, string(destructive.Charge), hold.Activity)
		require.EqualValues(t, 1, hold.Observed)
		require.EqualValues(t, 1, hold.Ceiling)
		require.Nil(t, hold.ClearedAt)
		replayed = submit("first-charge", input)
		require.Equal(t, first.ID, replayed.ID)
		require.Len(t, gateway.effects(t), 1)
	})
}
