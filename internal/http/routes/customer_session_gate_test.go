package routes

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/customerscope"
	"github.com/open-rails/openrails/internal/customersession"
	"github.com/open-rails/openrails/internal/db/gen"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
)

func TestEveryCustomerCatalogRouteIsCoveredByDefaultScopes(t *testing.T) {
	defaults := []string{"portal", "checkout"}
	for _, r := range Catalog() {
		if r.Group != Customer {
			require.False(t, customersession.AllowsRoute(defaults, r.Method, r.Path), "non-customer route %s must never be allowed", r.Key())
			continue
		}
		require.True(t, customersession.AllowsRoute(defaults, r.Method, r.Path), "customer route %s must be covered by default [portal, checkout] scopes", r.Key())
		if r.Method == GET {
			require.True(t, customersession.AllowsRoute([]string{"read_only"}, r.Method, r.Path), "GET customer route %s must be allowed by read_only", r.Key())
		} else {
			require.False(t, customersession.AllowsRoute([]string{"read_only"}, r.Method, r.Path), "non-GET customer route %s must be denied by read_only", r.Key())
		}
	}
}

func TestCustomerSessionGate(t *testing.T) {
	secret, hash, err := customersession.NewSecret()
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	otherMid := billing.MerchantID(uuid.New())
	cid := billing.CustomerID(uuid.New())
	sid := billing.CustomerSessionID(uuid.New())
	baseTime := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	makeRow := func(scopes []string, expiresAt time.Time, revokedAt *time.Time) gen.GetCustomerSessionBySecretHashRow {
		return gen.GetCustomerSessionBySecretHashRow{
			ID:         sid.UUID(),
			MerchantID: mid.UUID(),
			CustomerID: cid.UUID(),
			Scopes:     scopes,
			CreatedBy:  "staff:tester",
			ExpiresAt:  expiresAt,
			RevokedAt:  revokedAt,
			CreatedAt:  baseTime,
		}
	}

	run := func(route Route, token string, reqMut func(*http.Request), row *gen.GetCustomerSessionBySecretHashRow, now time.Time, live bool) (int, string, bool, billing.MerchantID, billing.CustomerID) {
		var hostAuthCalled bool
		a := stubSingleAuth{v: stubVerified{}}
		_ = a
		env := &Env{
			Options: Options{Auth: stubRootAuth{root: billingauth.Scope{Authority: "https://auth.example", ID: "root"}}},
			Customers: authFunc(func(*http.Request) (billingauth.Verified, error) {
				hostAuthCalled = true
				return nil, billingauth.ErrUnauthenticated
			}),
			live:  func(context.Context, billing.MerchantID) (bool, error) { return live, nil },
			clock: func() time.Time { return now },
			lookupCustomerSession: func(_ context.Context, h []byte) (gen.GetCustomerSessionBySecretHashRow, error) {
				if row == nil || string(h) != string(hash[:]) {
					return gen.GetCustomerSessionBySecretHashRow{}, pgx.ErrNoRows
				}
				return *row, nil
			},
		}

		var gotMid billing.MerchantID
		var gotCid billing.CustomerID
		admitted := false
		handler := recheck(route, func(r *httprequest.Request) {
			admitted = true
			if sc, ok := customerscope.From(r.Request.Context()); ok {
				gotMid = sc.Merchant()
				gotCid = sc.Customer()
			}
			r.SuccessJSON(map[string]bool{"ok": true})
		})

		mws := env.customerGates(route)
		for i := len(mws) - 1; i >= 0; i-- {
			handler = mws[i](handler)
		}

		rec := httptest.NewRecorder()
		httpReq := httptest.NewRequest(route.Method, route.Path, nil)
		if token != "" {
			httpReq.Header.Set("Authorization", "Bearer "+token)
		}
		if reqMut != nil {
			reqMut(httpReq)
		}
		r := httprequest.New(slog.Default(), rec, httpReq, nil)
		handler(r)
		require.False(t, hostAuthCalled, "host Authenticator must never be called for csess_ tokens")
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body.Error.Code, admitted, gotMid, gotCid
	}

	getMe := Route{Method: GET, Path: "/v1/me", Group: Customer, Auth: AuthCustomer}
	cancelSub := Route{Method: POST, Path: "/v1/me/subscriptions/{id}/cancel", Group: Customer, Auth: AuthCustomer}
	createCheckout := Route{Method: POST, Path: "/v1/me/checkout-sessions", Group: Customer, Auth: AuthCustomer}

	t.Run("valid session binds merchant and customer", func(t *testing.T) {
		row := makeRow([]string{"portal", "checkout"}, baseTime.Add(30*time.Minute), nil)
		status, code, admitted, gotMid, gotCid := run(getMe, secret, nil, &row, baseTime.Add(5*time.Minute), true)
		require.Equal(t, http.StatusOK, status, code)
		require.True(t, admitted)
		require.Equal(t, mid, gotMid)
		require.Equal(t, cid, gotCid)
	})

	t.Run("malformed csess rejected before DB lookup", func(t *testing.T) {
		row := makeRow([]string{"portal"}, baseTime.Add(30*time.Minute), nil)
		status, code, admitted, _, _ := run(getMe, "csess_bad", nil, &row, baseTime, true)
		require.Equal(t, http.StatusUnauthorized, status)
		require.Equal(t, string(billing.CodeAuthenticationRequired), code)
		require.False(t, admitted)
	})

	t.Run("unknown valid-shape csess rejected", func(t *testing.T) {
		otherSecret, _, err := customersession.NewSecret()
		require.NoError(t, err)
		row := makeRow([]string{"portal"}, baseTime.Add(30*time.Minute), nil)
		status, code, admitted, _, _ := run(getMe, otherSecret, nil, &row, baseTime, true)
		require.Equal(t, http.StatusUnauthorized, status)
		require.Equal(t, string(billing.CodeAuthenticationRequired), code)
		require.False(t, admitted)
	})

	t.Run("revoked session returns 401 credential_revoked before merchant checks", func(t *testing.T) {
		revAt := baseTime.Add(1 * time.Minute)
		row := makeRow([]string{"portal"}, baseTime.Add(30*time.Minute), &revAt)
		status, code, admitted, _, _ := run(getMe, secret, func(req *http.Request) {
			req.Header.Set(merchant.ExpectedHeader, otherMid.String())
		}, &row, baseTime.Add(2*time.Minute), false)
		require.Equal(t, http.StatusUnauthorized, status)
		require.Equal(t, string(billing.CodeCredentialRevoked), code)
		require.False(t, admitted)
	})

	t.Run("expired session returns 401 credential_expired before merchant checks", func(t *testing.T) {
		exp := baseTime.Add(30 * time.Minute)
		row := makeRow([]string{"portal"}, exp, nil)
		status, code, admitted, _, _ := run(getMe, secret, func(req *http.Request) {
			req.Header.Set(merchant.ExpectedHeader, otherMid.String())
		}, &row, exp, false)
		require.Equal(t, http.StatusUnauthorized, status)
		require.Equal(t, string(billing.CodeCredentialExpired), code)
		require.False(t, admitted)
	})

	t.Run("sensitive customer route refuses csess token", func(t *testing.T) {
		sensitiveRoute := Route{Method: POST, Path: "/v1/me/subscriptions/{id}/cancel", Group: Customer, Auth: AuthCustomer, Sensitive: true}
		row := makeRow([]string{"portal"}, baseTime.Add(30*time.Minute), nil)
		status, code, admitted, _, _ := run(sensitiveRoute, secret, nil, &row, baseTime, true)
		require.Equal(t, http.StatusForbidden, status)
		require.Equal(t, string(billing.CodeStepUpUnavailable), code)
		require.False(t, admitted)
	})

	t.Run("read_only allows GET and rejects POST", func(t *testing.T) {
		row := makeRow([]string{"read_only"}, baseTime.Add(30*time.Minute), nil)
		status, _, admitted, _, _ := run(getMe, secret, nil, &row, baseTime, true)
		require.Equal(t, http.StatusOK, status)
		require.True(t, admitted)

		status, code, admitted, _, _ := run(cancelSub, secret, nil, &row, baseTime, true)
		require.Equal(t, http.StatusForbidden, status)
		require.Equal(t, string(billing.CodePermissionRequired), code)
		require.False(t, admitted)
	})

	t.Run("checkout-only rejects portal-only routes", func(t *testing.T) {
		row := makeRow([]string{"checkout"}, baseTime.Add(30*time.Minute), nil)
		status, _, admitted, _, _ := run(createCheckout, secret, nil, &row, baseTime, true)
		require.Equal(t, http.StatusOK, status)
		require.True(t, admitted)

		status, code, admitted, _, _ := run(getMe, secret, nil, &row, baseTime, true)
		require.Equal(t, http.StatusForbidden, status)
		require.Equal(t, string(billing.CodePermissionRequired), code)
		require.False(t, admitted)
	})

	t.Run("customer discount routes enforce read_only, checkout, and portal scopes", func(t *testing.T) {
		listDiscounts := Route{Method: GET, Path: "/v1/me/discounts", Group: Customer, Auth: AuthCustomer}
		claimDiscount := Route{Method: POST, Path: "/v1/me/discounts/claim", Group: Customer, Auth: AuthCustomer}

		readOnly := makeRow([]string{"read_only"}, baseTime.Add(30*time.Minute), nil)
		status, _, admitted, _, _ := run(listDiscounts, secret, nil, &readOnly, baseTime, true)
		require.Equal(t, http.StatusOK, status)
		require.True(t, admitted)

		status, code, admitted, _, _ := run(claimDiscount, secret, nil, &readOnly, baseTime, true)
		require.Equal(t, http.StatusForbidden, status)
		require.Equal(t, string(billing.CodePermissionRequired), code)
		require.False(t, admitted)

		checkoutOnly := makeRow([]string{"checkout"}, baseTime.Add(30*time.Minute), nil)
		status, _, admitted, _, _ = run(listDiscounts, secret, nil, &checkoutOnly, baseTime, true)
		require.Equal(t, http.StatusOK, status)
		require.True(t, admitted)

		status, _, admitted, _, _ = run(claimDiscount, secret, nil, &checkoutOnly, baseTime, true)
		require.Equal(t, http.StatusOK, status)
		require.True(t, admitted)

		portalOnly := makeRow([]string{"portal"}, baseTime.Add(30*time.Minute), nil)
		status, _, admitted, _, _ = run(listDiscounts, secret, nil, &portalOnly, baseTime, true)
		require.Equal(t, http.StatusOK, status)
		require.True(t, admitted)

		status, _, admitted, _, _ = run(claimDiscount, secret, nil, &portalOnly, baseTime, true)
		require.Equal(t, http.StatusOK, status)
		require.True(t, admitted)
	})

	t.Run("cross-merchant context binding rejected", func(t *testing.T) {
		row := makeRow([]string{"portal"}, baseTime.Add(30*time.Minute), nil)
		status, code, admitted, _, _ := run(getMe, secret, func(req *http.Request) {
			*req = *req.WithContext(merchant.WithID(req.Context(), otherMid))
		}, &row, baseTime, true)
		require.Equal(t, http.StatusPreconditionFailed, status)
		require.Equal(t, string(billing.CodeMerchantMismatch), code)
		require.False(t, admitted)
	})

	t.Run("cross-merchant expected header rejected", func(t *testing.T) {
		row := makeRow([]string{"portal"}, baseTime.Add(30*time.Minute), nil)
		status, code, admitted, _, _ := run(getMe, secret, func(req *http.Request) {
			req.Header.Set(merchant.ExpectedHeader, otherMid.String())
		}, &row, baseTime, true)
		require.Equal(t, http.StatusPreconditionFailed, status)
		require.Equal(t, string(billing.CodeMerchantMismatch), code)
		require.False(t, admitted)
	})

	t.Run("inactive merchant returns merchant_unresolved", func(t *testing.T) {
		row := makeRow([]string{"portal"}, baseTime.Add(30*time.Minute), nil)
		status, code, admitted, _, _ := run(getMe, secret, nil, &row, baseTime, false)
		require.Equal(t, http.StatusForbidden, status)
		require.Equal(t, string(billing.CodeMerchantUnresolved), code)
		require.False(t, admitted)
	})

	t.Run("csess token refused on non-customer routes before host Authenticator", func(t *testing.T) {
		called := false
		hostAuth := authFunc(func(*http.Request) (billingauth.Verified, error) {
			called = true
			return stubVerified{}, nil
		})
		adminRoute := Route{Method: GET, Path: "/v1/customers", Group: Admin, Auth: AuthMerchant, Level: LevelRead}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(GET, "/v1/customers", nil)
		req.Header.Add("Authorization", "Bearer other-token")
		req.Header.Add("Authorization", "Bearer "+secret)
		r := httprequest.New(slog.Default(), rec, req, nil)
		verify(adminRoute, hostAuth)(func(*httprequest.Request) {
			t.Fatal("admin handler must never run with csess_ token")
		})(r)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.False(t, called)
	})
}

type authFunc func(*http.Request) (billingauth.Verified, error)

func (f authFunc) Authenticate(r *http.Request) (billingauth.Verified, error) { return f(r) }
