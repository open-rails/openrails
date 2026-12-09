//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
)

// A checkout.fallbacks PSP stays out of payment_options while a primary a
// browser can pay through is offered.
func TestCheckoutFallbacks(t *testing.T) {
	t.Run("OR-J38-S164/a-primary-no-browser-can-show-does-not-hide-its-fallback", func(t *testing.T) {
		a, _ := newNMIWorld(t, func(w *world) {
			w.deps.ProviderEndpoints = embedded.ProviderEndpoints{CCBillWebhookSources: []string{"127.0.0.1/32"}}
			m := cfgMerchant(w.cfg, "alpha")
			// Armed, but without the Collect.js key its card fields need.
			m.PSPs["nmi"] = embedded.NMIPSP{GatewayID: "critical-gateway", Environment: billing.EnvironmentTest, SecurityKey: "critical-nmi-key", WebhookSigningSecret: "critical-nmi-webhook"}.PSPConfig()
			m.PSPs["ccbill"] = embedded.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentSandbox, Salts: map[string]string{"0000": "critical-ccbill-salt"}}.PSPConfig()
			m.Checkout = &billing.MerchantCheckoutSettings{Fallbacks: map[string]billing.CheckoutFallback{"ccbill": {For: []string{"nmi"}, AfterFailures: 2}}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "member", DisplayName: "Member", Entitlements: []string{"member:paid"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "member-monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000),
			BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "member-ccbill", PSP: "ccbill", FlexID: "critical-flex",
			Currency: "USD", UnitAmount: ptr(decUSD(10_000_000)), BillingIntervalHours: ptr(720)})
		require.NoError(t, err)

		status, raw := a.request(t, http.MethodGet, "/v1/me/config", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var config billing.CustomerConfig
		require.NoError(t, json.Unmarshal(raw, &config))
		listed := map[string]bool{}
		for _, psp := range config.Payment.PSPs {
			listed[psp.Key] = psp.Status == ""
		}
		require.NotContains(t, listed, "nmi", "the page withholds the NMI account it cannot drive: %s", raw)
		require.True(t, listed["ccbill"], string(raw))

		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.Preview
		require.NoError(t, json.Unmarshal(raw, &preview))
		byRail := map[billing.Rail]billing.PaymentOption{}
		for _, option := range preview.PaymentOptions {
			byRail[option.Rail] = option
		}
		require.Contains(t, byRail, billing.RailNMI, "routing still offers the NMI account: %s", raw)
		require.Contains(t, byRail, billing.RailCCBill, "its fallback is not hidden behind a primary no page shows: %s", raw)
		require.True(t, byRail[billing.RailCCBill].Fallback, string(raw))
		require.False(t, byRail[billing.RailNMI].Fallback, string(raw))
	})
}
