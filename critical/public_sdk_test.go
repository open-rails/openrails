//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/signals"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// Browser drivers import the built SDK. This server only hosts its assets,
// supplies real fixture identities, and controls external provider/network
// boundaries. Every business response comes from the real OpenRails router.
func publicBrowser(t *testing.T, a *authorityWorld, p *providerLedger, cases ...string) {
	t.Helper()
	directory, err := filepath.Abs("../web/billing-ui")
	require.NoError(t, err)
	app := filepath.Join(directory, "test-results/critical-app/app.js")
	_, err = os.Stat(app)
	require.NoError(t, err, "build the SDK and its critical browser bundle before the default critical suite")
	_, price := publicSale(t, a, "sdk-purchase", amount("9.99 USD"), nil)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1_000_000), Source: "critical-sdk", SourceID: "opening-balance"}})
	require.NoError(t, err)
	compute, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "sdk-compute", DisplayName: "SDK compute"})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), a.alpha, "sdk-units", billing.SetMeterParams{EventType: "sdk-compute", ValueProperty: "units", Aggregation: catalog.AggregationSum}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: compute.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(10), DivideBy: 1}}}}, Currency: "USD"})
	require.NoError(t, err)
	oneUsage(t, a.alpha, billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: "sdk-compute",
		Properties: billing.UsageProperties{"units": 2}, Source: "critical-sdk", ID: "worked-usage"})
	for _, client := range []*openrails.Client{a.alpha, a.alphaRemote} {
		known, err := invoke[*billing.Price](t.Context(), client, "GetPrice", price.ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(9_990_000), known.UnitAmount)
		require.Equal(t, catalog.Currency("USD"), known.Currency)
	}
	var recurring []billing.PriceID
	for i, key := range []string{"sdk-basic", "sdk-premium"} {
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, TierGroup: ptr("sdk-plans"), TierRank: i + 1, Entitlements: []string{"subscription:read"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD([]int64{10_000_000, 20_000_000}[i]), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		recurring = append(recurring, price.ID)
	}
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	expired := a.signedToken(t, func(_ map[string]any, claims map[string]any) {
		claims["exp"] = time.Now().Add(-time.Minute).Unix()
		claims["iat"] = time.Now().Add(-time.Hour).Unix()
	})
	configuration := map[string]string{"alice": a.alice.ID, "bob": a.bob.ID, "token": a.aliceToken, "otherToken": a.bobToken, "expiredToken": expired, "price": price.ID.String(), "subscriptionPrice": recurring[0].String(), "upgradePrice": recurring[1].String(), "psp": psps.Items[0].ID.String()}
	var cards *authorityWorld
	var vault *nmimock.Mock
	if slices.Contains(cases, "OR-UI-07") {
		cards = newAuthorityWorld(t, func(w *world) {
			vault = nmimock.New(nmimock.Options{Clock: w.clock.Now})
			t.Cleanup(vault.Close)
			w.posture = "full"
			w.deps.ProviderEndpoints = embedded.ProviderEndpoints{NMIGatewayURL: vault.URL()}
			merchant := cfgMerchant(w.cfg, "alpha")
			merchant.PSPs = billing.PSPs{"nmi": embedded.NMIPSP{Environment: billing.EnvironmentSandbox, GatewayID: "sdk-vault", SecurityKey: "critical-sdk-vault", TokenizationKey: "critical-sdk-tokenization"}.PSPConfig()}
			setCfgMerchant(&w.cfg, "alpha", merchant)
		})
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), cards.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		configuration["nmiToken"] = cards.aliceToken
		configuration["nmiPSP"] = psps.Items[0].ID.String()
		configuration["nmiCardToken"] = vault.Tokenize(nmimock.Card{Brand: "visa", Last4: "5454", CVV: "M", AVS: "Y"})
	}

	target, err := url.Parse(a.server.URL)
	require.NoError(t, err)
	proxy := browserSession(t, a.auth, httputil.NewSingleHostReverseProxy(target))
	var mu sync.Mutex
	counts := map[string]int{}
	mux := http.NewServeMux()
	if cards != nil {
		cardURL, err := url.Parse(cards.server.URL)
		require.NoError(t, err)
		cardProxy := browserSession(t, cards.auth, httputil.NewSingleHostReverseProxy(cardURL))
		mux.HandleFunc("/__nmi/", func(w http.ResponseWriter, r *http.Request) {
			r.URL.Path = strings.TrimPrefix(r.URL.Path, "/__nmi")
			r.URL.RawPath = strings.TrimPrefix(r.URL.RawPath, "/__nmi")
			cardProxy.ServeHTTP(w, r)
		})
	}

	mux.HandleFunc("GET /__fixture/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(configuration)
	})
	mux.HandleFunc("GET /__fixture/counts", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(w).Encode(counts)
	})
	mux.HandleFunc("POST /__fixture/card", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Decline string `json:"decline"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			http.Error(w, "bad external card", 400)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"token": p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242", Decline: in.Decline})})
	})
	mux.HandleFunc("POST /__fixture/authenticate", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID string `json:"id"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			http.Error(w, "bad external proof", 400)
			return
		}
		ok := p.core.Authenticate(in.ID)
		if strings.HasPrefix(in.ID, "seti_") {
			ok = p.core.AuthenticateSetup(in.ID)
		}
		if !ok {
			http.Error(w, "no pending external challenge", 409)
			return
		}
		w.WriteHeader(204)
	})
	mux.Handle("GET /__critical/", http.StripPrefix("/__critical/", http.FileServer(http.Dir(filepath.Dir(app)))))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<!doctype html><html><body><script type="module" src="/__critical/app.js"></script></body></html>`))
			return
		}
		mu.Lock()
		counts[r.Method+" "+r.URL.Path]++
		if r.URL.Path == "/v1/config" && r.Header.Get("Authorization") != "" {
			counts["public-config-with-credential"]++
		}
		mu.Unlock()
		fault := r.Header.Get("X-Critical-Fault")
		if fault != "" {
			mu.Lock()
			counts[fault]++
			n := counts[fault]
			mu.Unlock()
			if fault == "hang" {
				<-r.Context().Done()
				return
			}
			if fault == "always-unavailable" || fault == "write-unavailable" || fault == "retry-once" && n == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(503)
				_, _ = w.Write([]byte(`{"error":{"type":"api_error","code":"service_unavailable","message":"controlled network boundary outage"}}`))
				return
			}
		}
		proxy.ServeHTTP(w, r)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	results := ""
	if root := os.Getenv("OPENRAILS_CRITICAL_REPORT_DIR"); root != "" {
		root, err = filepath.Abs(root)
		require.NoError(t, err)
		root = filepath.Join(root, "browser")
		require.NoError(t, os.MkdirAll(root, 0700))
		results, err = os.MkdirTemp(root, strings.Join(cases, "_")+"-")
		require.NoError(t, err)
	} else {
		results = t.TempDir()
	}
	report := filepath.Join(results, "report.json")
	command := exec.CommandContext(t.Context(), "pnpm", "exec", "playwright", "test", "-c", "playwright.critical.config.ts", "--grep", strings.Join(cases, "|"))
	command.Dir = directory
	command.Env = append(os.Environ(), "OPENRAILS_BROWSER_URL="+server.URL, "OPENRAILS_BROWSER_RESULTS="+results, "OPENRAILS_BROWSER_REPORT="+report)
	output, err := command.CombinedOutput()
	t.Log(string(output))
	require.NoError(t, err, "built public SDK browser assertions failed")
	check := exec.CommandContext(t.Context(), "node", "critical/check-results.mjs", report, strings.Join(cases, ","))
	check.Dir = directory
	output, err = check.CombinedOutput()
	t.Log(string(output))
	require.NoError(t, err, "every selected executable browser case and method must actually pass")
	if vault != nil {
		require.Empty(t, vault.Vaults(), "actual external vault no longer retains the removed instrument")
		require.Empty(t, vault.Sales(), "saving and removing a card must not purchase anything")
		require.Empty(t, vault.Unexpected())
	}
	mu.Lock()
	defer mu.Unlock()
	require.Zero(t, counts["public-config-with-credential"], "the public configuration call must not transmit a customer's token")
}

func TestPublicSDK(t *testing.T) {
	t.Run("OR-J04-S01/built-client-and-real-HTTP-preserve-domain-outcomes", func(t *testing.T) {
		values := exec.CommandContext(t.Context(), "node", "critical/values.mjs")
		values.Dir = "../web/billing-ui"
		output, err := values.CombinedOutput()
		require.NoError(t, err, string(output))
		t.Log(string(output))
		a, p := newPaymentWorld(t, func(w *world) { atMicrosecond(w) })
		publicBrowser(t, a, p, "OR-UI-01", "OR-UI-02", "OR-UI-03", "OR-UI-07")
		checkouts, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{})
		require.NoError(t, err)
		require.Len(t, checkouts.Items, 2)
		for _, checkout := range checkouts.Items {
			require.Equal(t, billing.CheckoutSessionComplete, checkout.Status)
			require.NotNil(t, checkout.InvoiceID)
		}
		effects := p.effects(t)
		require.Len(t, effects, 3, "one-off purchase, membership enrollment, and one upgrade")
		amounts := []int64{}
		for _, effect := range effects {
			require.Equal(t, "charge", effect.Kind)
			require.Equal(t, "usd", effect.Currency)
			amounts = append(amounts, effect.Amount)
		}
		require.ElementsMatch(t, []int64{2997, 1000, 1000}, amounts, "exact provider cents for purchase, enrollment, and the unused-period upgrade credit")
		// reportCheckoutPayURLFailure records portal.client_failure into signals.Counter
		// (raising portal.degraded only after the hourly threshold of 5) instead of
		// raising a permanent config.invalid incident on a single-user timeout.
		awaitSignal(t, a.world, signals.SignalPortalClientFailure, 1)

	})
	t.Run("OR-J04-S102/the-account-cancel-dialog-asks-no-reason-and-still-cancels", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		publicBrowser(t, a, p, "OR-UI-08")
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "the dialog's cancel is the customer's own")
		require.True(t, current.CancelAtPeriodEnd, "the dialog's cancel schedules period-end cancellation")
		decisions := cancelDecisions(t, a.world, a.alpha.MerchantID().UUID(), sub.ID.UUID())
		require.Len(t, decisions, 1)
		require.Equal(t, "user", decisions[0].CancelType)
		require.Empty(t, decisions[0].Reason, "it carries no words")
	})
	t.Run("OR-J04-S75/the-generated-client-gets-the-servers-own-refusals", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		// A malformed query value is refused before any handler, the same way
		// on every route.
		for _, path := range []string{"/v1/invoices?overdue=maybe", "/v1/payment-attempts?from=yesterday", "/v1/invoices?ids=in_nonsense"} {
			status, raw := a.request(t, http.MethodGet, path, a.alphaKey.Secret, nil)
			require.Equal(t, http.StatusBadRequest, status, path+": "+string(raw))
			require.Contains(t, string(raw), `"code":"invalid_query"`, path)
		}
		// What the client once refused itself the server now answers, in
		// process and over HTTP alike.
		for _, client := range []*openrails.Client{a.alpha, a.alphaRemote} {
			var refused *billing.StatusError
			_, err := client.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{Amount: decCredits(1), Currency: walletUnit, Source: "probe", SourceID: "probe"}})
			require.ErrorAs(t, err, &refused)
			require.Equal(t, billing.CodeInvalidParam, refused.Code)
			// No URL carries an empty path segment: refused before any I/O.
			_, err = client.Invoices().Get(t.Context(), billing.InvoiceID{})
			require.ErrorIs(t, err, billing.ErrInvalid)
			_, err = client.Customers().Get(t.Context(), billing.CustomerID{})
			require.ErrorIs(t, err, billing.ErrInvalid, "nor a zero customer id")
			_, err = client.UsageSessions().Get(t.Context(), "..")
			require.ErrorIs(t, err, billing.ErrInvalid, "nor a dot segment")
		}
		require.Empty(t, p.effects(t))
	})
	t.Run("OR-J04-S03/browser-network-retry-and-cancellation-stay-bounded", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		publicBrowser(t, a, p, "OR-UI-04")
		// The Go transport also honors its declared timeout even when the
		// host's injected HTTP client has none. The accepted request remains
		// blocked at a network boundary until cancellation reaches it.
		arrived := make(chan struct{}, 1)
		slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { arrived <- struct{}{}; <-r.Context().Done() }))
		defer slow.Close()
		remote, err := openrails.NewRemote(slow.URL, openrails.RemoteOptions{Timeout: 100 * time.Millisecond, HTTPClient: slow.Client(), Credentials: map[billing.MerchantID]openrails.RemoteCredential{a.alpha.MerchantID(): {APIKey: a.alphaKey.Secret}}})
		require.NoError(t, err)
		defer remote.Close(context.Background())
		client, err := remote.Merchant(a.alpha.MerchantID())
		require.NoError(t, err)
		_, err = invoke[*billing.ListPage[billing.Invoice]](t.Context(), client, "ListInvoices", billing.InvoiceListParams{})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, billing.ErrUnreachable)
		select {
		case <-arrived:
		default:
			t.Fatal("timeout never exercised the accepted network request")
		}
		require.Empty(t, p.effects(t))
	})
	t.Run("OR-J04-S04/expired-token-retry-commits-only-one-checkout", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		publicBrowser(t, a, p, "OR-UI-05")
		checkouts, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{})
		require.NoError(t, err)
		require.Len(t, checkouts.Items, 1)
		require.Equal(t, decUSD(19_980_000), checkouts.Items[0].Total)
		require.Equal(t, billing.CheckoutSessionOpen, checkouts.Items[0].Status)
		require.Nil(t, checkouts.Items[0].InvoiceID)
		invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{})
		require.NoError(t, err)
		require.Empty(t, invoices.Items)
		require.Empty(t, p.effects(t))
	})
}
