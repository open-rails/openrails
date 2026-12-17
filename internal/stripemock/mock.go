package stripemock

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Object is one Stripe API object as its JSON decodes.
type Object = map[string]any

// Options configure a Mock.
type Options struct {
	// Clock is the mock's only time source. Nil means time.Now.
	Clock func() time.Time
}

// Card is a card as a browser enters it. Decline "" approves; a Stripe
// decline_code declines its charges; "auth" makes them require issuer
// authentication.
type Card struct {
	Brand, Last4, Decline string
	// ExpMonth and ExpYear are its expiry; zero is 12/2035.
	ExpMonth, ExpYear int
}

// Call is one request the mock received.
type Call struct {
	Method, Path   string
	IdempotencyKey string
	Form           url.Values
}

// Stripe retains an executed request's status and body, including declines,
// for at least 24 hours. The mock chooses the earliest permitted expiry.
// https://docs.stripe.com/api/idempotent_requests
type idempotentRequest struct {
	method, path, params string
	createdAt            time.Time
	status               int
	body                 []byte
}

// Mock is a stateful Stripe. It is an http.Handler (for a listener) and an
// http.RoundTripper (for in-process clients). All methods are safe for
// concurrent use.
type Mock struct {
	server *httptest.Server

	mu              sync.Mutex
	now             func() time.Time
	customers       map[string]Object
	setups          map[string]Object
	methods         map[string]Object
	declines        map[string]string
	advice          map[string]Advice
	blocks          map[string]string
	intents         map[string]Object
	order           []string
	charges         map[string]Object
	disputes        map[string]Object
	refunds         map[string]Object
	refundOrder     []string
	subs            map[string]Object
	schedules       map[string]Object
	invoices        map[string]Object
	sessions        map[string]Object
	sessionOrder    []string
	idem            map[string]*idempotentRequest
	visibilityDelay time.Duration
	visibleAt       map[string]time.Time
	requests        []Call
	writes          []Call
	intercepts      []*intercept
	odd             []string
	lose, lost      int
	listDown        bool
	chargesDown     bool
	subsDown        bool
	pricesDown      bool
	// products and prices are the account's catalog; inline prices are
	// readable by id and never listed. reads are the GET paths served.
	products map[string]Object
	prices   map[string]Object
	inline   map[string]bool
	reads    []string
	// domains are each account's payment method domains.
	domains map[string][]Object
	// webhookEndpoints are each account's webhook endpoints.
	webhookEndpoints map[string][]Object
	webhook          webhookTarget
	events           []Event
	// thinEvents are the v2 events a thin destination was sent, by id.
	thinEvents map[string]Object

	// balances are the balance transactions for charges, refunds and disputes.
	balances map[string]Object

	// rawCardDisabled simulates a Stripe account without raw card data API access.
	rawCardDisabled bool
	// rawDeclines maps a raw card number to its decline behavior ("auth" or decline_code).
	rawDeclines map[string]string
	rawAdvice   map[string]Advice
}

// New starts a Mock on a loopback listener; see URL and Close.
func New(opts Options) *Mock {
	m := NewUnstarted(opts)
	m.server = httptest.NewServer(m)
	return m
}

// NewUnstarted is a Mock with no listener, for use as a RoundTripper or a
// Handler the caller serves.
func NewUnstarted(opts Options) *Mock {
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	return &Mock{now: opts.Clock, customers: map[string]Object{}, setups: map[string]Object{}, methods: map[string]Object{}, declines: map[string]string{}, advice: map[string]Advice{}, blocks: map[string]string{},
		intents: map[string]Object{}, charges: map[string]Object{}, disputes: map[string]Object{}, balances: map[string]Object{}, refunds: map[string]Object{}, subs: map[string]Object{}, schedules: map[string]Object{}, invoices: map[string]Object{}, sessions: map[string]Object{},
		idem: map[string]*idempotentRequest{}, visibleAt: map[string]time.Time{}, domains: map[string][]Object{}, webhookEndpoints: map[string][]Object{},
		products: map[string]Object{}, prices: map[string]Object{}, inline: map[string]bool{}, thinEvents: map[string]Object{}, rawDeclines: map[string]string{}}
}

// SetRawCardAccess controls whether the mock accepts raw card numbers on
// POST /v1/tokens, /v1/payment_intents, and /v1/setup_intents. Enabled by default.
func (m *Mock) SetRawCardAccess(enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rawCardDisabled = !enabled
}

// SetRawCardDecline sets the decline or "auth" behavior for a raw card number
// submitted via payment_method_data[card][number].
func (m *Mock) SetRawCardDecline(cardNumber, decline string, advice ...Advice) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rawAdvice, cardNumber)
	if decline == "" {
		delete(m.rawDeclines, cardNumber)
		return
	}
	m.rawDeclines[cardNumber] = decline
	if len(advice) != 0 {
		if m.rawAdvice == nil {
			m.rawAdvice = make(map[string]Advice)
		}
		m.rawAdvice[cardNumber] = advice[0]
	}
}

// URL is the loopback API root: Deps.ProviderEndpoints.StripeAPIURL.
func (m *Mock) URL() string {
	if m.server == nil {
		panic("stripemock: URL of an unstarted mock")
	}
	return m.server.URL
}

// Close stops the listener, if any.
func (m *Mock) Close() {
	if m.server != nil {
		m.server.Close()
	}
}

// idSeq is process-wide: Stripe ids are unique across accounts, so mocks
// standing in for two accounts never mint the same id.
var idSeq atomic.Int64

func (m *Mock) id(prefix string) string {
	return fmt.Sprintf("%s_gf%09d", prefix, idSeq.Add(1))
}

// ServeHTTP serves the API on a listener. A lost request aborts the
// connection.
func (m *Mock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	res, err := m.RoundTrip(r)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	defer res.Body.Close()
	for k, v := range res.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

// RoundTrip serves r in process.
func (m *Mock) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	form, _ := url.ParseQuery(string(body))
	m.mu.Lock()
	if r.Method != http.MethodGet {
		m.requests = append(m.requests, Call{Method: r.Method, Path: r.URL.Path, IdempotencyKey: r.Header.Get("Idempotency-Key"), Form: form})
	} else {
		m.reads = append(m.reads, r.URL.Path)
	}
	creates := r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents"
	lost := m.lose > 0 && creates
	if lost {
		m.lose--
		m.lost++
	}
	down := m.listDown && r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents" ||
		m.chargesDown && r.Method == http.MethodGet && r.URL.Path == "/v1/charges" ||
		m.subsDown && r.Method != http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/subscriptions/") ||
		m.pricesDown && r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/prices/")
	intercepts := append([]*intercept(nil), m.intercepts...)
	m.mu.Unlock()
	var hook *intercept
	for _, ic := range intercepts {
		if ic.match(r) {
			hook = ic
		}
	}
	if lost {
		return nil, errors.New("stripemock: connection reset before Stripe received the request")
	}
	if down {
		return respond(r, http.StatusServiceUnavailable, []byte(`{"error":{"type":"api_error","message":"unavailable"}}`)), nil
	}
	replay, key, claimed := m.beginIdempotentRequest(r, form)
	if replay != nil {
		return respond(r, replay.status, replay.body), nil
	}
	defer m.abandonIdempotentRequest(key, claimed)
	serve := func() *http.Response {
		status, raw := m.serve(r, form, claimed)
		return respond(r, status, raw)
	}
	if hook != nil {
		return hook.fn(r, serve)
	}
	return serve(), nil
}

func respond(r *http.Request, status int, raw []byte) *http.Response {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	rec.WriteHeader(status)
	_, _ = rec.Write(raw)
	res := rec.Result()
	res.Request = r
	return res
}

type stored struct {
	status int
	body   []byte
}

func (m *Mock) beginIdempotentRequest(r *http.Request, form url.Values) (*stored, string, *idempotentRequest) {
	key := r.Header.Get("Idempotency-Key")
	if r.Method != http.MethodPost || key == "" {
		return nil, "", nil
	}
	key = r.Header.Get("Stripe-Account") + "|" + key
	m.mu.Lock()
	defer m.mu.Unlock()
	if previous := m.idem[key]; previous != nil {
		switch {
		case previous.status != 0 && !m.now().Before(previous.createdAt.Add(24*time.Hour)):
			delete(m.idem, key)
		case previous.method != r.Method || previous.path != r.URL.Path || previous.params != form.Encode():
			return &stored{http.StatusBadRequest, []byte(`{"error":{"type":"idempotency_error","message":"Keys for idempotent requests can only be used with the same parameters"}}`)}, key, nil
		case previous.status == 0:
			return &stored{http.StatusConflict, []byte(`{"error":{"type":"invalid_request_error","code":"idempotency_key_in_use","message":"Another request is executing with this idempotency key"}}`)}, key, nil
		default:
			return &stored{previous.status, previous.body}, key, nil
		}
	}
	claim := &idempotentRequest{method: r.Method, path: r.URL.Path, params: form.Encode(), createdAt: m.now()}
	m.idem[key] = claim
	return nil, key, claim
}

func (m *Mock) abandonIdempotentRequest(key string, claim *idempotentRequest) {
	if claim == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.idem[key] == claim && claim.status == 0 {
		delete(m.idem, key)
	}
}

func (m *Mock) serve(r *http.Request, form url.Values, claimed *idempotentRequest) (int, []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Method != http.MethodGet {
		m.writes = append(m.writes, Call{Method: r.Method, Path: r.URL.Path, IdempotencyKey: r.Header.Get("Idempotency-Key"), Form: form})
	}
	status, out := m.route(r, form)
	raw, _ := json.Marshal(out)
	// Validation failures do not start an operation. Executed outcomes,
	// including issuer declines and server failures, retain status and body.
	if claimed != nil && status != http.StatusBadRequest && status != http.StatusNotFound {
		claimed.status, claimed.body = status, raw
	}
	return status, raw
}

func metadataOf(form url.Values) map[string]string {
	out := map[string]string{}
	for k, vs := range form {
		if strings.HasPrefix(k, "metadata[") {
			out[strings.TrimSuffix(strings.TrimPrefix(k, "metadata["), "]")] = vs[0]
		}
	}
	return out
}

var metadataQuery = regexp.MustCompile(`metadata\['([^']+)'\]:'([^']*)'`)

func (m *Mock) route(r *http.Request, form url.Values) (int, any) {
	p, q := r.URL.Path, r.URL.Query()
	seg := strings.Split(strings.TrimPrefix(p, "/v1/"), "/")
	switch {
	case p == "/v1/account":
		return 200, Object{"object": "account", "id": accountOf(r), "charges_enabled": true}
	case p == "/v1/balance":
		return 200, Object{"object": "balance", "livemode": liveKey(r), "available": []any{}, "pending": []any{}}
	case r.Method == http.MethodPost && p == "/v1/tokens":
		if num := form.Get("card[number]"); num != "" {
			if m.rawCardDisabled {
				return http.StatusBadRequest, rawCardDisabledErr()
			}
			if num == "0" {
				return http.StatusPaymentRequired, Object{"error": Object{"type": "card_error", "code": "incorrect_number", "message": "Your card number is incorrect."}}
			}
			return 200, Object{"object": "token", "id": m.id("tok"), "type": "card", "livemode": liveKey(r)}
		}
		return http.StatusBadRequest, stripeErr("parameter_missing")
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/v2/core/events/"):
		if event, ok := m.thinEvents[strings.TrimPrefix(p, "/v2/core/events/")]; ok {
			return 200, event
		}
		return 404, stripeErr("resource_missing")
	case seg[0] == "products" || seg[0] == "prices":
		if status, out, ok := m.catalogLocked(r, seg, q); ok {
			return status, out
		}
	case seg[0] == "payment_method_domains":
		return m.paymentMethodDomain(r, form, seg)
	case seg[0] == "webhook_endpoints":
		return m.webhookEndpoint(r, form, seg)
	case seg[0] == "subscription_items":
		return m.subscriptionItemRoute(r, form, seg, q)
	case r.Method == http.MethodGet && (seg[0] == "invoices" || seg[0] == "invoice_payments"):
		return m.invoiceRead(seg, q)
	case r.Method == http.MethodGet && p == "/v1/customers/search":
		data := []any{}
		for _, c := range m.customers {
			match := true
			for _, mq := range metadataQuery.FindAllStringSubmatch(q.Get("query"), -1) {
				if c["metadata"].(map[string]string)[mq[1]] != mq[2] {
					match = false
				}
			}
			if match {
				data = append(data, c)
			}
		}
		return 200, Object{"object": "search_result", "data": data, "has_more": false}
	case r.Method == http.MethodGet && p == "/v1/customers":
		list := stripeList(m.customers, q)
		if slices.Contains(q["expand[]"], "data.invoice_settings.default_payment_method") {
			data, _ := list["data"].([]any)
			for i, item := range data {
				if c, ok := item.(Object); ok {
					data[i] = m.withCustomerDefaultMethodLocked(c)
				}
			}
		}
		return 200, list
	case r.Method == http.MethodGet && p == "/v1/payment_methods":
		return 200, stripeList(m.methods, q)
	case r.Method == http.MethodPost && p == "/v1/customers":
		c := Object{"object": "customer", "id": m.id("cus"), "email": form.Get("email"), "metadata": metadataOf(form), "livemode": false}
		m.customers[c["id"].(string)] = c
		return 200, c
	case r.Method == http.MethodGet && seg[0] == "customers" && len(seg) == 2:
		if c, ok := m.customers[seg[1]]; ok {
			if slices.Contains(q["expand[]"], "invoice_settings.default_payment_method") {
				return 200, m.withCustomerDefaultMethodLocked(c)
			}
			return 200, c
		}
		return 404, stripeErr("resource_missing")
	case r.Method == http.MethodPost && p == "/v1/setup_intents":
		s := Object{"object": "setup_intent", "id": m.id("seti"), "status": "requires_payment_method", "customer": form.Get("customer"), "usage": form.Get("usage"),
			"payment_method_types": []string{"card"}, "livemode": false, "metadata": metadataOf(form)}
		s["client_secret"] = s["id"].(string) + "_secret_gf"
		m.setups[s["id"].(string)] = s
		if form.Get("payment_method_data[type]") == "card" && form.Get("payment_method_data[card][number]") != "" {
			if m.rawCardDisabled {
				return http.StatusBadRequest, rawCardDisabledErr()
			}
			num := form.Get("payment_method_data[card][number]")
			pm := m.ephemeralRawCardLocked(form)
			s["payment_method"] = pm
			switch decline := m.rawDeclines[num]; decline {
			case "":
				s["status"] = "succeeded"
			case "auth":
				s["status"] = "requires_action"
			default:
				s["status"], s["payment_method"] = "requires_payment_method", nil
				return 402, Object{"error": Object{"type": "card_error", "code": "card_declined", "decline_code": decline, "setup_intent": s}}
			}
			return 200, s
		}
		if pm := form.Get("payment_method"); pm != "" && form.Get("confirm") == "true" {
			// A server-confirmed setup of an attached card, its customer present.
			s["payment_method"] = pm
			switch decline := m.declines[pm]; decline {
			case "":
				s["status"] = "succeeded"
				if method, ok := m.methods[pm]; ok && method["customer"] == nil {
					method["customer"] = form.Get("customer")
				}
			case "auth":
				s["status"] = "requires_action"
			default:
				s["status"], s["payment_method"] = "requires_payment_method", nil
				return 402, Object{"error": Object{"type": "card_error", "code": "card_declined", "decline_code": decline, "setup_intent": s}}
			}
		}
		return 200, s
	case r.Method == http.MethodPost && seg[0] == "setup_intents" && len(seg) == 3 && seg[2] == "cancel":
		s, ok := m.setups[seg[1]]
		if !ok {
			return 404, stripeErr("resource_missing")
		}
		s["status"] = "canceled"
		return 200, s
	case r.Method == http.MethodPost && seg[0] == "payment_methods" && len(seg) == 2:
		pm, ok := m.methods[seg[1]]
		if !ok {
			return 404, stripeErr("resource_missing")
		}
		c := pm["card"].(Object)
		for _, field := range []string{"exp_month", "exp_year"} {
			if v := form.Get("card[" + field + "]"); v != "" {
				n, _ := strconv.Atoi(v)
				c[field] = n
			}
		}
		details, _ := pm["billing_details"].(Object)
		if details == nil {
			details = Object{}
		}
		for key, values := range form {
			if field, ok := strings.CutPrefix(key, "billing_details["); ok {
				details[strings.TrimSuffix(field, "]")] = values[0]
			}
		}
		pm["billing_details"] = details
		return 200, pm
	case r.Method == http.MethodGet && seg[0] == "setup_intents" && len(seg) == 2:
		if s, ok := m.setups[seg[1]]; ok {
			return 200, s
		}
		return 404, stripeErr("resource_missing")
	case r.Method == http.MethodGet && seg[0] == "payment_methods" && len(seg) == 2:
		if pm, ok := m.methods[seg[1]]; ok {
			return 200, pm
		}
		return 404, stripeErr("resource_missing")
	case r.Method == http.MethodPost && p == "/v1/payment_intents":
		return m.createIntent(form)
	case r.Method == http.MethodGet && p == "/v1/payment_intents":
		expandCharge := slices.Contains(q["expand[]"], "data.latest_charge")
		customer := q.Get("customer")
		matching := map[string]Object{}
		for _, id := range m.order {
			pi := m.intents[id]
			if (customer != "" && pi["customer"] != customer) || m.now().Before(m.visibleAt[id]) {
				continue
			}
			if expandCharge {
				if ch, ok := m.charges[fmt.Sprint(pi["latest_charge"])]; ok {
					expanded := Object{}
					for k, v := range pi {
						expanded[k] = v
					}
					expanded["latest_charge"] = ch
					pi = expanded
				}
			}
			matching[id] = pi
		}
		return 200, stripeList(matching, q)
	case r.Method == http.MethodPost && seg[0] == "payment_intents" && len(seg) == 3 && seg[2] == "cancel":
		pi, ok := m.intents[seg[1]]
		if !ok {
			return 404, stripeErr("resource_missing")
		}
		if pi["status"] == "succeeded" {
			return 400, stripeErr("payment_intent_unexpected_state")
		}
		// Stripe clears the card and the decline when it cancels an intent.
		pi["status"], pi["payment_method"] = "canceled", nil
		delete(pi, "last_payment_error")
		if reason := form.Get("cancellation_reason"); reason != "" {
			pi["cancellation_reason"] = reason
		}
		return 200, pi
	case r.Method == http.MethodGet && seg[0] == "payment_intents" && len(seg) == 2:
		if pi, ok := m.intents[seg[1]]; ok {
			nested := slices.Contains(q["expand[]"], "latest_charge.balance_transaction")
			if ch, ok := m.charges[fmt.Sprint(pi["latest_charge"])]; ok && (nested || slices.Contains(q["expand[]"], "latest_charge")) {
				expanded := clone(pi)
				if nested {
					ch = m.withBalanceLocked(ch)
				}
				expanded["latest_charge"] = ch
				return 200, expanded
			}
			return 200, pi
		}
		return 404, stripeErr("resource_missing")
	case r.Method == http.MethodGet && seg[0] == "charges" && len(seg) == 2:
		if ch, ok := m.charges[seg[1]]; ok {
			if slices.Contains(q["expand[]"], "balance_transaction") {
				return 200, m.withBalanceLocked(ch)
			}
			return 200, ch
		}
		return 404, stripeErr("resource_missing")
	case r.Method == http.MethodGet && seg[0] == "balance_transactions" && len(seg) == 2:
		if bt, ok := m.balances[seg[1]]; ok {
			return 200, bt
		}
		return 404, stripeErr("resource_missing")
	case r.Method == http.MethodGet && seg[0] == "disputes" && len(seg) == 2:
		if d, ok := m.disputes[seg[1]]; ok {
			return 200, d
		}
		return 404, stripeErr("resource_missing")
	case r.Method == http.MethodGet && p == "/v1/charges":
		return 200, stripeList(m.charges, q)
	case r.Method == http.MethodGet && p == "/v1/disputes":
		return 200, stripeList(m.disputes, q)
	case r.Method == http.MethodPost && p == "/v1/refunds":
		return m.createRefund(form)
	case r.Method == http.MethodGet && seg[0] == "refunds" && len(seg) == 2:
		if re, ok := m.refunds[seg[1]]; ok {
			if slices.Contains(q["expand[]"], "balance_transaction") {
				return 200, m.withBalanceLocked(re)
			}
			return 200, re
		}
		return 404, stripeErr("resource_missing")
	case r.Method == http.MethodGet && p == "/v1/refunds":
		matching := map[string]Object{}
		for _, re := range m.refunds {
			if (q.Get("charge") == "" || re["charge"] == q.Get("charge")) && (q.Get("payment_intent") == "" || re["payment_intent"] == q.Get("payment_intent")) {
				matching[re["id"].(string)] = re
			}
		}
		return 200, stripeList(matching, q)
	case r.Method == http.MethodGet && p == "/v1/subscriptions":
		expandPM := slices.Contains(q["expand[]"], "data.default_payment_method")
		data := []any{}
		for _, s := range m.subs {
			if q.Get("customer") == "" || s["customer"] == q.Get("customer") {
				if expandPM {
					data = append(data, m.withSubscriptionDefaultMethodLocked(s))
				} else {
					data = append(data, s)
				}
			}
		}
		return 200, Object{"object": "list", "data": data, "has_more": false}
	case seg[0] == "subscriptions" && len(seg) == 2:
		s, ok := m.subs[seg[1]]
		if !ok {
			return 404, stripeErr("resource_missing")
		}
		switch r.Method {
		case http.MethodPost:
			if form.Has("items[0][price]") {
				if status, out := m.changeItemLocked(s, form); status != 0 {
					return status, out
				}
			}
			if v := form.Get("cancel_at_period_end"); v != "" {
				s["cancel_at_period_end"] = v == "true"
			}
			if md := metadataOf(form); len(md) > 0 {
				merged, _ := s["metadata"].(map[string]string)
				if merged == nil {
					merged = map[string]string{}
				}
				for k, v := range md {
					merged[k] = v
				}
				s["metadata"] = merged
			}
		case http.MethodDelete:
			m.endLocked(s, "cancellation_requested")
		}
		if r.Method == http.MethodGet && slices.Contains(q["expand[]"], "default_payment_method") {
			return 200, m.withSubscriptionDefaultMethodLocked(s)
		}
		return 200, s
	case r.Method == http.MethodPost && p == "/v1/subscription_schedules":
		return m.createScheduleLocked(form)
	case seg[0] == "subscription_schedules" && len(seg) == 2:
		return m.scheduleLocked(r.Method, seg[1], form)
	case r.Method == http.MethodPost && seg[0] == "subscription_schedules" && len(seg) == 3 && seg[2] == "release":
		return m.releaseScheduleLocked(seg[1])
	case r.Method == http.MethodPost && p == "/v1/billing_portal/sessions":
		if _, ok := m.customers[form.Get("customer")]; !ok {
			return 400, stripeErr("resource_missing")
		}
		id := m.id("bps")
		return 200, Object{"object": "billing_portal.session", "id": id, "customer": form.Get("customer"), "return_url": form.Get("return_url"),
			"url": "https://billing.stripe.com/p/session/test_" + id, "livemode": false}
	case r.Method == http.MethodPost && p == "/v1/checkout/sessions":
		return m.createCheckoutSession(form)
	case seg[0] == "checkout" && len(seg) >= 3 && seg[1] == "sessions":
		s, ok := m.sessions[seg[2]]
		switch {
		case !ok:
			return 404, stripeErr("resource_missing")
		case r.Method == http.MethodGet && len(seg) == 3:
			return 200, s
		case r.Method == http.MethodPost && len(seg) == 4 && seg[3] == "expire":
			if s["status"] != "open" {
				return 400, stripeErr("checkout_session_not_open")
			}
			s["status"] = "expired"
			return 200, s
		}
	}
	m.odd = append(m.odd, r.Method+" "+p)
	return 404, stripeErr("resource_missing")
}

func stripeErr(code string) Object {
	return Object{"error": Object{"type": "invalid_request_error", "code": code, "message": code}}
}

// stripeList implements the created window and stable cursor used by provider
// refresh. Returning an unfiltered page would hide missing recovery windows.
func stripeList(objects map[string]Object, q url.Values) Object {
	ids := make([]string, 0, len(objects))
	for id := range objects {
		ids = append(ids, id)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	after := q.Get("starting_after")
	started := after == ""
	data := []any{}
	for _, id := range ids {
		if !started {
			started = id == after
			continue
		}
		object := objects[id]
		var created int64
		switch v := object["created"].(type) {
		case int64:
			created = v
		case float64:
			created = int64(v)
		}
		if lower, err := strconv.ParseInt(q.Get("created[gte]"), 10, 64); err == nil && created < lower {
			continue
		}
		if upper, err := strconv.ParseInt(q.Get("created[lte]"), 10, 64); err == nil && created > upper {
			continue
		}
		if q.Get("customer") != "" && object["customer"] != q.Get("customer") {
			continue
		}
		if len(data) == limit {
			return Object{"object": "list", "data": data, "has_more": true}
		}
		data = append(data, object)
	}
	return Object{"object": "list", "data": data, "has_more": false}
}

func rawCardDisabledErr() Object {
	return Object{"error": Object{
		"type":    "invalid_request_error",
		"code":    "raw_card_data_not_enabled",
		"message": "Sending credit card numbers directly to the Stripe API is generally unsafe. To continue processing use Stripe.js, the Stripe mobile bindings, or Stripe Elements.",
	}}
}

func (m *Mock) ephemeralRawCardLocked(form url.Values) string {
	num := form.Get("payment_method_data[card][number]")
	last4 := num
	if len(last4) > 4 {
		last4 = last4[len(last4)-4:]
	}
	expMonth, _ := strconv.Atoi(form.Get("payment_method_data[card][exp_month]"))
	expYear, _ := strconv.Atoi(form.Get("payment_method_data[card][exp_year]"))
	if expMonth == 0 {
		expMonth = 12
	}
	if expYear == 0 {
		expYear = 2035
	}
	if expYear < 100 {
		expYear += 2000
	}
	brand := "visa"
	if strings.HasPrefix(num, "5") {
		brand = "mastercard"
	} else if strings.HasPrefix(num, "3") {
		brand = "amex"
	}
	id := m.id("pm")
	m.methods[id] = Object{
		"object": "payment_method",
		"id":     id,
		"type":   "card",
		"card": Object{
			"brand":     brand,
			"last4":     last4,
			"exp_month": expMonth,
			"exp_year":  expYear,
			"country":   "US",
		},
	}
	return id
}

func (m *Mock) createIntent(form url.Values) (int, any) {
	amount, err := strconv.ParseInt(form.Get("amount"), 10, 64)
	if err != nil || amount <= 0 {
		return http.StatusBadRequest, stripeErr("parameter_invalid_integer")
	}
	if form.Get("currency") == "" {
		return http.StatusBadRequest, stripeErr("parameter_missing")
	}
	pm := form.Get("payment_method")
	var decline, blocked string
	if form.Get("payment_method_data[type]") == "card" && form.Get("payment_method_data[card][number]") != "" {
		if m.rawCardDisabled {
			return http.StatusBadRequest, rawCardDisabledErr()
		}
		rawNum := form.Get("payment_method_data[card][number]")
		pm = m.ephemeralRawCardLocked(form)
		decline = m.rawDeclines[rawNum]
		if advice, ok := m.rawAdvice[rawNum]; ok {
			m.advice[pm] = advice
		}
	} else {
		decline, blocked = m.declines[pm], m.blocks[pm]
	}
	pi := Object{"object": "payment_intent", "id": m.id("pi"), "amount": amount, "amount_received": 0, "currency": form.Get("currency"), "customer": form.Get("customer"),
		"payment_method": pm, "capture_method": form.Get("capture_method"), "confirmation_method": form.Get("confirmation_method"), "setup_future_usage": form.Get("setup_future_usage"),
		"livemode": false, "metadata": metadataOf(form), "created": m.now().Unix()}
	pi["client_secret"] = pi["id"].(string) + "_secret_gf"
	m.intents[pi["id"].(string)] = pi
	m.visibleAt[pi["id"].(string)] = m.now().Add(m.visibilityDelay)
	m.order = append(m.order, pi["id"].(string))
	if blocked != "" {
		decline = "fraudulent" // Stripe answers a Radar block as a fraudulent decline
	}
	switch decline {
	case "":
		ch := m.chargeLocked(pi)
		ch["created"] = m.now().Unix()
		if slices.Contains(form["expand[]"], "latest_charge") {
			expanded := clone(pi)
			expanded["latest_charge"] = clone(ch)
			return 200, expanded
		}
		return 200, pi
	case "auth":
		pi["status"] = "requires_action"
		pi["next_action"] = Object{"type": "use_stripe_sdk"}
		return 200, pi
	default:
		// Stripe detaches the refused method from the intent; it survives
		// only on last_payment_error.
		pi["status"], pi["payment_method"] = "requires_payment_method", nil
		pi["latest_charge"] = m.failedChargeLocked(pi, pm, decline, blocked)["id"]
		refusal := Object{"type": "card_error", "code": "card_declined", "decline_code": decline, "payment_method": Object{"id": pm, "object": "payment_method"}}
		m.advice[pm].on(refusal)
		pi["last_payment_error"] = refusal
		answer := Object{"type": "card_error", "code": "card_declined", "decline_code": decline, "payment_intent": pi}
		m.advice[pm].on(answer)
		return 402, Object{"error": answer}
	}
}

// failedChargeLocked records the failed charge of a refused attempt on pm. Its
// outcome says whether the issuer declined it or Radar (blocked, a block
// reason) stopped it before the network, with the network's advice.
func (m *Mock) failedChargeLocked(pi Object, pm, decline, blocked string) Object {
	outcome := Object{"type": "issuer_declined", "network_status": "declined_by_network", "reason": decline}
	if blocked != "" {
		outcome = Object{"type": "blocked", "network_status": "not_sent_to_network", "reason": blocked}
	} else {
		m.advice[pm].on(outcome)
	}
	card := Object{"country": "US"}
	if method, ok := m.methods[pm]; ok {
		for key, value := range method["card"].(Object) {
			card[key] = value
		}
	}
	ch := Object{"object": "charge", "id": m.id("ch"), "amount": pi["amount"], "amount_captured": int64(0), "currency": pi["currency"], "customer": pi["customer"], "payment_method": pm,
		"payment_intent": pi["id"], "status": "failed", "paid": false, "captured": false, "refunded": false, "amount_refunded": int64(0), "disputed": false, "livemode": false,
		"created": m.now().Unix(), "failure_code": "card_declined", "failure_message": "Your card was declined.", "outcome": outcome,
		"payment_method_details": Object{"type": "card", "card": card}}
	m.charges[ch["id"].(string)] = ch
	return ch
}

// chargeLocked settles a payment intent with one succeeded charge; one that
// saves its card attaches it to the intent's customer.
func (m *Mock) chargeLocked(pi Object) Object {
	pmID := fmt.Sprint(pi["payment_method"])
	if pm, ok := m.methods[pmID]; ok && pi["setup_future_usage"] != nil && pi["setup_future_usage"] != "" && pm["customer"] == nil {
		pm["customer"] = pi["customer"]
	}
	amount := pi["amount"].(int64)
	chID := m.id("ch")
	card := Object{"country": "US", "network_transaction_id": "ntid_" + chID}
	if method, ok := m.methods[pmID]; ok {
		if cardObj, ok := method["card"].(Object); ok {
			for key, value := range cardObj {
				card[key] = value
			}
		}
	}
	ch := Object{"object": "charge", "id": chID, "amount": amount, "amount_captured": amount, "currency": pi["currency"], "customer": pi["customer"], "payment_method": pi["payment_method"],
		"payment_intent": pi["id"], "status": "succeeded", "paid": true, "captured": true, "refunded": false, "amount_refunded": int64(0), "disputed": false, "livemode": false,
		"payment_method_details": Object{"type": "card", "card": card}}
	ch["balance_transaction"] = m.balanceLocked("charge", "charge", chID, amount, fmt.Sprint(ch["currency"]), chargeFee)["id"]
	m.charges[chID] = ch
	pi["status"], pi["amount_received"], pi["latest_charge"] = "succeeded", amount, chID
	return ch
}

// chargeFee is Stripe's card fee on an amount: 2.9% plus 30 minor units,
// rounded half up.
func chargeFee(amount int64) int64 { return (amount*29+500)/1000 + 30 }

// DisputeFee is what a dispute's balance transaction charges, in minor units.
const DisputeFee int64 = 1500

// balanceLocked records the balance transaction a charge, refund or dispute
// makes, in its own currency, with fee on the amount.
func (m *Mock) balanceLocked(typ, category, source string, amount int64, currency string, fee func(int64) int64) Object {
	cur := strings.ToLower(currency)
	magnitude := amount
	if magnitude < 0 {
		magnitude = -magnitude
	}
	f := fee(magnitude)
	details := []Object{}
	if f != 0 {
		details = append(details, Object{"amount": f, "currency": cur, "type": "stripe_fee", "description": "Stripe processing fees"})
	}
	bt := Object{"object": "balance_transaction", "id": m.id("txn"), "amount": amount, "currency": cur, "fee": f, "fee_details": details, "net": amount - f,
		"type": typ, "reporting_category": category, "source": source, "created": m.now().Unix(), "exchange_rate": nil, "status": "available"}
	m.balances[bt["id"].(string)] = bt
	return bt
}

// withBalanceLocked is o with its balance_transaction expanded.
func (m *Mock) withBalanceLocked(o Object) Object {
	out := clone(o)
	if bt, ok := m.balances[fmt.Sprint(o["balance_transaction"])]; ok {
		out["balance_transaction"] = clone(bt)
	}
	return out
}

func (m *Mock) withCustomerDefaultMethodLocked(c Object) Object {
	out := clone(c)
	settings, _ := out["invoice_settings"].(Object)
	if settings == nil {
		return out
	}
	if pmID, ok := settings["default_payment_method"].(string); ok {
		if pm, exists := m.methods[pmID]; exists {
			settings["default_payment_method"] = clone(pm)
		}
	}
	return out
}

func (m *Mock) withSubscriptionDefaultMethodLocked(s Object) Object {
	out := clone(s)
	if pmID, ok := out["default_payment_method"].(string); ok {
		if pm, exists := m.methods[pmID]; exists {
			out["default_payment_method"] = clone(pm)
		}
	}
	return out
}

func (m *Mock) createRefund(form url.Values) (int, any) {
	var ch Object
	if id := form.Get("charge"); id != "" {
		ch = m.charges[id]
	} else if pi := m.intents[form.Get("payment_intent")]; pi != nil {
		ch = m.charges[fmt.Sprint(pi["latest_charge"])]
	}
	if ch == nil {
		return 404, stripeErr("resource_missing")
	}
	amount, _ := strconv.ParseInt(form.Get("amount"), 10, 64)
	remaining := ch["amount"].(int64) - ch["amount_refunded"].(int64)
	if amount == 0 {
		amount = remaining
	}
	if amount > remaining {
		return 400, stripeErr("charge_already_refunded")
	}
	ch["amount_refunded"] = ch["amount_refunded"].(int64) + amount
	ch["refunded"] = ch["amount_refunded"] == ch["amount"]
	re := Object{"object": "refund", "id": m.id("re"), "amount": amount, "charge": ch["id"], "payment_intent": ch["payment_intent"], "currency": ch["currency"], "status": "succeeded",
		"reason": form.Get("reason"), "metadata": metadataOf(form), "created": m.now().Unix()}
	// Stripe keeps its fee when it refunds.
	re["balance_transaction"] = m.balanceLocked("refund", "refund", re["id"].(string), -amount, fmt.Sprint(ch["currency"]), func(int64) int64 { return 0 })["id"]
	m.refunds[re["id"].(string)] = re
	m.refundOrder = append(m.refundOrder, re["id"].(string))
	return 200, re
}

// clone is a deep copy of o through JSON, so callers never alias live state.
func clone(o Object) Object {
	raw, _ := json.Marshal(o)
	out := Object{}
	_ = json.Unmarshal(raw, &out)
	return out
}
