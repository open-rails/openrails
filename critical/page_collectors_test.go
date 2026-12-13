//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
)

// pagedNMIAccount is alice with her default card on NMI, at a merchant whose
// invoices may also be paid on a Stripe Checkout page.
func pagedNMIAccount(t *testing.T) (*authorityWorld, *nmiJournal, *providerLedger, billing.CustomerID) {
	t.Helper()
	var pages *providerLedger
	a, p := newNMIWorld(t, func(w *world) {
		pages = newProviderLedger(t, w)
		target, err := url.Parse(pages.server.URL)
		require.NoError(t, err)
		transport := http.DefaultTransport.(*http.Transport).Clone()
		t.Cleanup(transport.CloseIdleConnections)
		w.deps.StripeTransport = loopbackWire{target: target, wire: transport}
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs["stripe"] = billing.StripePSP{AccountID: "acct_e2e", Environment: billing.EnvironmentTest, SecretKey: "sk_test_critical", WebhookSigningSecret: "whsec_critical_fixture", PublishableKey: "pk_test_critical"}.PSPConfig()
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	var gateway billing.PSPID
	for _, psp := range psps.Items {
		if psp.Rail == billing.RailNMI {
			gateway = psp.ID
		}
	}
	require.False(t, gateway.IsZero())
	status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: gateway, Token: p.core.Tokenize(nmimock.Card{Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var saved billing.PaymentMethod
	require.NoError(t, json.Unmarshal(raw, &saved))
	setDefaultCard(t, a, a.aliceToken, saved.ID)
	return a, p, pages, billing.CustomerID(uuid.MustParse(a.alice.ID))
}

func TestPageCollectors(t *testing.T) {
	t.Run("OR-J16-S217/a-bank-debit-on-an-invoices-stripe-page-holds-it-past-its-deadline-and-its-scheduled-charge-sends-nothing", func(t *testing.T) {
		a, gateway, pages, customer := pagedNMIAccount(t)
		report := oneOffPrice(t, a, "debit-report", amount("25 USD"), nil)
		invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: report}},
			CollectionMethod: billing.CollectChargeAutomatically}, openrails.WithIdempotencyKey("debit-report"))
		require.NoError(t, err)
		// The customer pays on the invoice's Stripe page with a bank debit:
		// Stripe completes the page and processes the payment for days.
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken,
			billing.PayParams{ExpectedTotal: invoice.Total, Payment: billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "debit-page"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var waiting billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &waiting))
		require.NotNil(t, waiting.Payment.NextAction)
		page := strings.TrimPrefix(*waiting.Payment.NextAction.URL, stripemock.CheckoutURL)
		deliver := func(kind string) {
			t.Helper()
			var object stripemock.Object
			for _, s := range pages.core.CheckoutSessions() {
				if s["id"] == page {
					object = s
				}
			}
			require.NotNil(t, object)
			body := stripeNotice(t, "evt_"+strings.ReplaceAll(kind, ".", "_"), kind, object)
			status, response := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
			require.Equal(t, http.StatusOK, status, response)
		}
		_, err = pages.core.CompleteCheckoutSessionPending(t.Context(), page)
		require.ErrorIs(t, err, stripemock.ErrNoWebhook)
		deliver("checkout.session.completed")
		fleet := quietFleet(t, a.world)
		sent := len(gateway.core.Attempts())
		// While the page may still be paid, the invoice's scheduled charge
		// sends nothing.
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Len(t, gateway.core.Attempts(), sent, "no charge beside the open page")
		// Past the page's deadline Stripe is asked: the debit is processing,
		// so the invoice is too, and its scheduled charge still sends nothing.
		a.clock.Advance(25 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Len(t, gateway.core.Attempts(), sent, "no charge while Stripe processes the debit")
		held, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, held.Status)
		require.Equal(t, billing.PaymentIntentProcessing, held.Payment.Status)
		require.False(t, entitled(t, a.alpha, customer, "debit-report:owned"))
		// The debit succeeds days later: it pays the invoice, the one charge.
		a.clock.Advance(3 * 24 * time.Hour)
		_, err = pages.core.SettleDelayedCheckout(t.Context(), page, true)
		require.ErrorIs(t, err, stripemock.ErrNoWebhook)
		deliver("checkout.session.async_payment_succeeded")
		paid, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.NotNil(t, paid.Payment.PaymentID)
		payment, err := a.alpha.Payments().Get(t.Context(), *paid.Payment.PaymentID)
		require.NoError(t, err)
		require.NotNil(t, payment.Rail)
		require.Equal(t, billing.RailStripe, *payment.Rail)
		require.Equal(t, decUSD(25_000_000), payment.Amount)
		require.True(t, entitled(t, a.alpha, customer, "debit-report:owned"))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Len(t, gateway.core.Attempts(), sent, "the card is never charged")
		require.Empty(t, pages.core.Submitted("/v1/refunds"), "nothing to refund")

		t.Run("dropped-async-payment-failed-recovers-via-expiry-and-confirm", func(t *testing.T) {
			// Helper opens a send_invoice invoice on a Stripe Checkout page, completes it
			// with a delayed bank debit, and delivers checkout.session.completed.
			openDelayedDebit := func(key string) (*billing.Invoice, string) {
				t.Helper()
				item := oneOffPrice(t, a, "debit-"+key, amount("25 USD"), nil)
				inv, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
					CustomerID:       customer,
					Lines:            []billing.LineParams{{PriceID: item}},
					CollectionMethod: billing.CollectSendInvoice,
				}, openrails.WithIdempotencyKey(key))
				require.NoError(t, err)
				st, body := a.request(t, http.MethodPost, "/v1/me/invoices/"+inv.ID.String()+"/pay", a.aliceToken,
					billing.PayParams{ExpectedTotal: inv.Total, Payment: billing.PaymentParams{ReturnURL: alphaSite + "/paid"}},
					map[string]string{"Idempotency-Key": key + "-pay"})
				require.Equal(t, http.StatusOK, st, string(body))
				var wait billing.Invoice
				require.NoError(t, json.Unmarshal(body, &wait))
				require.NotNil(t, wait.Payment.NextAction)
				sessID := strings.TrimPrefix(*wait.Payment.NextAction.URL, stripemock.CheckoutURL)
				_, err = pages.core.CompleteCheckoutSessionPending(t.Context(), sessID)
				require.ErrorIs(t, err, stripemock.ErrNoWebhook)
				var obj stripemock.Object
				for _, s := range pages.core.CheckoutSessions() {
					if s["id"] == sessID {
						obj = s
					}
				}
				require.NotNil(t, obj)
				evBody := stripeNotice(t, "evt_completed_"+key, "checkout.session.completed", obj)
				evStatus, evResp := callback(t, a, "acct_e2e", evBody, stripeSignature(evBody, "whsec_critical_fixture"))
				require.Equal(t, http.StatusOK, evStatus, evResp)
				return inv, sessID
			}

			// 1. Dropped async_payment_failed webhook recovers on billing_pass (expireLapsedPage).
			invExpire, pageExpire := openDelayedDebit("dropped-fail-expire")
			// While still processing, confirm keeps it processing.
			st, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+invExpire.ID.String()+"/confirm", a.aliceToken, map[string]any{})
			require.Equal(t, http.StatusOK, st, string(raw))
			var stillProc billing.Invoice
			require.NoError(t, json.Unmarshal(raw, &stillProc))
			require.Equal(t, billing.InvoiceOpen, stillProc.Status)
			require.Equal(t, billing.PaymentIntentProcessing, stillProc.Payment.Status)

			// Bank debit fails at Stripe, but checkout.session.async_payment_failed is dropped.
			_, err := pages.core.SettleDelayedCheckout(t.Context(), pageExpire, false)
			require.ErrorIs(t, err, stripemock.ErrNoWebhook)
			a.clock.Advance(25 * time.Hour)
			runRegistered(t, fleet, "openrails.billing_pass", 1)

			reopened, err := a.alpha.Invoices().Get(t.Context(), invExpire.ID)
			require.NoError(t, err)
			require.Equal(t, billing.InvoiceOpen, reopened.Status)
			require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, reopened.Payment.Status)

			// 2. Dropped async_payment_failed webhook also recovers on confirmInvoiceHosted.
			invConfirm, pageConfirm := openDelayedDebit("dropped-fail-confirm")
			_, err = pages.core.SettleDelayedCheckout(t.Context(), pageConfirm, false)
			require.ErrorIs(t, err, stripemock.ErrNoWebhook)
			st, raw = a.request(t, http.MethodPost, "/v1/me/invoices/"+invConfirm.ID.String()+"/confirm", a.aliceToken, map[string]any{})
			require.Equal(t, http.StatusPaymentRequired, st, string(raw))
			confirmedFail, err := a.alpha.Invoices().Get(t.Context(), invConfirm.ID)
			require.NoError(t, err)
			require.Equal(t, billing.InvoiceOpen, confirmedFail.Status)
			require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, confirmedFail.Payment.Status)

			// 3. Dropped async_payment_succeeded webhook recovers on confirmInvoiceHosted.
			invSuccess, pageSuccess := openDelayedDebit("dropped-success-confirm")
			_, err = pages.core.SettleDelayedCheckout(t.Context(), pageSuccess, true)
			require.ErrorIs(t, err, stripemock.ErrNoWebhook)
			st, raw = a.request(t, http.MethodPost, "/v1/me/invoices/"+invSuccess.ID.String()+"/confirm", a.aliceToken, map[string]any{})
			require.Equal(t, http.StatusOK, st, string(raw))
			var confirmedPaid billing.Invoice
			require.NoError(t, json.Unmarshal(raw, &confirmedPaid))
			require.Equal(t, billing.InvoicePaid, confirmedPaid.Status)
			require.NotNil(t, confirmedPaid.Payment.PaymentID)
		})
	})
}
