package embedhttp

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/http/router"
)

func TestRouteRecorderTracksBrowserAndNativeTables(t *testing.T) {
	var rec RouteRecorder
	table := &router.Table{Log: slog.Default()}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	for _, r := range []struct {
		pattern string
		browser bool
	}{
		{"GET /{$}", false},
		{"GET /health/live", false},
		{"GET /v1/config", true},
		{"POST /v1/webhooks/stripe/{account_id}", false},
	} {
		table.Handle(r.pattern, ok)
		if r.browser {
			rec.RecordBrowser(r.pattern)
		} else {
			rec.Record(r.pattern)
		}
	}

	require.Equal(t, []string{
		"GET /{$}",
		"GET /health/live",
		"GET /v1/config",
		"POST /v1/webhooks/stripe/{account_id}",
	}, rec.Patterns())

	// Browser matching is path-based so OPTIONS preflight matches GET-only routes.
	require.True(t, rec.MatchBrowser(httptest.NewRequest(http.MethodOptions, "/v1/config", nil)))
	require.False(t, rec.MatchBrowser(httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe/acct_1", nil)))

	native := rec.NativeTable(table, "/{$}", "/health/live")
	require.Len(t, native.Entries, 2)
	require.Equal(t, "/v1/config", native.Entries[0].Path)
	require.True(t, native.Entries[0].Browser)
	require.Equal(t, "/v1/webhooks/stripe/{account_id}", native.Entries[1].Path)
	require.False(t, native.Entries[1].Browser)

	rec.MarkBrowser(table)
	require.False(t, table.Entries[0].Browser)
	require.True(t, table.Entries[2].Browser)
	require.False(t, table.Entries[3].Browser)
}

func TestSurfaceStackEmbeddedAndStandaloneOptions(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var rateCalls atomic.Int32
	countingLimiter := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rateCalls.Add(1)
			next.ServeHTTP(w, r)
		})
	}

	var rec RouteRecorder
	table := &router.Table{Log: logger}
	var sawCookie string
	table.Handle("GET /v1/config", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawCookie = r.Header.Get("Cookie")
		w.WriteHeader(http.StatusOK)
	}))
	rec.RecordBrowser("GET /v1/config")
	table.Handle("GET /auth/session", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawCookie = r.Header.Get("Cookie")
		w.WriteHeader(http.StatusOK)
	}))
	rec.Record("GET /auth/session")
	table.Handle("GET /health/live", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec.Record("GET /health/live")

	// Standalone stack: access logging (skipping /health/live) + custom credentials bypassing /auth.
	authBypass := func(next http.Handler) http.Handler {
		billing := billingauth.ExplicitCredentials(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/auth" || strings.HasPrefix(r.URL.Path, "/auth/") {
				next.ServeHTTP(w, r)
				return
			}
			billing.ServeHTTP(w, r)
		})
	}
	stack := SurfaceStack{
		Log:          logger,
		RequestLog:   true,
		SkipLogPaths: []string{"/health/live"},
		Credentials:  authBypass,
		RateLimit:    countingLimiter,
	}
	handler := stack.WrapHandler(table.Handler(), rec.MatchBrowser)

	// Browser route gets CORS headers and cookies stripped.
	req := httptest.NewRequest(http.MethodGet, "/v1/config", nil)
	req.Header.Set("Cookie", "session=secret")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	require.Equal(t, http.StatusOK, res.Code)
	require.Equal(t, "*", res.Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, "nosniff", res.Header().Get("X-Content-Type-Options"))
	require.Empty(t, sawCookie, "billing routes strip ambient cookies")
	require.Contains(t, logs.String(), `"/v1/config"`)

	// OPTIONS preflight on browser route returns 204 without invoking rate limiter.
	before := rateCalls.Load()
	optRes := httptest.NewRecorder()
	handler.ServeHTTP(optRes, httptest.NewRequest(http.MethodOptions, "/v1/config", nil))
	require.Equal(t, http.StatusNoContent, optRes.Code)
	require.Equal(t, "*", optRes.Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, before, rateCalls.Load())

	// Auth route skips CORS and preserves cookies via custom Credentials.
	authReq := httptest.NewRequest(http.MethodGet, "/auth/session", nil)
	authReq.Header.Set("Cookie", "refresh=ok")
	authRes := httptest.NewRecorder()
	handler.ServeHTTP(authRes, authReq)
	require.Equal(t, http.StatusOK, authRes.Code)
	require.Empty(t, authRes.Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, "refresh=ok", sawCookie)

	// Skipped health path is not logged.
	logs.Reset()
	healthRes := httptest.NewRecorder()
	handler.ServeHTTP(healthRes, httptest.NewRequest(http.MethodGet, "/health/live", nil))
	require.Equal(t, http.StatusOK, healthRes.Code)
	require.Empty(t, logs.String())

	// WrapTable registers explicit OPTIONS entries for browser routes only.
	native := rec.NativeTable(table, "/health/live")
	stack.WrapTable(native)
	var methods []string
	for _, e := range native.Entries {
		methods = append(methods, e.Method+" "+e.Path)
	}
	require.Equal(t, []string{
		"GET /v1/config",
		"GET /auth/session",
		"OPTIONS /v1/config",
	}, methods)
}
