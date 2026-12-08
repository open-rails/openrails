package routes

import (
	"bufio"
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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/modules/dashboard"
	"github.com/open-rails/openrails/internal/modules/metrics"
	"github.com/open-rails/openrails/internal/signals"
)

func TestMetricsOpsPermissionSeparation(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	rootScopeVal := billingauth.Scope{Authority: "https://auth.example", ID: "root"}
	merchantScopeVal := billingauth.Scope{Authority: "https://auth.example", ID: mid.String()}
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)

	type callerKind struct {
		ident  billingauth.Identity
		bound  billingauth.Scope
		target *billingauth.Target
		perms  map[billingauth.Scope]map[string]bool
		canErr map[string]error
	}

	merchantCaller := callerKind{
		ident: billingauth.Identity{
			Issuer:      "https://auth.example",
			Subject:     "user-merchant",
			SubjectKind: billingauth.SubjectUser,
			Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "user-merchant"},
		},
		bound: merchantScopeVal,
		perms: map[billingauth.Scope]map[string]bool{
			merchantScopeVal: {
				string(billing.MerchantMetricsRead):  true,
				string(billing.MerchantConfigManage): true,
			},
		},
	}

	operatorCaller := callerKind{
		ident: billingauth.Identity{
			Issuer:      "https://auth.example",
			Subject:     "user-operator",
			SubjectKind: billingauth.SubjectUser,
			Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "user-operator"},
		},
		bound: merchantScopeVal,
		perms: map[billingauth.Scope]map[string]bool{
			rootScopeVal: {
				string(billing.RootMetricsRead):  true,
				string(billing.RootConfigManage): true,
			},
		},
	}

	rootConfigOnlyCaller := callerKind{
		ident: billingauth.Identity{
			Issuer:      "https://auth.example",
			Subject:     "user-root-config-only",
			SubjectKind: billingauth.SubjectUser,
			Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "user-root-config-only"},
		},
		bound: merchantScopeVal,
		perms: map[billingauth.Scope]map[string]bool{
			rootScopeVal: {
				string(billing.RootConfigManage): true,
			},
		},
	}

	hostCaller := callerKind{
		ident: billingauth.Identity{
			Issuer:      billingauth.HostIssuer,
			Subject:     hostSubject,
			SubjectKind: billingauth.SubjectApplication,
			Invoker:     billingauth.Invoker{Issuer: billingauth.HostIssuer, ID: hostSubject},
		},
		target: &billingauth.Target{MerchantID: mid},
		perms: map[billingauth.Scope]map[string]bool{
			merchantScopeVal: {
				string(billing.MerchantMetricsRead):  true,
				string(billing.MerchantConfigManage): true,
			},
		},
	}

	authOutageCaller := callerKind{
		ident: merchantCaller.ident,
		bound: merchantScopeVal,
		perms: merchantCaller.perms,
		canErr: map[string]error{
			string(billing.RootMetricsRead): errors.New("auth service down"),
		},
	}

	execRoute := func(t *testing.T, key string, caller callerKind, body string) (*httptest.ResponseRecorder, *fakeMetricsTx) {
		t.Helper()
		route := declared(t, key)
		tx := &fakeMetricsTx{now: now}
		database := db.NewWithPgxTx(slog.New(slog.DiscardHandler), tx)
		rt := &app.Runtime{
			DB:               database,
			MetricsService:   metrics.NewService(database),
			DashboardService: dashboard.NewService(database),
		}
		v := &metricsStubVerified{
			ident:  caller.ident,
			bound:  caller.bound,
			perms:  caller.perms,
			canErr: caller.canErr,
		}
		if caller.target != nil {
			v.MerchantBinding = billingauth.BindsMerchant(*caller.target)
		}
		authImpl := metricsStubAuth{root: rootScopeVal, v: v}
		env := &Env{
			Runtime: rt,
			Options: Options{Auth: authImpl},
			live:    func(context.Context, billing.MerchantID) (bool, error) { return true, nil },
			clock:   func() time.Time { return now },
		}

		handler := env.Guarded(route)
		mws := env.staffGates(route)
		for i := len(mws) - 1; i >= 0; i-- {
			handler = mws[i](handler)
		}

		rec := httptest.NewRecorder()
		httpReq := httptest.NewRequest(route.Method, route.Path, strings.NewReader(body))
		if body != "" {
			httpReq.Header.Set("Content-Type", "application/json")
		}
		r := httprequest.New(slog.New(slog.DiscardHandler), rec, httpReq, rt)
		handler(r)
		return rec, tx
	}

	wantOps := map[string]bool{
		"unconfirmed_mrr":                   true,
		"verification_pressure":             true,
		"verification_pressure_age_seconds": true,
		"webhook_drift_events":              true,
		"webhook_rejects":                   true,
		"webhook_silence_age_seconds":       true,
	}

	t.Run("GET /v1/metrics/schema hides GroupOps from merchant and exposes them to operator and host", func(t *testing.T) {
		rec, _ := execRoute(t, "GET /v1/metrics/schema", merchantCaller, "")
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

		for name, caller := range map[string]callerKind{"operator": operatorCaller, "host": hostCaller} {
			rec, _ := execRoute(t, "GET /v1/metrics/schema", caller, "")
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

		rec, _ = execRoute(t, "GET /v1/metrics/schema", authOutageCaller, "")
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), string(billing.CodeAuthorizationUnavailable))
	})

	t.Run("POST /v1/metrics/query refuses GroupOps for merchant and allows business and operator", func(t *testing.T) {
		for _, body := range []string{
			`{"measures":["webhook_rejects"],"range":{"last":"7d"}}`,
			`{"measures":["unconfirmed_mrr"],"range":{"last":"7d"}}`,
			`{"measures":["mrr","unconfirmed_mrr"],"range":{"last":"7d"}}`,
		} {
			rec, _ := execRoute(t, "POST /v1/metrics/query", merchantCaller, body)
			require.Equal(t, http.StatusForbidden, rec.Code, body+": "+rec.Body.String())
			require.Contains(t, rec.Body.String(), string(billing.CodePermissionRequired))
			require.Contains(t, rec.Body.String(), "operator metrics need root:metrics:read")
		}

		// Business measures (including open_incidents) succeed for merchant.
		for _, body := range []string{
			`{"measures":["open_incidents"],"by":["incident_group"],"range":{"last":"1d"}}`,
			`{"measures":["cash"],"range":{"last":"7d"},"filters":{"currency":["USD"]}}`,
		} {
			rec, _ := execRoute(t, "POST /v1/metrics/query", merchantCaller, body)
			require.Equal(t, http.StatusOK, rec.Code, body+": "+rec.Body.String())
		}

		// Operator and host can query GroupOps measures.
		for name, caller := range map[string]callerKind{"operator": operatorCaller, "host": hostCaller} {
			for _, body := range []string{
				`{"measures":["webhook_rejects"],"range":{"last":"7d"}}`,
				`{"measures":["unconfirmed_mrr"],"range":{"last":"7d"},"filters":{"currency":["USD"]}}`,
			} {
				rec, _ := execRoute(t, "POST /v1/metrics/query", caller, body)
				require.Equal(t, http.StatusOK, rec.Code, "%s %s: %s", name, body, rec.Body.String())
			}
		}

		rec, _ := execRoute(t, "POST /v1/metrics/query", authOutageCaller, `{"measures":["webhook_rejects"],"range":{"last":"7d"}}`)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), string(billing.CodeAuthorizationUnavailable))
	})

	t.Run("POST /v1/metrics/batch refuses GroupOps per-query for merchant and succeeds for operator", func(t *testing.T) {
		batchBody := `{"queries":[
			{"id":"biz","query":{"measures":["open_incidents"],"by":["incident_group"],"range":{"last":"1d"}}},
			{"id":"ops-wh","query":{"measures":["webhook_rejects"],"range":{"last":"7d"}}},
			{"id":"ops-unconf","query":{"measures":["unconfirmed_mrr"],"range":{"last":"7d"},"filters":{"currency":["USD"]}}}
		]}`

		parseLines := func(t *testing.T, body string) map[string]billing.MetricsBatchAnswer {
			t.Helper()
			out := map[string]billing.MetricsBatchAnswer{}
			sc := bufio.NewScanner(strings.NewReader(body))
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" {
					continue
				}
				var ans billing.MetricsBatchAnswer
				require.NoError(t, json.Unmarshal([]byte(line), &ans))
				require.NotNil(t, ans.ID)
				out[*ans.ID] = ans
			}
			require.NoError(t, sc.Err())
			return out
		}

		rec, _ := execRoute(t, "POST /v1/metrics/batch", merchantCaller, batchBody)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		answers := parseLines(t, rec.Body.String())
		require.Len(t, answers, 3)
		require.Nil(t, answers["biz"].Error)
		require.NotNil(t, answers["biz"].Result)
		for _, id := range []string{"ops-wh", "ops-unconf"} {
			require.NotNil(t, answers[id].Error, "expected refusal on %s", id)
			require.Equal(t, billing.CodePermissionRequired, answers[id].Error.Code)
			require.Contains(t, answers[id].Error.Message, "operator metrics need root:metrics:read")
		}

		rec, _ = execRoute(t, "POST /v1/metrics/batch", operatorCaller, batchBody)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		opAnswers := parseLines(t, rec.Body.String())
		require.Len(t, opAnswers, 3)
		for _, id := range []string{"biz", "ops-wh", "ops-unconf"} {
			require.Nil(t, opAnswers[id].Error, "unexpected error on %s: %+v", id, opAnswers[id].Error)
			require.NotNil(t, opAnswers[id].Result)
		}
	})

	t.Run("PUT /v1/dashboard requires root:metrics:read for GroupOps widgets and charts", func(t *testing.T) {
		opsWidget := `{"widgets":[{"id":"w1","title":"Unconfirmed MRR","viz":"kpi","query":{"measures":["unconfirmed_mrr"],"range":{"last":"30d"}},"grid":{"x":0,"y":0,"w":3,"h":3}}]}`
		opsChartWidget := `{"widgets":[{"id":"w1","title":"MRR","viz":"kpi","query":{"measures":["mrr"],"range":{"last":"30d"}},"chart":{"measures":["webhook_rejects"],"label":"Webhook rejects"},"grid":{"x":0,"y":0,"w":3,"h":3}}]}`
		bizWidget := `{"widgets":[{"id":"w1","title":"Open incidents","viz":"kpi","query":{"measures":["open_incidents"],"range":{"last":"1d"}},"grid":{"x":0,"y":0,"w":3,"h":3}}]}`

		for name, body := range map[string]string{"ops query": opsWidget, "ops chart": opsChartWidget} {
			rec, tx := execRoute(t, "PUT /v1/dashboard", merchantCaller, body)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", name, rec.Body.String())
			require.Contains(t, rec.Body.String(), string(billing.CodePermissionRequired))
			require.Contains(t, rec.Body.String(), "operator metrics need root:metrics:read")
			require.False(t, tx.savedDashboard, "%s must not persist dashboard", name)
		}

		// Caller with root:config:manage but WITHOUT root:metrics:read must also be refused.
		rec, tx := execRoute(t, "PUT /v1/dashboard", rootConfigOnlyCaller, opsWidget)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), string(billing.CodePermissionRequired))
		require.Contains(t, rec.Body.String(), "operator metrics need root:metrics:read")
		require.False(t, tx.savedDashboard)

		// Merchant can save business widgets (including open_incidents).
		rec, tx = execRoute(t, "PUT /v1/dashboard", merchantCaller, bizWidget)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.True(t, tx.savedDashboard)

		// Operator with root:metrics:read and host can save GroupOps widgets.
		for name, caller := range map[string]callerKind{"operator": operatorCaller, "host": hostCaller} {
			rec, tx := execRoute(t, "PUT /v1/dashboard", caller, opsWidget)
			require.Equal(t, http.StatusOK, rec.Code, "%s: %s", name, rec.Body.String())
			require.True(t, tx.savedDashboard, "%s should persist dashboard", name)
		}
	})

	t.Run("GET /v1/deployment/payment-health is root:metrics:read only and rejects merchant callers", func(t *testing.T) {
		route := declared(t, "GET /v1/deployment/payment-health")
		require.Equal(t, AuthRoot, route.Auth)
		require.Equal(t, Pair{Root: billing.RootMetricsRead}, route.Needs())
		require.True(t, route.NoConn)

		unboundOperator := callerKind{
			ident: billingauth.Identity{
				Issuer:      "https://auth.example",
				Subject:     "user-root-unbound",
				SubjectKind: billingauth.SubjectUser,
				Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "user-root-unbound"},
			},
			// No BoundScope: simulates direct AuthKit root operator session (auth.authFetch).
			perms: map[billingauth.Scope]map[string]bool{
				rootScopeVal: {
					string(billing.RootMetricsRead): true,
				},
			},
		}

		execRoot := func(t *testing.T, caller callerKind, query string) *httptest.ResponseRecorder {
			t.Helper()
			tx := &fakeMetricsTx{now: now}
			database := db.NewWithPgxTx(slog.New(slog.DiscardHandler), tx)
			rt := &app.Runtime{DB: database}
			v := &metricsStubVerified{
				ident:  caller.ident,
				bound:  caller.bound,
				perms:  caller.perms,
				canErr: caller.canErr,
			}
			if caller.target != nil {
				v.MerchantBinding = billingauth.BindsMerchant(*caller.target)
			}
			env := &Env{
				Runtime: rt,
				Options: Options{Auth: metricsStubAuth{root: rootScopeVal, v: v}},
				live:    func(context.Context, billing.MerchantID) (bool, error) { return true, nil },
				clock:   func() time.Time { return now },
				opsPaymentHealth: func(ctx context.Context, at time.Time, last string) (billing.DeploymentPaymentHealth, error) {
					return signals.DeploymentPaymentHealthWithQueries(ctx, gen.New(tx), at, last)
				},
			}
			handler := env.Guarded(route)
			mws := env.gates(route)
			for i := len(mws) - 1; i >= 0; i-- {
				handler = mws[i](handler)
			}
			rec := httptest.NewRecorder()
			httpReq := httptest.NewRequest(route.Method, route.Path+query, nil)
			r := httprequest.New(slog.New(slog.DiscardHandler), rec, httpReq, rt)
			handler(r)
			return rec
		}

		// Merchant caller holding merchant:metrics:read and merchant:config:manage must be refused 403.
		rec := execRoot(t, merchantCaller, "?last=24h")
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), string(billing.CodePermissionRequired))

		// Root caller holding root:config:manage without root:metrics:read must be refused 403.
		rec = execRoot(t, rootConfigOnlyCaller, "?last=24h")
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), string(billing.CodePermissionRequired))

		// Authorization outage fails closed 503.
		rec = execRoot(t, authOutageCaller, "?last=24h")
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), string(billing.CodeAuthorizationUnavailable))

		// Both unbound and merchant-bound root:metrics:read operators receive 200 with rollup.
		for name, caller := range map[string]callerKind{"unbound operator": unboundOperator, "bound operator": operatorCaller} {
			rec = execRoot(t, caller, "")
			require.Equal(t, http.StatusOK, rec.Code, "%s: %s", name, rec.Body.String())
			var got billing.DeploymentPaymentHealth
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			require.Equal(t, "24h", got.Window.Last)
			require.NotNil(t, got.Rails)
			require.NotNil(t, got.PortalFailures)
			require.NotNil(t, got.CheckoutFunnel)
			require.NotNil(t, got.DegradedMerchants)
		}

		// Invalid trailing window is refused 400 invalid_param.
		rec = execRoot(t, unboundOperator, "?last=99d")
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

// fakeMetricsTx implements pgx.Tx for database-free metrics and dashboard route tests.
type fakeMetricsTx struct {
	now            time.Time
	savedDashboard bool
}

func (f *fakeMetricsTx) Begin(context.Context) (pgx.Tx, error) { return f, nil }
func (f *fakeMetricsTx) Commit(context.Context) error          { return nil }
func (f *fakeMetricsTx) Rollback(context.Context) error        { return nil }
func (f *fakeMetricsTx) Conn() *pgx.Conn                       { return nil }
func (f *fakeMetricsTx) LargeObjects() pgx.LargeObjects        { return pgx.LargeObjects{} }
func (f *fakeMetricsTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults {
	return nil
}
func (f *fakeMetricsTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, nil
}
func (f *fakeMetricsTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, nil
}
func (f *fakeMetricsTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (f *fakeMetricsTx) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return &emptyMetricsRows{}, nil
}
func (f *fakeMetricsTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "set_config") {
		return setConfigRow{}
	}
	if strings.Contains(sql, "UpsertDashboardConfig") {
		f.savedDashboard = true
		mid, _ := args[0].(uuid.UUID)
		layout, _ := args[1].([]byte)
		by, _ := args[2].(*string)
		return dashboardUpsertRow{mid: mid, layout: layout, at: f.now, by: by}
	}
	return errMetricsRow{err: pgx.ErrNoRows}
}

type setConfigRow struct{}

func (setConfigRow) Scan(dest ...any) error {
	if len(dest) == 1 {
		switch d := dest[0].(type) {
		case *string:
			*d = ""
		case **string:
			empty := ""
			*d = &empty
		}
	}
	return nil
}

type errMetricsRow struct{ err error }

func (r errMetricsRow) Scan(...any) error { return r.err }

type dashboardUpsertRow struct {
	mid    uuid.UUID
	layout []byte
	at     time.Time
	by     *string
}

func (r dashboardUpsertRow) Scan(dest ...any) error {
	*(dest[0].(*uuid.UUID)) = r.mid
	*(dest[1].(*[]byte)) = r.layout
	*(dest[2].(*time.Time)) = r.at
	*(dest[3].(**string)) = r.by
	return nil
}

type emptyMetricsRows struct{ pgx.Rows }

func (emptyMetricsRows) Close()                                       {}
func (emptyMetricsRows) Err() error                                   { return nil }
func (emptyMetricsRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (emptyMetricsRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (emptyMetricsRows) Next() bool                                   { return false }
func (emptyMetricsRows) Scan(...any) error                            { return nil }
func (emptyMetricsRows) Values() ([]any, error)                       { return nil, nil }
func (emptyMetricsRows) RawValues() [][]byte                          { return nil }
func (emptyMetricsRows) Conn() *pgx.Conn                              { return nil }
