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
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestCheckoutSessionLifecycle(t *testing.T) {
	t.Run("OR-J08-S76/a-hosted-checkout-issues-one-invoice-only-at-settlement", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		price := uniqueSale(t, a, "session-settlement")
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, Attribution: &billing.Attribution{Source: ptr("newsletter")}}
		path := "/v1/me/checkout-sessions"
		status, raw := a.request(t, http.MethodPost, path+"/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{Lines: input.Lines})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.Preview
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.Len(t, preview.Lines, 1)
		status, raw = a.request(t, http.MethodPost, path, a.aliceToken, input)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var session billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &session))
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Nil(t, session.InvoiceID)
		require.Len(t, session.Lines, 1)
		require.Equal(t, preview.Total, session.Total)
		bills := func() int {
			t.Helper()
			var count int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+
				pgx.Identifier{a.schema, "invoices"}.Sanitize()+" WHERE merchant_id = $1 AND customer_id = $2",
				a.alpha.MerchantID().UUID(), customerOf(a.alice).UUID()).Scan(&count))
			return count
		}
		require.Zero(t, bills(), "a checkout creates no unpaid invoice")
		status, raw = a.request(t, http.MethodPost, path, a.aliceToken, input)
		require.Equal(t, http.StatusOK, status, string(raw))
		var replay billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &replay))
		require.Equal(t, session.ID, replay.ID)
		require.Zero(t, bills())
		p.core.SendWebhooksTo(a.server.URL+"/v1/webhooks/stripe/acct_e2e", "whsec_critical_fixture")
		pay := billing.PayParams{ExpectedTotal: session.Total, Payment: billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}
		key := map[string]string{"Idempotency-Key": "checkout-session-pay"}
		payPath := path + "/" + session.ID.String() + "/pay"
		status, raw = a.request(t, http.MethodPost, payPath, a.aliceToken, pay, key)
		require.Equal(t, http.StatusOK, status, string(raw))
		var awaiting billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &awaiting))
		require.Equal(t, billing.PaymentIntentRequiresAction, awaiting.Payment.Status)
		require.Nil(t, awaiting.InvoiceID)
		require.Zero(t, bills())
		require.NotNil(t, awaiting.Payment.NextAction)
		stripeID := strings.TrimPrefix(*awaiting.Payment.NextAction.URL, stripemock.CheckoutURL)
		event, err := p.core.CompleteCheckoutSession(t.Context(), stripeID)
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodGet, path+"/"+session.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var settled billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &settled))
		require.Equal(t, billing.CheckoutSessionComplete, settled.Status)
		require.NotNil(t, settled.InvoiceID)
		invoice, err := a.alphaRemote.Invoices().Get(t.Context(), *settled.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.NotNil(t, invoice.Number)
		require.Equal(t, session.Total, invoice.Total)
		require.Equal(t, 1, bills())
		require.NoError(t, p.core.Redeliver(t.Context(), event))
		require.Equal(t, 1, bills())
		require.Len(t, p.core.Ledger(""), 1)
		require.Equal(t, &session.ID, invoice.CheckoutSessionID)
		a.clock.Advance(time.Second)
		metricsRange := &billing.MetricsRange{Last: "7d"}
		recorded := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{
			Measures: []string{"sales"}, By: []string{"attribution_source"}, Range: metricsRange,
		}))
		require.Equal(t, "newsletter", recorded["attribution_source"])
		require.EqualValues(t, 1, whole(t, recorded["sales"]))
		host, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"checkout.session.completed", "invoice.paid"}, Limit: 10})
		require.NoError(t, err)
		require.Len(t, host.Data, 2)
	})
	t.Run("OR-J08-S77/a-card-decline-and-a-later-success-keep-distinct-checkout-receipts", func(t *testing.T) {
		a, provider := newPaymentWorld(t)
		price := uniqueSale(t, a, "session-card")
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var session billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &session))
		base := "/v1/me/checkout-sessions/" + session.ID.String()
		pay := func(key, token string) (int, []byte) {
			t.Helper()
			input := billing.PayParams{ExpectedTotal: session.Total, Payment: billing.PaymentParams{Token: token}}
			return a.request(t, http.MethodPost, base+"/pay", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
		}
		receipt := func(key string) billing.PaymentIntent {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, base+"/payment-intent?idempotency_key="+key, a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var result billing.PaymentIntent
			require.NoError(t, json.Unmarshal(raw, &result))
			require.Equal(t, &session.ID, result.CheckoutSessionID)
			require.Nil(t, result.InvoiceID)
			return result
		}
		status, raw = a.request(t, http.MethodGet, base+"/payment-intent?idempotency_key=never-paid", a.aliceToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		var unknown struct {
			Error billing.ErrorDetails `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &unknown), string(raw))
		require.Equal(t, billing.CodeResourceNotFound, unknown.Error.Code)
		require.Equal(t, "No payment was made with this idempotency key.", unknown.Error.Message)
		decline := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4002", Decline: "insufficient_funds"})
		status, raw = pay("checkout-declined", decline)
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		var failure struct {
			Error struct {
				CheckoutSession *billing.CheckoutSession `json:"checkout_session"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &failure))
		require.NotNil(t, failure.Error.CheckoutSession)
		require.Equal(t, billing.CheckoutSessionOpen, failure.Error.CheckoutSession.Status)
		require.NotNil(t, failure.Error.CheckoutSession.Payment.LastPaymentError)
		declined := receipt("checkout-declined")
		require.Equal(t, billing.PaymentIntentFailed, declined.Status)
		require.Empty(t, provider.effects(t))

		success := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		status, raw = pay("checkout-succeeded", success)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &session))
		require.Equal(t, billing.CheckoutSessionComplete, session.Status)
		require.NotNil(t, session.InvoiceID)
		require.NotNil(t, session.Payment.PaymentID)
		status, raw = pay("checkout-succeeded", success)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, provider.effects(t), 1)
		require.Equal(t, declined, receipt("checkout-declined"))
		status, raw = a.request(t, http.MethodPost, base+"/pay", a.aliceToken, billing.PayParams{
			ExpectedTotal: session.Total, Payment: billing.PaymentParams{Token: success}, Reusable: ptr(true),
		}, map[string]string{"Idempotency-Key": "checkout-succeeded"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeIdempotencyKeyReused))
		paid := receipt("checkout-succeeded")
		require.Equal(t, billing.PaymentIntentSucceeded, paid.Status)
		require.Equal(t, session.Payment.PaymentID, paid.PaymentID)
	})

	t.Run("OR-J08-S78/a-late-ccbill-sale-settles-only-a-buyable-checkout", func(t *testing.T) {
		for _, held := range []bool{false, true} {
			name := "still-buyable"
			if held {
				name = "already-bought-by-card"
			}
			t.Run(name, func(t *testing.T) {
				a, provider, lines, page := ccbillMembership(t)
				const amount = 10_000_000
				const checkoutPath = "/v1/me/checkout-sessions"
				status, raw := a.request(t, http.MethodPost, checkoutPath, a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines})
				require.Equal(t, http.StatusCreated, status, string(raw))
				var session billing.CheckoutSession
				require.NoError(t, json.Unmarshal(raw, &session))
				path := checkoutPath + "/" + session.ID.String()
				pay := billing.PayParams{ExpectedTotal: decUSD(amount), Payment: billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"}}
				status, raw = a.request(t, http.MethodPost, path+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "late-ccbill"})
				require.Equal(t, http.StatusOK, status, string(raw))
				reservation := ccbillReservation(t, raw)
				require.NotEmpty(t, reservation)
				status, raw = a.request(t, http.MethodPost, path+"/expire", a.aliceToken, nil)
				require.Equal(t, http.StatusOK, status, string(raw))
				require.NoError(t, json.Unmarshal(raw, &session))
				require.Equal(t, billing.CheckoutSessionExpired, session.Status)
				require.Nil(t, session.InvoiceID)
				if held {
					card := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
					status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
						Lines: lines, ExpectedTotal: ptr(decUSD(amount)), Payment: &billing.PaymentParams{Token: card},
					}, map[string]string{"Idempotency-Key": "replacement-card"})
					require.Equal(t, http.StatusCreated, status, string(raw))
				}
				sale := ccbillLateSale(a, reservation, "0778899001122334461", "0812233445566778831")
				for range 2 {
					status, body := ccbillNotice(t, a, "NewSaleSuccess", sale)
					require.Equal(t, http.StatusOK, status, body)
				}
				status, raw = a.request(t, http.MethodGet, path, a.aliceToken, nil)
				require.Equal(t, http.StatusOK, status, string(raw))
				require.NoError(t, json.Unmarshal(raw, &session))
				require.NotNil(t, session.Payment.PaymentID)
				retried, err := a.alpha.Payments().Get(t.Context(), *session.Payment.PaymentID)
				require.NoError(t, err)
				require.Equal(t, "812233445566778831", retried.TransactionID, "its sale, as CCBill numbers it")
				subscription := onlySubscription(t, a.alpha, customerOf(a.alice))
				if held {
					require.Equal(t, billing.CheckoutSessionExpired, session.Status)
					require.Nil(t, session.InvoiceID)
					require.Equal(t, &session.ID, retried.CheckoutSessionID)
					require.Nil(t, retried.InvoiceID)
					require.Equal(t, billing.RailStripe, subscription.Rail)
					require.Len(t, incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeLateCheckout, ""), 1)
				} else {
					require.Equal(t, billing.CheckoutSessionComplete, session.Status)
					require.NotNil(t, session.InvoiceID)
					require.Equal(t, session.InvoiceID, retried.InvoiceID)
					require.Equal(t, billing.RailCCBill, subscription.Rail)
				}
			})
		}
	})
	t.Run("OR-J08-S79/the-expiry-pass-closes-an-unpaid-checkout", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		fleet := quietFleet(t, a.world)
		price := uniqueSale(t, a, "session-expiry")
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var session billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &session))
		path := "/v1/me/checkout-sessions/" + session.ID.String()
		a.clock.advanceTo(session.ExpiresAt.Add(time.Minute))
		bill := billFor(t, a, "bill-after-session-expiry", price)
		require.Equal(t, billing.InvoiceOpen, bill.Status, "a bill opens beside the expired session before the pass")
		require.False(t, runPass(t, fleet))
		status, raw = a.request(t, http.MethodGet, path, a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &session))
		require.Equal(t, billing.CheckoutSessionExpired, session.Status)
		require.Nil(t, session.InvoiceID)
		events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"checkout.session.expired"}, Limit: 10})
		require.NoError(t, err)
		require.Len(t, events.Data, 1, "the worker persisted the expiry")
	})

	t.Run("OR-J08-S81/a-single-call-purchase-replays-its-session-and-invoice", func(t *testing.T) {
		a, provider := newPaymentWorld(t)
		_, price := publicSale(t, a, "one-call-checkout", amount("9.99 USD"), nil)
		const path = "/v1/me/checkout-sessions"
		params := billing.CreateMyCheckoutSessionParams{
			Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(9_990_000)),
			Payment: &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})},
		}
		status, raw := a.request(t, http.MethodPost, path, a.aliceToken, params)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeIdempotencyKeyRequired))
		require.Empty(t, provider.effects(t))
		key := map[string]string{"Idempotency-Key": "single-call-checkout"}
		status, raw = a.request(t, http.MethodPost, path, a.aliceToken, params, key)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var purchased billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &purchased))
		require.Equal(t, billing.CheckoutSessionComplete, purchased.Status)
		require.NotNil(t, purchased.InvoiceID)
		status, raw = a.request(t, http.MethodPost, path, a.aliceToken, params, key)
		require.Equal(t, http.StatusOK, status, string(raw))
		var replay billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &replay))
		require.Equal(t, purchased.ID, replay.ID)
		require.Equal(t, purchased.InvoiceID, replay.InvoiceID)
		require.Len(t, provider.effects(t), 1)
	})

	t.Run("OR-J08-S82/shoppers-use-checkout-and-can-still-pay-an-issued-bill", func(t *testing.T) {
		a, provider := newPaymentWorld(t)
		_, price := publicSale(t, a, "issued-invoice", amount("9.99 USD"), nil)
		lines := []billing.LineParams{{PriceID: price.ID}}
		for _, path := range []string{"/v1/me/invoices", "/v1/me/invoices/preview"} {
			status, raw := a.request(t, http.MethodPost, path, a.aliceToken, billing.PreviewMyCheckoutSessionParams{Lines: lines})
			require.Contains(t, []int{http.StatusNotFound, http.StatusMethodNotAllowed}, status, string(raw))
		}
		invoice := billFor(t, a, "issued-invoice", price.ID)
		require.Equal(t, billing.InvoiceOpen, invoice.Status)
		require.Nil(t, invoice.CheckoutSessionID)
		path := "/v1/me/invoices/" + invoice.ID.String()
		status, raw := a.request(t, http.MethodGet, path, a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		status, raw = a.request(t, http.MethodPost, path+"/cancel", a.aliceToken, nil)
		require.Contains(t, []int{http.StatusNotFound, http.StatusMethodNotAllowed}, status, string(raw))
		card := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		payment := billing.PayParams{ExpectedTotal: invoice.Total, Payment: billing.PaymentParams{Token: card}}
		status, raw = a.request(t, http.MethodPost, path+"/pay", a.aliceToken, payment, map[string]string{"Idempotency-Key": "pay-issued-invoice"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var paid billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &paid))
		require.Equal(t, invoice.ID, paid.ID)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.Nil(t, paid.CheckoutSessionID)
		status, raw = a.request(t, http.MethodPost, path+"/confirm", a.aliceToken, billing.ConfirmParams{})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, provider.effects(t), 1)
	})

}

func TestCCBillCheckoutAmount(t *testing.T) {
	t.Run("OR-J08-S154/checkout-refuses-a-flexform-with-sub-cent-terms", func(t *testing.T) {
		a, _, exact, page := ccbillMembership(t)
		const path = "/v1/me/checkout-sessions"
		const subCent = 9_995_000
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "sub-cent-member", DisplayName: "Sub-cent member"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{
			ProductID: product.ID, Key: "sub-cent-flexform", PSP: "ccbill", FlexID: "sub-cent-flex",
			UnitAmount: ptr(decUSD(subCent)), Currency: "USD", BillingIntervalHours: ptr(720),
		})
		require.NoError(t, err)

		lines := []billing.LineParams{{PriceID: price.ID}}
		status, raw := a.request(t, http.MethodPost, path+"/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{Lines: lines})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.Preview
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.Empty(t, preview.PaymentOptions)

		create := func(lines []billing.LineParams) billing.CheckoutSession {
			status, raw := a.request(t, http.MethodPost, path, a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var out billing.CheckoutSession
			require.NoError(t, json.Unmarshal(raw, &out))
			return out
		}
		pay := func(session billing.CheckoutSession) (int, []byte) {
			return a.request(t, http.MethodPost, path+"/"+session.ID.String()+"/pay", a.aliceToken, billing.PayParams{
				ExpectedTotal: session.Total, Payment: billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"},
			}, map[string]string{"Idempotency-Key": "sub-cent-flexform"})
		}

		session := create(lines)
		status, raw = pay(session)
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodePaymentOptionUnavailable))
		require.Zero(t, recoveryCount(t, a.world, "payment_collections", "checkout_session_id = $2", session.ID.UUID()))

		control := create(exact)
		status, raw = pay(control)
		require.Equal(t, http.StatusOK, status, string(raw))
		reservation := ccbillReservation(t, raw)
		status, body := ccbillNotice(t, a, "NewSaleSuccess", ccbillLateSale(a, reservation, "0778899001122334461", "0812233445566778831"))
		require.Equal(t, http.StatusOK, status, body)
		status, raw = a.request(t, http.MethodGet, path+"/"+control.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &control))
		require.Equal(t, billing.CheckoutSessionComplete, control.Status)
	})
}
