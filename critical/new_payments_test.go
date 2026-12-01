//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

// vaultNMIWorld is an NMI merchant whose configuration lives in Vault, with
// no PSP yet.
func vaultNMIWorld(t *testing.T) *authorityWorld {
	t.Helper()
	t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
	t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
	vault := vaulttest.New(t)
	a, _ := newNMIWorld(t, func(w *world) {
		w.cfg.Vault = vault.Config()
		w.deps.Vault = vault.Client()
		for i := range w.cfg.Merchants {
			w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
		}
	})
	return a
}

func nmiAccount(key, gateway string) billing.CreatePSPParams {
	return billing.CreatePSPParams{Key: key, Rail: billing.RailNMI, Environment: "test", PSPAccount: billing.PSPAccount{GatewayID: gateway}, TokenizationKey: "critical-collect-key",
		Credentials: map[string]string{"security_key": "critical-nmi-key-" + key, "webhook_signing_secret": "critical-nmi-webhook-" + key}}
}

func setNewPayments(t *testing.T, a *authorityWorld, psp billing.PSPID, on bool) {
	t.Helper()
	updated, err := a.alphaRemote.UpdatePSP(t.Context(), psp, billing.UpdatePSPParams{TakesNewPayments: ptr(on)})
	require.NoError(t, err)
	require.Equal(t, on, updated.TakesNewPayments)
}

// routedTo is the PSP a checkout of price would get, and why each candidate
// was passed over.
func routedTo(t *testing.T, a *authorityWorld, price billing.PriceID) (string, map[string]string) {
	t.Helper()
	preview, err := a.alphaRemote.PreviewPSPRouting(t.Context(), billing.PreviewPSPRoutingParams{PriceID: price})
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
		a := vaultNMIWorld(t)
		product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "routed-pass", DisplayName: "Routed pass"})
		require.NoError(t, err)
		price, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000}})
		require.NoError(t, err)

		primary, err := a.alphaRemote.CreatePSP(t.Context(), nmiAccount("primary", "critical-primary"))
		require.NoError(t, err)
		require.False(t, primary.TakesNewPayments, "a newly added PSP starts off")
		psp, skips := routedTo(t, a, price.ID)
		require.Empty(t, psp, "no PSP on refuses the checkout")
		require.Equal(t, "not_taking_new_payments", skips["nmi"], "the nmi rail's one account is off")
		require.Equal(t, map[string]bool{"primary": false}, paymentPage(t, a), "listed for its cards, not routed")

		setNewPayments(t, a, primary.ID, true)
		psp, _ = routedTo(t, a, price.ID)
		require.Equal(t, "primary", psp)

		backup, err := a.alphaRemote.CreatePSP(t.Context(), nmiAccount("backup", "critical-backup"))
		require.NoError(t, err)
		require.False(t, backup.TakesNewPayments)
		psp, _ = routedTo(t, a, price.ID)
		require.Equal(t, "primary", psp, "the rail resolves to its one account that takes new payments")

		setNewPayments(t, a, primary.ID, false)
		setNewPayments(t, a, backup.ID, true)
		psp, _ = routedTo(t, a, price.ID)
		require.Equal(t, "backup", psp)
		require.Equal(t, map[string]bool{"primary": false, "backup": true}, paymentPage(t, a))
		explicit, err := a.alphaRemote.PreviewPSPRouting(t.Context(), billing.PreviewPSPRoutingParams{PriceID: price.ID, PSP: "primary"})
		require.NoError(t, err)
		require.Nil(t, explicit.PSP, "a PSP named outright still must take new payments")

		listed, err := a.alphaRemote.ListPSPs(t.Context(), billing.PSPListParams{})
		require.NoError(t, err)
		on := map[string]bool{}
		for _, p := range listed.Items {
			on[p.Key] = p.TakesNewPayments
		}
		require.Equal(t, map[string]bool{"primary": false, "backup": true}, on)
	})
}
