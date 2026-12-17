package middleware

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/captcha"
	"github.com/open-rails/openrails/internal/http/request"
)

func TestRateLimitHTTPDynamicHotReload(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	state := abusestate.New(logger, nil)
	challenges := captcha.NewChallengeStore(logger, state)

	var cfgPtr atomic.Pointer[billing.Config]
	initial := billing.DefaultConfig()
	initial.RateLimits.Purchase = &billing.RateLimit{RequestsPerMinute: 1}
	cfgPtr.Store(&initial)

	mw := RateLimitHTTPDynamic(logger, cfgPtr.Load, state, challenges, nil)
	handler := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	send := func() int {
		req := httptest.NewRequest(http.MethodPost, "/v1/me/checkout-sessions/pay", nil)
		req.RemoteAddr = "203.0.113.10:12345"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := send(); code != http.StatusOK {
		t.Fatalf("first request = %d, want 200", code)
	}
	if code := send(); code != http.StatusTooManyRequests {
		t.Fatalf("second request at limit 1 = %d, want 429", code)
	}

	// Hot-reload rate_limits.purchase to 5 without rebuilding middleware!
	updated := billing.DefaultConfig()
	updated.RateLimits.Purchase = &billing.RateLimit{RequestsPerMinute: 5}
	cfgPtr.Store(&updated)

	if code := send(); code != http.StatusOK {
		t.Fatalf("request after hot-reload to limit 5 = %d, want 200", code)
	}
}

func TestPayURLRateLimitNilRuntimeDoesNotPanic(t *testing.T) {
	mw := PayURLRateLimit(nil, "pay-url-read", PayURLReadsPerMinute, func(*request.Request) string {
		return "doc_1"
	})
	called := false
	h := mw(func(*request.Request) { called = true })
	req := httptest.NewRequest(http.MethodGet, "/v1/me/invoices/in_1", nil)
	h(request.New(slog.New(slog.DiscardHandler), httptest.NewRecorder(), req, nil))
	if !called {
		t.Fatal("expected next handler to run when runtime is nil")
	}
}

func TestVerifierCacheReusesUntilConfigChanges(t *testing.T) {
	cache := newVerifierCache()
	cfg1 := billing.CaptchaAccount{Provider: "turnstile", SiteKey: "site1", SecretKey: "sec1"}
	v1 := cache.get(cfg1)
	v2 := cache.get(cfg1)
	if v1 != v2 {
		t.Fatal("expected same verifier instance for unchanged captcha config")
	}
	cfg2 := billing.CaptchaAccount{Provider: "turnstile", SiteKey: "site2", SecretKey: "sec2"}
	v3 := cache.get(cfg2)
	if v3 == v1 {
		t.Fatal("expected new verifier instance after captcha config change")
	}
}
