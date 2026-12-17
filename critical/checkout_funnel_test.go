//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/archivewire"
	"github.com/open-rails/openrails/internal/captcha"
	"github.com/open-rails/openrails/internal/modules/metrics"
	"github.com/open-rails/openrails/internal/sqlschema"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// checkoutOf reads the checkout's staff-only facts.
func checkoutOf(t *testing.T, a *authorityWorld, id billing.CheckoutSessionID) *billing.CheckoutFacts {
	t.Helper()
	session, err := a.alpha.Checkouts().Get(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, session.Facts)
	return session.Facts
}

func openCheckout(t *testing.T, a *authorityWorld, price billing.PriceID, attribution *billing.Attribution, headers map[string]string) billing.CheckoutSession {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, Attribution: attribution}, headers)
	require.Contains(t, []int{http.StatusCreated, http.StatusOK}, status, string(raw))
	return readCheckout(t, raw)
}

func payCheckout(t *testing.T, a *authorityWorld, session billing.CheckoutSession, payment billing.PaymentParams, key string, headers map[string]string) (int, billing.CheckoutSession) {
	t.Helper()
	all := map[string]string{"Idempotency-Key": key}
	for k, v := range headers {
		all[k] = v
	}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken, billing.PayParams{Payment: payment, ExpectedTotal: session.Total}, all)
	if status != http.StatusOK {
		return status, billing.CheckoutSession{}
	}
	return status, readCheckout(t, raw)
}

// cloudflareEdge is an address in Cloudflare's published egress ranges.
const cloudflareEdge = "173.245.48.1"

// behindCloudflare puts the test client behind the merchant's own proxy
// (loopback, a trusted proxy), which Cloudflare fronts.
func behindCloudflare(w *world) {
	w.cfg.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
}

// viaCloudflare is the X-Forwarded-For of client's request through
// Cloudflare's edge and the merchant's proxy.
func viaCloudflare(client string) string { return client + ", " + cloudflareEdge }

// underAttack is the precondition of a card-testing attack on the world's
// merchant: its captcha challenges every pay request until cleared.
func underAttack(t *testing.T, a *authorityWorld) (clear func()) {
	t.Helper()
	store := captcha.NewChallengeStore(slog.New(slog.DiscardHandler), abusestate.New(slog.New(slog.DiscardHandler), a.deps.Redis))
	subject := captcha.CardAttackModeSubject(a.alpha.MerchantID().UUID())
	store.MarkChallenged(t.Context(), subject, time.Hour)
	return func() { store.ClearChallenged(t.Context(), subject) }
}

// readIndexes is the indexes the plan of sql reads billing.invoices through,
// with sequential scans off: a sequential scan of the merchant's invoices
// fails it.
func readIndexes(t *testing.T, a *authorityWorld, sql string, args []any) []string {
	t.Helper()
	sql, err := sqlschema.Rewrite(sql, a.schema)
	require.NoError(t, err)
	tx, err := a.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), "SET LOCAL enable_seqscan = off")
	require.NoError(t, err)
	var explained string
	require.NoError(t, tx.QueryRow(t.Context(), "EXPLAIN (FORMAT JSON) "+sql, args...).Scan(&explained))
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	require.NoError(t, json.Unmarshal([]byte(explained), &plans))
	var out []string
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		require.False(t, n["Node Type"] == "Seq Scan" && (n["Relation Name"] == "invoices" || n["Relation Name"] == "checkout_sessions"), "invoices are scanned whole: %s", explained)
		if index, ok := n["Index Name"].(string); ok && (strings.HasPrefix(index, "invoices_") || strings.HasPrefix(index, "checkout_sessions_")) {
			out = append(out, index)
		}
		children, _ := n["Plans"].([]any)
		for _, c := range children {
			if child, ok := c.(map[string]any); ok {
				walk(child)
			}
		}
	}
	walk(plans[0].Plan)
	require.NotEmpty(t, out, "invoices are read through an index: %s", explained)
	return out
}

func TestCheckoutFunnel(t *testing.T) {
	t.Run("OR-J47-S01/steps-are-recorded-where-the-customer-takes-them", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) {
			w.deps.Redis = criticalRedis(t)
			w.cfg.Captcha = billing.CaptchaAccount{Provider: "turnstile", SiteKey: "critical-site", SecretKey: "critical-secret"}
			w.cfg.RateLimits = billing.RateLimitsConfig{Purchase: &billing.RateLimit{RequestsPerMinute: 1000}}
		})
		_, price := publicSale(t, a, "funnel-steps", amount("9.99 USD"), nil)
		created := openCheckout(t, a, price.ID, nil, nil)
		require.Nil(t, created.Facts, "the customer never reads their own checkout facts")
		facts := checkoutOf(t, a, created.ID)
		require.Equal(t, 1, facts.PurchaseNumber)
		require.Nil(t, facts.OpenedAt, "creating the invoice is not opening the payment form")
		require.Nil(t, facts.SubmittedAt)

		a.clock.Advance(time.Minute)
		opened := a.clock.Now()
		status, raw := a.request(t, http.MethodGet, "/v1/me/checkout-sessions/"+created.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		facts = checkoutOf(t, a, created.ID)
		require.NotNil(t, facts.OpenedAt)
		require.WithinDuration(t, opened, *facts.OpenedAt, time.Second)
		a.clock.Advance(time.Minute)
		status, raw = a.request(t, http.MethodGet, "/v1/me/checkout-sessions/"+created.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		_, err := a.alpha.Checkouts().Get(t.Context(), created.ID)
		require.NoError(t, err)
		again := checkoutOf(t, a, created.ID)
		same(t, facts.OpenedAt, again.OpenedAt, "only the first read in person opens it")

		// The attack captcha refuses the pay request ahead of its handler; the
		// customer still asked to pay.
		a.clock.Advance(time.Minute)
		submitted := a.clock.Now()
		clear := underAttack(t, a)
		token := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+created.ID.String()+"/pay", a.aliceToken,
			billing.PayParams{Payment: billing.PaymentParams{Token: token}, ExpectedTotal: created.Total}, map[string]string{"Idempotency-Key": "funnel-challenged"})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), "captcha_required")
		require.Empty(t, p.effects(t), "the challenged request charged nothing")
		facts = checkoutOf(t, a, created.ID)
		require.NotNil(t, facts.SubmittedAt, "a challenged pay request is still a submission")
		require.WithinDuration(t, submitted, *facts.SubmittedAt, time.Second)
		clear()

		a.clock.Advance(time.Minute)
		declined := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "0002", Decline: "insufficient_funds"})
		status, _ = payCheckout(t, a, created, billing.PaymentParams{Token: declined}, "funnel-declined", nil)
		require.Equal(t, http.StatusPaymentRequired, status)
		facts = checkoutOf(t, a, created.ID)
		require.WithinDuration(t, submitted, *facts.SubmittedAt, time.Second, "the first submission is kept")
		a.clock.Advance(time.Minute)
		status, paid := payCheckout(t, a, created, billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}, "funnel-paid", nil)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, billing.CheckoutSessionComplete, paid.Status)
		facts = checkoutOf(t, a, created.ID)
		same(t, again.OpenedAt, facts.OpenedAt)
		require.WithinDuration(t, submitted, *facts.SubmittedAt, time.Second, "the first submission is kept")

		// A one-call buy is opened and submitted when it is created.
		input := saleInput(t, a, p)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "funnel-one-call"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		bought := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, bought.Status)
		facts = checkoutOf(t, a, *bought.CheckoutSessionID)
		require.Equal(t, 2, facts.PurchaseNumber)
		require.NotNil(t, facts.OpenedAt)
		same(t, facts.OpenedAt, facts.SubmittedAt)

		// Renewals and other bills are not checkouts.
		page, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Len(t, page.Items, 2)
		for _, invoice := range page.Items {
			require.NotNil(t, invoice.Facts, "staff lists carry the facts")
		}
	})
	t.Run("OR-J47-S02/a-pay-url-is-opened-only-by-its-page", func(t *testing.T) {
		var page *httptest.Server
		a, p := newPaymentWorld(t, func(w *world) { page = declareCheckoutPage(t, &w.cfg, &w.deps) })
		serveCheckoutPage(t, page, a.engine)
		link := func(key string) (*billing.CheckoutSession, string) {
			_, price := publicSale(t, a, key, amount("10 USD"), nil)
			session, err := a.alpha.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{
				CustomerID: customerOf(a.alice), Lines: []billing.LineParams{{PriceID: price.ID}},
				PayURL: &billing.CheckoutPayURLParams{SuccessURL: alphaSite + "/paid"},
			}, openrails.WithIdempotencyKey(key))
			require.NoError(t, err)
			require.NotNil(t, session.PayURL)
			_, secret, claimed := strings.Cut(*session.PayURL, "#")
			require.True(t, claimed)
			return session, secret
		}
		unopened, _ := link("funnel-unopened")
		invoice, secret := link("funnel-opened")
		require.Nil(t, checkoutOf(t, a, invoice.ID).OpenedAt, "the merchant creating the link is not the customer opening it")
		status, _, raw := hostPageRequest(t, page, http.MethodGet, "/v1/me/checkout-sessions/"+invoice.ID.String(), secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NotNil(t, checkoutOf(t, a, invoice.ID).OpenedAt)
		token := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "0002", Decline: "insufficient_funds"})
		status, _, raw = hostPageRequest(t, page, http.MethodPost, "/v1/me/checkout-sessions/"+invoice.ID.String()+"/pay", secret,
			billing.PayParams{Payment: billing.PaymentParams{Token: token}, ExpectedTotal: invoice.Total}, map[string]string{"Idempotency-Key": "funnel-page-declined"})
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))

		a.clock.advanceTo(invoice.ExpiresAt.Add(time.Minute))
		for _, id := range []billing.CheckoutSessionID{unopened.ID, invoice.ID} {
			closed, err := invoke[*billing.CheckoutSession](t.Context(), a.alpha, "ExpireCheckoutSession", id)
			require.NoError(t, err)
			require.Equal(t, billing.CheckoutSessionExpired, closed.Status)
		}
		left := checkoutOf(t, a, unopened.ID)
		require.Nil(t, left.OpenedAt, "abandoned at created: the link was never opened")
		tried := checkoutOf(t, a, invoice.ID)
		require.NotNil(t, tried.OpenedAt)
		require.NotNil(t, tried.SubmittedAt, "abandoned after a submission")
	})
	t.Run("OR-J47-S03/checkout-measures-read-the-funnel-as-it-happened", func(t *testing.T) {
		a, p := newPaymentWorld(t, behindCloudflare)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		sale := func(key string) billing.PriceID {
			_, price := publicSale(t, a, key, amount("10 USD"), nil)
			return price.ID
		}
		via := func(country string, more map[string]string) map[string]string {
			out := map[string]string{"CF-IPCountry": country, "CF-Connecting-IP": "203.0.113.90", "X-Forwarded-For": viaCloudflare("203.0.113.90")}
			for k, v := range more {
				out[k] = v
			}
			return out
		}
		as := func(token string, method, path string, body any) {
			status, raw := a.request(t, method, path, token, body)
			require.Equal(t, http.StatusOK, status, string(raw))
		}
		card := func() string { return p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"}) }

		// Alice buys at once from France, from a newsletter: her first purchase.
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: sale("measures-first")}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: card()}, Attribution: &billing.Attribution{Source: ptr("newsletter")}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, via("FR", map[string]string{"Idempotency-Key": "measures-first"}))
		require.Equal(t, http.StatusCreated, status, string(raw))
		// She opens a second checkout from Germany and pays it.
		second := openCheckout(t, a, sale("measures-second"), &billing.Attribution{Source: ptr("search")}, via("DE", nil))
		as(a.aliceToken, http.MethodGet, "/v1/me/checkout-sessions/"+second.ID.String(), nil)
		status, _ = payCheckout(t, a, second, billing.PaymentParams{Token: card()}, "measures-second", nil)
		require.Equal(t, http.StatusOK, status)
		// Bob opens one and leaves.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: sale("measures-left")}}}, via("FR", nil))
		require.Equal(t, http.StatusCreated, status, string(raw))
		left := readCheckout(t, raw)
		as(a.bobToken, http.MethodGet, "/v1/me/checkout-sessions/"+left.ID.String(), nil)
		as(a.bobToken, http.MethodPost, "/v1/me/checkout-sessions/"+left.ID.String()+"/expire", nil)
		// Alice tries a card that is declined, and leaves.
		tried := openCheckout(t, a, sale("measures-tried"), nil, nil)
		as(a.aliceToken, http.MethodGet, "/v1/me/checkout-sessions/"+tried.ID.String(), nil)
		status, _ = payCheckout(t, a, tried, billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "0002", Decline: "insufficient_funds"})}, "measures-tried", nil)
		require.Equal(t, http.StatusPaymentRequired, status)
		as(a.aliceToken, http.MethodPost, "/v1/me/checkout-sessions/"+tried.ID.String()+"/expire", nil)
		// The merchant expires a session the customer never opened.
		unopened, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{CustomerID: customer,
			Lines: []billing.LineParams{{PriceID: sale("measures-unopened")}}}, openrails.WithIdempotencyKey("measures-unopened"))
		require.NoError(t, err)
		a.clock.Advance(2 * time.Hour)
		_, err = invoke[*billing.CheckoutSession](t.Context(), a.alphaRemote, "ExpireCheckoutSession", unopened.ID)
		require.NoError(t, err)
		// One is open, its form loaded.
		pending := openCheckout(t, a, sale("measures-open"), nil, nil)
		as(a.aliceToken, http.MethodGet, "/v1/me/checkout-sessions/"+pending.ID.String(), nil)

		window := &billing.MetricsRange{Last: "7d"}
		usd := map[string][]string{"currency": {"USD"}}
		funnel := map[string]int64{}
		for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"checkouts"}, By: []string{"step", "outcome"}, Range: window}) {
			if n := whole(t, row["checkouts"]); n != 0 {
				funnel[fmt.Sprint(row["step"])+"/"+fmt.Sprint(row["outcome"])] = n
			}
		}
		require.Equal(t, map[string]int64{"paid/paid": 2, "submitted/abandoned": 1, "opened/abandoned": 1, "created/abandoned": 1, "opened/open": 1}, funnel)
		rates := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"checkout_conversion_rate"}, Range: window}))
		require.InDelta(t, 2.0/4, fraction(t, rates["checkout_conversion_rate"]), 1e-12, "paid / settled opened: the unopened link and the open one are out")

		sales := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"sales", "sales_customers"}, Range: window}))
		require.EqualValues(t, 2, whole(t, sales["sales"]))
		require.EqualValues(t, 1, whole(t, sales["sales_customers"]))
		require.Equal(t, map[string]int64{"1": 1, "2": 1},
			split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"sales"}, By: []string{"purchase_number"}, Range: window}), "purchase_number", "sales"))

		// Where purchases and cash come from: country and source.
		require.Equal(t, map[string]int64{"FR": 10_000_000, "DE": 10_000_000},
			split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"country"}, Filters: usd, Range: window}), "country", "cash"))
		require.Equal(t, map[string]int64{"newsletter": 1, "search": 1},
			split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"sales"}, By: []string{"attribution_source"}, Range: window}), "attribution_source", "sales"))
		require.Equal(t, map[string]int64{"newsletter": 10_000_000, "search": 10_000_000},
			split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"attribution_source"}, Filters: usd, Range: window}), "attribution_source", "cash"))

		// Checkouts and sales read their own indexes, never every invoice.
		for measure, index := range map[string][]string{"checkouts": {"invoices_checkout_created_at_idx", "invoices_created_at_id_idx", "invoices_customer_id_created_at_id_idx", "checkout_sessions_created_idx", "checkout_sessions_customer_created_idx"}, "sales": {"invoices_sale_completed_at_idx", "checkout_sessions_completed_idx"}} {
			q := billing.QueryMetricsParams{Measures: []string{measure}, By: []string{"country"}, Range: window}
			plan, refused := metrics.ValidateIn(&q, a.clock.Now(), time.UTC)
			require.Nil(t, refused)
			statements, err := metrics.Statements(plan, a.alpha.MerchantID().UUID())
			require.NoError(t, err)
			for _, st := range statements {
				require.Subset(t, index, readIndexes(t, a, st.SQL, st.Args), "%s: %s", measure, st.SQL)
			}
		}

		// The overview carries the checkout section, and each of its widgets answers.
		board, err := invoke[*ops.Dashboard](t.Context(), a.alpha, "GetDashboard")
		require.NoError(t, err)
		require.True(t, board.Profile.Checkouts)
		ids := map[string]bool{}
		for _, w := range board.Widgets {
			ids[w.ID] = true
		}
		for _, id := range []string{"kpi-checkout-conversion", "section-checkouts", "checkout-funnel", "customers-by-type"} {
			require.True(t, ids[id], id)
		}
		overviewAnswers(t, a.alpha, board.Widgets, "USD")
		_, err = invoke[*ops.Dashboard](t.Context(), a.alpha, "SetDashboard", ops.SetDashboardParams{Widgets: board.Widgets})
		require.NoError(t, err, "the overview is a layout the merchant may save")
		notFunnel := ops.DashboardWidget{ID: "cash-funnel", Title: "Cash", Viz: "funnel", Grid: ops.DashboardGrid{W: 6, H: 4},
			Query: billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"cash_kind"}, Range: window}}
		_, err = invoke[*ops.Dashboard](t.Context(), a.alpha, "SetDashboard", ops.SetDashboardParams{Widgets: []ops.DashboardWidget{notFunnel}})
		var refusal *billing.StatusError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, billing.CodeDashboardInvalid, refusal.Code)
		require.Contains(t, fmt.Sprint(refusal.Metadata), "funnel_shape", "a funnel draws a count, never money")
	})
	t.Run("OR-J47-S04/purchase-number-counts-the-customers-paid-purchases", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		_, first := publicSale(t, a, "funnel-first", amount("5 USD"), nil)
		_, second := publicSale(t, a, "funnel-second", amount("6 USD"), nil)
		bought := publicPurchase(t, a, p, first.ID, 1, 5_000_000, "funnel-number-1")
		require.Equal(t, 1, checkoutOf(t, a, *bought.CheckoutSessionID).PurchaseNumber)
		abandoned, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: second.ID}}}, openrails.WithIdempotencyKey("funnel-number-abandoned"))
		require.NoError(t, err)
		require.NotNil(t, abandoned.Facts, "the application reads its own invoice's checkout facts")
		require.Equal(t, 2, abandoned.Facts.PurchaseNumber)
		_, err = invoke[*billing.CheckoutSession](t.Context(), a.alphaRemote, "ExpireCheckoutSession", abandoned.ID)
		require.NoError(t, err)
		again := publicPurchase(t, a, p, second.ID, 1, 6_000_000, "funnel-number-2")
		require.Equal(t, 2, checkoutOf(t, a, *again.CheckoutSessionID).PurchaseNumber, "an abandoned checkout is not a purchase")

		// A refunded purchase was still bought.
		armDestructive(t, a, true)
		_, err = a.alpha.Payments().Refund(t.Context(), *again.Payment.PaymentID, billing.RefundPaymentParams{Full: true, Reason: "Refund the second purchase"}, openrails.WithIdempotencyKey("funnel-number-refund"))
		require.NoError(t, err)
		third := publicPurchase(t, a, p, first.ID, 1, 5_000_000, "funnel-number-3")
		require.Equal(t, 3, checkoutOf(t, a, *third.CheckoutSessionID).PurchaseNumber)

		// Two checkouts open at once share the number neither has paid yet.
		left, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: first.ID}}}, openrails.WithIdempotencyKey("funnel-number-open-a"))
		require.NoError(t, err)
		right, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: second.ID}}}, openrails.WithIdempotencyKey("funnel-number-open-b"))
		require.NoError(t, err)
		require.Equal(t, 4, left.Facts.PurchaseNumber)
		require.Equal(t, 4, right.Facts.PurchaseNumber)

		other, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{CustomerID: billing.CustomerID(uuid.MustParse(a.bob.ID)), Lines: []billing.LineParams{{PriceID: first.ID}}}, openrails.WithIdempotencyKey("funnel-number-bob"))
		require.NoError(t, err)
		require.Equal(t, 1, other.Facts.PurchaseNumber, "purchases are counted per customer")
	})
	t.Run("OR-J47-S05/the-country-is-the-billing-address-then-the-ip-never-the-address", func(t *testing.T) {
		a, p := newPaymentWorld(t, behindCloudflare)
		_, price := publicSale(t, a, "funnel-country", amount("9.99 USD"), nil)
		_, other := publicSale(t, a, "funnel-country-ip", amount("9.99 USD"), nil)
		// The client's own address reaches OpenRails only in X-Forwarded-For.
		const client = "203.0.113.77"
		viaFrance := map[string]string{"CF-IPCountry": "FR", "CF-Connecting-IP": client, "X-Forwarded-For": viaCloudflare(client)}
		invoice := openCheckout(t, a, price.ID, nil, viaFrance)
		facts := checkoutOf(t, a, invoice.ID)
		require.Equal(t, "FR", *facts.IPCountry)
		require.Equal(t, "FR", *facts.Country)
		require.Equal(t, billing.CountrySourceIP, *facts.CountrySource)
		billingDE := &billing.BillingDetails{Address: &billing.BillingAddress{Country: ptr("de")}}
		status, _ := payCheckout(t, a, invoice, billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billingDE}, "funnel-country-pay", map[string]string{"CF-IPCountry": "US", "CF-Connecting-IP": client, "X-Forwarded-For": viaCloudflare(client)})
		require.Equal(t, http.StatusOK, status)
		facts = checkoutOf(t, a, invoice.ID)
		require.Equal(t, "DE", *facts.BillingCountry)
		require.Equal(t, "DE", *facts.Country)
		require.Equal(t, billing.CountrySourceBillingAddress, *facts.CountrySource)
		require.Equal(t, "FR", *facts.IPCountry, "the first request's country is kept")

		// Unknown and malformed countries are no evidence.
		unknown := openCheckout(t, a, other.ID, nil, map[string]string{"CF-IPCountry": "XX", "CF-Connecting-IP": client, "X-Forwarded-For": viaCloudflare(client)})
		facts = checkoutOf(t, a, unknown.ID)
		require.Nil(t, facts.IPCountry)
		require.Nil(t, facts.Country)
		require.Nil(t, facts.CountrySource)

		// A request that did not come through Cloudflare's edge is never read
		// for a country, though a trusted proxy relays the header.
		_, untrusted := publicSale(t, a, "funnel-untrusted", amount("9.99 USD"), nil)
		spoofed := openCheckout(t, a, untrusted.ID, nil, map[string]string{"CF-IPCountry": "FR", "X-Forwarded-For": client})
		require.Nil(t, checkoutOf(t, a, spoofed.ID).IPCountry)

		// Neither the invoice nor its archived row holds the address; the export
		// comes last, as it leaves the merchant's writes readonly.
		staff, raw := a.request(t, http.MethodGet, "/v1/checkout-sessions/"+invoice.ID.String(), a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, staff, string(raw))
		require.NotContains(t, string(raw), client)
		table, archived := "", 0
		_, err := archivewire.Read(bytes.NewReader(archiveBytes(t, a.alpha)), func(archivewire.Header) error { return nil }, func(r archivewire.Record) error {
			switch {
			case r.Kind == "table":
				table = r.Table
			case r.Kind == "copy" && table == "checkout_sessions":
				archived++
				if r.Data != nil {
					require.NotContains(t, *r.Data, client)
				}
			}
			return nil
		})
		require.NoError(t, err)
		require.Positive(t, archived)
	})
	t.Run("OR-J47-S06/the-language-is-the-first-in-person-requests", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		_, price := publicSale(t, a, "funnel-language", amount("9.99 USD"), nil)
		invoice := openCheckout(t, a, price.ID, nil, map[string]string{"Accept-Language": "pt-BR,pt;q=0.9,en;q=0.5"})
		require.Equal(t, "pt-BR", *checkoutOf(t, a, invoice.ID).Language)
		status, raw := a.request(t, http.MethodGet, "/v1/me/checkout-sessions/"+invoice.ID.String(), a.aliceToken, nil, map[string]string{"Accept-Language": "de"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, "pt-BR", *checkoutOf(t, a, invoice.ID).Language, "the first wins")
		for i, header := range []string{"*", "zh-Hant-TW", "es-419;q=0.8, fr;q=0.9", "not a tag!"} {
			want := []string{"", "zh-TW", "fr", ""}[i]
			_, each := publicSale(t, a, "funnel-language-"+string(rune('a'+i)), amount("9.99 USD"), nil)
			got := checkoutOf(t, a, openCheckout(t, a, each.ID, nil, map[string]string{"Accept-Language": header}).ID).Language
			if want == "" {
				require.Nil(t, got, header)
				continue
			}
			require.NotNil(t, got, header)
			require.Equal(t, want, *got, header)
		}
	})
	t.Run("OR-J47-S07/attribution-is-kept-bounded-and-never-refuses-a-sale", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		_, price := publicSale(t, a, "funnel-attribution", amount("9.99 USD"), nil)
		_, creator := publicSale(t, a, "funnel-attribution-creator", amount("9.99 USD"), nil)
		_, merchantPrice := publicSale(t, a, "funnel-attribution-app", amount("9.99 USD"), nil)
		given := &billing.Attribution{Source: ptr(" newsletter "), Medium: ptr("email"), Campaign: ptr("spring%2D2026"),
			Term: ptr("running shoes"), Content: ptr("banner%20a"), Referrer: ptr("https://Blog.Example.com/post/42?email=x"), Affiliate: ptr("partner-7")}
		invoice := openCheckout(t, a, price.ID, given, nil)
		got := checkoutOf(t, a, invoice.ID).Attribution
		require.Equal(t, "newsletter", *got.Source)
		require.Equal(t, "email", *got.Medium)
		require.Equal(t, "spring-2026", *got.Campaign, "percent escapes are decoded")
		require.Equal(t, "running shoes", *got.Term)
		require.Equal(t, "banner a", *got.Content)
		require.Equal(t, "blog.example.com", *got.Referrer, "never the path or query")
		require.Equal(t, "partner-7", *got.Affiliate)
		reopened := openCheckout(t, a, price.ID, &billing.Attribution{Source: ptr("search")}, nil)
		require.Equal(t, invoice.ID, reopened.ID)
		require.Equal(t, "newsletter", *checkoutOf(t, a, invoice.ID).Attribution.Source, "the open invoice keeps its first attribution")

		// An @creator source or a card number still makes the checkout, without that field.
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: creator.ID}},
			Attribution: &billing.Attribution{Source: ptr("@creator"), Campaign: ptr("launch"), Affiliate: ptr("4242424242424242")}})
		require.Equal(t, http.StatusCreated, status, string(raw))
		made := readCheckout(t, raw)
		kept := checkoutOf(t, a, made.ID).Attribution
		require.Nil(t, kept.Source)
		require.Nil(t, kept.Affiliate)
		require.Equal(t, "launch", *kept.Campaign)

		app, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: merchantPrice.ID}},
			Attribution: &billing.Attribution{Affiliate: ptr("reseller-1"), Referrer: ptr("partner_shop.example.org:8443/landing")}}, openrails.WithIdempotencyKey("funnel-attribution-app"))
		require.NoError(t, err)
		require.Equal(t, "reseller-1", *app.Facts.Attribution.Affiliate)
		require.Equal(t, "partner_shop.example.org", *app.Facts.Attribution.Referrer)
		require.Nil(t, app.Facts.Attribution.Source)

		// Each of these is left out; the rest of the invoice stands.
		for i, bad := range []billing.Attribution{
			{Source: ptr(strings.Repeat("a", 101))},
			{Medium: ptr("line\nbreak")},
			{Medium: ptr("zero\u200bwidth")},
			{Medium: ptr("bidi\u202eflip")},
			{Campaign: ptr("alice@example.com")},
			{Campaign: ptr("alice\uff20example.com")},
			{Campaign: ptr("alice\ufe6bexample.com")},
			{Campaign: ptr("alice%40example.com")},
			{Campaign: ptr("alice%2540example.com")},
			{Term: ptr("alice@example.com")},
			{Content: ptr(strings.Repeat(" ", 4096) + "short")},
			{Affiliate: ptr("4242424242424242")},
			{Affiliate: ptr("4242.4242.4242.4242")},
			{Affiliate: ptr("4242/4242/4242/4242")},
			{Affiliate: ptr("\uff14\uff12\uff14\uff12\uff14\uff12\uff14\uff12\uff14\uff12\uff14\uff12\uff14\uff12\uff14\uff12")},
			{Referrer: ptr("https://[2001:db8::1]/")},
			{Referrer: ptr("https://exa%zzmple.com/")},
			{Referrer: ptr("not a host")},
		} {
			bad.Source = coalesce(bad.Source, ptr("kept"))
			made, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: merchantPrice.ID}}, Attribution: &bad}, openrails.WithIdempotencyKey("funnel-attribution-bad-"+string(rune('a'+i))))
			require.NoError(t, err, "case %d", i)
			got := made.Facts.Attribution
			for _, field := range []*string{got.Medium, got.Campaign, got.Term, got.Content, got.Referrer, got.Affiliate} {
				require.Nil(t, field, "case %d is left out", i)
			}
			if i == 0 {
				require.Nil(t, got.Source)
			} else {
				require.Equal(t, "kept", *got.Source, "case %d keeps the other fields", i)
			}
		}
		require.Equal(t, "50%off", *firstCampaign(t, a, customer, merchantPrice.ID, "50%off"), "a lone % stays as written")
	})
	t.Run("OR-J47-S09/an-unpaid-checkout-keeps-its-facts-for-90-days", func(t *testing.T) {
		a, _ := newPaymentWorld(t, behindCloudflare)
		w := a.world
		fleet := quietFleet(t, w)
		_, price := publicSale(t, a, "funnel-retained", amount("9.99 USD"), nil)
		invoice := openCheckout(t, a, price.ID, &billing.Attribution{Campaign: ptr("retained")}, map[string]string{"CF-IPCountry": "JP", "CF-Connecting-IP": "203.0.113.81", "X-Forwarded-For": viaCloudflare("203.0.113.81"), "Accept-Language": "ja"})
		status, raw := a.request(t, http.MethodGet, "/v1/me/checkout-sessions/"+invoice.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		w.clock.Advance(25 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		w.clock.Advance(89 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		facts := checkoutOf(t, a, invoice.ID)
		require.NotNil(t, facts.OpenedAt, "an abandoned checkout is kept for 90 days")
		require.Equal(t, "JP", *facts.Country)
		require.Equal(t, "ja", *facts.Language)
		require.Equal(t, "retained", *facts.Attribution.Campaign)
		// The merchant's archive carries the facts to a restore.
		_, restored := archiveTarget(t, w)
		_, err := importArchive(t.Context(), restored, bytes.NewReader(archiveBytes(t, a.alpha)))
		require.NoError(t, err)
		moved, err := restored.Checkouts().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		same(t, facts, moved.Facts)
		w.clock.Advance(2 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		_, err = a.alpha.Checkouts().Get(t.Context(), invoice.ID)
		require.ErrorIs(t, err, billing.ErrNotFound, "90 days after it closed it is gone")
	})
	t.Run("OR-J47-S08/renewals-name-the-checkout-that-bought-their-subscription", func(t *testing.T) {
		a, p := newPaymentWorld(t, behindCloudflare)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "funnel-membership", DisplayName: "Membership", Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "funnel-membership-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}, Attribution: &billing.Attribution{Campaign: ptr("renewals")}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "funnel-membership", "CF-IPCountry": "SE", "CF-Connecting-IP": "203.0.113.80", "X-Forwarded-For": viaCloudflare("203.0.113.80")})
		require.Equal(t, http.StatusCreated, status, string(raw))
		bought := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.InvoicePaid, bought.Status)
		require.NotNil(t, bought.Lines[0].SubscriptionID)
		sub, err := a.alpha.Subscriptions().Get(t.Context(), *bought.Lines[0].SubscriptionID)
		require.NoError(t, err)

		due := *sub.CurrentPeriodEndsAt
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		renewalSettled(t, a, p, sub, due)
		bills, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, bills.Items, 1)
		renewal := bills.Items[0]
		require.Equal(t, billing.InvoiceOriginSubscription, renewal.Origin)
		require.NotNil(t, renewal.CheckoutSessionID, "a renewal names the checkout that bought it")
		require.Equal(t, bought.CheckoutSessionID, renewal.CheckoutSessionID)
		checkout := checkoutOf(t, a, *renewal.CheckoutSessionID)
		require.Equal(t, "SE", *checkout.Country)
		require.Equal(t, "renewals", *checkout.Attribution.Campaign)
		// The renewal's cash counts where and from what its checkout came.
		window := &billing.MetricsRange{From: due.Add(-48 * time.Hour).Format(time.DateOnly), To: due.Add(24 * time.Hour).Format(time.DateOnly)}
		usd := map[string][]string{"currency": {"USD"}, "cash_kind": {"payment"}}
		require.Equal(t, map[string]int64{"SE": 20_000_000},
			split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"country"}, Filters: usd, Range: window}), "country", "cash"))
		require.Equal(t, map[string]int64{"renewals": 20_000_000},
			split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"attribution_campaign"}, Filters: usd, Range: window}), "attribution_campaign", "cash"))
		require.Equal(t, map[string]int64{"new": 10_000_000, "": 10_000_000},
			split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"customer_type"}, Filters: usd, Range: window}), "customer_type", "cash"),
			"a renewal's cash bought nothing new: no customer type")

		// An upgrade's membership keeps the checkout, and so do its bills.
		higher := upgradePrice(t, a, sub)
		a.clock.Advance(12 * time.Hour)
		status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": higher.ID}, map[string]string{"Idempotency-Key": "funnel-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.NotNil(t, changed.SubscriptionID)
		require.Equal(t, sub.ID, *changed.SubscriptionID, "the engine mutates the subscription in place")
		upgraded, err := a.alpha.Subscriptions().Get(t.Context(), *changed.SubscriptionID)
		require.NoError(t, err)
		upgradeDue := *upgraded.CurrentPeriodEndsAt
		renewedAt(t, a, fleet, upgraded.ID, upgradeDue, upgradeDue)
		bills, err = invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{SubscriptionID: upgraded.ID})
		require.NoError(t, err)
		renewed := 0
		for _, bill := range bills.Items {
			if bill.Origin != billing.InvoiceOriginSubscription || bill.Renewal == nil {
				continue
			}
			require.NotNil(t, bill.CheckoutSessionID, "%s names the checkout", bill.ID)
			require.Equal(t, bought.CheckoutSessionID, bill.CheckoutSessionID)
			if bill.Renewal.PeriodStartsAt.Equal(upgradeDue) {
				renewed++
			}
		}
		require.Equal(t, 1, renewed, "the upgraded membership's renewal")
	})
	t.Run("OR-J47-S10/the-customer-type-is-new-returning-or-reactivated", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		card := func() string { return p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"}) }
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "type-membership", DisplayName: "Membership", Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		daily, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "type-membership-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		_, book := publicSale(t, a, "type-book", amount("5 USD"), nil)
		_, extra := publicSale(t, a, "type-extra", amount("6 USD"), nil)

		// A first purchase by a customer who never subscribed is new.
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: daily.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: card()}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "type-membership"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Nil(t, readCheckout(t, raw).Facts, "the customer never reads its own type")
		joined := paidCheckoutInvoice(t, a, raw)
		require.Equal(t, billing.CustomerTypeNew, checkoutOf(t, a, *joined.CheckoutSessionID).CustomerType)
		require.NotNil(t, joined.Lines[0].SubscriptionID)
		sub := *joined.Lines[0].SubscriptionID

		// A subscriber buying more is returning.
		more := publicPurchase(t, a, p, book.ID, 1, 5_000_000, "type-more")
		require.Equal(t, billing.CustomerTypeReturning, checkoutOf(t, a, *more.CheckoutSessionID).CustomerType)

		// Once its subscription ended, a former subscriber's purchase reactivates it.
		_, err = a.alpha.Subscriptions().Cancel(t.Context(), sub, billing.CancelSubscriptionParams{Reason: "Membership ends now", RevokeAccess: true})
		require.NoError(t, err)
		back := publicPurchase(t, a, p, extra.ID, 1, 6_000_000, "type-back")
		require.Equal(t, billing.CustomerTypeReactivated, checkoutOf(t, a, *back.CheckoutSessionID).CustomerType)

		// Another customer's first checkout is new, whoever started it.
		bob, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{CustomerID: billing.CustomerID(uuid.MustParse(a.bob.ID)), Lines: []billing.LineParams{{PriceID: book.ID}}}, openrails.WithIdempotencyKey("type-bob"))
		require.NoError(t, err)
		require.Equal(t, billing.CustomerTypeNew, bob.Facts.CustomerType)

		// Sales and their cash split by it.
		now := a.clock.Now()
		window := &billing.MetricsRange{From: now.Add(-48 * time.Hour).Format(time.DateOnly), To: now.Add(48 * time.Hour).Format(time.DateOnly)}
		byType := func(measure string, filters map[string][]string) map[string]int64 {
			return split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{measure}, By: []string{"customer_type"}, Filters: filters, Range: window}), "customer_type", measure)
		}
		require.Equal(t, map[string]int64{"new": 1, "returning": 1, "reactivated": 1}, byType("sales", nil))
		require.Equal(t, map[string]int64{"new": 10_000_000, "returning": 5_000_000, "reactivated": 6_000_000},
			byType("cash", map[string][]string{"currency": {"USD"}, "cash_kind": {"payment"}}))
	})
	t.Run("OR-J47-S11/spending-a-merchants-units-is-not-a-checkout", func(t *testing.T) {
		s, _ := unitPaymentWorld(t)
		a := s.a
		gold := s.pack(t, "funnel-gold", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
		sword := s.item(t, "funnel-sword", catalog.OwnershipConsumable, 50, "GOLD", "shop:sword")

		pack := s.buy(t, gold["usd"], 20_000_000, "funnel-gold")
		require.Equal(t, 1, checkoutOf(t, a, *pack.CheckoutSessionID).PurchaseNumber)
		for i := range 3 {
			status, raw := s.spend(t, sword, fmt.Sprintf("funnel-sword-%d", i))
			require.Equal(t, http.StatusCreated, status, string(raw))
			spent := readCheckout(t, raw)
			require.Equal(t, billing.CheckoutSessionComplete, spent.Status)
			read, err := a.alpha.Checkouts().Get(t.Context(), spent.ID)
			require.NoError(t, err)
			require.Nil(t, read.Facts, "a unit purchase has no money-checkout facts")
		}
		again := s.buy(t, gold["usd"], 20_000_000, "funnel-gold-again")
		facts := checkoutOf(t, a, *again.CheckoutSessionID)
		require.Equal(t, 2, facts.PurchaseNumber, "spends are no purchases")
		require.Equal(t, billing.CustomerTypeReturning, facts.CustomerType)

		window := &billing.MetricsRange{Last: "7d"}
		funnel := map[string]int64{}
		for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"checkouts"}, By: []string{"step", "outcome"}, Range: window}) {
			if n := whole(t, row["checkouts"]); n != 0 {
				funnel[fmt.Sprint(row["step"])+"/"+fmt.Sprint(row["outcome"])] = n
			}
		}
		require.Equal(t, map[string]int64{"paid/paid": 2}, funnel)
		read := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"checkout_conversion_rate", "sales", "sales_customers"}, Range: window}))
		require.InDelta(t, 1.0, fraction(t, read["checkout_conversion_rate"]), 1e-12)
		require.EqualValues(t, 2, whole(t, read["sales"]))
		require.EqualValues(t, 1, whole(t, read["sales_customers"]))
		require.Equal(t, map[string]int64{"1": 1, "2": 1},
			split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"sales"}, By: []string{"purchase_number"}, Range: window}), "purchase_number", "sales"))
	})
	t.Run("OR-J47-S12/an-erasure-clears-a-checkouts-attribution", func(t *testing.T) {
		a, provider := newPaymentWorld(t, func(w *world) { w.deps.UserInfo = nil })
		customer := customerOf(a.alice)
		declareContact(t, a.alpha, customer, "erased-buyer", "erased-buyer@directory.invalid")
		other := keptCustomer(t, a, "other-buyer")
		_, price := publicSale(t, a, "funnel-erased", amount("9.99 USD"), nil)
		given := billing.Attribution{Source: ptr("newsletter"), Medium: ptr("email"), Campaign: ptr("spring"), Term: ptr("recipient-4711"),
			Content: ptr("variant-b"), Referrer: ptr("news.example.org"), Affiliate: ptr("partner-7")}
		read := func(cursor string) *billing.EventPage {
			t.Helper()
			page, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Cursor: cursor})
			require.NoError(t, err)
			require.False(t, page.HasMore)
			return page
		}
		checkoutFact := func(page *billing.EventPage, id billing.CheckoutSessionID, kind billing.HostEventType) (billing.Event, billing.CheckoutSessionHostEvent) {
			t.Helper()
			for _, event := range page.Data {
				if event.Type == string(kind) && event.Subject.ID == id.String() {
					var data billing.CheckoutSessionHostEvent
					require.NoError(t, json.Unmarshal(event.Data, &data))
					return event, data
				}
			}
			t.Fatalf("missing %s fact for %s", kind, id)
			return billing.Event{}, billing.CheckoutSessionHostEvent{}
		}
		start := read("").NextCursor
		otherCheckout, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{CustomerID: other, Lines: []billing.LineParams{{PriceID: price.ID}},
			Attribution: &billing.Attribution{Term: ptr("recipient-4712")}}, openrails.WithIdempotencyKey("funnel-other"))
		require.NoError(t, err)
		made, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, Attribution: &given}, openrails.WithIdempotencyKey("funnel-erased"))
		require.NoError(t, err)
		made, err = a.alphaRemote.Checkouts().Update(t.Context(), made.ID, billing.UpdateMerchantCheckoutSessionParams{CustomerID: customer})
		require.NoError(t, err)
		before := read(start)
		created, data := checkoutFact(before, made.ID, billing.HostEventCheckoutSessionCreated)
		require.True(t, data.CustomerID.IsZero(), "its creation fact predates customer binding")
		require.Equal(t, decUSD(9_990_000), data.Amount)
		require.Equal(t, &given, data.Attribution)

		// Erase while the provider's accepted payment is on its way back,
		// then let settlement record its checkout fact.
		held := provider.core.Hold(stripePaymentIntentPosts, stripemock.HoldResponse)
		defer held.Release()
		pay := billing.PayParams{ExpectedTotal: made.Total, Payment: billing.PaymentParams{
			Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"}),
		}}
		done := make(chan error, 1)
		go func() {
			status, raw, err := a.do(t.Context(), http.MethodPost, "/v1/me/checkout-sessions/"+made.ID.String()+"/pay", a.aliceToken, pay,
				map[string]string{"Idempotency-Key": "funnel-erased-payment"})
			if err == nil && status != http.StatusOK {
				err = fmt.Errorf("checkout pay answered %d: %s", status, raw)
			}
			done <- err
		}()
		select {
		case <-held.Arrived():
		case err := <-done:
			t.Fatalf("payment finished before the provider hold: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("payment did not reach the provider")
		}
		_, err = a.alphaRemote.Customers().Delete(t.Context(), customer)
		require.NoError(t, err)
		facts := checkoutOf(t, a, made.ID)
		require.Equal(t, billing.Attribution{}, facts.Attribution, "an erasure leaves nothing attribution said of the customer")
		require.Equal(t, 1, facts.PurchaseNumber, "the checkout itself stands")
		after := read(before.NextCursor)
		require.True(t, slices.ContainsFunc(after.Data, func(event billing.Event) bool {
			return event.Type == string(billing.HostEventCustomerErased) && event.Subject.ID == customer.String()
		}), "the checkout cursor still reads through to the erasure")
		held.Release()
		require.NoError(t, <-done)

		replay := read(start)
		redacted, scrubbed := checkoutFact(replay, made.ID, billing.HostEventCheckoutSessionCreated)
		require.Equal(t, created.ID, redacted.ID)
		assert.Nil(t, scrubbed.Attribution, "replaying the original fact after erasure returns no attribution")
		data.Attribution, scrubbed.Attribution = nil, nil
		same(t, data, scrubbed)
		_, otherData := checkoutFact(replay, otherCheckout.ID, billing.HostEventCheckoutSessionCreated)
		require.Equal(t, &billing.Attribution{Term: ptr("recipient-4712")}, otherData.Attribution)
		_, completed := checkoutFact(read(after.NextCursor), made.ID, billing.HostEventCheckoutSessionCompleted)
		require.Equal(t, decUSD(9_990_000), completed.Amount)
		require.Nil(t, completed.Attribution, "settlement beside erasure does not restore attribution")
	})
	t.Run("OR-J47-S13/a-charges-captcha-subjects-keep-no-client-address", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) {
			behindCloudflare(w)
			w.deps.Redis = criticalRedis(t)
			w.cfg.Captcha = billing.CaptchaAccount{Provider: "turnstile", SiteKey: "critical-site", SecretKey: "critical-secret"}
			w.cfg.RateLimits = billing.RateLimitsConfig{Purchase: &billing.RateLimit{RequestsPerMinute: 1000}}
		})
		_, price := publicSale(t, a, "funnel-subjects", amount("9.99 USD"), nil)
		const client, other = "203.0.113.78", "203.0.113.79"
		from := func(ip string) map[string]string {
			return map[string]string{"CF-Connecting-IP": ip, "X-Forwarded-For": viaCloudflare(ip)}
		}
		session := openCheckout(t, a, price.ID, nil, from(client))
		declined := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "0002", Decline: "insufficient_funds"})
		status, _ := payCheckout(t, a, session, billing.PaymentParams{Token: declined}, "funnel-subjects-declined", from(client))
		require.Equal(t, http.StatusPaymentRequired, status)

		// The charge keeps its request's captcha subjects for its worker; no
		// client address is among them.
		var payload []byte
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT payload FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND payload ? 'order_captcha_subjects' ORDER BY created_at DESC LIMIT 1", a.alpha.MerchantID().UUID()).Scan(&payload))
		require.NotContains(t, string(payload), client)
		var kept struct {
			Subjects []string `json:"order_captcha_subjects"`
		}
		require.NoError(t, json.Unmarshal(payload, &kept))
		require.Len(t, kept.Subjects, 1)

		// It is the subject the limiter checks: challenged, the address's next
		// pay is refused and another address's is not.
		store := captcha.NewChallengeStore(slog.New(slog.DiscardHandler), abusestate.New(slog.New(slog.DiscardHandler), a.deps.Redis))
		store.MarkChallenged(t.Context(), kept.Subjects[0], time.Hour)
		approved := func() billing.PaymentParams {
			return billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}
		}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+session.ID.String()+"/pay", a.aliceToken,
			billing.PayParams{Payment: approved(), ExpectedTotal: session.Total}, map[string]string{"Idempotency-Key": "funnel-subjects-challenged", "CF-Connecting-IP": client, "X-Forwarded-For": viaCloudflare(client)})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), "captcha_required")
		status, _ = payCheckout(t, a, session, approved(), "funnel-subjects-other", from(other))
		require.Equal(t, http.StatusOK, status)
	})
}

func coalesce(v, fallback *string) *string {
	if v != nil {
		return v
	}
	return fallback
}

// firstCampaign is the campaign a new merchant invoice of price keeps.
func firstCampaign(t *testing.T, a *authorityWorld, customer billing.CustomerID, price billing.PriceID, campaign string) *string {
	t.Helper()
	made, err := a.alphaRemote.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: []billing.LineParams{{PriceID: price}},
		Attribution: &billing.Attribution{Campaign: &campaign}}, openrails.WithIdempotencyKey("funnel-campaign-"+campaign))
	require.NoError(t, err)
	return made.Facts.Attribution.Campaign
}
