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
	auth "github.com/open-rails/authkit/auth"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/http/router"
)

type staffStepUpVerified struct {
	ident        billingauth.Identity
	bound        billingauth.Scope
	perms        map[string]bool
	recentErr    error
	recentCalled int
}

func (v *staffStepUpVerified) Identity() billingauth.Identity { return v.ident }
func (v *staffStepUpVerified) BoundScope() billingauth.Scope  { return v.bound }
func (v *staffStepUpVerified) Can(_ context.Context, scope billingauth.Scope, permission string) (bool, error) {
	return v.perms[scope.ID+":"+permission], nil
}
func (v *staffStepUpVerified) CheckRecentSignIn(context.Context) error {
	v.recentCalled++
	return v.recentErr
}

type staffStepUpVerifiedNoChecker struct {
	ident billingauth.Identity
	bound billingauth.Scope
	perms map[string]bool
}

func (v *staffStepUpVerifiedNoChecker) Identity() billingauth.Identity { return v.ident }
func (v *staffStepUpVerifiedNoChecker) BoundScope() billingauth.Scope  { return v.bound }
func (v *staffStepUpVerifiedNoChecker) Can(_ context.Context, scope billingauth.Scope, permission string) (bool, error) {
	return v.perms[scope.ID+":"+permission], nil
}

type staffStepUpAuth struct {
	root     billingauth.Scope
	verified billingauth.Verified
}

func (a staffStepUpAuth) Authenticate(*http.Request) (billingauth.Verified, error) {
	return a.verified, nil
}
func (a staffStepUpAuth) RootScope(context.Context) (billingauth.Scope, error) {
	return a.root, nil
}
func (a staffStepUpAuth) KnownPermission(string) bool { return true }

func TestRouteStaffWrite(t *testing.T) {
	refund, ok := routeByKey("POST /v1/payments/{id}/refunds")
	require.True(t, ok)
	require.True(t, refund.StaffWrite())

	listPayments, ok := routeByKey("GET /v1/payments")
	require.True(t, ok)
	require.False(t, listPayments.StaffWrite())

	metricsQuery, ok := routeByKey("POST /v1/metrics/query")
	require.True(t, ok)
	require.False(t, metricsQuery.StaffWrite())

	subPreview, ok := routeByKey("POST /v1/subscriptions/{id}/change/preview")
	require.True(t, ok)
	require.False(t, subPreview.StaffWrite())

	customerCancel, ok := routeByKey("POST /v1/me/subscriptions/{id}/cancel")
	require.True(t, ok)
	require.False(t, customerCancel.StaffWrite())
}

func TestStaffWriteRecentSignInGate(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	rootScope := billingauth.Scope{Authority: "https://auth.example", ID: "root"}
	merchantScope := billingauth.Scope{Authority: "https://auth.example", ID: mid.String()}
	ident := billingauth.Identity{
		Issuer:      "https://auth.example",
		Subject:     "staff-1",
		SubjectKind: billingauth.SubjectUser,
		Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "staff-1"},
		Credential:  billingauth.Credential{Kind: billingauth.CredentialAccessToken},
	}
	stepUpChallenge := &auth.Challenge{
		Err:    auth.ErrStepUpRequired,
		MaxAge: 15 * time.Minute,
		Metadata: map[string]any{
			"step_up_methods": []string{"2fa", "passkey"},
			"max_age_seconds": 900,
		},
	}

	run := func(route Route, requireStepUp bool, verified billingauth.Verified, hostPrincipal bool) (*httptest.ResponseRecorder, bool) {
		env := &Env{
			Options: Options{
				Auth:                              staffStepUpAuth{root: rootScope, verified: verified},
				RequireRecentSignInForStaffWrites: requireStepUp,
			},
			live: func(context.Context, billing.MerchantID) (bool, error) { return true, nil },
			Log:  slog.New(slog.DiscardHandler),
		}
		var mws []router.Middleware
		if route.Auth == AuthRoot {
			mws = env.rootGates(route)
		} else {
			mws = env.staffGates(route)
		}
		reached := false
		h := func(r *httprequest.Request) {
			reached = true
			r.Status(http.StatusOK)
		}
		for i := len(mws) - 1; i >= 0; i-- {
			h = mws[i](h)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(route.Method, route.Path, nil)
		if hostPrincipal {
			req = req.WithContext(billingauth.WithHostPrincipal(req.Context(), &billingauth.HostPrincipal{}))
		}
		r := httprequest.New(env.Log, rec, req, nil)
		h(r)
		return rec, reached
	}

	refundRoute, ok := routeByKey("POST /v1/payments/{id}/refunds")
	require.True(t, ok)
	listRoute, ok := routeByKey("GET /v1/payments")
	require.True(t, ok)
	metricsRoute, ok := routeByKey("POST /v1/metrics/query")
	require.True(t, ok)
	deploymentConfigRoute, ok := routeByKey("PATCH /v1/deployment/configuration")
	require.True(t, ok)

	t.Run("default disabled allows stale billing writer on staff write", func(t *testing.T) {
		v := &staffStepUpVerified{
			ident:     ident,
			bound:     merchantScope,
			perms:     map[string]bool{rootScope.ID + ":" + string(billing.RootCustomerManage): true},
			recentErr: stepUpChallenge,
		}
		rec, reached := run(refundRoute, false, v, false)
		require.True(t, reached)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, 0, v.recentCalled)
	})

	t.Run("enabled refuses stale billing writer with 401 step_up_required and challenge metadata", func(t *testing.T) {
		v := &staffStepUpVerified{
			ident:     ident,
			bound:     merchantScope,
			perms:     map[string]bool{rootScope.ID + ":" + string(billing.RootCustomerManage): true},
			recentErr: stepUpChallenge,
		}
		rec, reached := run(refundRoute, true, v, false)
		require.False(t, reached)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.Equal(t, 1, v.recentCalled)
		require.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="insufficient_user_authentication"`)
		require.Contains(t, rec.Header().Get("WWW-Authenticate"), `max_age="900"`)

		var body struct {
			Error struct {
				Code     string         `json:"code"`
				Metadata map[string]any `json:"metadata"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, string(billing.CodeStepUpRequired), body.Error.Code)
		require.Equal(t, []any{"2fa", "passkey"}, body.Error.Metadata["step_up_methods"])
	})

	t.Run("enabled allows fresh billing writer on staff write", func(t *testing.T) {
		v := &staffStepUpVerified{
			ident: ident,
			bound: merchantScope,
			perms: map[string]bool{rootScope.ID + ":" + string(billing.RootCustomerManage): true},
		}
		rec, reached := run(refundRoute, true, v, false)
		require.True(t, reached)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, 1, v.recentCalled)
	})

	t.Run("enabled allows stale billing writer on GET reads and read-only POST queries", func(t *testing.T) {
		v := &staffStepUpVerified{
			ident: ident,
			bound: merchantScope,
			perms: map[string]bool{
				rootScope.ID + ":" + string(billing.RootCustomerRead): true,
				rootScope.ID + ":" + string(billing.RootMetricsRead):  true,
			},
			recentErr: stepUpChallenge,
		}
		rec, reached := run(listRoute, true, v, false)
		require.True(t, reached)
		require.Equal(t, http.StatusOK, rec.Code)

		rec, reached = run(metricsRoute, true, v, false)
		require.True(t, reached)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, 0, v.recentCalled)
	})

	t.Run("enabled still returns 403 permission_required for unauthorized caller before checking recent sign-in", func(t *testing.T) {
		v := &staffStepUpVerified{
			ident:     ident,
			bound:     merchantScope,
			perms:     map[string]bool{rootScope.ID + ":" + string(billing.RootCustomerRead): true},
			recentErr: stepUpChallenge,
		}
		rec, reached := run(refundRoute, true, v, false)
		require.False(t, reached)
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.Equal(t, 0, v.recentCalled)
	})

	t.Run("enabled returns 403 step_up_unavailable when credential cannot prove recent sign-in", func(t *testing.T) {
		v := &staffStepUpVerifiedNoChecker{
			ident: ident,
			bound: merchantScope,
			perms: map[string]bool{rootScope.ID + ":" + string(billing.RootCustomerManage): true},
		}
		rec, reached := run(refundRoute, true, v, false)
		require.False(t, reached)
		require.Equal(t, http.StatusForbidden, rec.Code)
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, string(billing.CodeStepUpUnavailable), body.Error.Code)
	})

	t.Run("enabled enforces step-up on root write routes for humans while allowing in-process host", func(t *testing.T) {
		v := &staffStepUpVerified{
			ident:     ident,
			perms:     map[string]bool{rootScope.ID + ":" + string(billing.RootDeploymentConfigManage): true},
			recentErr: stepUpChallenge,
		}
		rec, reached := run(deploymentConfigRoute, true, v, false)
		require.False(t, reached)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.Equal(t, 1, v.recentCalled)

		hostIdent := billingauth.Identity{
			Issuer:      billingauth.HostIssuer,
			Subject:     hostSubject,
			SubjectKind: billingauth.SubjectApplication,
			Invoker:     billingauth.Invoker{Issuer: billingauth.HostIssuer, ID: hostSubject},
		}
		hostV := &staffStepUpVerified{ident: hostIdent, recentErr: stepUpChallenge}
		rec, reached = run(deploymentConfigRoute, true, hostV, true)
		require.True(t, reached)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, 0, hostV.recentCalled)
	})
}
