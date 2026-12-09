//go:build integration

package critical_test

import (
	"encoding/base64"
	"maps"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

func TestAuthorityBoundaries(t *testing.T) {
	t.Run("OR-J01-S01/merchant-and-root-authority-read-owned-state", func(t *testing.T) {
		a := newAuthorityWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "owned", DisplayName: "Owned product"})
		require.NoError(t, err)
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(a.alice.ID), iam.RootPersona().OwnerRole())
		root := a.remote(t, a.alpha.MerchantID(), a.aliceToken)
		read, err := invoke[*billing.Product](t.Context(), root, "GetProduct", product.ID)
		require.NoError(t, err)
		require.Equal(t, product.ID, read.ID)
		require.Equal(t, "Owned product", read.DisplayName)
		merchant, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "GetProduct", product.ID)
		require.NoError(t, err)
		same(t, read, merchant)
		// An admin write's authority is its permission: a stale session updates a customer.
		stale := a.remote(t, a.alpha.MerchantID(), authtest.StaleSession(t, a.auth, a.aliceToken))
		_, err = stale.Customers().Update(t.Context(), billing.CustomerID(uuid.New()), billing.UpdateCustomerParams{})
		require.NoError(t, err)
	})
	t.Run("OR-J01-S02/every-route-refuses-a-missing-malformed-or-foreign-credential", func(t *testing.T) {
		// The payment world arms Stripe, so its customer routes mount; one
		// with Vault-held configuration mounts the configuration edits.
		// Neither limits a buyer: the sweep sends each route three times
		// from one address, and the purchase bucket counts before the gate.
		a, _ := newPaymentWorld(t, buyerLimitsOff)
		probed := credentialSweep(t, a)
		t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
		t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
		vault := vaulttest.New(t)
		edits := newAuthorityWorld(t, buyerLimitsOff, func(w *world) {
			w.cfg.Vault = vault.Config()
			w.deps.Vault = vault.Client()
		})
		maps.Copy(probed, credentialSweep(t, edits))
		for _, route := range httproutes.Catalog() {
			if takesCredential(route) && !probed[route.Key()] {
				require.NotEqual(t, httproutes.Always, route.When, "%s needs no feature, yet no world mounts it", route.Key())
				t.Logf("%s is mounted with %s, which neither world configures", route.Key(), route.When)
			}
		}
		for _, w := range []*authorityWorld{a, edits} {
			products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), w.alpha, "ListProducts", billing.ProductListParams{})
			require.NoError(t, err)
			require.Empty(t, products.Items)
			invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), w.alpha, "ListInvoices", billing.InvoiceListParams{})
			require.NoError(t, err)
			require.Empty(t, invoices.Items)
		}
	})
	t.Run("OR-J01-S03/expired-and-revoked-credentials-fail-closed", func(t *testing.T) {
		a := newAuthorityWorld(t)
		expired := a.signedToken(t, func(_ map[string]any, c map[string]any) {
			c["exp"] = time.Now().Add(-2 * time.Hour).Unix()
			c["iat"] = time.Now().Add(-3 * time.Hour).Unix()
			c["nbf"] = time.Now().Add(-3 * time.Hour).Unix()
		})
		status, raw := a.request(t, "GET", "/v1/me", expired, nil)
		require.Equal(t, http.StatusUnauthorized, status, string(raw))
		require.Contains(t, string(raw), `"code":"credential_expired"`)
		_, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alphaRemote, "ListProducts", billing.ProductListParams{})
		require.NoError(t, err, "credential must work before revocation")
		require.NoError(t, a.auth.APIKeys().Revoke(t.Context(), iam.SystemIdentity(), a.alphaGroup, a.alphaKey.APIKey.ID))
		_, err = invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "after-revoke", DisplayName: "Refused"})
		var refusal *billing.StatusError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, 401, refusal.Status)
		require.Equal(t, billing.CodeCredentialRevoked, refusal.Code)
		products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{})
		require.NoError(t, err)
		require.Empty(t, products.Items)
	})
	t.Run("OR-J01-S04/issuer-audience-signature-and-sender-proof", func(t *testing.T) {
		a := newAuthorityWorld(t)
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(a.alice.ID), iam.RootPersona().OwnerRole())
		root := a.remote(t, a.alpha.MerchantID(), a.aliceToken)
		_, err := invoke[*billing.Product](t.Context(), root, "CreateProduct", billing.CreateProductParams{Key: "valid-control", DisplayName: "Valid"})
		require.NoError(t, err)
		mutations := []struct {
			name   string
			change func(map[string]any, map[string]any)
		}{
			{"issuer", func(_ map[string]any, c map[string]any) { c["iss"] = "https://other-issuer.invalid" }},
			{"audience", func(_ map[string]any, c map[string]any) { c["aud"] = []string{"other-service"} }},
			{"key-id", func(h map[string]any, _ map[string]any) { h["kid"] = "not-a-trusted-key" }},
			{"sender-proof", func(_ map[string]any, c map[string]any) {
				c["cnf"] = map[string]any{"jkt": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}
			}},
		}
		for _, mutation := range mutations {
			token := a.signedToken(t, mutation.change)
			status, raw := a.request(t, "POST", "/v1/products", token, billing.CreateProductParams{Key: mutation.name, DisplayName: "Refused"})
			require.Equal(t, http.StatusUnauthorized, status, mutation.name+": "+string(raw))
		}
		parts := strings.Split(a.aliceToken, ".")
		signature, err := base64.RawURLEncoding.DecodeString(parts[2])
		require.NoError(t, err)
		signature[0] ^= 0x80
		parts[2] = base64.RawURLEncoding.EncodeToString(signature)
		status, raw := a.request(t, "POST", "/v1/products", strings.Join(parts, "."), billing.CreateProductParams{Key: "bad-signature", DisplayName: "Refused"})
		require.Equal(t, http.StatusUnauthorized, status, string(raw))
		products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{})
		require.NoError(t, err)
		require.Len(t, products.Items, 1)
		require.Equal(t, "valid-control", products.Items[0].Key)
	})
	t.Run("OR-J01-S05/correct-permission-in-wrong-merchant", func(t *testing.T) {
		a := newAuthorityWorld(t)
		wrong := a.remote(t, a.alpha.MerchantID(), a.betaKey.Secret)
		_, err := invoke[*billing.Product](t.Context(), wrong, "CreateProduct", billing.CreateProductParams{Key: "misdirected", DisplayName: "Refused"})
		var mismatch *openrails.BoundMerchantError
		require.ErrorAs(t, err, &mismatch)
		require.Equal(t, a.alpha.MerchantID(), mismatch.Merchant)
		require.Equal(t, a.beta.MerchantID(), mismatch.Bound)
		status, raw := a.request(t, "POST", "/v1/products", a.betaKey.Secret, billing.CreateProductParams{Key: "wire-misdirected", DisplayName: "Refused"}, map[string]string{"OpenRails-Expected-Merchant": a.alpha.MerchantID().String()})
		require.Equal(t, 412, status, string(raw))
		require.Contains(t, string(raw), `"code":"merchant_mismatch"`)
		for _, client := range []*openrails.Client{a.alpha, a.beta} {
			page, err := invoke[*billing.ListPage[billing.Product]](t.Context(), client, "ListProducts", billing.ProductListParams{})
			require.NoError(t, err)
			require.Empty(t, page.Items)
		}
		_, err = invoke[*billing.Product](t.Context(), a.betaRemote, "CreateProduct", billing.CreateProductParams{Key: "correct-control", DisplayName: "Beta"})
		require.NoError(t, err)
	})
	t.Run("OR-J01-S07/foreign-resource-detail-list-batch-and-cursor", func(t *testing.T) {
		a := newAuthorityWorld(t)
		for _, key := range []string{"alpha-secret-one", "alpha-secret-two"} {
			_, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: "Alpha private"})
			require.NoError(t, err)
		}
		alpha, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{PageRequest: billing.PageRequest{Limit: 1}})
		require.NoError(t, err)
		require.Len(t, alpha.Items, 1)
		require.NotEmpty(t, alpha.Next)
		beta, err := invoke[*billing.Product](t.Context(), a.beta, "CreateProduct", billing.CreateProductParams{Key: "beta-control", DisplayName: "Beta"})
		require.NoError(t, err)
		_, err = invoke[*billing.Product](t.Context(), a.betaRemote, "GetProduct", alpha.Items[0].ID)
		require.ErrorIs(t, err, billing.ErrNotFound)
		batch, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.betaRemote, "ListProducts", billing.ProductListParams{IDs: []billing.ProductID{alpha.Items[0].ID, beta.ID}})
		require.NoError(t, err)
		require.Len(t, batch.Items, 1)
		require.Equal(t, beta.ID, batch.Items[0].ID)
		page, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.betaRemote, "ListProducts", billing.ProductListParams{PageRequest: billing.PageRequest{Cursor: alpha.Next}})
		require.NoError(t, err)
		for _, item := range page.Items {
			require.Equal(t, beta.ID, item.ID)
		}
		all, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.betaRemote, "ListProducts", billing.ProductListParams{})
		require.NoError(t, err)
		require.Len(t, all.Items, 1)
		require.Equal(t, beta.ID, all.Items[0].ID)
	})
	t.Run("OR-J01-S08/real-authority-storage-failure-denies-mutations", func(t *testing.T) {
		a := newAuthorityWorld(t)
		_, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "before-outage", DisplayName: "Control"})
		require.NoError(t, err)
		// A new credential has never been resolved. The earlier valid call is
		// a positive control for this real issuer and route before its storage fails.
		cold, err := a.auth.APIKeys().Create(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewAPIKey{Name: "cold-outage-key", Role: a.merchant.Owner})
		require.NoError(t, err)
		// Cut existing and future AuthKit TCP connections. Its owned schema pool
		// cloned this DSN; closing only the input pool would not create an outage.
		a.storage.cut()
		status, raw := a.request(t, "POST", "/v1/products", cold.Secret, billing.CreateProductParams{Key: "outage-write", DisplayName: "Refused"})
		products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{})
		require.NoError(t, err)
		require.Len(t, products.Items, 1, "an authority outage must not authorize a mutation")
		require.Equal(t, "before-outage", products.Items[0].Key)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		require.Contains(t, string(raw), `"code":"authentication_unavailable"`)
	})

}

// takesCredential reports a route whose gate admits a credential.
func takesCredential(route httproutes.Route) bool {
	return route.Auth != httproutes.AuthPublic && route.Auth != httproutes.AuthProvider
}

// credentialSweep sends every route a's server mounts that takes a
// credential with none, with a string that is no credential and with an
// unsigned token, each answered 401, and a customer route with the
// merchant's own application key, answered 403: a credential, but no
// customer's. It answers the routes it sent.
func credentialSweep(t *testing.T, a *authorityWorld) map[string]bool {
	t.Helper()
	routes, err := a.engine.Routes(embedded.Routes{Auth: a.auth.Authenticator(), RouteGroups: embedded.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Metrics: true, Programmatic: true}})
	require.NoError(t, err)
	mounted := map[string]bool{}
	for _, route := range routes {
		mounted[route.Method+" "+route.Path] = true
	}
	unsigned := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"`+a.alice.ID+`","iss":"`+authtest.Issuer+`"}`)) + "."
	probed := map[string]bool{}
	for _, route := range httproutes.Catalog() {
		if !takesCredential(route) || !mounted[route.Key()] {
			continue
		}
		probed[route.Key()] = true
		for _, credential := range []string{"", "not-a-valid-credential", unsigned} {
			status, code := probeRoute(t, a, route, credential)
			require.Equal(t, http.StatusUnauthorized, status, "%s admitted %q: %s", route.Key(), credential, code)
		}
		if route.Auth == httproutes.AuthCustomer {
			status, code := probeRoute(t, a, route, a.alphaKey.Secret)
			require.Equal(t, http.StatusForbidden, status, "%s admitted an application key: %s", route.Key(), code)
			require.Equal(t, string(billing.CodeInvokerScopedPrincipal), code, route.Key())
		}
	}
	require.Greater(t, len(probed), 150, "the catalog's credentialed routes are mounted and sent")
	return probed
}
