//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

// hostedBrowser frames alice's two embedded pay URLs on a merchant page,
// beside another origin's page, and runs the browser case against the real
// payment page.
func hostedBrowser(t *testing.T, browserCase string) (*authorityWorld, *providerLedger, []billing.InvoiceID) {
	t.Helper()
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<!doctype html><title>Other origin</title>"))
	}))
	t.Cleanup(attacker.Close)
	directory, err := filepath.Abs("../web/billing-ui")
	require.NoError(t, err)
	app := filepath.Join(directory, "test-results", "hosted-app", "app.js")
	_, err = os.Stat(app)
	require.NoError(t, err, "critical:build must build the real SDK consumer")
	var fixture atomic.Value
	mux := http.NewServeMux()
	mux.HandleFunc("GET /__fixture/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fixture.Load())
	})
	mux.HandleFunc("GET /app.js", func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, app) })
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.FileServer(http.Dir(filepath.Dir(app))).ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><div id="app"></div><script type="module" src="/app.js"></script>`))
	})
	merchant := httptest.NewServer(mux)
	t.Cleanup(merchant.Close)
	var page *httptest.Server
	a, p := newPaymentWorld(t, func(w *world) {
		declaration := cfgMerchant(w.cfg, "alpha")
		declaration.Checkout = &billing.MerchantCheckoutSettings{EmbedOrigins: []string{merchant.URL}}
		setCfgMerchant(&w.cfg, "alpha", declaration)
		page = declareCheckoutPage(t, &w.cfg, &w.deps)
	})
	serveCheckoutPage(t, page, a.engine)
	first, _ := hostPayInvoice(t, a, "browser-first", true)
	second, _ := hostPayInvoice(t, a, "browser-second", true)
	require.Contains(t, *first.PayURL, page.URL)
	data := map[string]any{"urls": []string{*first.PayURL, *second.PayURL}, "invoices": []string{first.ID.String(), second.ID.String()}, "attacker": attacker.URL}
	if browserCase == "OR-HOSTED-03" {
		price := hostProduct(t, a.alpha, "browser-checkout")
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, map[string]any{
			"lines":   []billing.LineParams{{PriceID: price.ID}},
			"pay_url": map[string]bool{"embedded": true},
		}, map[string]string{"Idempotency-Key": "browser-checkout", "Origin": merchant.URL})
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
		var session billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &session))
		require.NotNil(t, session.PayURL)
		require.Nil(t, session.InvoiceID)
		require.Contains(t, *session.PayURL, page.URL+"/pay/"+session.ID.String())
		data["urls"] = []string{*session.PayURL, *second.PayURL}
		data["checkoutSession"] = session.ID.String()
	}
	fixture.Store(data)
	results := t.TempDir()
	if root := os.Getenv("OPENRAILS_CRITICAL_REPORT_DIR"); root != "" {
		root, err = filepath.Abs(root)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(root, 0700))
		results, err = os.MkdirTemp(root, "hosted-browser-")
		require.NoError(t, err)
	}
	report := filepath.Join(results, "report.json")
	cmd := exec.CommandContext(t.Context(), "pnpm", "exec", "playwright", "test", "-c", "playwright.hosted.config.ts", "--grep", browserCase)
	cmd.Dir = directory
	cmd.Env = append(os.Environ(), "OPENRAILS_BROWSER_URL="+merchant.URL, "OPENRAILS_BROWSER_RESULTS="+results, "OPENRAILS_BROWSER_REPORT="+report)
	output, err := cmd.CombinedOutput()
	t.Log(string(output))
	require.NoError(t, err)
	raw, err := os.ReadFile(report)
	require.NoError(t, err)
	var receipt struct {
		Stats struct{ Expected, Unexpected, Flaky, Skipped int }
	}
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.Equal(t, 1, receipt.Stats.Expected)
	require.Zero(t, receipt.Stats.Unexpected)
	require.Zero(t, receipt.Stats.Flaky)
	require.Zero(t, receipt.Stats.Skipped)
	return a, p, []billing.InvoiceID{first.ID, second.ID}
}

func TestHostedBrowser(t *testing.T) {
	t.Run("OR-J03-S04/built-iframe-origin-source-invoice-and-fallback-boundaries", func(t *testing.T) {
		a, p, invoices := hostedBrowser(t, "OR-HOSTED-01")
		// Completion messages are UI notifications, never financial admission.
		require.Empty(t, p.effects(t))
		for _, id := range invoices {
			invoice, err := a.alpha.Invoices().Get(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, billing.InvoiceOpen, invoice.Status)
		}
	})
	t.Run("OR-J03-S07/the-payment-page-reads-its-invoice-once-before-showing-it", func(t *testing.T) {
		a, p, invoices := hostedBrowser(t, "OR-HOSTED-02")
		require.Empty(t, p.effects(t), "showing the invoice pays nothing")
		invoice, err := a.alpha.Invoices().Get(t.Context(), invoices[0])
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, invoice.Status)
	})
	t.Run("OR-J03-S09/the-payment-page-binds-the-frame-to-its-checkout", func(t *testing.T) {
		_, p, _ := hostedBrowser(t, "OR-HOSTED-03")
		require.Empty(t, p.effects(t), "a read and frame messages move no money")
	})
}
