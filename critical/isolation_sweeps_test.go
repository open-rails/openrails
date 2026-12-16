//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/destructive"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/stretchr/testify/require"
)

// Tenant isolation is a merchant_id or customer predicate on every query, so
// these sweeps walk the route catalog: every route that names an object is
// sent another party's real ids, and answers exactly as it answers ids that
// name nothing anywhere, shows none of the owner's ids and changes none of
// the owner's objects.

// party is the real objects one merchant or one customer owns, by kind: the
// name of the billing id type that names one ("InvoiceID"), or a name its
// owner chose ("meter", "allowance", "reference", ...).
type party map[string][]string

func (p party) add(kind string, values ...string) {
	for _, v := range values {
		if v != "" && !slices.Contains(p[kind], v) {
			p[kind] = append(p[kind], v)
		}
	}
}

// pathKinds name what a path wildcard holds: by the wildcard itself, else by
// the collection segment before it.
var pathKinds = map[string]string{
	"{customer_id}": "CustomerID", "{price_id}": "PriceID", "{currency}": "currency", "{action}": "action",
	"{item_id}": "SubscriptionItemID", "{address_id}": "AddressID",
}

var collectionKinds = map[string]string{
	"invoices": "InvoiceID", "checkout-sessions": "CheckoutSessionID", "products": "ProductID", "prices": "PriceID",
	"subscriptions": "SubscriptionID", "price-migrations": "PriceMigrationID", "entitlement-grants": "EntitlementGrantID",
	"credit-grants": "CreditGrantID", "credit-notes": "CreditNoteID", "reservations": "ReservationID", "payments": "PaymentID",
	"payment-attempts": "PaymentAttemptID", "disputes": "DisputeID", "renewals": "RenewalID",
	"payment-methods": "PaymentMethodID", "psps": "PSPID", "psp-imports": "PSPImportID", "incidents": "IncidentID",
	"mandates": "MandateID", "meters": "meter", "allowances": "allowance", "card-vaults": "card_vault", "usage-sessions": "reference",
	"tax-providers": "tax_provider", "shipping-providers": "shipping_provider", "shipping-rates": "ShippingRateID", "discounts": "DiscountID", "discount-codes": "DiscountCodeID",
	"customer-sessions": "CustomerSessionID", "backfills": "UsageBackfillID", "events": "usage-event", "addresses": "AddressID",
	"duplicate-resolutions": "DuplicateResolutionID", "price-overrides": "CustomerPriceOverrideID", "commits": "CommitID",
}

// filterKinds are the query parameters that take a name, not a typed id.
var filterKinds = map[string]string{
	"transaction_id": "transaction", "source_id": "grant-source", "keys": "product-key", "product_key": "product-key",
	"key": "price-key", "price_key": "price-key", "meter_key": "meter",
}

var billingPkg = reflect.TypeFor[billing.InvoiceID]().PkgPath()

// idTypes are the uuid-backed id types a stranger's value is minted in.
var idTypes = func() map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for _, id := range []any{billing.CustomerID{}, billing.ProductID{}, billing.SubscriptionID{}, billing.SubscriptionItemID{}, billing.PaymentID{}, billing.PaymentMethodID{},
		billing.MandateID{}, billing.PaymentAttemptID{}, billing.PSPID{}, billing.InvoiceID{}, billing.CheckoutSessionID{}, billing.ReservationID{},
		billing.CreditGrantID{}, billing.CreditNoteID{}, billing.DisputeID{}, billing.IncidentID{}, billing.PriceMigrationID{},
		billing.EntitlementGrantID{}, billing.ProviderOperationID{}, billing.PSPImportID{}, billing.GateSessionID{},
		billing.ShippingRateID{}, billing.DiscountID{}, billing.DiscountCodeID{}, billing.CustomerSessionID{}, billing.UsageBackfillID{}, billing.AddressID{},
		billing.DuplicateResolutionID{}, billing.CustomerPriceOverrideID{}, billing.CommitID{}} {
		t := reflect.TypeOf(id)
		out[t.Name()] = t
	}
	return out
}()

// stranger is a value of every kind of p's that names nothing anywhere.
func stranger(p party) party {
	out := party{}
	short := func() string { return strings.ReplaceAll(uuid.NewString(), "-", "")[:12] }
	for kind := range p {
		switch t, ok := idTypes[kind]; {
		case ok:
			v := reflect.New(t).Elem()
			v.Set(reflect.ValueOf(uuid.New()).Convert(t))
			out.add(kind, v.Interface().(fmt.Stringer).String())
		case kind == "PriceID":
			out.add(kind, "stranger-"+short()+":stranger:v1")
		case kind == "RenewalID":
			out.add(kind, billing.NewRenewalID(billing.SubscriptionID(uuid.New()), time.Now()).String())
		case kind == "currency":
			out.add(kind, p[kind]...)
		default:
			out.add(kind, "stranger-"+short())
		}
	}
	return out
}

// wildcardKinds is the kind of each of route's path wildcards, in order.
func wildcardKinds(t *testing.T, route httproutes.Route) []string {
	t.Helper()
	segments := strings.Split(route.Path, "/")
	var kinds []string
	for i, segment := range segments {
		if !strings.HasPrefix(segment, "{") {
			continue
		}
		kind := pathKinds[segment]
		if kind == "" {
			kind = collectionKinds[segments[i-1]]
		}
		require.NotEmpty(t, kind, "%s: name what %s holds in collectionKinds", route.Key(), segment)
		kinds = append(kinds, kind)
	}
	return kinds
}

// paths is route's path with its wildcards filled from p, one path per
// combination of values; missing is a kind p has none of.
func (p party) paths(t *testing.T, route httproutes.Route) (paths []string, missing string) {
	t.Helper()
	paths = []string{route.Path}
	for _, kind := range wildcardKinds(t, route) {
		if len(p[kind]) == 0 {
			return nil, kind
		}
		var next []string
		for _, path := range paths {
			for _, v := range p[kind] {
				next = append(next, strings.Replace(path, routeWildcard.FindString(path), url.PathEscape(v), 1))
			}
		}
		paths = next
	}
	return paths, ""
}

// filters pairs a query of route's for each id parameter and value of
// owner's with the same parameter holding the stranger's value.
func filters(t *testing.T, route httproutes.Route, owner, stranger party) [][2]url.Values {
	t.Helper()
	params, err := route.QueryParams()
	require.NoError(t, err)
	var out [][2]url.Values
	for _, param := range params {
		kind := filterKinds[param.Name]
		if param.Type.PkgPath() == billingPkg {
			kind = param.Type.Name()
		}
		for _, v := range owner[kind] {
			out = append(out, [2]url.Values{{param.Name: {v}}, {param.Name: {stranger[kind][0]}}})
		}
	}
	return out
}

// body is route's request with each id field p holds a kind of set to its
// first value, and whether it set any; nil for a route without a body.
func (p party) body(route httproutes.Route, now time.Time) (any, bool) {
	if route.Request == nil {
		return nil, false
	}
	v := reflect.New(reflect.TypeOf(route.Request)).Elem()
	// These writes need valid terms to reach their customer lookup.
	switch route.Request.(type) {
	case billing.CreateCustomerPriceOverrideParams:
		v.Set(reflect.ValueOf(isolationOverrideParams(now)))
	case billing.CreateCommitParams:
		v.Set(reflect.ValueOf(isolationCommitParams(now)))
	}
	set := p.set(v, 0)
	return v.Interface(), set
}

// set fills v's id fields from p, making a pointer, list or struct only to
// hold one.
func (p party) set(v reflect.Value, depth int) bool {
	t := v.Type()
	if t.PkgPath() == billingPkg && strings.HasSuffix(t.Name(), "ID") {
		values := p[t.Name()]
		u, ok := v.Addr().Interface().(encoding.TextUnmarshaler)
		return len(values) > 0 && ok && u.UnmarshalText([]byte(values[0])) == nil
	}
	if depth > 6 {
		return false
	}
	switch t.Kind() {
	case reflect.Struct:
		set := false
		for i := range t.NumField() {
			if t.Field(i).IsExported() && p.set(v.Field(i), depth+1) {
				set = true
			}
		}
		return set
	case reflect.Pointer:
		elem := reflect.New(t.Elem())
		if p.set(elem.Elem(), depth+1) {
			v.Set(elem)
			return true
		}
	case reflect.Slice:
		elem := reflect.New(t.Elem()).Elem()
		if p.set(elem, depth+1) {
			v.Set(reflect.Append(reflect.MakeSlice(t, 0, 1), elem))
			return true
		}
	}
	return false
}

// secrets are p's values but those of shared kinds, each also as its bare
// UUID: what another party is never shown.
func (p party) secrets(shared ...string) []string {
	var out []string
	for kind, values := range p {
		if slices.Contains(shared, kind) {
			continue
		}
		for _, v := range values {
			out = append(out, v)
			out = append(out, uuidPattern.FindAllString(v, -1)...)
		}
	}
	return out
}

var (
	uuidPattern    = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	instantPattern = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
)

// sweepAnswer is one route's reply, as the sweep compares it.
type sweepAnswer struct {
	status int
	code   string
	body   string
}

// isolationSweep sends routes as an intruder with an owner's real ids and
// with a stranger's, and collects every difference.
type isolationSweep struct {
	a               *authorityWorld
	owner, stranger party
	secrets         []string
	// as is the intruder's credential for a route; false skips it.
	as func(httproutes.Route) (string, bool)
	// missing counts the routes skipped for a kind the owner has none of.
	missing  map[string]int
	sent     int
	problems []string
}

func newIsolationSweep(a *authorityWorld, owner party, as func(httproutes.Route) (string, bool), shared ...string) *isolationSweep {
	return &isolationSweep{a: a, owner: owner, stranger: stranger(owner), secrets: owner.secrets(shared...), as: as, missing: map[string]int{}}
}

func (s *isolationSweep) problem(format string, args ...any) {
	s.problems = append(s.problems, fmt.Sprintf(format, args...))
}

func routeNeedsIdempotencyKeyQuery(route httproutes.Route) bool {
	params, err := route.QueryParams()
	if err != nil {
		return false
	}
	for _, q := range params {
		if q.Name == "idempotency_key" {
			return true
		}
	}
	return false
}

// send is one request of route's, normalized: values it named, every UUID
// and every instant replaced, so two parties' answers compare.
func (s *isolationSweep) send(t *testing.T, route httproutes.Route, credential, path string, body any, named []string) sweepAnswer {
	t.Helper()
	headers := map[string]string{}
	if route.IdempotencyKey {
		headers["Idempotency-Key"] = uuid.NewString()
	}
	if routeNeedsIdempotencyKeyQuery(route) && !strings.Contains(path, "idempotency_key=") {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		path += sep + "idempotency_key=" + uuid.NewString()
	}
	status, raw := s.a.request(t, route.Method, path, credential, body, headers)
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &envelope)
	out := sweepAnswer{status: status, code: envelope.Error.Code}
	if status < 300 {
		text := string(raw)
		for _, v := range named {
			text = strings.ReplaceAll(text, v, "<named>")
		}
		text = uuidPattern.ReplaceAllString(text, "<uuid>")
		out.body = instantPattern.ReplaceAllString(text, "<instant>")
		for _, secret := range s.secrets {
			if strings.Contains(string(raw), secret) {
				s.problem("LEAK %s %s answered %d showing the owner's %s", route.Method, path, status, secret)
			}
		}
	}
	switch {
	case status >= 500:
		s.problem("%s %s answered %d %s: %.300s", route.Method, path, status, out.code, raw)
	case gateRefused(status, out.code):
		s.problem("%s %s: the gate refused the sweep's credential: %d %s", route.Method, path, status, out.code)
	}
	return out
}

// compare sends route once with the stranger's values and once with the
// owner's: the two answers must be the same, a read's body included.
func (s *isolationSweep) compare(t *testing.T, route httproutes.Route, credential, ownerPath, strangerPath string, ownerBody, strangerBody any) {
	t.Helper()
	s.sent++
	theirs := s.send(t, route, credential, strangerPath, strangerBody, s.named(s.stranger))
	ours := s.send(t, route, credential, ownerPath, ownerBody, s.named(s.owner))
	read := route.Method == http.MethodGet || route.Level == httproutes.LevelRead
	if ours.status == http.StatusTooManyRequests || theirs.status == http.StatusTooManyRequests {
		return
	}
	if ours.status != theirs.status || ours.code != theirs.code || read && ours.body != theirs.body {
		s.problem("LEAK %s %s answered %d %s %.300s, unlike a stranger's %d %s %.300s", route.Method, ownerPath, ours.status, ours.code, ours.body, theirs.status, theirs.code, theirs.body)
	}
}

func (s *isolationSweep) named(p party) []string {
	var out []string
	for _, values := range p {
		out = append(out, values...)
	}
	// Longest first, so a value inside another is replaced after it.
	slices.SortFunc(out, func(a, b string) int { return len(b) - len(a) })
	return out
}

// run sends every route the world mounts and as admits: each path the
// owner's ids fill, each id filter, and each body that holds an id. Reads go
// first, so a write cannot make two parties differ.
func (s *isolationSweep) run(t *testing.T) {
	t.Helper()
	mounted := mountedKeys(t, s.a)
	now := s.a.clock.Now()
	var reads, writes []httproutes.Route
	for _, route := range httproutes.Catalog() {
		if _, ok := s.as(route); !ok || !mounted[route.Key()] {
			continue
		}
		if route.Method == http.MethodGet {
			reads = append(reads, route)
		} else {
			writes = append(writes, route)
		}
	}
	for _, route := range append(reads, writes...) {
		credential, _ := s.as(route)
		ownerPaths, missing := s.owner.paths(t, route)
		if missing != "" {
			s.missing[missing]++
			continue
		}
		strangerPaths, _ := s.stranger.paths(t, route)
		ownerBody, ownerSet := s.owner.body(route, now)
		strangerBody, _ := s.stranger.body(route, now)
		if len(wildcardKinds(t, route)) > 0 || ownerSet {
			for i := range ownerPaths {
				s.compare(t, route, credential, ownerPaths[i], strangerPaths[i%len(strangerPaths)], ownerBody, strangerBody)
			}
		}
		if route.Method != http.MethodGet {
			continue
		}
		for _, query := range filters(t, route, s.owner, s.stranger) {
			s.compare(t, route, credential, ownerPaths[0]+"?"+query[0].Encode(), strangerPaths[0]+"?"+query[1].Encode(), nil, nil)
		}
	}
	require.Greater(t, s.sent, 40, "the sweep reached the catalog's routes")
	t.Logf("compared %d requests; skipped for a kind the owner has none of: %v", s.sent, s.missing)
}

// report fails with every difference the sweep found.
func (s *isolationSweep) report(t *testing.T) {
	t.Helper()
	require.Empty(t, s.problems, "%d problems:\n%s", len(s.problems), strings.Join(s.problems, "\n"))
}

func mountedKeys(t *testing.T, a *authorityWorld) map[string]bool {
	t.Helper()
	routes, err := a.engine.Routes(embedded.Routes{Auth: a.auth.Authenticator(), RouteGroups: embedded.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Metrics: true, Programmatic: true}})
	require.NoError(t, err)
	mounted := map[string]bool{}
	for _, route := range routes {
		mounted[route.Method+" "+route.Path] = true
	}
	return mounted
}

// snapshot is what the owner's credentials (as) read of p's objects: every
// mounted GET whose wildcards p fills and, with lists, every one without
// wildcards.
func snapshot(t *testing.T, a *authorityWorld, p party, as func(httproutes.Route) (string, bool), lists bool) map[string]string {
	t.Helper()
	mounted := mountedKeys(t, a)
	out := map[string]string{}
	for _, route := range httproutes.Catalog() {
		credential, ok := as(route)
		if !ok || route.Method != http.MethodGet || !mounted[route.Key()] || route.IdempotencyKey || routeNeedsIdempotencyKeyQuery(route) {
			continue
		}
		if len(wildcardKinds(t, route)) == 0 && !lists {
			continue
		}
		paths, missing := p.paths(t, route)
		if missing != "" {
			continue
		}
		for _, path := range paths {
			status, raw := a.request(t, http.MethodGet, path, credential, nil)
			out[path] = fmt.Sprintf("%d %s", status, bytes.TrimSpace(raw))
		}
	}
	return out
}

// stableSnapshot is snapshot less what changes between two reads with
// nothing done between them, after a first that settles what a read itself
// records.
func stableSnapshot(t *testing.T, read func() map[string]string) map[string]string {
	t.Helper()
	read()
	first, second := read(), read()
	for path, v := range first {
		if second[path] != v {
			t.Logf("%s changes while nothing happens; left out", path)
			delete(first, path)
		}
	}
	require.NotEmpty(t, first)
	return first
}

// unchanged reports each read that answers differently from before.
func (s *isolationSweep) unchanged(before, after map[string]string) {
	for path, v := range before {
		if after[path] != v {
			s.problem("EFFECT the owner's %s changed:\n  before %.400s\n  after  %.400s", path, v, after[path])
		}
	}
}

// listIDs is the ids of the items a list route answers credential.
func listIDs(t *testing.T, a *authorityWorld, credential, path string) []string {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, path, credential, nil)
	require.Equal(t, http.StatusOK, status, "%s: %s", path, raw)
	var page struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &page), path)
	var out []string
	for _, item := range page.Data {
		out = append(out, item.ID)
	}
	return out
}

// buyerLimitsOff turns off the buyers' request limits, which a sweep's many
// requests would trip; webhooks keep theirs.
func buyerLimitsOff(w *world) {
	w.cfg.RateLimits = billing.RateLimitsConfig{Purchase: &billing.RateLimit{}, Payment: &billing.RateLimit{}, Subscribe: &billing.RateLimit{}}
}

func isolationOverrideParams(now time.Time) billing.CreateCustomerPriceOverrideParams {
	return billing.CreateCustomerPriceOverrideParams{
		MeterKey: isolationMeter, Currency: "USD", EffectiveFrom: now,
		Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(1_000_000), DivideBy: 1}},
	}
}

const isolationMeter = "isolation-meter"

func isolationCommitParams(now time.Time) billing.CreateCommitParams {
	starts := now.Add(time.Hour)
	return billing.CreateCommitParams{
		Kind: billing.CommitKindPrepaid, Currency: "USD", TotalAmount: decUSD(10_000_000),
		StartsAt: starts, EndsAt: starts.AddDate(0, 0, 30),
	}
}

func seedIsolationPricing(t *testing.T, a *authorityWorld, customer billing.CustomerID, p party) {
	t.Helper()
	ctx, now := t.Context(), a.clock.Now()
	_, err := invoke[*billing.Meter](ctx, a.alpha, "SetMeter", isolationMeter, billing.SetMeterParams{
		EventType: isolationMeter, ValueProperty: "units", Aggregation: catalog.AggregationSum,
	})
	require.NoError(t, err)
	override, err := a.alpha.Customers().CreatePriceOverride(ctx, customer, isolationOverrideParams(now))
	require.NoError(t, err)
	p.add("CustomerPriceOverrideID", override.ID.String())
	params := isolationCommitParams(now)
	params.CustomerID = customer
	commit, err := a.alpha.Commits().Create(ctx, params, openrails.WithIdempotencyKey("isolation-commit"))
	require.NoError(t, err)
	p.add("CommitID", commit.ID.String())
}

// alphaEstate is alpha's real objects of every kind a route names: alice's
// Stripe membership with its invoice, payment, attempt, card and agreement,
// an inquiry against it, an open invoice and checkout, catalog objects,
// usage, a running charge, credit, product access, an incident, a PSP import
// and a destructive hold.
func alphaEstate(t *testing.T) (*authorityWorld, party) {
	t.Helper()
	m := newDisputedMembership(t, buyerLimitsOff)
	a, ctx := m.a, t.Context()
	alice := customerOf(a.alice)
	owner := a.alphaKey.Secret
	p := party{}
	p.add("CustomerID", alice.String())
	p.add("SubscriptionID", m.sub.ID.String())
	for _, item := range m.sub.Items {
		p.add("SubscriptionItemID", item.ID.String())
	}
	p.add("PaymentID", m.payment.String())
	p.add("transaction", m.charge)

	m.notice(t, "evt_isolation_inquiry", "charge.dispute.created", m.dispute("dp_isolation", "warning_needs_response", "inquiry", "general"))
	p.add("DisputeID", disputeOf(t, a, m.payment).ID.String())

	extra := hostProduct(t, a.alpha, "isolation-extra")
	openInv, err := a.alpha.Invoices().Create(ctx, billing.CreateInvoiceParams{CustomerID: alice, Lines: []billing.LineParams{{PriceID: extra.ID}}}, openrails.WithIdempotencyKey("isolation-open"))
	require.NoError(t, err)
	cn, err := a.alpha.CreditNotes().Create(ctx, billing.CreateCreditNoteParams{
		InvoiceID:              openInv.ID,
		Reason:                 billing.CreditNoteReasonOrderChange,
		Lines:                  []billing.CreditNoteLineParams{{Description: "Isolation credit", Amount: ptr(decUSD(1_000_000))}},
		AppliedToInvoiceAmount: ptr(decUSD(1_000_000)),
	}, openrails.WithIdempotencyKey("isolation-cn"))
	require.NoError(t, err)
	p.add("CreditNoteID", cn.ID.String())
	// Owner decision (2026-12-06): manual /v1/tax-rates were retired in favor
	// of Vault-backed /v1/tax-providers/{key} (probed via "tax_provider" below,
	// matching "card_vault").
	shippingRate, err := a.alpha.ShippingRates().Create(ctx, billing.CreateShippingRateParams{
		Code:        "standard",
		DisplayName: "Isolation US Standard",
		Currency:    "USD",
		Country:     "US",
		BaseAmount:  "5.99",
	})
	require.NoError(t, err)
	p.add("ShippingRateID", shippingRate.ID.String())
	disc, err := a.alpha.Discounts().Create(ctx, billing.CreateDiscountParams{
		Name:       "Isolation 10%",
		Kind:       billing.DiscountKindPercent,
		PercentBps: ptr(1000),
		Duration:   billing.DiscountDurationOnce,
	})
	require.NoError(t, err)
	p.add("DiscountID", disc.ID.String())
	discCode, err := a.alpha.Discounts().CreateCode(ctx, billing.CreateDiscountCodeParams{
		DiscountID: disc.ID,
		Code:       "ISOLATION10",
	})
	require.NoError(t, err)
	p.add("DiscountCodeID", discCode.ID.String())
	cs, err := a.alpha.Customers().CreateSession(ctx, billing.CreateCustomerSessionParams{CustomerID: alice})
	require.NoError(t, err)
	p.add("CustomerSessionID", cs.ID.String())
	addr, err := a.alpha.Customers().CreateAddress(ctx, alice, billing.CreateCustomerAddressParams{
		Label:         ptr("Home"),
		RecipientName: "Alice Isolation",
		Address:       billing.PostalAddress{Line1: "123 Main St", City: "Austin", State: "TX", PostalCode: "78701", Country: "US"},
	})
	require.NoError(t, err)
	p.add("AddressID", addr.ID.String())
	_, err = a.alpha.Checkouts().Create(ctx, billing.CreateCheckoutSessionParams{CustomerID: alice, Lines: []billing.LineParams{{PriceID: extra.ID}}}, openrails.WithIdempotencyKey("isolation-open"))
	require.NoError(t, err)

	applyAllowances(t, a.alpha, votesCatalog)
	walletMeter(t, a.alpha, 100)
	fund(t, a.alpha, alice, "isolation-funds", 1_000_000)
	grants := listIDs(t, a, owner, "/v1/credit-grants?customer_id="+alice.String())
	p.add("CreditGrantID", grants...)
	p.add("grant-source", "isolation-funds")
	stream := newStream()
	settleUsage(t, a.alpha, stream, walletInput(alice, "isolation-work", 2))
	p.add("usage-event", "isolation-work")
	bf, err := a.alpha.Usage().CreateBackfill(ctx, billing.CreateUsageBackfillParams{
		Reason: "isolation backfill",
		Events: []billing.UsageEvent{{
			ID:         "isolation-bf-1",
			CustomerID: alice,
			Currency:   walletUnit,
			EventType:  "compute",
			Timestamp:  a.clock.Now().Add(-time.Hour),
			Properties: billing.UsageProperties{"value": 1},
		}},
	}, openrails.WithIdempotencyKey("isolation-bf"))
	require.NoError(t, err)
	p.add("UsageBackfillID", bf.ID.String())
	p.add("GateSessionID", stream.String())
	p.add("ReservationID", vote(t, a.alpha, alice, "isolation-vote").ID.String())
	p.add("meter", "translation-votes", "compute", isolationMeter)
	p.add("allowance", "votes")
	seedIsolationPricing(t, a, alice, p)
	_, err = a.alpha.UsageSessions().Start(ctx, billing.StartUsageSessionParams{Reference: "isolation-running", CustomerID: alice, Currency: walletUnit, RatePerHour: decCredits(3600)})
	require.NoError(t, err)
	p.add("reference", "isolation-running")

	access, err := a.alpha.Entitlements().Grant(ctx, []billing.CreateEntitlementGrantParams{
		{CustomerID: alice, ProductID: extra.ProductID, Hours: ptr(24), Reason: billing.GrantReasonComp},
		{CustomerID: alice, ProductID: extra.ProductID, Hours: ptr(48), Reason: billing.GrantReasonComp},
	}, openrails.WithIdempotencyKey("isolation-access"))
	require.NoError(t, err)
	require.Len(t, access, 2)
	for _, grant := range access {
		p.add("EntitlementGrantID", grant.ID.String())
	}
	// One revocation an hour trips alpha's breaker at the second.
	a.setLimits(func(l *destructive.Limits) { l.Merchant.Hour = flat(1) })
	{
		_, err := a.alpha.Entitlements().Revoke(ctx, access[0].ID, billing.RevokeEntitlementGrantParams{Reason: "isolation"})
		require.NoError(t, err)
	}
	{
		_, err := a.alpha.Entitlements().Revoke(ctx, access[1].ID, billing.RevokeEntitlementGrantParams{Reason: "isolation"})
		require.Error(t, err)
	}
	a.setLimits(func(*destructive.Limits) {})
	p.add("IncidentID", onlyTrip(t, a.alpha).ID.String())

	p.add("IncidentID", raiseRecommendation(t, a, "isolation:refund", recommend.RefundChargeOffer(billing.PaymentID(uuid.New()), 0, billing.RefundDuplicate)).String())
	p.add("action", string(incidents.ActionRefundCharge))
	imported, err := invoke[*billing.PSPImport](ctx, a.alpha, "CreatePSPImport", billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}})
	require.NoError(t, err)
	p.add("PSPImportID", imported.ID.String())

	p.add("InvoiceID", listIDs(t, a, owner, "/v1/invoices?customer_id="+alice.String())...)
	p.add("CheckoutSessionID", listIDs(t, a, owner, "/v1/checkout-sessions?customer_id="+alice.String())...)
	p.add("PaymentMethodID", listIDs(t, a, owner, "/v1/customers/"+alice.String()+"/payment-methods")...)
	p.add("PaymentAttemptID", listIDs(t, a, owner, "/v1/payment-attempts?customer_id="+alice.String())...)
	p.add("PSPID", listIDs(t, a, owner, "/v1/psps")...)
	p.add("ProductID", listIDs(t, a, owner, "/v1/products")...)
	p.add("PriceID", listIDs(t, a, owner, "/v1/prices")...)
	p.add("RenewalID", billing.NewRenewalID(m.sub.ID, *m.sub.CurrentPeriodEndsAt).String())
	p.add("product-key", "membership", "isolation-extra")
	p.add("price-key", "membership-day", "isolation-extra")
	for _, kind := range []string{"InvoiceID", "CheckoutSessionID", "PaymentMethodID", "PaymentAttemptID", "PSPID", "ProductID", "PriceID", "CreditGrantID", "CreditNoteID", "ShippingRateID", "DiscountID", "DiscountCodeID", "CustomerSessionID", "SubscriptionItemID", "UsageBackfillID", "AddressID"} {
		require.NotEmpty(t, p[kind], "alpha has a %s", kind)
	}
	require.Len(t, p["InvoiceID"], 2, "the membership's paid invoice and an open one")
	require.Len(t, p["CheckoutSessionID"], 2, "the membership's completed checkout and an open one")
	return a, p
}

func TestIsolationSweeps(t *testing.T) {
	t.Run("OR-J01-S44/another-merchants-real-ids-reach-nothing-on-any-route", func(t *testing.T) {
		a, alpha := alphaEstate(t)
		// Beta's owner key. A person's own sign-in is bound to the merchant
		// declaring its issuer, alpha here, so the routes only a person may
		// take are left out.
		intruder := func(route httproutes.Route) (string, bool) {
			switch {
			case route.Person:
				return "", false
			case route.Auth == httproutes.AuthMerchant, route.Auth == httproutes.AuthSignedIn, route.Auth == httproutes.AuthApplication:
				return a.betaKey.Secret, true
			}
			return "", false
		}
		ownerKey := func(route httproutes.Route) (string, bool) {
			_, ok := intruder(route)
			return a.alphaKey.Secret, ok
		}
		read := func() map[string]string { return snapshot(t, a, alpha, ownerKey, false) }
		before := stableSnapshot(t, read)
		// Customers, streams and the names a merchant gives its objects are
		// the host's: beta may know them too.
		s := newIsolationSweep(a, alpha, intruder, "CustomerID", "GateSessionID", "meter", "allowance", "card_vault", "tax_provider", "shipping_provider", "reference", "transaction", "grant-source", "product-key", "price-key", "currency")
		s.run(t)
		s.unchanged(before, read())
		s.report(t)
		require.Equal(t, map[string]int{"DuplicateResolutionID": 2, "PriceMigrationID": 2}, s.missing, "alpha holds an object of every kind a route names but duplicate resolutions and price migrations")
	})

	t.Run("OR-J01-S45/another-customers-real-ids-reach-nothing-on-any-me-route", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 24, buyerLimitsOff)
		alice := customerOf(a.alice)
		extra := hostProduct(t, a.alpha, "isolation-extra")
		_, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: alice, Lines: []billing.LineParams{{PriceID: extra.ID}}}, openrails.WithIdempotencyKey("alice-open"))
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: extra.ID}}},
			map[string]string{"Idempotency-Key": "alice-open"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		draft := setDraftLine(t, a, a.aliceToken, extra.ID, nil)
		status, raw = a.request(t, http.MethodPut, "/v1/me/low-balance-lines/"+walletUnit, a.aliceToken, billing.SetLowBalanceLineParams{Amount: ptr(decCredits(5_000_000))})
		require.Equal(t, http.StatusOK, status, string(raw))
		status, raw = a.request(t, http.MethodPost, "/v1/me/addresses", a.aliceToken, billing.CreateCustomerAddressParams{
			Label:         ptr("Home"),
			RecipientName: "Alice Self",
			Address:       billing.PostalAddress{Line1: "456 Oak Ave", City: "Austin", State: "TX", PostalCode: "78701", Country: "US"},
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var aliceAddr billing.CustomerAddress
		require.NoError(t, json.Unmarshal(raw, &aliceAddr))

		mine := party{}
		mine.add("CustomerID", alice.String())
		mine.add("SubscriptionID", sub.ID.String())
		for _, item := range sub.Items {
			mine.add("SubscriptionItemID", item.ID.String())
		}
		mine.add("InvoiceID", listIDs(t, a, a.aliceToken, "/v1/me/invoices")...)
		mine.add("CheckoutSessionID", append(listIDs(t, a, a.aliceToken, "/v1/me/checkout-sessions"), draft.ID.String())...)
		mine.add("PaymentMethodID", listIDs(t, a, a.aliceToken, "/v1/me/payment-methods")...)
		mine.add("MandateID", listIDs(t, a, a.aliceToken, "/v1/me/mandates")...)
		mine.add("PaymentID", listIDs(t, a, a.aliceToken, "/v1/me/payments")...)
		mine.add("AddressID", aliceAddr.ID.String())
		mine.add("transaction", p.effects(t)[0].ID)
		seedIsolationPricing(t, a, alice, mine)
		require.Len(t, mine["InvoiceID"], 2, "the membership's paid invoice and an open one")
		require.Len(t, mine["CheckoutSessionID"], 3, "the membership's completed checkout, an open one and her draft")
		for _, kind := range []string{"PaymentMethodID", "MandateID", "PaymentID", "AddressID"} {
			require.NotEmpty(t, mine[kind], "alice has a %s", kind)
		}

		bob := func(route httproutes.Route) (string, bool) { return a.bobToken, route.Auth == httproutes.AuthCustomer }
		// Alice's own view of her account, and the merchant's of her
		// objects.
		read := func() map[string]string {
			out := snapshot(t, a, mine, func(route httproutes.Route) (string, bool) {
				return a.aliceToken, route.Auth == httproutes.AuthCustomer
			}, true)
			for path, v := range snapshot(t, a, mine, func(route httproutes.Route) (string, bool) {
				return a.alphaKey.Secret, route.Auth == httproutes.AuthMerchant
			}, false) {
				out["staff "+path] = v
			}
			return out
		}
		before := stableSnapshot(t, read)
		s := newIsolationSweep(a, mine, bob, "currency", "transaction")
		s.run(t)
		s.unchanged(before, read())
		s.report(t)
		require.Len(t, p.effects(t), 1, "nothing was charged")
		// A draft's line names a price of the merchant's, and a low-balance
		// line a currency: neither is a customer's object.
		require.Equal(t, map[string]int{"PriceID": 1, "currency": 1}, s.missing)
	})

	t.Run("OR-J01-S46/one-customer-id-at-two-merchants-shares-nothing", func(t *testing.T) {
		w := newWorld(t)
		ctx := t.Context()
		customer := billing.CustomerID(uuid.New())
		for _, client := range []*openrails.Client{w.alpha, w.beta} {
			applyAllowances(t, client, votesCatalog)
			walletMeter(t, client, 100)
			hostProduct(t, client, "isolation-pass")
		}
		fund(t, w.alpha, customer, "alpha-funds", 1000)
		fund(t, w.beta, customer, "beta-funds", 5000)
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "alpha-work", 3))
		settleUsage(t, w.beta, newStream(), walletInput(customer, "beta-work", 7))
		vote(t, w.alpha, customer, "alpha-vote")
		_, err := w.alpha.Entitlements().Grant(ctx, []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: allowanceProduct(t, w.alpha, "isolation-pass"), Hours: ptr(24), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("alpha-pass"))
		require.NoError(t, err)
		// A gate at alpha holds two units of the customer's balance there.
		g := newGate(t, w.alpha, openrails.GateDeps{})
		held := gateAdmit(t, g, walletWork(customer, "alpha-held", 2))
		t.Cleanup(func() { _ = held.Release(context.Background()) })
		gateFlush(t, g)
		deadline := time.Now().Add(15 * time.Second)
		for customerAllowance(t, w.alpha, customer, catalog.BalanceAllowance).Held != decCredits(200) {
			require.True(t, time.Now().Before(deadline), "alpha's balance line shows the gate's hold")
			time.Sleep(200 * time.Millisecond)
		}

		// Balances, the balance's allowance line and its holds.
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
		walletBalance(t, w.beta, customer, 4300, 700, 5000)
		same(t, billing.CustomerAllowance{CustomerID: customer, Allowance: catalog.BalanceAllowance, Unit: walletUnit, Capacity: decCredits(1000), Used: decCredits(300), Held: decCredits(200), Remaining: decCredits(500)},
			customerAllowance(t, w.alpha, customer, catalog.BalanceAllowance))
		same(t, billing.CustomerAllowance{CustomerID: customer, Allowance: catalog.BalanceAllowance, Unit: walletUnit, Capacity: decCredits(5000), Used: decCredits(700), Held: decCredits(0), Remaining: decCredits(4300)},
			customerAllowance(t, w.beta, customer, catalog.BalanceAllowance), "alpha's hold is not beta's")
		// Allowances: alpha's vote is not beta's, nor beta's alpha's.
		require.Equal(t, decQty(catalog.Unit), voteLine(t, w.alpha, customer).Used)
		require.Equal(t, decQty(0), voteLine(t, w.beta, customer).Used)
		vote(t, w.beta, customer, "beta-vote")
		require.Equal(t, decQty(catalog.Unit), voteLine(t, w.beta, customer).Used)
		require.Equal(t, decQty(catalog.Unit), voteLine(t, w.alpha, customer).Used)
		// Usage reads, series and the metrics' customer filter.
		window := [2]time.Time{w.clock.Now().Add(-time.Hour), w.clock.Now().Add(time.Hour)}
		for client, amount := range map[*openrails.Client]int64{w.alpha: 300, w.beta: 700} {
			report, err := invoke[*billing.Usage](ctx, client, "GetUsage", customer, billing.GetUsageParams{Currency: walletUnit, GroupBy: billing.UsageByEventType, From: window[0], To: window[1]})
			require.NoError(t, err)
			require.Equal(t, amount, computed(t, report.Data), "usage report")
			series, err := invoke[*billing.UsageSeries](ctx, client, "GetUsageSeries", customer, billing.GetUsageSeriesParams{Currency: walletUnit, Interval: billing.UsageByHour,
				GroupBy: billing.UsageByEventType, From: window[0], To: window[1]})
			require.NoError(t, err)
			var total int64
			for _, bucket := range series.Buckets {
				total += computed(t, bucket.Rows)
			}
			require.Equal(t, amount, total, "usage series")
			require.Equal(t, amount, usageChargedOn(t, client, customer, w.clock.Now()), "usage_charged filtered to the customer")
		}
		// Entitlements.
		for client, granted := range map[*openrails.Client]bool{w.alpha: true, w.beta: false} {
			check, err := client.Entitlements().Check(ctx, billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"isolation-pass:owned"}})
			require.NoError(t, err)
			require.Equal(t, granted, check.Entitlements["isolation-pass:owned"])
		}
		// Saved addresses: alpha's saved address and default pointer never leak into beta.
		alphaAddr, err := w.alpha.Customers().CreateAddress(ctx, customer, billing.CreateCustomerAddressParams{
			Label:         ptr("Alpha Home"),
			RecipientName: "Shared Customer",
			Address:       billing.PostalAddress{Line1: "100 Alpha Way", Country: "US"},
		})
		require.NoError(t, err)
		betaList := make([]billing.CustomerAddress, 0)
		for addr, err := range w.beta.Customers().ListAddresses(ctx, customer) {
			require.NoError(t, err)
			betaList = append(betaList, addr)
		}
		require.Empty(t, betaList, "beta sees none of alpha's saved addresses")
		_, err = w.beta.Customers().GetAddress(ctx, customer, alphaAddr.ID)
		require.ErrorIs(t, err, billing.ErrNotFound, "beta cannot read alpha's address by id")
	})
}

// computed is the amount of a usage report's compute rows.
func computed(t *testing.T, rows []billing.UsageRow) int64 {
	t.Helper()
	var total int64
	for _, row := range rows {
		if row.Key == "compute" {
			total += parseCredits(t, row.Amount)
		}
	}
	return total
}

// usageChargedOn is client's usage_charged in walletUnit for customer on
// day's UTC day.
func usageChargedOn(t *testing.T, client *openrails.Client, customer billing.CustomerID, day time.Time) int64 {
	t.Helper()
	date := day.UTC().Format(time.DateOnly)
	result, err := invoke[*billing.MetricsResult](t.Context(), client, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"usage_charged"},
		Filters: map[string][]string{"customer": {customer.String()}, "currency": {walletUnit}}, Range: &billing.MetricsRange{From: date, To: date}})
	require.NoError(t, err)
	columns := map[string]int{}
	for i, c := range result.Columns {
		columns[c.Name] = i
	}
	var out int64
	for _, row := range result.Rows {
		out += parseCredits(t, catalog.Decimal(fmt.Sprint(row[columns["usage_charged"]])))
	}
	return out
}
