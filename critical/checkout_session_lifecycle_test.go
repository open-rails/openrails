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
}
