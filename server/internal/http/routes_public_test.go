package server

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
)

// The standalone meta routes are mounted with no runtime of their own: they
// log through the server's logger.
func TestStandaloneMetaRoutesLogThroughTheServer(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, nil))
	s := &Server{Log: logger, runtime: &app.Runtime{Log: logger, Config: &billing.Config{}}}
	mux := http.NewServeMux()
	s.registerStandaloneMetaRoutes(mux)
	for path, status := range map[string]int{"/": http.StatusOK, "/nope": http.StatusNotFound, "/health/live": http.StatusOK, "/health/nope": http.StatusNotFound} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != status {
			t.Fatalf("GET %s = %d, want %d: %s", path, rec.Code, status, rec.Body)
		}
	}
	// Starting and draining fail readiness quietly.
	for state, flag := range map[string]*atomic.Bool{"starting": &s.starting, "draining": &s.draining} {
		flag.Store(true)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"service_unavailable"`) || out.Len() != 0 {
			t.Fatalf("%s /health/ready = %d, body %s, logged %q", state, rec.Code, rec.Body.String(), out.String())
		}
		flag.Store(false)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(out.String(), `"msg":"not ready"`) {
		t.Fatalf("not ready /health/ready = %d, logged %q", rec.Code, out.String())
	}
}
