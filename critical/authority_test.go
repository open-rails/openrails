//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/authkit/keys"
	"github.com/open-rails/openrails"
	openrailshttp "github.com/open-rails/openrails/adapters/http"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/stretchr/testify/require"
)

type authorityWorld struct {
	*world
	// tb presents its sessions' DPoP proofs (present).
	tb                      testing.TB
	storage                 *storageLink
	auth                    *authkit.Client
	authPool                *pgxpool.Pool
	tenant                  iam.TenantID
	server                  *httptest.Server
	alice, bob              authtest.User
	aliceToken, bobToken    string
	alphaKey, betaKey       iam.APIKeyCreated
	alphaGroup, betaGroup   iam.GroupRef
	alphaRemote, betaRemote *openrails.Client
	merchant                *authkit.PersonaDef
	reader                  iam.Role
	signer                  keys.Signer
	privateSigner           ed25519.PrivateKey
}

// alphaSite is the origin of alpha's declared issuer: one of its return
// origins.
const alphaSite = authtest.Issuer

func newAuthorityWorld(t *testing.T, configure ...func(*world)) *authorityWorld {
	t.Helper()
	return newAuthorityWorldWithAuth(t, nil, configure...)
}

func newAuthorityWorldWithAuth(t *testing.T, configureAuth func(*authkit.Config), configure ...func(*world)) *authorityWorld {
	t.Helper()
	a := &authorityWorld{tenant: iam.NewTenantID(), tb: t}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	a.signer, err = keys.SignerFromKey("critical-issuer", "", private)
	require.NoError(t, err)
	a.privateSigner = private
	roles := authkit.NewRoles(authkit.APIKeys)
	a.merchant = roles.Persona(billing.MerchantGroupPersona, authkit.APIKeys, authkit.CustomRoles, authkit.RemoteApplications)
	for _, permission := range billing.Permissions() {
		if permission.Persona() == billing.MerchantGroupPersona {
			a.merchant.Declare(string(permission))
		} else {
			roles.Root.Declare(string(permission))
		}
	}
	a.reader = a.merchant.Role("viewer", mustPermission(t, string(billing.MerchantCustomerRead)))
	a.world = newWorld(t, func(w *world) {
		var err error
		pc := w.pool.Config().Copy()
		a.storage = newStorageLink(t, net.JoinHostPort(pc.ConnConfig.Host, strconv.Itoa(int(pc.ConnConfig.Port))))
		pc.ConnConfig.Host = "127.0.0.1"
		pc.ConnConfig.Port = uint16(a.storage.listener.Addr().(*net.TCPAddr).Port)
		pc.ConnConfig.ConnectTimeout = time.Second
		a.authPool, err = pgxpool.NewWithConfig(t.Context(), pc)
		require.NoError(t, err)
		t.Cleanup(a.authPool.Close)
		authSchema := w.schema + "_auth"
		t.Cleanup(func() {
			_, err := w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{authSchema}.Sanitize()+" CASCADE")
			require.NoError(t, err)
		})
		a.auth, _ = authtest.New(t, authtest.WithConfig(func(c *authkit.Config) {
			// Several user bases sign in at one issuer (TestIssuerTenants).
			c.Tenancy, c.DefaultTenantID = authkit.TenancyMulti, a.tenant
			c.Database.Schema, c.Database.RiverSchema = authSchema, authSchema
			c.Roles = roles
			c.TwoFactor = iam.TwoFactorDisabled
			c.HTTP.Groups = iam.AllRouteGroups()
			if configureAuth != nil {
				configureAuth(c)
			}
		}), authtest.WithDeps(func(d *authkit.Deps) {
			d.Postgres = a.authPool
			d.KeySource = keys.Static{Signing: []keys.Signer{a.signer}}
		}))
		// Alpha's customers sign in at the issuer; it keeps the world's
		// declaration (its units).
		alpha := cfgMerchant(w.cfg, "alpha")
		alpha.Issuer = authtest.Issuer
		setCfgMerchant(&w.cfg, "alpha", alpha)
		w.deps.UserInfo = a.auth.UserInfo()
		for _, change := range configure {
			change(w)
		}
		if w.cfg.Network.Enabled && w.deps.Network.Auth == nil {
			w.deps.Network.Auth = a.auth.Authenticator()
		}
	})
	a.alice, a.bob = authtest.NewUser(t, a.auth), authtest.NewUser(t, a.auth)
	a.aliceToken = signIn(t, a.auth, a.alice).AccessToken
	a.bobToken = signIn(t, a.auth, a.bob).AccessToken
	owner := iam.UserSubject(a.alice.ID)
	for _, item := range []struct {
		client *openrails.Client
		group  *iam.GroupRef
		key    *iam.APIKeyCreated
	}{
		{a.alpha, &a.alphaGroup, &a.alphaKey}, {a.beta, &a.betaGroup, &a.betaKey},
	} {
		group, err := a.auth.Groups().Create(t.Context(), iam.NewGroup{ID: item.client.MerchantID().String(), TenantID: a.tenant, Persona: a.merchant.Persona, Owner: &owner})
		require.NoError(t, err)
		*item.group = iam.GroupByID(group.ID)
		*item.key, err = a.auth.APIKeys().Create(t.Context(), iam.SystemIdentity(), *item.group, iam.NewAPIKey{Name: "merchant-backend", Role: a.merchant.Owner})
		require.NoError(t, err)
	}
	a.serve(t)
	a.alphaRemote = a.remote(t, a.alpha.MerchantID(), a.alphaKey.Secret)
	a.betaRemote = a.remote(t, a.beta.MerchantID(), a.betaKey.Secret)
	return a
}

// serve mounts the engine's routes on the world's server.
func (a *authorityWorld) serve(t *testing.T) {
	t.Helper()
	mux := http.NewServeMux()
	require.NoError(t, openrailshttp.Mount(mux, a.engine, embedded.Routes{Auth: a.auth.Authenticator(), RouteGroups: embedded.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Metrics: true, Programmatic: true}}))
	a.server = httptest.NewServer(mux)
	a.server.Client().Timeout = 5 * time.Second
	t.Cleanup(a.server.Close)
}

// bindCustomers restarts the engine with the customer sign-in bound to slug's
// merchant instead.
func (a *authorityWorld) bindCustomers(t *testing.T, slug string) {
	t.Helper()
	for i := range a.cfg.Merchants {
		a.cfg.Merchants[i].Issuer = ""
		if a.cfg.Merchants[i].Slug == slug {
			a.cfg.Merchants[i].Issuer = authtest.Issuer
		}
	}
	a.restart(t)
}

// restart closes the engine and starts it again on a.cfg and a.deps, served
// on a new server its remote clients call.
func (a *authorityWorld) restart(t *testing.T) {
	t.Helper()
	require.NoError(t, a.engine.Close(context.Background()))
	var err error
	a.engine, err = embedded.New(t.Context(), a.cfg, a.deps)
	require.NoError(t, err)
	a.applyAllowances()
	a.alpha, err = declaredMerchant(a.engine, "alpha")
	require.NoError(t, err)
	a.beta, err = declaredMerchant(a.engine, "beta")
	require.NoError(t, err)
	a.serve(t)
	a.alphaRemote = a.remote(t, a.alpha.MerchantID(), a.alphaKey.Secret)
	a.betaRemote = a.remote(t, a.beta.MerchantID(), a.betaKey.Secret)
}

// browserSession is next with each request's bearer presented as the browser
// holding its session's DPoP key would (present): a fixture page cannot sign
// with the key the suite keeps, so its proxy does.
func browserSession(t testing.TB, ak *authkit.Client, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			present(t, ak, r, token)
		}
		next.ServeHTTP(w, r)
	})
}

func mustPermission(t *testing.T, text string) iam.Perm {
	t.Helper()
	var p iam.Perm
	require.NoError(t, p.UnmarshalText([]byte(text)))
	return p
}

// remote is merchant's handle over HTTP with credential: a session
// authtest bound goes as DPoP with a fresh proof, any other as Bearer.
func (a *authorityWorld) remote(t *testing.T, merchant billing.MerchantID, credential string) *openrails.Client {
	t.Helper()
	r, err := openrails.NewRemote(a.server.URL, openrails.RemoteOptions{Credentials: map[billing.MerchantID]openrails.RemoteCredential{merchant: {APIKey: credential}},
		HTTPClient: &http.Client{Transport: presenting{t, a.auth, credential}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close(context.Background())) })
	c, err := r.Merchant(merchant)
	require.NoError(t, err)
	return c
}

func (a *authorityWorld) request(t *testing.T, method, path, credential string, body any, extraHeaders ...map[string]string) (int, []byte) {
	t.Helper()
	status, raw, err := a.do(t.Context(), method, path, credential, body, extraHeaders...)
	require.NoError(t, err)
	return status, raw
}

// Concurrent callers return errors to the test goroutine; they never call
// testing.FailNow from an application/request goroutine.
func (a *authorityWorld) do(ctx context.Context, method, path, credential string, body any, extraHeaders ...map[string]string) (int, []byte, error) {
	return a.doWith(ctx, a.server.Client(), method, path, credential, body, extraHeaders...)
}

// doWith is do on client, for a request a scenario holds open past the
// shared client's timeout.
func (a *authorityWorld) doWith(ctx context.Context, client *http.Client, method, path, credential string, body any, extraHeaders ...map[string]string) (int, []byte, error) {
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, a.server.URL+path, bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	if credential != "" {
		// A browser's session goes as DPoP with a fresh proof; an API key or
		// another issuer's token as Bearer.
		present(a.tb, a.auth, request, credential)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for _, headers := range extraHeaders {
		for key, value := range headers {
			request.Header.Set(key, value)
		}
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	return response.StatusCode, raw, err
}

func TestAuthority(t *testing.T) {
	t.Run("OR-J01-S06/human-cannot-use-application-authority", func(t *testing.T) {
		a := newAuthorityWorld(t)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "CREDITS", Amount: decCredits(1000), Source: "critical", SourceID: "authority-control"}})
		require.NoError(t, err)
		before, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "CREDITS"})
		require.NoError(t, err)
		status, raw := a.request(t, "POST", "/v1/usage/sync", a.aliceToken, billing.SyncUsageParams{SessionID: newStream(),
			Events: []billing.UsageEvent{{CustomerID: customer, Invoker: a.alice.ID, Currency: "USD", EventType: "critical.call"}}})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"application_required"`)
		after, err := invoke[*billing.CreditBalance](t.Context(), a.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "CREDITS"})
		require.NoError(t, err)
		require.Equal(t, before.Balance, after.Balance)
		require.Equal(t, before.PendingAmount, after.PendingAmount)
		status, raw = a.request(t, "GET", "/v1/me", a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"invoker_scoped_principal"`)
	})
}

// Sign deliberately invalid authority claims with the real configured issuer
// key. The actual AuthKit verifier remains in the HTTP request path.
func (a *authorityWorld) signedToken(t *testing.T, change func(map[string]any, map[string]any)) string {
	t.Helper()
	parts := strings.Split(a.aliceToken, ".")
	require.Len(t, parts, 3)
	var header, claims map[string]any
	for i, into := range []*map[string]any{&header, &claims} {
		raw, err := base64.RawURLEncoding.DecodeString(parts[i])
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, into))
	}
	change(header, claims)
	h, err := json.Marshal(header)
	require.NoError(t, err)
	c, err := json.Marshal(claims)
	require.NoError(t, err)
	input := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	signature, err := a.signer.Sign(t.Context(), []byte(input))
	require.NoError(t, err)
	return input + "." + base64.RawURLEncoding.EncodeToString(signature)
}
