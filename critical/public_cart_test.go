//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func TestPublicCart(t *testing.T) {
	t.Run("OR-J08-S01/draft-preview-and-checkout-have-exact-totals", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "cart-total", amount("9.99 USD"), nil)
		draft := setDraftLine(t, a, a.aliceToken, price.ID, ptr(3))
		require.Equal(t, decUSD(29_970_000), draft.Total)
		require.Len(t, draft.Lines, 1)
		require.Equal(t, price.ID, draft.Lines[0].PriceID)
		require.Equal(t, 3, *draft.Lines[0].Quantity)
		require.Equal(t, decUSD(29_970_000), draft.Lines[0].Amount)
		require.Equal(t, 30*24*time.Hour, draft.ExpiresAt.Sub(draft.CreatedAt))
		status, raw := a.request(t, "POST", "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID, Quantity: ptr(3)}}})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.Preview
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.Equal(t, decUSD(29_970_000), preview.Total)
		status, raw = freezeDraft(t, a, draft, 29_970_000, "cart-total")
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.Equal(t, draft.ID, session.ID)
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Equal(t, decUSD(29_970_000), session.Total)
		require.Nil(t, session.InvoiceID)
		_, found := myDraft(t, a, a.aliceToken)
		require.False(t, found)
		require.Empty(t, p.effects(t))
	})
	t.Run("OR-J08-S02/application-invoice-never-charges-the-saved-card", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "saved-card", amount("9.99 USD"), nil)
		paid := publicPurchase(t, a, p, price.ID, 1, 9_990_000, "save-card")
		methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alphaRemote, "ListPaymentMethods", paid.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, methods.Items, 1)
		input := billing.CreateInvoiceParams{CustomerID: paid.CustomerID, Lines: []billing.LineParams{{PriceID: price.ID, Quantity: ptr(2)}}}
		unpaid, err := a.alphaRemote.Invoices().Create(t.Context(), input, openrails.WithIdempotencyKey("unpaid-application"))
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, unpaid.Status)
		require.Equal(t, decUSD(19_980_000), unpaid.Total)
		require.Nil(t, unpaid.Payment.PaymentID)
		replay, err := a.alphaRemote.Invoices().Create(t.Context(), input, openrails.WithIdempotencyKey("unpaid-application"))
		require.NoError(t, err)
		require.Equal(t, unpaid.ID, replay.ID)
		listed, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alphaRemote, "ListInvoices", billing.InvoiceListParams{CustomerID: paid.CustomerID, Status: billing.InvoiceOpen})
		require.NoError(t, err)
		require.Len(t, listed.Items, 1)
		require.Equal(t, unpaid.ID, listed.Items[0].ID)
		_, err = invoke[*billing.Payment](t.Context(), a.alphaRemote, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: unpaid.ID, Amount: decUSD(parseUSD(t, unpaid.Total) - 1), TransactionID: "underpayment"})
		var underpayment *billing.StatusError
		require.ErrorAs(t, err, &underpayment)
		require.Equal(t, http.StatusConflict, underpayment.Status)
		require.Equal(t, billing.CodePaymentExceedsDue, underpayment.Code)
		require.Equal(t, "A recorded payment must equal the invoice's total.", underpayment.Message)
		voided, err := invoke[*billing.Invoice](t.Context(), a.alphaRemote, "VoidInvoice", unpaid.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceVoid, voided.Status)
		require.Len(t, p.effects(t), 1, "only the explicit original purchase charged")
	})
	t.Run("OR-J08-S03/unavailable-quantity-and-stale-total-cannot-charge", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "refused-cart", amount("9.99 USD"), nil)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		preview, err := invoke[*billing.Preview](t.Context(), a.alphaRemote, "PreviewInvoice", billing.PreviewParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID, Quantity: ptr(-1)}}})
		require.ErrorIs(t, err, billing.ErrInvalid)
		var badQuantity *billing.StatusError
		require.ErrorAs(t, err, &badQuantity)
		require.Equal(t, billing.CodeInvalidParam, badQuantity.Code)
		require.Nil(t, preview)
		preview, err = invoke[*billing.Preview](t.Context(), a.alphaRemote, "PreviewInvoice", billing.PreviewParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID, Quantity: ptr(10_001)}}})
		require.NoError(t, err)
		require.Equal(t, "quantity_invalid", preview.Lines[0].Refusal.Code)
		require.Equal(t, "The maximum quantity is 10000.", preview.Lines[0].Refusal.Message)
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(1_000_000)), Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
		status, raw := a.request(t, "POST", "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "stale-total"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"total_changed"`)
		_, err = invoke[*billing.Price](t.Context(), a.alphaRemote, "UpdatePrice", price.ID, billing.UpdatePriceParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		preview, err = invoke[*billing.Preview](t.Context(), a.alphaRemote, "PreviewInvoice", billing.PreviewParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}}})
		require.NoError(t, err)
		require.Len(t, preview.Lines, 1)
		require.NotNil(t, preview.Lines[0].Refusal)
		require.Equal(t, "unavailable", preview.Lines[0].Refusal.Code)
		invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alphaRemote, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, invoices.Items)
		sessions, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alphaRemote, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, sessions.Items)
		require.Empty(t, p.effects(t))
		_, payable := publicSale(t, a, "pay-expected-total", amount("9.99 USD"), nil)
		invoice, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: payable.ID}}}, openrails.WithIdempotencyKey("pay-expected-total"))
		require.NoError(t, err)
		pay := map[string]any{"payment": input.Payment}
		status, raw = a.request(t, "POST", "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "pay-missing-total"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_param"`)
		require.Contains(t, string(raw), `"param":"expected_total"`)
		require.Contains(t, string(raw), "expected_total is required with a payment")
		pay["expected_total"] = "0"
		status, raw = a.request(t, "POST", "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "pay-zero-total"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"total_changed"`)
		// A total it cannot read exactly is refused as such, never compared.
		pay["expected_total"] = "1.0000001"
		status, raw = a.request(t, "POST", "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "pay-unreadable-total"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"param":"expected_total"`)
		require.Empty(t, p.effects(t))
	})
	t.Run("OR-J08-S04/cancel-and-expiry-preserve-settled-invoice", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		fleet := startFleet(t, a.world)
		_, price := publicSale(t, a, "invoice-expiry", amount("9.99 USD"), nil)
		paid := publicPurchase(t, a, p, price.ID, 1, 9_990_000, "settled-before-expiry")
		_, err := invoke[*billing.Invoice](t.Context(), a.alphaRemote, "VoidInvoice", paid.ID)
		require.Error(t, err)
		require.NotNil(t, paid.CheckoutSessionID)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+paid.CheckoutSessionID.String()+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"checkout_session_not_expirable"`)
		pending := openPurchase(t, a, price.ID, 1)
		a.clock.advanceTo(pending.ExpiresAt)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+pending.ID.String()+"/pay", a.aliceToken, billing.PayParams{ExpectedTotal: decUSD(9_990_000), Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}, map[string]string{"Idempotency-Key": "expired-payment"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"checkout_session_not_payable"`)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		expired, err := a.alphaRemote.Checkouts().Get(t.Context(), pending.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionExpired, expired.Status)
		require.Nil(t, expired.InvoiceID)
		requireTypedHostFacts(t, eventLog(t, a.alpha))
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+pending.ID.String()+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		same(t, expired.ExpiredAt, readCheckout(t, raw).ExpiredAt)
		a.clock.Advance(31 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		kept, err := a.alphaRemote.Invoices().Get(t.Context(), paid.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, kept.Status)
		require.Equal(t, paid.Payment.PaymentID, kept.Payment.PaymentID)
		require.Len(t, p.effects(t), 1)
	})
}
