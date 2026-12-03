//go:build integration

package critical_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/stretchr/testify/require"
)

func TestCustomerAddress(t *testing.T) {
	t.Run("OR-J12-S83/a-customers-own-card-payment-reaches-nmi-with-its-address-and-a-renewal-without", func(t *testing.T) {
		a, p := newNMIWorld(t, func(w *world) { w.cfg.TrustedProxies = []string{"127.0.0.1/32", "::1/128"} })
		// sent is the Direct Post forms of type kind NMI received, the
		// merchant's own or the customer's.
		sent := func(kind string, merchant bool) []url.Values {
			var forms []url.Values
			for _, call := range p.core.CallsTo(http.MethodPost, "transact.php", func(form url.Values) bool {
				return form.Get("type") == kind && (form.Get("initiated_by") == "merchant") == merchant
			}) {
				forms = append(forms, call.Form)
			}
			return forms
		}
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "addressed-membership", DisplayName: "Addressed membership", Entitlements: []string{"nmi:addressed"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "addressed-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)}})
		require.NoError(t, err)

		// Alice buys in person through a trusted proxy: the sale names her address.
		buy := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, buy, map[string]string{"Idempotency-Key": "addressed-purchase", "X-Forwarded-For": "203.0.113.7"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, invoice.Status, string(raw))
		sales := sent("sale", false)
		require.Len(t, sales, 1)
		require.Equal(t, "customer", sales[0].Get("initiated_by"))
		require.Equal(t, "203.0.113.7", sales[0].Get("ipaddress"))

		// The engine renews it unattended: the merchant-initiated sale names no address.
		sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
		require.NoError(t, err)
		due := *sub.CurrentPeriodEndsAt
		a.clock.Advance(due.Sub(a.clock.Now()))
		renewedAt(t, a, startFleet(t, a.world), sub.ID, due, due)
		renewals := sent("sale", true)
		require.Len(t, renewals, 1)
		require.False(t, renewals[0].Has("ipaddress"), "a renewal sends no customer's address")
		require.Len(t, sent("sale", false), 1)

		// A card she saves is verified with her address; one relayed from the
		// deployment's own network names none, nor one from IPv6, which NMI
		// does not document.
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		before := len(sent("validate", false))
		for _, tc := range []struct{ last4, from string }{{"5454", "198.51.100.9"}, {"1111", "10.0.0.5"}, {"4444", "2001:db8::9"}} {
			card := billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID, Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: tc.last4}), BillingDetails: billedTo("US", "10001")}
			status, raw = a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, card, map[string]string{"X-Forwarded-For": tc.from})
			require.Equal(t, http.StatusCreated, status, string(raw))
		}
		checks := sent("validate", false)[before:]
		require.Len(t, checks, 3)
		require.Equal(t, "198.51.100.9", checks[0].Get("ipaddress"))
		require.False(t, checks[1].Has("ipaddress"), "a private address is never the customer's")
		require.False(t, checks[2].Has("ipaddress"), "NMI is sent IPv4 only")
	})
}
