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
	"github.com/open-rails/openrails/internal/stripemock"
)

func TestCheckoutSessionLifecycle(t *testing.T) {
	t.Run("OR-J08-S76/a-hosted-checkout-issues-one-invoice-only-at-settlement", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		price := uniqueSale(t, a, "session-settlement")
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.InvoiceLineParams{{PriceID: price}}}
		path := "/v1/me/checkout-sessions"
		status, raw := a.request(t, http.MethodPost, path, a.aliceToken, input)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var session billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &session))
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Nil(t, session.InvoiceID)
		require.Len(t, session.Lines, 1)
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
		pay := billing.PayInvoiceParams{ExpectedTotal: session.Total, Payment: billing.InvoicePaymentParams{ReturnURL: alphaSite + "/paid"}}
		key := map[string]string{"Idempotency-Key": "checkout-session-pay"}
		payPath := path + "/" + session.ID.String() + "/pay"
		status, raw = a.request(t, http.MethodPost, payPath, a.aliceToken, pay, key)
		require.Equal(t, http.StatusOK, status, string(raw))
		var awaiting billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &awaiting))
		require.Equal(t, billing.InvoicePaymentRequiresAction, awaiting.Payment.Status)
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
		invoice, err := a.alphaRemote.GetInvoice(t.Context(), *settled.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.NotNil(t, invoice.Number)
		require.Equal(t, session.Total, invoice.Total)
		require.Equal(t, 1, bills())
		require.NoError(t, p.core.Redeliver(t.Context(), event))
		require.Equal(t, 1, bills())
		require.Len(t, p.core.Ledger(""), 1)
		host, err := a.alpha.ListEvents(t.Context(), billing.EventListParams{Types: []string{"checkout.session.completed", "invoice.paid"}, Limit: 10})
		require.NoError(t, err)
		require.Len(t, host.Events, 2)
	})
	t.Run("OR-J08-S77/a-card-decline-and-a-later-success-keep-distinct-checkout-receipts", func(t *testing.T) {
		a, provider := newPaymentWorld(t)
		price := uniqueSale(t, a, "session-card")
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.InvoiceLineParams{{PriceID: price}}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var session billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &session))
		base := "/v1/me/checkout-sessions/" + session.ID.String()
		pay := func(key, token string) (int, []byte) {
			t.Helper()
			input := billing.PayInvoiceParams{ExpectedTotal: session.Total, Payment: billing.InvoicePaymentParams{Token: token}}
			return a.request(t, http.MethodPost, base+"/pay", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
		}
		receipt := func(key string) billing.CollectionAttempt {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, base+"/collection-attempt", a.aliceToken, nil, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusOK, status, string(raw))
			var result billing.CollectionAttempt
			require.NoError(t, json.Unmarshal(raw, &result))
			require.Equal(t, &session.ID, result.CheckoutSessionID)
			require.Nil(t, result.InvoiceID)
			return result
		}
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
		require.Equal(t, "failed", declined.State)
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
		paid := receipt("checkout-succeeded")
		require.Equal(t, "succeeded", paid.State)
		require.Equal(t, session.Payment.PaymentID, paid.PaymentID)
	})

}
