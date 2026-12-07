//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

// invoicePaymentBrowser opens a merchant-issued Solana invoice in the built
// InvoicePayment, against the real router, and runs the browser case. The
// page holds the invoice as its creation answered it ("given"), or prepares
// a checkout for a price with a BuyButton ("buy").
func invoicePaymentBrowser(t *testing.T, browserCase string, mode ...string) (*solanaWorld, billing.InvoiceID) {
	t.Helper()
	s := newSolanaWorld(t, false)
	product, err := invoke[*billing.Product](t.Context(), s.alpha, "CreateProduct", billing.CreateProductParams{Key: "chain-content", DisplayName: "Chain purchase", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"chain:paid"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), s.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), SellVia: []catalog.SellVia{catalog.SellViaSolana}}})
	require.NoError(t, err)
	var invoice billing.Invoice
	var created json.RawMessage
	if !slices.Contains(mode, "buy") {
		issued, err := s.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: billing.CustomerID(uuid.MustParse(s.alice.ID)),
			Lines:      []billing.LineParams{{PriceID: price.ID}},
		}, openrails.WithIdempotencyKey("browser-issued-invoice"))
		require.NoError(t, err)
		invoice = *issued
		require.Equal(t, billing.InvoiceOpen, invoice.Status)
		require.Equal(t, billing.InvoiceOriginMerchant, invoice.Origin)
		if slices.Contains(mode, "given") {
			status, raw := s.request(t, http.MethodGet, "/v1/me/invoices/"+invoice.ID.String(), s.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			created = raw
		}
	}

	config := map[string]any{"invoiceId": invoice.ID.String(), "token": s.aliceToken}
	switch {
	case slices.Contains(mode, "given"):
		config["invoice"] = created
	case slices.Contains(mode, "buy"):
		config["buy"] = price
	}
	invoicePage(t, s.authorityWorld, config, browserCase)
	return s, invoice.ID
}

// invoicePage serves the built invoice payment app, its fixture config and
// a's real router, and runs the browser case against it.
func invoicePage(t *testing.T, a *authorityWorld, config map[string]any, browserCase string) {
	t.Helper()
	directory, err := filepath.Abs("../web/billing-ui")
	require.NoError(t, err)
	app := filepath.Join(directory, "test-results", "invoice-app", "app.js")
	_, err = os.Stat(app)
	require.NoError(t, err, "critical:build must build the invoice payment app")
	target, err := url.Parse(a.server.URL)
	require.NoError(t, err)
	api := httputil.NewSingleHostReverseProxy(target)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /__fixture/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(config)
	})
	mux.HandleFunc("GET /app.js", func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, app) })
	mux.Handle("/v1/", browserSession(t, a.auth, api))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.FileServer(http.Dir(filepath.Dir(app))).ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><div id="app"></div><script type="module" src="/app.js"></script>`))
	})
	page := httptest.NewServer(mux)
	t.Cleanup(page.Close)
	results := t.TempDir()
	if root := os.Getenv("OPENRAILS_CRITICAL_REPORT_DIR"); root != "" {
		root, err = filepath.Abs(root)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(root, 0700))
		results, err = os.MkdirTemp(root, "invoice-payment-browser-")
		require.NoError(t, err)
	}
	report := filepath.Join(results, "report.json")
	cmd := exec.CommandContext(t.Context(), "pnpm", "exec", "playwright", "test", "-c", "playwright.invoice.config.ts", "--grep", browserCase)
	cmd.Dir = directory
	cmd.Env = append(os.Environ(), "OPENRAILS_BROWSER_URL="+page.URL, "OPENRAILS_BROWSER_RESULTS="+results, "OPENRAILS_BROWSER_REPORT="+report)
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
}

// collections counts the invoice's payment collections.
func collections(t *testing.T, w *world, id billing.InvoiceID) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "payment_collections"}.Sanitize()+" WHERE invoice_id = $1", id.UUID()).Scan(&n))
	return n
}

func TestInvoicePaymentBrowser(t *testing.T) {
	t.Run("OR-J04-S78/a-lost-pay-answer-is-read-back-under-its-key-and-a-retry-keeps-it", func(t *testing.T) {
		s, invoice := invoicePaymentBrowser(t, "OR-ORDERPAY-01")
		require.Equal(t, 1, collections(t, s.world, invoice), "the retry was answered as the pay it repeated")
		// The customer's view carries the wallet's next action.
		status, raw := s.request(t, http.MethodGet, "/v1/me/invoices/"+invoice.String(), s.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var current billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &current))
		require.NotNil(t, current.Payment.NextAction)
		require.Equal(t, "solana_pay", current.Payment.NextAction.Type)
	})
	t.Run("OR-J04-S79/an-invoice-awaiting-its-wallet-is-read-and-confirmed-well-under-the-purchase-limit", func(t *testing.T) {
		s, invoice := invoicePaymentBrowser(t, "OR-ORDERPAY-02")
		require.Equal(t, 1, collections(t, s.world, invoice))
		current, err := s.alpha.Invoices().Get(t.Context(), invoice)
		require.NoError(t, err)
		require.NotEqual(t, billing.InvoicePaid, current.Status, "no wallet paid")
	})
	t.Run("OR-J04-S98/an-invoice-the-page-already-read-shows-its-payment-without-reading-it-again", func(t *testing.T) {
		s, invoice := invoicePaymentBrowser(t, "OR-ORDERPAY-04", "given")
		require.Zero(t, collections(t, s.world, invoice), "showing it pays nothing")
	})
	t.Run("OR-J04-S99/a-buy-button-shows-its-new-checkout-without-reading-it-or-the-merchant-config-again", func(t *testing.T) {
		s, _ := invoicePaymentBrowser(t, "OR-ORDERPAY-05", "buy")
		customer := billing.CustomerID(uuid.MustParse(s.alice.ID))
		page, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), s.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, page.Items, "opening checkout has no invoice")
		var checkouts, attempts int
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+
			pgx.Identifier{s.schema, "checkout_sessions"}.Sanitize()+" WHERE merchant_id = $1 AND customer_id = $2",
			s.alpha.MerchantID().UUID(), customer.UUID()).Scan(&checkouts))
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+
			pgx.Identifier{s.schema, "payment_collections"}.Sanitize()+" WHERE merchant_id = $1 AND customer_id = $2",
			s.alpha.MerchantID().UUID(), customer.UUID()).Scan(&attempts))
		require.Equal(t, 1, checkouts)
		require.Zero(t, attempts, "opening checkout starts no payment")
	})
	t.Run("OR-J04-S100/a-second-buy-button-click-reopens-the-customers-open-checkout", func(t *testing.T) {
		s, _ := invoicePaymentBrowser(t, "OR-ORDERPAY-06", "buy")
		customer := billing.CustomerID(uuid.MustParse(s.alice.ID))
		sessions, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), s.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, sessions.Items, 1, "two clicks open one checkout")
		require.Equal(t, billing.CheckoutSessionOpen, sessions.Items[0].Status)
		require.Nil(t, sessions.Items[0].InvoiceID)
	})
	t.Run("OR-J04-S97/an-invoice-awaiting-its-wallet-is-read-one-request-at-a-time-not-while-hidden-and-not-past-its-wait", func(t *testing.T) {
		s, invoice := invoicePaymentBrowser(t, "OR-ORDERPAY-03")
		require.Equal(t, 1, collections(t, s.world, invoice))
		current, err := s.alpha.Invoices().Get(t.Context(), invoice)
		require.NoError(t, err)
		require.NotEqual(t, billing.InvoicePaid, current.Status, "no wallet paid")
	})
}
