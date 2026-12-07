package engine

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/deploymentdocs"
	"github.com/open-rails/openrails/internal/integrations/vault"
)

type stubPaymentPageDepSource struct {
	rev int64
	env deploymentdocs.Envelope
}

func (m *stubPaymentPageDepSource) Writable() bool    { return true }
func (m *stubPaymentPageDepSource) VaultPath() string { return "secret/data/openrails/deployment" }
func (m *stubPaymentPageDepSource) Load(context.Context) (deploymentdocs.Stored, error) {
	if m.rev == 0 {
		return deploymentdocs.Stored{}, nil
	}
	return deploymentdocs.Stored{Found: true, Revision: m.rev, Envelope: m.env}, nil
}
func (m *stubPaymentPageDepSource) LoadVersion(ctx context.Context, _ int64) (deploymentdocs.Stored, error) {
	return m.Load(ctx)
}
func (m *stubPaymentPageDepSource) Metadata(context.Context) (vault.DocumentMetadata, error) {
	return vault.DocumentMetadata{}, nil
}
func (m *stubPaymentPageDepSource) Put(_ context.Context, env deploymentdocs.Envelope, cas int64) (deploymentdocs.Stored, error) {
	if cas != m.rev {
		return deploymentdocs.Stored{}, &deploymentdocs.CASMismatchError{Expected: cas, Current: m.rev}
	}
	m.rev++
	m.env = env
	return deploymentdocs.Stored{Found: true, Revision: m.rev, Envelope: env}, nil
}

func TestPaymentPageCSPReflectsLiveCaptchaChanges(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	base := billing.DefaultConfig()
	cache := deploymentdocs.NewCache(logger, base, nil, &stubPaymentPageDepSource{})
	defer cache.Close()

	rt := &app.Runtime{
		Log:              logger,
		Config:           &base,
		DB:               &db.DB{Log: logger},
		Clock:            clockwork.NewRealClock(),
		DeploymentConfig: cache,
	}
	assets := fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><html></html>")},
	}
	_, handler, err := newPaymentPage(rt, "https://pay.example.com", assets, nil, func(next http.Handler) http.Handler { return next })
	if err != nil {
		t.Fatalf("newPaymentPage: %v", err)
	}

	getCSP := func() string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "https://pay.example.com/pay/not-found", nil)
		handler.ServeHTTP(rec, req)
		return rec.Header().Get("Content-Security-Policy")
	}

	// Initially captcha is disabled: no Turnstile or hCaptcha origins in CSP.
	csp0 := getCSP()
	if strings.Contains(csp0, "challenges.cloudflare.com") || strings.Contains(csp0, "js.hcaptcha.com") {
		t.Fatalf("initial CSP unexpectedly includes captcha origins: %s", csp0)
	}

	// Enable Turnstile live via Vault deployment config: CSP must update immediately.
	turnstile := "turnstile"
	siteKey := "site-live"
	secretKey := "secret-live"
	if _, err := cache.Update(context.Background(), billing.UpdateDeploymentConfigurationParams{
		Captcha: &billing.CaptchaPatch{
			Provider:  &turnstile,
			SiteKey:   &siteKey,
			SecretKey: &secretKey,
		},
	}, billing.DeploymentConfigAudit{Actor: "op"}); err != nil {
		t.Fatalf("enable turnstile: %v", err)
	}
	csp1 := getCSP()
	if !strings.Contains(csp1, "https://challenges.cloudflare.com") {
		t.Fatalf("CSP did not add Turnstile origin after live update: %s", csp1)
	}

	// Switch to hCaptcha live: CSP must immediately switch to hCaptcha origins and drop Turnstile.
	hcaptcha := "hcaptcha"
	if _, err := cache.Update(context.Background(), billing.UpdateDeploymentConfigurationParams{
		Captcha: &billing.CaptchaPatch{
			Provider: &hcaptcha,
		},
	}, billing.DeploymentConfigAudit{Actor: "op"}); err != nil {
		t.Fatalf("switch to hcaptcha: %v", err)
	}
	csp2 := getCSP()
	if !strings.Contains(csp2, "https://js.hcaptcha.com") || strings.Contains(csp2, "challenges.cloudflare.com") {
		t.Fatalf("CSP did not switch to hCaptcha after live update: %s", csp2)
	}
}
