package routes

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/auth"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/config"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

type stubVerified struct {
	id       billingauth.Identity
	scope    billingauth.Scope
	asserted bool
}

func (s stubVerified) Identity() billingauth.Identity { return s.id }
func (s stubVerified) BoundScope() billingauth.Scope  { return s.scope }
func (s stubVerified) Asserted() bool                 { return s.asserted }

type scopedStubVerified struct {
	stubVerified
	scopes []string
}

func (s scopedStubVerified) Scopes() []string { return s.scopes }

type stubRootAuth struct {
	root billingauth.Scope
}

func (s stubRootAuth) Authenticate(*http.Request) (auth.Verified, error) {
	return nil, auth.ErrUnauthenticated
}
func (s stubRootAuth) RootScope(context.Context) (auth.Scope, error) { return s.root, nil }

type stubSingleAuth struct {
	v auth.Verified
}

func (s stubSingleAuth) Authenticate(*http.Request) (auth.Verified, error) { return s.v, nil }

func TestCustomerIssuerEnforcesScopeSelfOnUnboundScopedTokens(t *testing.T) {
	const rootIss = "https://auth.openrails.example"
	const extIss = "https://issuer.merchant.example"
	rootAuth := stubRootAuth{root: billingauth.Scope{Authority: rootIss, ID: "root"}}
	plainAuth := stubSingleAuth{}
	bound := billingauth.Scope{Authority: rootIss, ID: uuid.NewString()}

	cases := []struct {
		name       string
		auth       any
		v          billingauth.Verified
		issuer     string
		wantSelf   bool
		wantIssuer string
	}{
		{
			name:     "unbound non-scoped native session on non-root auth",
			auth:     plainAuth,
			v:        stubVerified{id: billingauth.Identity{Issuer: extIss}},
			issuer:   extIss,
			wantSelf: true,
		},
		{
			name:     "unbound non-scoped native session on root auth",
			auth:     rootAuth,
			v:        stubVerified{id: billingauth.Identity{Issuer: rootIss}},
			issuer:   rootIss,
			wantSelf: true,
		},
		{
			name:     "unbound scoped OAuth token missing ScopeSelf on non-root auth is refused",
			auth:     plainAuth,
			v:        scopedStubVerified{stubVerified: stubVerified{id: billingauth.Identity{Issuer: extIss}}, scopes: []string{"openid", billing.ScopeMerchant}},
			issuer:   extIss,
			wantSelf: false,
		},
		{
			name:     "unbound scoped OAuth token missing ScopeSelf on root auth (same issuer) is refused",
			auth:     rootAuth,
			v:        scopedStubVerified{stubVerified: stubVerified{id: billingauth.Identity{Issuer: rootIss}}, scopes: []string{"openid"}},
			issuer:   rootIss,
			wantSelf: false,
		},
		{
			name:     "unbound scoped OAuth token missing ScopeSelf on root auth (other issuer) is refused",
			auth:     rootAuth,
			v:        scopedStubVerified{stubVerified: stubVerified{id: billingauth.Identity{Issuer: extIss}}, scopes: []string{"openid"}},
			issuer:   extIss,
			wantSelf: false,
		},
		{
			name:     "unbound scoped OAuth token with ScopeSelf is allowed",
			auth:     plainAuth,
			v:        scopedStubVerified{stubVerified: stubVerified{id: billingauth.Identity{Issuer: extIss}}, scopes: []string{"openid", billing.ScopeSelf}},
			issuer:   extIss,
			wantSelf: true,
		},
		{
			name:     "bound scoped OAuth token missing ScopeSelf is refused",
			auth:     rootAuth,
			v:        scopedStubVerified{stubVerified: stubVerified{id: billingauth.Identity{Issuer: extIss}, scope: bound}, scopes: []string{billing.ScopeMerchant}},
			issuer:   extIss,
			wantSelf: false,
		},
		{
			name:       "bound scoped OAuth token with ScopeSelf from foreign issuer pins issuer",
			auth:       rootAuth,
			v:          scopedStubVerified{stubVerified: stubVerified{id: billingauth.Identity{Issuer: extIss}, scope: bound}, scopes: []string{billing.ScopeSelf}},
			issuer:     extIss,
			wantSelf:   true,
			wantIssuer: extIss,
		},
		{
			name:     "asserted principal is allowed even without ScopeSelf",
			auth:     rootAuth,
			v:        scopedStubVerified{stubVerified: stubVerified{id: billingauth.Identity{Issuer: extIss}, scope: bound, asserted: true}, scopes: []string{"openid"}},
			issuer:   extIss,
			wantSelf: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := customerIssuer(t.Context(), tc.auth, tc.v, billingauth.Identity{Issuer: tc.issuer})
			require.NoError(t, err)
			require.Equal(t, tc.wantSelf, got.self)
			require.Equal(t, tc.wantIssuer, got.issuer)
		})
	}
}

func TestMappedCustomerCheckEnforcesScopeSelf(t *testing.T) {
	sub := uuid.NewString()
	id := billingauth.Identity{
		Issuer:      "https://issuer.example",
		Subject:     sub,
		SubjectKind: billingauth.SubjectUser,
		Invoker:     billingauth.Invoker{Issuer: "https://issuer.example", ID: sub},
		Credential:  billingauth.Credential{Kind: billingauth.CredentialSession, ID: "sess-1"},
	}
	route := Route{Method: http.MethodGet, Path: "/v1/me/invoices", Auth: AuthCustomer}

	run := func(v auth.Verified) (int, string, bool) {
		resolved := false
		env := &Env{
			resolveCustomer: func(*http.Request, billingauth.Verified) (config.CustomerBinding, error) {
				resolved = true
				return config.CustomerBinding{}, billing.ErrNotFound
			},
		}
		a := stubSingleAuth{v: v}
		rec := httptest.NewRecorder()
		httpReq := httptest.NewRequest(http.MethodGet, "/me/invoices", nil)
		r := httprequest.New(slog.Default(), rec, httpReq, nil)
		mw := verify(route, a)(env.mappedCustomerCheck(route, a)(func(*httprequest.Request) {
			t.Fatal("next handler should not run")
		}))
		mw(r)
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body.Error.Code, resolved
	}

	t.Run("scoped token missing ScopeSelf is refused before resolver", func(t *testing.T) {
		v := scopedStubVerified{stubVerified: stubVerified{id: id}, scopes: []string{"openid", billing.ScopeMerchant}}
		status, code, resolved := run(v)
		require.Equal(t, http.StatusForbidden, status)
		require.Equal(t, string(billing.CodePermissionRequired), code)
		require.False(t, resolved, "resolver must not be called when ScopeSelf is missing")
	})

	t.Run("scoped token with ScopeSelf reaches resolver", func(t *testing.T) {
		v := scopedStubVerified{stubVerified: stubVerified{id: id}, scopes: []string{"openid", billing.ScopeSelf}}
		status, code, resolved := run(v)
		require.Equal(t, http.StatusNotFound, status)
		require.Equal(t, string(billing.CodeResourceNotFound), code)
		require.True(t, resolved)
	})

	t.Run("native non-scoped session reaches resolver", func(t *testing.T) {
		v := stubVerified{id: id}
		status, code, resolved := run(v)
		require.Equal(t, http.StatusNotFound, status)
		require.Equal(t, string(billing.CodeResourceNotFound), code)
		require.True(t, resolved)
	})

	t.Run("asserted token reaches resolver", func(t *testing.T) {
		v := scopedStubVerified{stubVerified: stubVerified{id: id, asserted: true}, scopes: []string{"openid"}}
		status, code, resolved := run(v)
		require.Equal(t, http.StatusNotFound, status)
		require.Equal(t, string(billing.CodeResourceNotFound), code)
		require.True(t, resolved)
	})
}
