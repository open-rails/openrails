//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

// vaultNMIWorld is an NMI merchant whose configuration lives in Vault, with
// no PSP yet; the journal sees every gateway call. configure runs after it.
func vaultNMIWorld(t *testing.T, configure ...func(*world)) (*authorityWorld, *nmiJournal) {
	t.Helper()
	t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
	t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
	vault := vaulttest.New(t)
	return newNMIWorld(t, append([]func(*world){func(w *world) {
		w.cfg.Vault = vault.Config()
		w.deps.Vault = vault.Client()
		for i := range w.cfg.Merchants {
			w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
		}
	}}, configure...)...)
}

func nmiAccount(key, gateway string) billing.CreatePSPParams {
	return billing.CreatePSPParams{Key: key, Rail: billing.RailNMI, Environment: "test", PSPAccount: billing.PSPAccount{GatewayID: gateway}, TokenizationKey: "critical-collect-key",
		Credentials: map[string]string{"security_key": "critical-nmi-key-" + key, "webhook_signing_secret": "critical-nmi-webhook-" + key}}
}

func setNewPayments(t *testing.T, a *authorityWorld, psp billing.PSPID, on bool) {
	t.Helper()
	updated, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp, billing.UpdatePSPParams{TakesNewPayments: ptr(on)})
	require.NoError(t, err)
	require.Equal(t, on, updated.TakesNewPayments)
}

// routedTo is the PSP a checkout of price would get, and why each candidate
// was passed over.
func routedTo(t *testing.T, a *authorityWorld, price billing.PriceID) (string, map[string]string) {
	t.Helper()
	preview, err := invoke[*billing.PSPRoutingPreview](t.Context(), a.alphaRemote, "PreviewPSPRouting", billing.PreviewPSPRoutingParams{PriceID: price})
	require.NoError(t, err)
	skips := map[string]string{}
	for _, c := range preview.Candidates {
		if c.Skip != nil {
			skips[c.PSP] = *c.Skip
		}
	}
	if preview.PSP == nil {
		return "", skips
	}
	return *preview.PSP, skips
}

// paymentPage is whether the customer's payment page routes new purchases to
// each listed PSP.
func paymentPage(t *testing.T, a *authorityWorld) map[string]bool {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/me/config", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var config billing.CustomerConfig
	require.NoError(t, json.Unmarshal(raw, &config))
	out := map[string]bool{}
	for _, p := range config.Payment.PSPs {
		out[p.Key] = p.Routed
	}
	return out
}

func TestTakesNewPayments(t *testing.T) {
	t.Run("OR-J06-S21/new-checkouts-route-only-to-psps-that-take-new-payments", func(t *testing.T) {
		a, _ := vaultNMIWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "routed-pass", DisplayName: "Routed pass"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000)}})
		require.NoError(t, err)

		primary, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiAccount("primary", "critical-primary"))
		require.NoError(t, err)
		require.False(t, primary.TakesNewPayments, "a newly added PSP starts off")
		psp, skips := routedTo(t, a, price.ID)
		require.Empty(t, psp, "no PSP on refuses the checkout")
		require.Equal(t, "not_taking_new_payments", skips["nmi"], "the nmi rail's one account is off")
		require.Equal(t, map[string]bool{"primary": false}, paymentPage(t, a), "listed for its cards, not routed")

		setNewPayments(t, a, primary.ID, true)
		psp, _ = routedTo(t, a, price.ID)
		require.Equal(t, "primary", psp)

		backup, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiAccount("backup", "critical-backup"))
		require.NoError(t, err)
		require.False(t, backup.TakesNewPayments)
		psp, _ = routedTo(t, a, price.ID)
		require.Equal(t, "primary", psp, "the rail resolves to its one account that takes new payments")

		setNewPayments(t, a, primary.ID, false)
		setNewPayments(t, a, backup.ID, true)
		psp, _ = routedTo(t, a, price.ID)
		require.Equal(t, "backup", psp)
		require.Equal(t, map[string]bool{"primary": false, "backup": true}, paymentPage(t, a))
		explicit, err := invoke[*billing.PSPRoutingPreview](t.Context(), a.alphaRemote, "PreviewPSPRouting", billing.PreviewPSPRoutingParams{PriceID: price.ID, PSP: "primary"})
		require.NoError(t, err)
		require.Nil(t, explicit.PSP, "a PSP named outright still must take new payments")

		listed, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alphaRemote, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		on := map[string]bool{}
		for _, p := range listed.Items {
			on[p.Key] = p.TakesNewPayments
		}
		require.Equal(t, map[string]bool{"primary": false, "backup": true}, on)
	})

	t.Run("OR-J06-S160/a-psp-keyed-like-its-rail-yields-the-rail-while-it-takes-no-new-payments", func(t *testing.T) {
		a, journal := vaultNMIWorld(t)
		price := oneTimePrice(t, a, "rail-keyed-pass", amount("10 USD"))
		first, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiAccount("nmi", "critical-first"))
		require.NoError(t, err)
		setNewPayments(t, a, first.ID, true)
		psp, _ := routedTo(t, a, price)
		require.Equal(t, "nmi", psp, "the rail's selector names its namesake while it takes new payments")

		// The merchant moves new payments to a second gateway: the rail's
		// selector passes over its namesake and picks among those that take them.
		second, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiAccount("second", "critical-second"))
		require.NoError(t, err)
		setNewPayments(t, a, first.ID, false)
		setNewPayments(t, a, second.ID, true)
		psp, skips := routedTo(t, a, price)
		require.Equal(t, "second", psp, "skips: %v", skips)
		explicit, err := invoke[*billing.PSPRoutingPreview](t.Context(), a.alphaRemote, "PreviewPSPRouting", billing.PreviewPSPRoutingParams{PriceID: price, PSP: "nmi"})
		require.NoError(t, err)
		require.NotNil(t, explicit.PSP)
		require.Equal(t, "second", *explicit.PSP, "naming the rail is naming the rail, not its namesake")

		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(10_000_000)),
			Payment: &billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")}}, map[string]string{"Idempotency-Key": "rail-keyed-off"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
		sales := journal.core.CallsTo(http.MethodPost, "transact.php", func(v url.Values) bool { return v.Get("type") == "sale" })
		require.Len(t, sales, 1)
		require.Equal(t, "critical-nmi-key-second", sales[0].Form.Get("security_key"), "the second gateway took the charge")

		// With neither taking new payments, the namesake is named and skipped.
		setNewPayments(t, a, second.ID, false)
		psp, skips = routedTo(t, a, price)
		require.Empty(t, psp)
		require.Equal(t, "not_taking_new_payments", skips["nmi"])
	})
}
