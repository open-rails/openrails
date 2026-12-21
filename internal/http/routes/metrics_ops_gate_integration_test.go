//go:build integration

package routes

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/db"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/dashboard"
	"github.com/open-rails/openrails/internal/modules/metrics"
	"github.com/open-rails/openrails/internal/signals"
)

func TestMetricsOpsPermissionSeparation(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "routes_metrics_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "metrics-gate-"+uuid.NewString()[:8])
	require.NoError(t, err)

	callers := newMetricsGateCallers(mid)
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)

	execRoute := func(t *testing.T, key string, caller metricsGateCaller, body string) *httptest.ResponseRecorder {
		t.Helper()
		route := declared(t, key)
		rt := &app.Runtime{
			DB:               database,
			MetricsService:   metrics.NewService(database),
			DashboardService: dashboard.NewService(database),
		}
		env := &Env{
			Runtime: rt,
			Options: Options{Auth: caller.authenticator(callers.rootScope)},
			live:    func(context.Context, billing.MerchantID) (bool, error) { return true, nil },
			clock:   func() time.Time { return now },
			opsPaymentHealth: func(ctx context.Context, at time.Time, last string) (billing.DeploymentPaymentHealth, error) {
				return signals.DeploymentPaymentHealth(ctx, database, at, last)
			},
		}
		handler := env.Guarded(route)
		mws := env.staffGates(route)
		if route.Auth == AuthRoot {
			mws = env.gates(route)
		}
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
		return rec
	}

	dashboardExists := func(t *testing.T) bool {
		t.Helper()
		var exists bool
		err := database.DataPool().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing.dashboard_configs WHERE merchant_id = $1)`, mid.UUID()).Scan(&exists)
		require.NoError(t, err)
		return exists
	}

	clearDashboard := func(t *testing.T) {
		t.Helper()
		_, err := database.DataPool().Exec(ctx, `DELETE FROM billing.dashboard_configs WHERE merchant_id = $1`, mid.UUID())
		require.NoError(t, err)
	}

	t.Run("metrics range refusal", func(t *testing.T) {
		rec := execRoute(t, "POST /v1/metrics/query", callers.merchant,
			`{"measures":["cash"],"range":{"from":"2000-01-01","to":"2026-01-01"}}`)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		var response api.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		require.Equal(t, billing.CodeMetricsQueryInvalid, response.Error.Code)
		require.Contains(t, rec.Body.String(), `"code":"range_too_many_buckets"`)
		require.Contains(t, rec.Body.String(), `"param":"range"`)
	})

	t.Run("POST /v1/metrics/query refuses GroupOps for merchant and allows business and operator", func(t *testing.T) {
		for _, body := range []string{
			`{"measures":["webhook_rejects"],"range":{"last":"7d"}}`,
			`{"measures":["unconfirmed_mrr"],"range":{"last":"7d"}}`,
			`{"measures":["mrr","unconfirmed_mrr"],"range":{"last":"7d"}}`,
		} {
			rec := execRoute(t, "POST /v1/metrics/query", callers.merchant, body)
			require.Equal(t, http.StatusForbidden, rec.Code, body+": "+rec.Body.String())
			require.Contains(t, rec.Body.String(), string(billing.CodePermissionRequired))
			require.Contains(t, rec.Body.String(), "operator metrics need root:metrics:read")
		}

		for _, body := range []string{
			`{"measures":["open_incidents"],"by":["incident_group"],"range":{"last":"1d"}}`,
			`{"measures":["cash"],"range":{"last":"7d"},"filters":{"currency":["USD"]}}`,
		} {
			rec := execRoute(t, "POST /v1/metrics/query", callers.merchant, body)
			require.Equal(t, http.StatusOK, rec.Code, body+": "+rec.Body.String())
		}

		for name, caller := range map[string]metricsGateCaller{"operator": callers.operator, "host": callers.host} {
			for _, body := range []string{
				`{"measures":["webhook_rejects"],"range":{"last":"7d"}}`,
				`{"measures":["unconfirmed_mrr"],"range":{"last":"7d"},"filters":{"currency":["USD"]}}`,
			} {
				rec := execRoute(t, "POST /v1/metrics/query", caller, body)
				require.Equal(t, http.StatusOK, rec.Code, "%s %s: %s", name, body, rec.Body.String())
			}
		}

		rec := execRoute(t, "POST /v1/metrics/query", callers.authOutage, `{"measures":["webhook_rejects"],"range":{"last":"7d"}}`)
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

		rec := execRoute(t, "POST /v1/metrics/batch", callers.merchant, batchBody)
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

		rec = execRoute(t, "POST /v1/metrics/batch", callers.operator, batchBody)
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
			clearDashboard(t)
			rec := execRoute(t, "PUT /v1/dashboard", callers.merchant, body)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", name, rec.Body.String())
			require.Contains(t, rec.Body.String(), string(billing.CodePermissionRequired))
			require.Contains(t, rec.Body.String(), "operator metrics need root:metrics:read")
			require.False(t, dashboardExists(t), "%s must not persist dashboard", name)
		}

		clearDashboard(t)
		rec := execRoute(t, "PUT /v1/dashboard", callers.rootConfigOnly, opsWidget)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), string(billing.CodePermissionRequired))
		require.Contains(t, rec.Body.String(), "operator metrics need root:metrics:read")
		require.False(t, dashboardExists(t))

		clearDashboard(t)
		rec = execRoute(t, "PUT /v1/dashboard", callers.merchant, bizWidget)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.True(t, dashboardExists(t))

		for name, caller := range map[string]metricsGateCaller{"operator": callers.operator, "host": callers.host} {
			clearDashboard(t)
			rec := execRoute(t, "PUT /v1/dashboard", caller, opsWidget)
			require.Equal(t, http.StatusOK, rec.Code, "%s: %s", name, rec.Body.String())
			require.True(t, dashboardExists(t), "%s should persist dashboard", name)
		}
	})

	t.Run("GET /v1/deployment/payment-health queries real rollup for root:metrics:read", func(t *testing.T) {
		rec := execRoute(t, "GET /v1/deployment/payment-health", callers.unboundOperator, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var got billing.DeploymentPaymentHealth
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Equal(t, "24h", got.Window.Last)
		require.NotNil(t, got.Rails)
		require.NotNil(t, got.PortalFailures)
		require.NotNil(t, got.CheckoutFunnel)
		require.NotNil(t, got.DegradedMerchants)
	})
}
