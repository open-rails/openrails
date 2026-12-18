//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// declareCheckoutPage declares the payment page on a loopback origin of its
// own, from the built assets, before the engine is built;
// serveCheckoutPage serves it there.
func declareCheckoutPage(t *testing.T, cfg *embedded.Config, deps *embedded.Deps) *httptest.Server {
	t.Helper()
	assets := os.Getenv("OPENRAILS_CRITICAL_PAYMENT_ASSETS")
	require.NotEmpty(t, assets, "built real payment assets are mandatory")
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	cfg.CheckoutOrigin = "http://" + server.Listener.Addr().String()
	deps.CheckoutAssets = os.DirFS(assets)
	return server
}

func serveCheckoutPage(t *testing.T, server *httptest.Server, engine *embedded.Engine) *httptest.Server {
	t.Helper()
	origin, handler := engine.CheckoutPage()
	require.Equal(t, "http://"+server.Listener.Addr().String(), origin)
	require.NotNil(t, handler)
	server.Config.Handler = handler
	server.Start()
	return server
}
func hostPageRequest(t *testing.T, server *httptest.Server, method, path, token string, body any, headers ...map[string]string) (int, http.Header, []byte) {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, bytes.NewReader(data))
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	for _, extra := range headers {
		for k, v := range extra {
			req.Header.Set(k, v)
		}
	}
	response, err := server.Client().Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, response.Header, raw
}
func hostPayInvoice(t *testing.T, a *authorityWorld, key string, embedded bool) (*billing.Invoice, string) {
	t.Helper()
	price := hostProduct(t, a.alpha, key)
	invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: price.ID}}, PayURL: &billing.InvoicePayURLParams{SuccessURL: alphaSite + "/done?invoice={INVOICE_ID}", Embedded: embedded}}, openrails.WithIdempotencyKey(key))
	require.NoError(t, err)
	require.NotNil(t, invoice.PayURL)
	address, err := url.Parse(*invoice.PayURL)
	require.NoError(t, err)
	require.NotEmpty(t, address.Fragment)
	return invoice, address.Fragment
}
func TestHostedCheckout(t *testing.T) {
	t.Run("OR-J03-S01/capability-pays-only-its-invoice", func(t *testing.T) {
		var page *httptest.Server
		a, p := newPaymentWorld(t, func(w *world) { page = declareCheckoutPage(t, &w.cfg, &w.deps) })
		serveCheckoutPage(t, page, a.engine)
		invoice, secret := hostPayInvoice(t, a, "hosted", false)
		status, headers, raw := hostPageRequest(t, page, "GET", "/v1/me/invoices/"+invoice.ID.String(), secret, nil)
		require.Equal(t, 200, status, string(raw))
		require.Equal(t, "no-store", headers.Get("Cache-Control"))
		var found billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &found))
		require.Equal(t, invoice.ID, found.ID)
		require.Equal(t, decUSD(10_000_000), found.Total)
		status, _, raw = hostPageRequest(t, page, "GET", "/v1/me/config", secret, nil)
		require.Equal(t, 200, status, string(raw))
		status, _, raw = hostPageRequest(t, page, "GET", "/v1/me/payment-methods", secret, nil)
		require.Equal(t, 404, status, string(raw))
		token := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		status, _, raw = hostPageRequest(t, page, "POST", "/v1/me/invoices/"+invoice.ID.String()+"/pay", secret, billing.PayParams{Payment: billing.PaymentParams{Token: token}, ExpectedTotal: decUSD(10_000_000)}, map[string]string{"Idempotency-Key": "hosted-pay"})
		require.Equal(t, 200, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &found))
		require.Equal(t, billing.InvoicePaid, found.Status)
		require.Len(t, p.effects(t), 1)
		require.EqualValues(t, 1000, p.effects(t)[0].Amount)
		canonical, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, found.Payment.PaymentID, canonical.Payment.PaymentID)
	})
	t.Run("OR-J03-S02/foreign-tampered-and-expired-capability-refused", func(t *testing.T) {
		var page *httptest.Server
		a, p := newPaymentWorld(t, func(w *world) { page = declareCheckoutPage(t, &w.cfg, &w.deps) })
		serveCheckoutPage(t, page, a.engine)
		first, secret := hostPayInvoice(t, a, "first", false)
		second, secondSecret := hostPayInvoice(t, a, "second", false)
		for _, trial := range []struct {
			id    billing.InvoiceID
			token string
		}{{first.ID, secondSecret}, {second.ID, secret}, {first.ID, secret[:len(secret)-2] + "XX"}, {first.ID, ""}} {
			status, _, raw := hostPageRequest(t, page, "GET", "/v1/me/invoices/"+trial.id.String(), trial.token, nil)
			require.Equal(t, 404, status, string(raw))
		}
		a.clock.advanceTo(*first.PayURLExpiresAt)
		status, _, raw := hostPageRequest(t, page, "GET", "/v1/me/invoices/"+first.ID.String(), secret, nil)
		require.Equal(t, 410, status, string(raw))
		require.Contains(t, string(raw), "pay_url_expired")
		require.Empty(t, p.effects(t))
		money, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Empty(t, money.Items)
	})
	t.Run("OR-J03-S03/checkout-and-api-authority-stay-separate", func(t *testing.T) {
		const betaSite = "https://merchant.beta.critical.invalid"
		var page *httptest.Server
		a, _ := newNMIWorld(t, func(w *world) {
			declaration := cfgMerchant(w.cfg, "alpha")
			nmi := declaration.PSPs["nmi"]
			nmi.Environment = billing.EnvironmentSandbox
			declaration.PSPs["nmi"] = nmi
			declaration.Checkout = &billing.MerchantCheckoutSettings{EmbedOrigins: []string{"https://merchant.critical.invalid"}}
			setCfgMerchant(&w.cfg, "alpha", declaration)
			beta := cfgMerchant(w.cfg, "beta")
			beta.Checkout = &billing.MerchantCheckoutSettings{EmbedOrigins: []string{betaSite}}
			setCfgMerchant(&w.cfg, "beta", beta)
			page = declareCheckoutPage(t, &w.cfg, &w.deps)
		})
		serveCheckoutPage(t, page, a.engine)
		invoice, secret := hostPayInvoice(t, a, "embedded", true)
		for _, token := range []string{secret, a.alphaKey.Secret, a.aliceToken} {
			status, _, raw := hostPageRequest(t, page, "GET", "/v1/customers", token, nil)
			require.Equal(t, 404, status, string(raw))
		}
		status, raw := a.request(t, "GET", "/v1/customers", secret, nil)
		require.Equal(t, 401, status, string(raw))
		status, headers, raw := hostPageRequest(t, page, "GET", "/pay/"+invoice.ID.String(), "", nil, map[string]string{"Origin": "https://evil.critical.invalid"})
		require.Equal(t, 200, status, string(raw))
		csp := headers.Get("Content-Security-Policy")
		require.Contains(t, csp, "frame-ancestors https://merchant.critical.invalid")
		require.NotContains(t, csp, "evil.critical.invalid")
		require.Empty(t, headers.Get("Access-Control-Allow-Origin"))

		status, _, raw = hostPageRequest(t, page, http.MethodGet, "/v1/me/config", secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var config billing.CustomerConfig
		require.NoError(t, json.Unmarshal(raw, &config))
		require.Len(t, config.Payment.PSPs, 1)
		require.Equal(t, "https://sandbox.nmi.com/token/Collect.js", config.Payment.PSPs[0].Config["tokenization_url"])

		price := hostProduct(t, a.alpha, "sandbox-checkout")
		checkout, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{
			CustomerID: customerOf(a.alice), Lines: []billing.LineParams{{PriceID: price.ID}},
			PayURL: &billing.CheckoutPayURLParams{SuccessURL: alphaSite + "/done"},
		}, openrails.WithIdempotencyKey("sandbox-checkout"))
		require.NoError(t, err)
		require.NotNil(t, checkout.PayURL)
		status, headers, raw = hostPageRequest(t, page, http.MethodGet, "/pay/"+checkout.ID.String(), "", nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		checkoutCSP := headers.Get("Content-Security-Policy")
		require.Contains(t, checkoutCSP, "frame-ancestors 'none'")
		for _, name := range []string{"script-src", "frame-src", "connect-src"} {
			for _, policy := range []string{csp, checkoutCSP} {
				require.Regexp(t, `(?:^|; )`+name+` (?:[^;]* )?https://sandbox\.nmi\.com(?: |;|$)`, policy)
			}
		}

		betaPrice := hostProduct(t, a.beta, "no-sandbox")
		require.NoError(t, a.beta.Customers().Ensure(t.Context(), []billing.CustomerID{customerOf(a.bob)}))
		betaInvoice, err := a.beta.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: customerOf(a.bob), Lines: []billing.LineParams{{PriceID: betaPrice.ID}},
			PayURL: &billing.InvoicePayURLParams{SuccessURL: betaSite + "/done"},
		}, openrails.WithIdempotencyKey("no-sandbox"))
		require.NoError(t, err)
		require.NotNil(t, betaInvoice.PayURL)
		status, headers, raw = hostPageRequest(t, page, http.MethodGet, "/pay/"+betaInvoice.ID.String(), "", nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NotContains(t, headers.Get("Content-Security-Policy"), "https://sandbox.nmi.com")
	})
	t.Run("OR-J03-S08/checkout-session-link-is-bound-to-its-purchase", func(t *testing.T) {
		var page *httptest.Server
		a, _ := newPaymentWorld(t, func(w *world) {
			declaration := cfgMerchant(w.cfg, "alpha")
			declaration.Checkout = &billing.MerchantCheckoutSettings{EmbedOrigins: []string{alphaSite}}
			setCfgMerchant(&w.cfg, "alpha", declaration)
			page = declareCheckoutPage(t, &w.cfg, &w.deps)
		})
		serveCheckoutPage(t, page, a.engine)
		price := hostProduct(t, a.alpha, "checkout-pay-link")
		create := billing.CreateCheckoutSessionParams{
			CustomerID: customerOf(a.alice), Lines: []billing.LineParams{{PriceID: price.ID}},
			PayURL: &billing.CheckoutPayURLParams{Embedded: true, SuccessURL: alphaSite + "/done?session={CHECKOUT_SESSION_ID}"},
		}
		first, err := a.alphaRemote.Checkouts().Create(t.Context(), create, openrails.WithIdempotencyKey("merchant-checkout-link"))
		require.NoError(t, err)
		require.NotNil(t, first.PayURL)
		require.Equal(t, ptr(alphaSite+"/done?session="+first.ID.String()), first.SuccessURL)
		retry, err := a.alphaRemote.Checkouts().Create(t.Context(), create, openrails.WithIdempotencyKey("merchant-checkout-link"))
		require.NoError(t, err)
		require.Equal(t, first.PayURL, retry.PayURL)
		address, err := url.Parse(*first.PayURL)
		require.NoError(t, err)
		require.Equal(t, "/pay/"+first.ID.String(), address.Path)
		require.NotEmpty(t, address.Fragment)
		status, headers, raw := hostPageRequest(t, page, http.MethodGet, address.Path, "", nil)
		require.Equal(t, 200, status, string(raw))
		require.Contains(t, headers.Get("Content-Security-Policy"), "frame-ancestors "+alphaSite)
		path := "/v1/me/checkout-sessions/" + first.ID.String()
		status, headers, raw = hostPageRequest(t, page, http.MethodGet, path, address.Fragment, nil)
		require.Equal(t, 200, status, string(raw))
		require.Equal(t, "no-store", headers.Get("Cache-Control"))
		var found billing.CheckoutSession
		require.NoError(t, json.Unmarshal(raw, &found))
		require.Equal(t, first.ID, found.ID)
		require.Nil(t, found.PayURL)
		create.PayURL = nil
		second, err := a.alphaRemote.Checkouts().Create(t.Context(), create, openrails.WithIdempotencyKey("another-checkout-link"))
		require.NoError(t, err)
		invoice, invoiceSecret := hostPayInvoice(t, a, "separate-invoice-link", false)
		for _, trial := range []struct{ path, secret string }{
			{"/v1/me/checkout-sessions/" + second.ID.String(), address.Fragment},
			{"/v1/me/invoices/" + invoice.ID.String(), address.Fragment},
			{path, invoiceSecret},
		} {
			status, _, raw = hostPageRequest(t, page, http.MethodGet, trial.path, trial.secret, nil)
			require.Equal(t, 404, status, string(raw))
		}
		badPayable := "not_a_payable"
		status, raw = a.request(t, http.MethodPost, "/v1/me/portal-failures", a.bobToken, billing.ReportPortalFailureParams{
			PayableID: &badPayable,
			Surface:   billing.PortalFailureSurfaceEmbedded,
			Driver:    billing.PortalFailureDriverIframe,
			Reason:    billing.PortalFailureIframeLoadTimeout,
		})
		require.Equal(t, 400, status, string(raw))
		payableID := first.ID.String()
		status, raw = a.request(t, http.MethodPost, "/v1/me/portal-failures", a.aliceToken, billing.ReportPortalFailureParams{
			PayableID: &payableID,
			Surface:   billing.PortalFailureSurfaceEmbedded,
			Driver:    billing.PortalFailureDriverIframe,
			Reason:    billing.PortalFailureIframeLoadTimeout,
		})
		require.Equal(t, 204, status, string(raw))
		a.clock.advanceTo(first.ExpiresAt)
		status, _, raw = hostPageRequest(t, page, http.MethodGet, path, address.Fragment, nil)
		require.Equal(t, 410, status, string(raw))
	})

	t.Run("OR-J03-S06/return-urls-name-only-the-merchants-own-sites", func(t *testing.T) {
		const alphaShop, betaShop = "https://shop.alpha.critical.invalid", "https://shop.beta.critical.invalid"
		a, p := newPaymentWorld(t, func(w *world) {
			for slug, site := range map[string]string{"alpha": alphaShop, "beta": betaShop} {
				declaration := cfgMerchant(w.cfg, slug)
				declaration.Checkout = &billing.MerchantCheckoutSettings{EmbedOrigins: []string{site}}
				setCfgMerchant(&w.cfg, slug, declaration)
			}
			declareCheckoutPage(t, &w.cfg, &w.deps)
		})
		price := hostProduct(t, a.alpha, "returns")
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		payURL := func(key, success string, cancel *string) error {
			_, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}},
				PayURL: &billing.InvoicePayURLParams{SuccessURL: success, CancelURL: cancel}}, openrails.WithIdempotencyKey(key))
			return err
		}
		refused := func(err error, param string) {
			t.Helper()
			var apiErr *billing.StatusError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, http.StatusBadRequest, apiErr.Status)
			require.Equal(t, billing.CodeInvalidParam, apiErr.Code)
			require.Equal(t, ptr(param), apiErr.Param)
		}
		refused(payURL("beta-success", betaShop+"/done", nil), "pay_url.success_url")
		refused(payURL("beta-cancel", alphaShop+"/done", ptr(betaShop+"/cart")), "pay_url.cancel_url")
		refused(payURL("unlisted", "https://critical.invalid/done", nil), "pay_url.success_url")
		require.NoError(t, payURL("issuer", alphaSite+"/done?invoice={INVOICE_ID}", ptr(alphaSite+"/cart")), "the merchant's issuer origin is its own")
		require.NoError(t, payURL("embed", alphaShop+"/done?invoice={INVOICE_ID}", ptr(alphaShop+"/cart")), "a registered embed origin is its own")

		sale := saleInput(t, a, p)
		hosted := func(key, returnURL string) (int, []byte) {
			return a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: sale.Lines, ExpectedTotal: sale.ExpectedTotal,
				Payment: &billing.PaymentParams{ReturnURL: returnURL}}, map[string]string{"Idempotency-Key": key})
		}
		status, raw := hosted("hosted-beta", betaShop+"/paid")
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_param"`)
		status, raw = hosted("hosted-embed", alphaShop+"/paid")
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		require.NotNil(t, session.Payment.NextAction)
		require.Equal(t, "redirect_to_url", session.Payment.NextAction.Type)
	})
	t.Run("OR-J03-S05/real-assets-and-config-redact-private-state", func(t *testing.T) {
		var page *httptest.Server
		a, p := newPaymentWorld(t, func(w *world) { page = declareCheckoutPage(t, &w.cfg, &w.deps) })
		serveCheckoutPage(t, page, a.engine)
		invoice, secret := hostPayInvoice(t, a, "assets", false)
		status, headers, html := hostPageRequest(t, page, "GET", "/pay/"+invoice.ID.String(), "", nil)
		require.Equal(t, 200, status, string(html))
		require.Contains(t, headers.Get("Content-Security-Policy"), "frame-ancestors 'none'")
		require.Equal(t, "no-referrer", headers.Get("Referrer-Policy"))
		paths := regexp.MustCompile(`(?:src|href)="(/assets/[^" ]+)"`).FindAllSubmatch(html, -1)
		require.NotEmpty(t, paths, "the actual built payment app must be loaded")
		blobs := [][]byte{html}
		for _, path := range paths {
			status, _, raw := hostPageRequest(t, page, "GET", string(path[1]), "", nil)
			require.Equal(t, 200, status, string(raw))
			require.NotEmpty(t, raw)
			blobs = append(blobs, raw)
		}
		for _, path := range []string{"/v1/config", "/v1/me/config"} {
			status, _, raw := hostPageRequest(t, page, "GET", path, secret, nil)
			require.Equal(t, 200, status, string(raw))
			blobs = append(blobs, raw)
		}
		for _, blob := range blobs {
			for _, private := range []string{secret, a.alphaKey.Secret, a.aliceToken, p.secret, "whsec_critical_fixture", a.bob.ID} {
				require.False(t, strings.Contains(string(blob), private), "private fixture data appeared in shared assets/config")
			}
		}
		_, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
	})
	t.Run("OR-J03-S10/a-checkout-pay-urls-limit-is-its-own", func(t *testing.T) {
		var page *httptest.Server
		a, _ := newPaymentWorld(t, func(w *world) {
			// The address limit is off; each pay URL's own limit stays on.
			w.cfg.RateLimits.Purchase = &billing.RateLimit{}
			page = declareCheckoutPage(t, &w.cfg, &w.deps)
		})
		serveCheckoutPage(t, page, a.engine)
		busy, busySecret := checkoutPayURL(t, a, "busy-link", customerOf(a.alice), hostProduct(t, a.alpha, "busy-link"))
		quiet, quietSecret := checkoutPayURL(t, a, "quiet-link", customerOf(a.bob), hostProduct(t, a.alpha, "quiet-link"))
		confirm := func(id billing.CheckoutSessionID, secret string) (int, []byte) {
			status, _, raw := hostPageRequest(t, page, http.MethodPost, "/v1/me/checkout-sessions/"+id.String()+"/confirm", secret, map[string]any{})
			return status, raw
		}
		for i := range middleware.PayURLPaysPerMinute {
			status, raw := confirm(busy, busySecret)
			require.NotEqual(t, http.StatusTooManyRequests, status, "request %d: %s", i+1, raw)
		}
		status, raw := confirm(busy, busySecret)
		require.Equal(t, http.StatusTooManyRequests, status, string(raw))
		require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
		status, raw = confirm(quiet, quietSecret)
		require.NotEqual(t, http.StatusTooManyRequests, status, "another buyer's link counts on its own: %s", raw)
	})
	t.Run("OR-J03-S11/a-paid-voided-completed-or-expired-payable-collects-nothing", func(t *testing.T) {
		var page *httptest.Server
		a, p := newPaymentWorld(t, func(w *world) {
			w.cfg.RateLimits.Purchase = &billing.RateLimit{}
			page = declareCheckoutPage(t, &w.cfg, &w.deps)
		})
		serveCheckoutPage(t, page, a.engine)
		card := func() billing.PayParams {
			return billing.PayParams{Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}, ExpectedTotal: decUSD(10_000_000)}
		}
		key := func() map[string]string { return map[string]string{"Idempotency-Key": uuid.NewString()} }
		viaLink := func(path, secret string) int {
			status, _, raw := hostPageRequest(t, page, http.MethodPost, path, secret, card(), key())
			require.Less(t, status, 500, "%s: %s", path, raw)
			return status
		}
		viaSession := func(path string) int {
			status, raw := a.request(t, http.MethodPost, path, a.aliceToken, card(), key())
			require.Less(t, status, 500, "%s: %s", path, raw)
			return status
		}
		charges := func() int { return len(p.effects(t)) }

		// An invoice its customer paid in their own session while its pay URL
		// was out: the link pays it no second time.
		settled, settledSecret := hostPayInvoice(t, a, "settled-elsewhere", false)
		settledPath := "/v1/me/invoices/" + settled.ID.String() + "/pay"
		require.Equal(t, http.StatusOK, viaSession(settledPath))
		require.Equal(t, 1, charges())
		paid, err := a.alpha.Invoices().Get(t.Context(), settled.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		viaLink(settledPath, settledSecret)
		viaSession(settledPath)
		require.Equal(t, 1, charges(), "a paid invoice is charged once")
		again, err := a.alpha.Invoices().Get(t.Context(), settled.ID)
		require.NoError(t, err)
		require.Equal(t, paid.Payment.PaymentID, again.Payment.PaymentID)

		// A voided invoice: neither its link nor its customer pays it.
		voided, voidedSecret := hostPayInvoice(t, a, "voided", false)
		_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "VoidInvoice", voided.ID)
		require.NoError(t, err)
		voidedPath := "/v1/me/invoices/" + voided.ID.String() + "/pay"
		viaLink(voidedPath, voidedSecret)
		viaSession(voidedPath)
		require.Equal(t, 1, charges(), "a void invoice collects nothing")
		void, err := a.alpha.Invoices().Get(t.Context(), voided.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceVoid, void.Status)
		require.Nil(t, void.Payment.PaymentID)

		// A checkout its link completed: neither the link nor the customer's
		// session pays it again.
		done, doneSecret := checkoutPayURL(t, a, "completed", customerOf(a.alice), hostProduct(t, a.alpha, "completed"))
		donePath := "/v1/me/checkout-sessions/" + done.String() + "/pay"
		require.Equal(t, http.StatusOK, viaLink(donePath, doneSecret))
		require.Equal(t, 2, charges())
		viaLink(donePath, doneSecret)
		viaSession(donePath)
		require.Equal(t, 2, charges(), "a completed checkout is charged once")

		// A checkout the merchant expired, and one its time ran out on.
		expired, expiredSecret := checkoutPayURL(t, a, "expired", customerOf(a.alice), hostProduct(t, a.alpha, "expired"))
		_, err = invoke[*billing.CheckoutSession](t.Context(), a.alpha, "ExpireCheckoutSession", expired)
		require.NoError(t, err)
		expiredPath := "/v1/me/checkout-sessions/" + expired.String() + "/pay"
		viaLink(expiredPath, expiredSecret)
		viaSession(expiredPath)
		lapsed, lapsedSecret := checkoutPayURL(t, a, "lapsed", customerOf(a.alice), hostProduct(t, a.alpha, "lapsed"))
		session, err := a.alpha.Checkouts().Get(t.Context(), lapsed)
		require.NoError(t, err)
		a.clock.advanceTo(session.ExpiresAt)
		lapsedPath := "/v1/me/checkout-sessions/" + lapsed.String() + "/pay"
		viaLink(lapsedPath, lapsedSecret)
		viaSession(lapsedPath)
		require.Equal(t, 2, charges(), "an expired checkout collects nothing")
		for _, id := range []billing.CheckoutSessionID{expired, lapsed} {
			read, err := a.alpha.Checkouts().Get(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, billing.CheckoutSessionExpired, read.Status)
		}
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customerOf(a.alice)})
		require.NoError(t, err)
		require.Len(t, payments.Items, 2, "one payment per payable that was open")
	})
}

// checkoutPayURL is a checkout of price for customer that alpha's backend
// made with a pay URL, and the URL's secret.
func checkoutPayURL(t *testing.T, a *authorityWorld, key string, customer billing.CustomerID, price *billing.Price) (billing.CheckoutSessionID, string) {
	t.Helper()
	session, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price.ID}},
		PayURL: &billing.CheckoutPayURLParams{SuccessURL: alphaSite + "/done?session={CHECKOUT_SESSION_ID}"}}, openrails.WithIdempotencyKey(key))
	require.NoError(t, err)
	require.NotNil(t, session.PayURL)
	address, err := url.Parse(*session.PayURL)
	require.NoError(t, err)
	require.NotEmpty(t, address.Fragment)
	return session.ID, address.Fragment
}
