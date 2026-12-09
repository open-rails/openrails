package routes

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/modules/metrics"
	"github.com/open-rails/openrails/internal/signals"
)

type metricsGateCaller struct {
	ident  billingauth.Identity
	bound  billingauth.Scope
	target *billingauth.Target
	perms  map[billingauth.Scope]map[string]bool
	canErr map[string]error
}

type metricsGateCallers struct {
	rootScope       billingauth.Scope
	merchantScope   billingauth.Scope
	merchant        metricsGateCaller
	operator        metricsGateCaller
	rootConfigOnly  metricsGateCaller
	host            metricsGateCaller
	authOutage      metricsGateCaller
	unboundOperator metricsGateCaller
}

func newMetricsGateCallers(mid billing.MerchantID) metricsGateCallers {
	rootScope := billingauth.Scope{Authority: "https://auth.example", ID: "root"}
	merchantScope := billingauth.Scope{Authority: "https://auth.example", ID: mid.String()}
	merchantCaller := metricsGateCaller{
		ident: billingauth.Identity{
			Issuer:      "https://auth.example",
			Subject:     "user-merchant",
			SubjectKind: billingauth.SubjectUser,
			Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "user-merchant"},
		},
		bound: merchantScope,
		perms: map[billingauth.Scope]map[string]bool{
			merchantScope: {
				string(billing.MerchantMetricsRead):  true,
				string(billing.MerchantConfigManage): true,
			},
		},
	}
	return metricsGateCallers{
		rootScope:     rootScope,
		merchantScope: merchantScope,
		merchant:      merchantCaller,
		operator: metricsGateCaller{
			ident: billingauth.Identity{
				Issuer:      "https://auth.example",
				Subject:     "user-operator",
				SubjectKind: billingauth.SubjectUser,
				Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "user-operator"},
			},
			bound: merchantScope,
			perms: map[billingauth.Scope]map[string]bool{
				rootScope: {
					string(billing.RootMetricsRead):  true,
					string(billing.RootConfigManage): true,
				},
			},
		},
		rootConfigOnly: metricsGateCaller{
			ident: billingauth.Identity{
				Issuer:      "https://auth.example",
				Subject:     "user-root-config-only",
				SubjectKind: billingauth.SubjectUser,
				Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "user-root-config-only"},
			},
			bound: merchantScope,
			perms: map[billingauth.Scope]map[string]bool{
				rootScope: {
					string(billing.RootConfigManage): true,
				},
			},
		},
		host: metricsGateCaller{
			ident: billingauth.Identity{
				Issuer:      billingauth.HostIssuer,
				Subject:     hostSubject,
				SubjectKind: billingauth.SubjectApplication,
				Invoker:     billingauth.Invoker{Issuer: billingauth.HostIssuer, ID: hostSubject},
			},
			target: &billingauth.Target{MerchantID: mid},
			perms: map[billingauth.Scope]map[string]bool{
				merchantScope: {
					string(billing.MerchantMetricsRead):  true,
					string(billing.MerchantConfigManage): true,
				},
			},
		},
		authOutage: metricsGateCaller{
			ident: merchantCaller.ident,
			bound: merchantScope,
			perms: merchantCaller.perms,
			canErr: map[string]error{
				string(billing.RootMetricsRead): errors.New("auth service down"),
			},
		},
		unboundOperator: metricsGateCaller{
			ident: billingauth.Identity{
				Issuer:      "https://auth.example",
				Subject:     "user-root-unbound",
				SubjectKind: billingauth.SubjectUser,
				Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "user-root-unbound"},
			},
			perms: map[billingauth.Scope]map[string]bool{
				rootScope: {
					string(billing.RootMetricsRead): true,
				},
			},
		},
	}
}

func (c metricsGateCaller) authenticator(rootScope billingauth.Scope) billingauth.Authenticator {
	v := &metricsStubVerified{
		ident:  c.ident,
		bound:  c.bound,
		perms:  c.perms,
		canErr: c.canErr,
	}
	if c.target != nil {
		v.MerchantBinding = billingauth.BindsMerchant(*c.target)
	}
	return metricsStubAuth{root: rootScope, v: v}
}

func TestMetricsSchemaAndPaymentHealthGates(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	callers := newMetricsGateCallers(mid)
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)

	wantOps := map[string]bool{
		"unconfirmed_mrr":                   true,
		"verification_pressure":             true,
		"verification_pressure_age_seconds": true,
		"webhook_drift_events":              true,
		"webhook_rejects":                   true,
		"webhook_silence_age_seconds":       true,
	}

	t.Run("GET /v1/metrics/schema hides GroupOps from merchant and exposes them to operator and host", func(t *testing.T) {
		route := declared(t, "GET /v1/metrics/schema")
		execSchema := func(caller metricsGateCaller) *httptest.ResponseRecorder {
			rt := &app.Runtime{}
			env := &Env{
				Runtime: rt,
				Options: Options{Auth: caller.authenticator(callers.rootScope)},
				live:    func(context.Context, billing.MerchantID) (bool, error) { return true, nil },
				clock:   func() time.Time { return now },
			}
			handler := env.Guarded(route)
			mws := env.staffGates(route)
			for i := len(mws) - 1; i >= 0; i-- {
				handler = mws[i](handler)
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(route.Method, route.Path, nil)
			handler(httprequest.New(slog.New(slog.DiscardHandler), rec, req, rt))
			return rec
		}

		rec := execSchema(callers.merchant)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var bizSchema billing.MetricsSchema
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &bizSchema))
		var hasOpenIncidents, hasMRR bool
		for _, m := range bizSchema.Measures {
			require.NotEqual(t, metrics.GroupOps, m.Group, "merchant schema leaked ops measure %q", m.Name)
			require.False(t, wantOps[m.Name], "merchant schema leaked ops measure %q", m.Name)
			if m.Name == "open_incidents" {
				hasOpenIncidents = true
			}
			if m.Name == "mrr" {
				hasMRR = true
			}
		}
		require.True(t, hasOpenIncidents, "merchant schema must include open_incidents")
		require.True(t, hasMRR, "merchant schema must include business measures")

		for name, caller := range map[string]metricsGateCaller{"operator": callers.operator, "host": callers.host} {
			rec := execSchema(caller)
			require.Equal(t, http.StatusOK, rec.Code, "%s: %s", name, rec.Body.String())
			var fullSchema billing.MetricsSchema
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &fullSchema))
			gotOps := map[string]bool{}
			for _, m := range fullSchema.Measures {
				if m.Group == metrics.GroupOps {
					gotOps[m.Name] = true
				}
			}
			require.Equal(t, wantOps, gotOps, "%s schema ops measures", name)
		}

		rec = execSchema(callers.authOutage)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), string(billing.CodeAuthorizationUnavailable))
	})

	t.Run("GET /v1/deployment/payment-health is root:metrics:read only and rejects merchant callers", func(t *testing.T) {
		route := declared(t, "GET /v1/deployment/payment-health")
		require.Equal(t, AuthRoot, route.Auth)
		require.Equal(t, Pair{Root: billing.RootMetricsRead}, route.Needs())
		require.True(t, route.NoConn)

		execRoot := func(caller metricsGateCaller, query string) *httptest.ResponseRecorder {
			rt := &app.Runtime{}
			env := &Env{
				Runtime: rt,
				Options: Options{Auth: caller.authenticator(callers.rootScope)},
				live:    func(context.Context, billing.MerchantID) (bool, error) { return true, nil },
				clock:   func() time.Time { return now },
				opsPaymentHealth: func(_ context.Context, at time.Time, last string) (billing.DeploymentPaymentHealth, error) {
					lbl, dur, err := signals.ParseDeploymentHealthWindow(last)
					if err != nil {
						return billing.DeploymentPaymentHealth{}, err
					}
					return billing.DeploymentPaymentHealth{
						Window:            billing.DeploymentPaymentHealthWindow{From: at.Add(-dur), To: at, Last: lbl},
						Rails:             []billing.DeploymentRailHealth{},
						PortalFailures:    []billing.DeploymentPortalFailureSummary{},
						CheckoutFunnel:    []billing.DeploymentSurfaceFunnel{},
						DegradedMerchants: []billing.DeploymentDegradedMerchant{},
					}, nil
				},
			}
			handler := env.Guarded(route)
			mws := env.gates(route)
			for i := len(mws) - 1; i >= 0; i-- {
				handler = mws[i](handler)
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(route.Method, route.Path+query, strings.NewReader(""))
			handler(httprequest.New(slog.New(slog.DiscardHandler), rec, req, rt))
			return rec
		}

		rec := execRoot(callers.merchant, "?last=24h")
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), string(billing.CodePermissionRequired))

		rec = execRoot(callers.rootConfigOnly, "?last=24h")
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), string(billing.CodePermissionRequired))

		rec = execRoot(callers.authOutage, "?last=24h")
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), string(billing.CodeAuthorizationUnavailable))

		for name, caller := range map[string]metricsGateCaller{"unbound operator": callers.unboundOperator, "bound operator": callers.operator} {
			rec = execRoot(caller, "")
			require.Equal(t, http.StatusOK, rec.Code, "%s: %s", name, rec.Body.String())
			var got billing.DeploymentPaymentHealth
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			require.Equal(t, "24h", got.Window.Last)
			require.NotNil(t, got.Rails)
			require.NotNil(t, got.PortalFailures)
			require.NotNil(t, got.CheckoutFunnel)
			require.NotNil(t, got.DegradedMerchants)
		}

		rec = execRoot(callers.unboundOperator, "?last=99d")
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), string(billing.CodeInvalidParam))
	})
}

type metricsStubAuth struct {
	root billingauth.Scope
	v    billingauth.Verified
}

func (a metricsStubAuth) Authenticate(*http.Request) (billingauth.Verified, error) { return a.v, nil }
func (a metricsStubAuth) RootScope(context.Context) (billingauth.Scope, error)     { return a.root, nil }

type metricsStubVerified struct {
	billingauth.MerchantBinding
	ident  billingauth.Identity
	bound  billingauth.Scope
	perms  map[billingauth.Scope]map[string]bool
	canErr map[string]error
}

func (v *metricsStubVerified) Identity() billingauth.Identity { return v.ident }
func (v *metricsStubVerified) BoundScope() billingauth.Scope  { return v.bound }
func (v *metricsStubVerified) Can(_ context.Context, scope billingauth.Scope, perm string) (bool, error) {
	if err, ok := v.canErr[perm]; ok {
		return false, err
	}
	return v.perms[scope][perm], nil
}
