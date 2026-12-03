//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

// storageWorld is an NMI merchant whose configuration lives in Vault, with a
// Basis Theory tenant of its own and, when hosted, the deployment's vault.
func storageWorld(t *testing.T, hosted bool) (*authorityWorld, *merchantBT) {
	t.Helper()
	vendor := newMerchantBT(t)
	t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
	t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
	vault := vaulttest.New(t)
	a, _ := newNMIWorld(t, func(w *world) {
		w.cfg.Vault = vault.Config()
		w.deps.Vault = vault.Client()
		if hosted {
			w.cfg.CardVault = billing.CardVaultConfig{TenantID: merchantBTTenant, KVMount: vault.Config().KVMount}
		}
		vendor.gateway = w.deps.NMITransport
		target, err := url.Parse(vendor.server.URL)
		require.NoError(t, err)
		wire := http.DefaultTransport.(*http.Transport).Clone()
		t.Cleanup(wire.CloseIdleConnections)
		w.deps.BasisTheoryTransport = custodianProbeWire{loopback: loopbackWire{target: target, wire: wire}, wire: wire}
		for i := range w.cfg.Merchants {
			w.cfg.Merchants[i].MerchantDocument = billing.MerchantDocument{Slug: w.cfg.Merchants[i].Slug}
		}
	})
	if hosted {
		_, err := a.deps.Vault.Logical().WriteWithContext(t.Context(), a.cfg.Vault.KVMount+"/data/openrails/platform_vault/"+merchantBTTenant, map[string]any{"data": map[string]any{"api_key": "private-merchant", "collection_applications": map[string]any{a.alpha.MerchantID().UUID().String(): map[string]string{"id": merchantBTApplication, "public_api_key": "public-merchant"}}}})
		require.NoError(t, err)
	}
	_, err := invoke[*billing.Custodian](t.Context(), a.alphaRemote, "SetCustodian", "owned", billing.SetCustodianParams{ExpectedRevision: 0, Kind: "basis_theory", Environment: "test", AccountID: merchantBTTenant, Settings: map[string]any{"public_api_key": "public-merchant"}, Credentials: map[string]string{"api_key": "private-merchant"}})
	require.NoError(t, err)
	return a, vendor
}

func nmiStoragePSP(custodian string) billing.CreatePSPParams {
	return billing.CreatePSPParams{Key: "nmi", Rail: billing.RailNMI, Environment: "test", Custodian: custodian, PSPAccount: billing.PSPAccount{GatewayID: "critical-gateway"}, TokenizationKey: "critical-collect-key",
		Credentials: map[string]string{"security_key": "critical-nmi-key", "webhook_signing_secret": "critical-nmi-webhook"}}
}

// storedIn is who holds a saved card: payment_methods.custodian.
func storedIn(t *testing.T, a *authorityWorld, id billing.PaymentMethodID) string {
	t.Helper()
	var custodian string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT custodian FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), id.UUID()).Scan(&custodian))
	return custodian
}

func saveStoredCard(t *testing.T, a *authorityWorld, customer string, psp billing.PSPID, token string) billing.PaymentMethod {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", customer, billing.CreatePaymentMethodParams{PSPID: psp, Token: token, BillingDetails: billedTo("US", "10001")})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var method billing.PaymentMethod
	require.NoError(t, json.Unmarshal(raw, &method))
	require.Equal(t, billing.PaymentMethodActive, method.Status)
	return method
}

func TestCardStoragePerPSP(t *testing.T) {
	t.Run("OR-J12-S24/a-psp-stores-new-cards-where-it-names-and-a-change-moves-none", func(t *testing.T) {
		a, vendor := storageWorld(t, true)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiStoragePSP(""))
		require.NoError(t, err)
		require.Empty(t, psp.Custodian, "a new PSP stores its cards in its own vault")
		require.Equal(t, []string{"", "owned", billing.PlatformCustodian}, psp.CardStorageOptions, "its own vault, the merchant's tenant of its environment, the hosted vault")

		psp, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{Custodian: ptr(billing.PlatformCustodian)})
		require.NoError(t, err)
		require.Equal(t, billing.PlatformCustodian, psp.Custodian)
		hosted := saveStoredCard(t, a, a.aliceToken, psp.ID, vendor.collect(merchantBTTenant))
		require.Nil(t, hosted.PSPID, "a custodian's card belongs to no PSP")
		require.Equal(t, "platform", storedIn(t, a, hosted.ID))

		psp, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{Custodian: ptr("owned")})
		require.NoError(t, err)
		require.Equal(t, "owned", psp.Custodian)
		owned := saveStoredCard(t, a, a.bobToken, psp.ID, vendor.collect(merchantBTTenant))
		require.Equal(t, "basis_theory", storedIn(t, a, owned.ID), "the next card goes where the PSP now says")
		require.Equal(t, "platform", storedIn(t, a, hosted.ID), "changing storage moves no saved card")
		cards, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", hosted.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, cards.Items, 1)
		require.Equal(t, billing.PaymentMethodActive, cards.Items[0].Status, "the hosted card stays active")

		listed, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, listed.Items, 1)
		require.Equal(t, []string{"", "owned", billing.PlatformCustodian}, listed.Items[0].CardStorageOptions)
	})

	t.Run("OR-J12-S205/without-a-hosted-vault-a-psp-cannot-name-it", func(t *testing.T) {
		a, _ := storageWorld(t, false)
		_, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiStoragePSP(billing.PlatformCustodian))
		requireCode(t, err, billing.CodePlatformVaultUnavailable)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", nmiStoragePSP(""))
		require.NoError(t, err)
		require.Equal(t, []string{"", "owned"}, psp.CardStorageOptions)
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{Custodian: ptr(billing.PlatformCustodian)})
		requireCode(t, err, billing.CodePlatformVaultUnavailable)
	})
}
