//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

type accountWire struct {
	primary, alternate http.RoundTripper
}

func (w accountWire) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") == "Bearer sk_test_alternate" {
		return w.alternate.RoundTrip(r)
	}
	return w.primary.RoundTrip(r)
}

// armAlternateStripe declares alpha's second Stripe account, "alternate",
// served by its own provider and chosen on the wire by its key. New cards may
// go to either account.
func armAlternateStripe(t *testing.T, w *world) *providerLedger {
	t.Helper()
	alternate := newProviderLedger(t, w)
	alternate.secret = "sk_test_alternate"
	target, err := url.Parse(alternate.server.URL)
	require.NoError(t, err)
	wire := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(wire.CloseIdleConnections)
	w.deps.StripeTransport = accountWire{primary: w.deps.StripeTransport, alternate: loopbackWire{target: target, wire: wire}}
	declaration := cfgMerchant(w.cfg, "alpha")
	declaration.PSPRouting = &[]billing.PSPRoutingRule{{Prefer: []string{"stripe", "alternate"}}}
	declaration.PSPs["alternate"] = embedded.StripePSP{AccountID: "acct_other", Environment: billing.EnvironmentTest, SecretKey: "sk_test_alternate", WebhookSigningSecret: "whsec_alternate", PublishableKey: "pk_test_alternate"}.PSPConfig()
	setCfgMerchant(&w.cfg, "alpha", declaration)
	return alternate
}

func TestUnresolvedRouting(t *testing.T) {
	t.Run("OR-J11-S04/unknown-debit-forbids-replacement-and-alternate-account", func(t *testing.T) {
		var alternate *providerLedger
		a, p := newPaymentWorld(t, func(w *world) { alternate = armAlternateStripe(t, w) })
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 2)
		var primaryID, alternateID billing.PSPID
		for _, psp := range psps.Items {
			if psp.Key == "stripe" {
				primaryID = psp.ID
			} else {
				alternateID = psp.ID
			}
		}
		input := saleInput(t, a, p)
		routing, err := invoke[*billing.PSPRoutingPreview](t.Context(), a.alpha, "PreviewPSPRouting", billing.PreviewPSPRoutingParams{PriceID: input.Lines[0].PriceID})
		require.NoError(t, err)
		t.Logf("declared account routing: %+v", routing.Candidates)
		// Positive control: the second account really is reachable and armed.
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: alternateID, Token: alternate.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "5556"})})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var saved billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &saved))
		control := input
		control.Payment = &billing.PaymentParams{PaymentMethodID: &saved.ID}
		control.Reusable = nil
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, control, map[string]string{"Idempotency-Key": "alternate-positive-control"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Len(t, alternate.effects(t), 1)
		require.EqualValues(t, 3000, alternate.effects(t)[0].Amount)
		input.Payment.PSPID = &primaryID
		p.interruptPaymentResponses()
		p.unavailableEvidence(true)
		_, _ = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "unresolved-account"})
		sessions, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Len(t, sessions.Items, 2)
		var session billing.CheckoutSession
		for _, item := range sessions.Items {
			if item.Payment.Status == billing.PaymentIntentProcessing {
				session = item
			}
		}
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Equal(t, billing.PaymentIntentProcessing, session.Payment.Status)
		require.Nil(t, session.InvoiceID)
		for _, change := range []struct {
			key    string
			method billing.PaymentParams
		}{
			{"replacement", billing.PaymentParams{PSPID: &primaryID, Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}},
			{"alternate", *control.Payment},
		} {
			pay := billing.PayParams{ExpectedTotal: decUSD(30_000_000), Payment: change.method}
			if change.method.Token != "" {
				pay.Reusable = ptr(true)
			}
			status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": change.key})
			require.Equal(t, http.StatusConflict, status, string(raw))
		}
		require.Len(t, p.effects(t), 1)
		require.Len(t, alternate.effects(t), 1, "only the independent positive control may debit the alternate account")
		retained, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentIntentProcessing, retained.Payment.Status)
		p.restorePaymentResponses()
		p.unavailableEvidence(false)
		a.clock.Advance(20 * time.Minute)
		fleet := startFleet(t, a.world)
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		for _, job := range jobs.Jobs {
			if jobWaits(fleet, job) {
				_, err = fleet.JobRetry(t.Context(), job.ID)
				require.NoError(t, err)
			}
		}
		eventually(t, func() bool {
			out, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
			return err == nil && out.Status == billing.CheckoutSessionComplete
		}, 20*time.Second, 20*time.Millisecond)
		retained, err = a.alpha.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.NotNil(t, retained.InvoiceID)
		invoice, err := a.alpha.Invoices().Get(t.Context(), *retained.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, &session.ID, invoice.CheckoutSessionID)
		require.NotNil(t, invoice.Payment.PaymentID)
		payment, err := a.alpha.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, decUSD(30_000_000), payment.Amount)
		require.Equal(t, primaryID, *payment.PSPID)
		require.Len(t, p.effects(t), 1)
		require.Len(t, alternate.effects(t), 1)
		encoded, err := json.Marshal(payment)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), "sk_test_")
	})
}
