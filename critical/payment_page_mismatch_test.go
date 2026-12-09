//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestPaymentPageMismatch(t *testing.T) {
	t.Run("OR-J08-S102/a-stripe-page-asks-exactly-the-bills-currency-and-amount-and-no-local-price", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "page-terms", amount("9.99 USD"), nil)
		bill := billFor(t, a, "page-terms", price.ID)
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+bill.ID.String()+"/pay", a.aliceToken,
			billing.PayParams{ExpectedTotal: decUSD(9_990_000), Payment: billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "page-terms"})
		require.Equal(t, http.StatusOK, status, string(raw))
		sent := p.core.Submitted("/v1/checkout/sessions")
		require.Len(t, sent, 1)
		form := sent[0].Form
		require.Equal(t, "usd", form.Get("line_items[0][price_data][currency]"))
		require.Equal(t, "999", form.Get("line_items[0][price_data][unit_amount]"), "$9.99 in cents")
		require.Equal(t, "1", form.Get("line_items[0][quantity]"))
		require.False(t, form.Has("line_items[1][quantity]"), "one line, the bill's total")
		require.Equal(t, "false", form.Get("adaptive_pricing[enabled]"), "Stripe may not price it in the customer's currency: the ledger takes no FX")
	})
	t.Run("OR-J08-S114/a-stripe-page-names-the-customers-stripe-customer-minted-once-and-reused", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, price := publicSale(t, a, "page-customer", amount("9.99 USD"), nil)
		// page opens a bill's Stripe page and answers the session it asked for.
		page := func(key string) stripemock.Call {
			t.Helper()
			bill := billFor(t, a, key, price.ID)
			status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+bill.ID.String()+"/pay", a.aliceToken,
				billing.PayParams{ExpectedTotal: decUSD(9_990_000), Payment: billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusOK, status, string(raw))
			sent := p.core.Submitted("/v1/checkout/sessions")
			require.NotEmpty(t, sent)
			return sent[len(sent)-1]
		}
		// Alice has no Stripe customer yet: her first page mints one, by her id.
		first := page("page-customer-first").Form
		minted := p.core.Submitted("/v1/customers")
		require.Len(t, minted, 1)
		require.Equal(t, a.alice.ID, minted[0].Form.Get("metadata[app_user_id]"))
		customer := first.Get("customer")
		require.True(t, strings.HasPrefix(customer, "cus_"), "the page names her Stripe customer: %v", first)
		require.False(t, first.Has("customer_email"), "a page naming its customer sends no email of its own")
		var mapped string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT remote_customer_ref FROM "+pgx.Identifier{a.schema, "psp_customers"}.Sanitize()+
			" WHERE merchant_id = $1 AND customer_id = $2", a.alpha.MerchantID().UUID(), customerOf(a.alice).UUID()).Scan(&mapped))
		require.Equal(t, customer, mapped, "the customer is kept as hers")
		// Her next page reuses it and mints nothing.
		second := page("page-customer-second").Form
		require.Equal(t, customer, second.Get("customer"))
		require.False(t, second.Has("customer_email"))
		require.Len(t, p.core.Submitted("/v1/customers"), 1)
	})
	t.Run("OR-J08-S100/a-stripe-page-paid-another-amount-or-currency-is-recorded-unpaid-and-refunded-on-approval", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		quietFleet(t, a.world)
		_, price := publicSale(t, a, "page-mismatch", amount("9.99 USD"), nil)
		// took opens a bill's page and sends Stripe's completion of it as
		// having taken amount minor units of currency.
		took := func(key string, amount int64, currency string) (billing.InvoiceID, stripemock.Object, int, string) {
			t.Helper()
			bill := billFor(t, a, key, price.ID)
			status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+bill.ID.String()+"/pay", a.aliceToken,
				billing.PayParams{ExpectedTotal: decUSD(9_990_000), Payment: billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusOK, status, string(raw))
			var waiting billing.Invoice
			require.NoError(t, json.Unmarshal(raw, &waiting))
			require.NotNil(t, waiting.Payment.NextAction)
			page := strings.TrimPrefix(*waiting.Payment.NextAction.URL, stripemock.CheckoutURL)
			_, err := p.core.CompleteCheckoutSession(t.Context(), page)
			require.ErrorIs(t, err, stripemock.ErrNoWebhook)
			var object stripemock.Object
			for _, s := range p.core.CheckoutSessions() {
				if s["id"] == page {
					object = s
				}
			}
			require.NotNil(t, object)
			object["amount_total"], object["currency"] = amount, currency
			body := stripeNotice(t, "evt_"+key, "checkout.session.completed", object)
			status, response := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
			return bill.ID, object, status, response
		}
		mismatched := func() []billing.Incident {
			t.Helper()
			return incidentsOf(t, a.alpha, incidents.ChargeUnexpected, checkout.PageMismatch, "")
		}
		items := func() []billing.IncidentItem {
			t.Helper()
			open := mismatched()
			if len(open) == 0 {
				return nil
			}
			require.Len(t, open, 1)
			require.Equal(t, string(incidents.Critical), open[0].Severity)
			page, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", open[0].ID, billing.IncidentItemListParams{})
			require.NoError(t, err)
			return page.Items
		}
		// unpaid reads a bill the page did not pay: open again, and payable.
		unpaid := func(id billing.InvoiceID) {
			t.Helper()
			bill, err := a.alphaRemote.Invoices().Get(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, billing.InvoiceOpen, bill.Status)
			require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, bill.Payment.Status)
			require.Nil(t, bill.Payment.PaymentID)
			require.NotNil(t, bill.Payment.LastPaymentError)
			require.False(t, entitledTo(t, a.alpha, bill.CustomerID, "library:read"), "the page granted nothing")
		}

		// A discount Stripe applied took $7.99 for the $9.99 bill: the money
		// is recorded beside the bill, which it does not pay.
		short, completed, status, response := took("page-short", 799, "usd")
		require.Equal(t, http.StatusOK, status, response)
		unpaid(short)
		found := items()
		require.Len(t, found, 1, "one item: the payment the page took")
		record := found[0].Body
		require.Equal(t, "7990000", record["amount"])
		require.Equal(t, "USD", record["currency"])
		require.Equal(t, "9990000", record["expected_amount"])
		require.Equal(t, short.String(), record["invoice_id"])
		paymentID, err := billing.ParsePaymentID(record["payment_id"].(string))
		require.NoError(t, err)
		require.Equal(t, paymentID.UUID().String(), found[0].Key)
		require.Equal(t, "refund_charge", record["recommended_action"], "a refund: nothing to cancel")
		require.Equal(t, map[string]any{"refund_charge": map[string]any{"refund_payment_id": paymentID.String(), "refund_reason": "other"}}, record["actions"], "a refund: nothing to cancel")
		charge, err := a.alpha.Payments().Get(t.Context(), paymentID)
		require.NoError(t, err)
		require.Equal(t, decUSD(7_990_000), charge.Amount)
		require.Equal(t, "USD", string(charge.Currency))
		require.NotNil(t, charge.InvoiceID)
		require.Equal(t, short, *charge.InvoiceID)
		var collected string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+pgx.Identifier{a.schema, "payment_collections"}.Sanitize()+" WHERE merchant_id = $1 AND payment_id = $2",
			a.alpha.MerchantID().UUID(), paymentID.UUID()).Scan(&collected))
		require.Equal(t, "succeeded", collected, "the page's collection names the money it took")

		// Stripe delivering it again records nothing more.
		body := stripeNotice(t, "evt_page-short-again", "checkout.session.completed", completed)
		status, response = callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
		require.Equal(t, http.StatusOK, status, response)
		require.Len(t, items(), 1)

		// Paid in euros, the page's currency is recorded as it took it.
		euro, _, status, response := took("page-euro", 920, "eur")
		require.Equal(t, http.StatusOK, status, response)
		unpaid(euro)
		found = items()
		require.Len(t, found, 2)
		var euros map[string]any
		for _, f := range found {
			if f.Body["invoice_id"] == euro.String() {
				euros = f.Body
			}
		}
		require.Equal(t, "9200000", euros["amount"])
		require.Equal(t, "EUR", euros["currency"])
		require.Equal(t, "USD", euros["expected_currency"])

		// A currency OpenRails holds no scale for is left to an operator's
		// refund in Stripe, recorded nowhere; the bill takes another payment.
		forint, _, status, response := took("page-forint", 350_000, "huf")
		require.Equal(t, http.StatusOK, status, response)
		unpaid(forint)
		require.Len(t, items(), 2)
		require.Equal(t, 1, recoveryCount(t, a.world, "incident_items", "type = $2 AND body::text LIKE '%' || $3 || '%'", incidents.LedgerUnbooked, "stripe_checkout_unhonored"))
		require.Zero(t, recoveryCount(t, a.world, "payments", "invoice_id = $2", forint.UUID()))

		// The bill takes its total again.
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+short.String()+"/pay", a.aliceToken,
			billing.PayParams{ExpectedTotal: decUSD(9_990_000), Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}},
			map[string]string{"Idempotency-Key": "page-short-paid"})
		require.Equal(t, http.StatusOK, status, string(raw))
		paid, err := a.alphaRemote.Invoices().Get(t.Context(), short)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.NotEqual(t, paymentID, *paid.Payment.PaymentID)

		// Nothing is refunded until a person approves the item; then the
		// $7.99 goes back.
		for _, effect := range p.effects(t) {
			require.NotEqual(t, "refund", effect.Kind, "no refund before approval")
		}
		armDestructive(t, a, true)
		open := mismatched()
		require.Len(t, open, 1)
		res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, a), "ActOnIncident", open[0].ID, incidents.ActionRefundCharge,
			billing.IncidentActionParams{Items: []string{paymentID.UUID().String()}, Reason: "page took a discounted amount"})
		require.NoError(t, err)
		require.Contains(t, []any{"completed", "queued"}, res.Done[0].Execution["refund"], "%v", res.Done[0].Execution)
		eventually(t, func() bool {
			for _, effect := range p.effects(t) {
				if effect.Kind == "refund" {
					return effect.Amount == 799 && effect.Currency == "usd"
				}
			}
			return false
		}, 20*time.Second, 50*time.Millisecond)
	})
}
