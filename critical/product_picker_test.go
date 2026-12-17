//go:build integration

package critical_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// A merchant selling two products: the overview's product picker lists them,
// revenue sums across the products asked, and each product's members stand
// alone, a customer holding both counted in each; a tier group's tiers are
// one product.
func TestProductPicker(t *testing.T) {
	t.Run("OR-J53-S30/a-two-product-merchants-revenue-sums-its-products-and-each-products-members-stand-alone", twoProducts)
	t.Run("OR-J53-S43/a-clickhouse-out-of-reach-or-hung-fails-only-the-pages-usage-lines", pageWithoutUsageStore)
}

func pageWithoutUsageStore(t *testing.T) {
	var down *downConn
	var hung *hungConn
	a, p := newPaymentWorld(t, func(w *world) {
		down = &downConn{Conn: w.deps.ClickHouse}
		hung = &hungConn{Conn: down}
		w.deps.ClickHouse = hung
	})
	t.Cleanup(func() {
		down.down.Store(false)
		hung.hung.Store(false)
	})
	price := mrrPlan(t, a.alpha, "s43-monthly", billing.CreatePriceParams{Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
	buyAs(t, a, p, a.aliceToken, price, 10_000_000, "s43-monthly")
	a.clock.Advance(time.Hour)

	month := &billing.MetricsRange{Last: "30d"}
	body := billing.QueryMetricsBatchParams{Page: &billing.MetricsPage{Range: *month}, Queries: []billing.MetricsBatchQuery{
		{ID: "mrr", Query: billing.QueryMetricsParams{Measures: []string{"mrr"}, By: []string{"currency"}, Range: month}},
		{ID: "usage_charged", Query: billing.QueryMetricsParams{Measures: []string{"usage_charged"}, Range: month}},
		{ID: "depletion", Query: billing.QueryMetricsParams{Measures: []string{"customers_at_depletion_risk"}, Range: month}},
	}}
	// A page asked in EUR, where PostgreSQL shows no activity: what it has
	// may be usage alone, which the store cannot tell.
	euro := billing.QueryMetricsBatchParams{Page: &billing.MetricsPage{Range: *month, Currency: "EUR"}, Queries: []billing.MetricsBatchQuery{
		{ID: "mrr", Query: billing.QueryMetricsParams{Measures: []string{"mrr"}, Range: month}},
	}}
	client := *a.server.Client()
	client.Timeout = 0
	batch := func(body billing.QueryMetricsBatchParams, hanging bool) (*billing.MetricsPageAnswer, map[string]billing.MetricsBatchAnswer) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		status, raw, err := a.doWith(ctx, &client, http.MethodPost, "/v1/metrics/batch", a.alphaKey.Secret, body)
		require.NoError(t, err, "hanging=%t", hanging)
		require.Equal(t, http.StatusOK, status, string(raw))
		var answers []billing.MetricsBatchAnswer
		lines := bufio.NewScanner(bytes.NewReader(raw))
		for lines.Scan() {
			var line billing.MetricsBatchAnswer
			require.NoError(t, json.Unmarshal(lines.Bytes(), &line))
			answers = append(answers, line)
		}
		require.NoError(t, lines.Err())
		require.Len(t, answers, len(body.Queries)+1, string(raw))
		require.NotNil(t, answers[0].Page)
		byID := map[string]billing.MetricsBatchAnswer{}
		for _, answer := range answers[1:] {
			require.NotNil(t, answer.ID)
			byID[*answer.ID] = answer
		}
		require.Len(t, byID, len(body.Queries))
		return answers[0].Page, byID
	}
	for _, hanging := range []bool{false, true} {
		down.down.Store(!hanging)
		hung.hung.Store(hanging)
		page, byID := batch(body, hanging)
		require.Len(t, page.Currencies, 1)
		require.EqualValues(t, "USD", page.Currencies[0])
		require.NotNil(t, page.Currency)
		require.EqualValues(t, "USD", *page.Currency)
		require.Nil(t, byID["mrr"].Error)
		require.Nil(t, byID["usage_charged"].Result)
		require.NotNil(t, byID["usage_charged"].Error)
		require.Equal(t, billing.CodeServiceUnavailable, byID["usage_charged"].Error.Code)
		require.NotNil(t, byID["depletion"].Error)
		require.Equal(t, billing.CodeServiceUnavailable, byID["depletion"].Error.Code)
		out := pageAnswer{Answers: map[string]pageQueryAnswer{"mrr": {Result: byID["mrr"].Result}}}
		require.EqualValues(t, 10_000_000, out.cell(t, "mrr", map[string]string{"currency": "USD"}, "mrr"))

		// The currency asked stays the page's, listed after those PostgreSQL
		// shows, and applies to its queries: the page does not switch to USD.
		page, byID = batch(euro, hanging)
		require.Len(t, page.Currencies, 2, "hanging=%t", hanging)
		require.EqualValues(t, "USD", page.Currencies[0])
		require.EqualValues(t, "EUR", page.Currencies[1])
		require.NotNil(t, page.Currency)
		require.EqualValues(t, "EUR", *page.Currency)
		require.Nil(t, byID["mrr"].Error)
		require.NotNil(t, byID["mrr"].Currency)
		require.EqualValues(t, "EUR", *byID["mrr"].Currency)
	}
}

// hungConn holds ClickHouse reads until their context ends while hung is set.
type hungConn struct {
	driver.Conn
	hung atomic.Bool
}

func (c *hungConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	if c.hung.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.Conn.Query(ctx, query, args...)
}

func (c *hungConn) QueryRow(ctx context.Context, query string, args ...any) driver.Row {
	if c.hung.Load() {
		<-ctx.Done()
		return hungRow{err: ctx.Err()}
	}
	return c.Conn.QueryRow(ctx, query, args...)
}

type hungRow struct{ err error }

func (r hungRow) Err() error           { return r.err }
func (r hungRow) Scan(...any) error    { return r.err }
func (r hungRow) ScanStruct(any) error { return r.err }

// Comics is a product; plans is a tier group of basic and premium. Alice
// holds comics and basic, Bob premium. The page lists comics and plans once,
// not a product without a price. Members are one per customer, by product
// group each group's holders (plans two, Alice in both), filtered to products
// those products'; MRR sums the products asked, and a page narrowed to plans
// narrows each query that takes products. Alice leaves comics (churn on
// comics alone: she keeps MRR) and upgrades basic to premium: within plans no
// churn, between the two products churn on basic and new on premium.
func twoProducts(t *testing.T) {
	a, p := newPaymentWorld(t)
	monthly := func(amount int64) billing.CreatePriceParams {
		return billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}}
	}
	tier := func(key string, rank int, amount int64) billing.PriceID {
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, TierGroup: ptr("s30-plans"), TierRank: rank, Entitlements: []string{"s30-plans:paid"}})
		require.NoError(t, err)
		price := monthly(amount)
		price.ProductID, price.Key = product.ID, key
		created, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", price)
		require.NoError(t, err)
		return created.ID
	}
	comicsPrice := mrrPlan(t, a.alpha, "s30-comics", monthly(10_000_000))
	basicPrice, premiumPrice := tier("s30-basic", 1, 10_000_000), tier("s30-premium", 2, 20_000_000)
	comics, basic, premium := productOf(t, a, comicsPrice), productOf(t, a, basicPrice), productOf(t, a, premiumPrice)
	const plans = "tier_group:s30-plans"
	_, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "s30-unpriced", DisplayName: "s30-unpriced", Entitlements: []string{"s30-unpriced:paid"}})
	require.NoError(t, err)

	aliceComics := buyAs(t, a, p, a.aliceToken, comicsPrice, 10_000_000, "s30-alice-comics")
	aliceBasic := buyAs(t, a, p, a.aliceToken, basicPrice, 10_000_000, "s30-alice-basic")
	buyAs(t, a, p, a.bobToken, premiumPrice, 20_000_000, "s30-bob-premium")
	a.clock.Advance(time.Hour)

	month := &billing.MetricsRange{Last: "30d"}
	read := func(measure string, by []string, filters map[string][]string) []map[string]any {
		t.Helper()
		return metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{measure}, By: by, Filters: filters, Range: month})
	}
	total := func(measure string, products ...string) int64 {
		t.Helper()
		var filters map[string][]string
		if len(products) > 0 {
			filters = map[string][]string{"product_id": products}
		}
		return whole(t, only(t, read(measure, nil, filters))[measure])
	}
	byGroup := func(measure string) map[string]int64 {
		t.Helper()
		return split(t, read(measure, []string{"product_group"}, nil), "product_group", measure)
	}
	moves := func(by string) map[string]int64 {
		t.Helper()
		out := map[string]int64{}
		for _, row := range read("subscriber_movements", []string{by, "movement"}, map[string][]string{"currency": {"USD"}}) {
			if n := whole(t, row["subscriber_movements"]); n != 0 {
				out[row[by].(string)+" "+row["movement"].(string)] += n
			}
		}
		return out
	}

	page := metricsPage(t, a, nil)
	require.Equal(t, []pageProduct{{ID: comics, Name: "s30-comics", ProductIDs: []string{comics}}, {ID: plans, Name: "s30-plans", ProductIDs: []string{basic, premium}}},
		page.Products, "the picker offers comics and the tier group once, by name, and no product without a price")

	require.EqualValues(t, 2, total("members"), "each customer once")
	require.Equal(t, map[string]int64{comics: 1, plans: 2}, byGroup("members"), "each product's holders apart: Alice in both")
	require.Equal(t, map[string]int64{comics: 1, basic: 1, premium: 1}, split(t, read("members", []string{"product_id"}, nil), "product_id", "members"))
	require.EqualValues(t, 1, total("members", comics), "comics alone")
	require.EqualValues(t, 2, total("members", basic, premium))
	require.EqualValues(t, 2, total("members", comics, basic, premium), "holding any")
	require.Equal(t, map[string]int64{comics: 1, plans: 2}, byGroup("net_new_members"), "each product's joins")
	require.Equal(t, map[string]int64{comics + " new": 1, plans + " new": 2}, moves("product_group"), "new on each product")

	mrr := split(t, read("mrr", []string{"product_id"}, nil), "product_id", "mrr")
	require.Len(t, mrr, 3)
	require.Equal(t, mrr[basic]+mrr[premium], total("mrr", basic, premium), "revenue sums the products asked")
	require.Equal(t, total("mrr"), total("mrr", comics, basic, premium))

	narrowed := metricsPage(t, a, []string{plans},
		billing.MetricsBatchQuery{ID: "mrr", Query: billing.QueryMetricsParams{Measures: []string{"mrr"}, Range: month}},
		billing.MetricsBatchQuery{ID: "members", Query: billing.QueryMetricsParams{Measures: []string{"members"}, By: []string{"product_group"}, Range: month}},
		billing.MetricsBatchQuery{ID: "attempts", Query: billing.QueryMetricsParams{Measures: []string{"attempts"}, Range: month}})
	require.Equal(t, []string{plans}, narrowed.Answers["mrr"].Products, "the page narrows MRR to the plans")
	require.Equal(t, mrr[basic]+mrr[premium], narrowed.cell(t, "mrr", nil, "mrr"))
	require.EqualValues(t, 2, narrowed.cell(t, "members", map[string]string{"product_group": plans}, "members"))
	require.Len(t, narrowed.Answers["members"].Result.Rows, 1, "members of the plans alone")
	require.Empty(t, narrowed.Answers["attempts"].Products, "attempts take no product")

	cash := billing.MetricsBatchQuery{ID: "cash", Query: billing.QueryMetricsParams{Measures: []string{"cash"}, Range: month}}
	require.EqualValues(t, 40_000_000, metricsPage(t, a, nil, cash).cell(t, "cash", nil, "cash"))
	require.EqualValues(t, 10_000_000, metricsPage(t, a, []string{comics}, cash).cell(t, "cash", nil, "cash"))
	absent := billing.ProductID(uuid.New()).String()
	foreign, err := invoke[*billing.Product](t.Context(), a.beta, "CreateProduct", billing.CreateProductParams{Key: "s30-foreign", DisplayName: "Foreign"})
	require.NoError(t, err)
	for _, id := range []string{absent, foreign.ID.String()} {
		stale := metricsPage(t, a, []string{id}, cash)
		assert.Equal(t, []string{id}, stale.ClearedProducts, "the page explicitly cleared the selection")
		assert.Nil(t, stale.Answers["cash"].Result, "a stale selection must not return merchant-wide cash")
		if failure := stale.Answers["cash"].Error; assert.NotNil(t, failure) {
			assert.Equal(t, billing.CodeMetricsQueryInvalid, failure.Code)
		}
	}
	partial := metricsPage(t, a, []string{absent, comics}, cash)
	assert.Equal(t, []string{absent}, partial.ClearedProducts)
	require.EqualValues(t, 10_000_000, partial.cell(t, "cash", nil, "cash"))

	_, err = a.alpha.Subscriptions().Cancel(t.Context(), aliceComics.ID, billing.CancelSubscriptionParams{Reason: "Alice leaves comics", RevokeAccess: true})
	require.NoError(t, err)
	a.clock.Advance(time.Hour)
	// Her own upgrade applies now; a staff change waits for the renewal. While
	// its provider confirms it (202), the same key reads the result.
	upgrade := func() (int, []byte) {
		return a.request(t, http.MethodPost, "/v1/me/subscriptions/"+aliceBasic.ID.String()+"/change", a.aliceToken,
			map[string]any{"price_id": premiumPrice}, map[string]string{"Idempotency-Key": "s30-alice-upgrade"})
	}
	status, raw := upgrade()
	for tries := 0; status == http.StatusAccepted && tries < 10; tries++ {
		a.clock.Advance(time.Second)
		status, raw = upgrade()
	}
	require.Equal(t, http.StatusOK, status, string(raw))
	var changed billing.SubscriptionChange
	require.NoError(t, json.Unmarshal(raw, &changed))
	require.Equal(t, "succeeded", changed.Status, string(raw))
	require.Equal(t, "now", changed.Effective, string(raw))
	a.clock.Advance(time.Hour)

	require.EqualValues(t, 2, total("members"), "Alice still holds plans")
	require.Equal(t, map[string]int64{plans: 2}, byGroup("members"), "comics has none")
	require.Zero(t, total("members", comics))
	require.Equal(t, map[string]int64{plans: 2}, byGroup("net_new_members"), "comics' join and leave net out")
	require.EqualValues(t, 2, total("net_new_members"))
	require.Equal(t, map[string]int64{comics + " new": 1, comics + " churn": -1, plans + " new": 2}, moves("product_group"),
		"churn on comics alone, and a tier change is no churn")
	require.Equal(t, map[string]int64{comics + " new": 1, comics + " churn": -1, basic + " new": 1, basic + " churn": -1, premium + " new": 2}, moves("product_id"),
		"between products a change is churn on one and new on the other")
	require.Zero(t, whole(t, only(t, read("subscriber_movements", nil, map[string][]string{"currency": {"USD"}, "movement": {"churn"}}))["subscriber_movements"]),
		"the merchant lost no customer")
}

type pageProduct struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	ProductIDs []string `json:"product_ids"`
}

type pageAnswer struct {
	ClearedProducts []string
	Products        []pageProduct
	Answers         map[string]pageQueryAnswer
}

type pageQueryAnswer struct {
	Error    *billing.ErrorDetails  `json:"error"`
	Products []string               `json:"products"`
	Result   *billing.MetricsResult `json:"result"`
}

// cell is measure in answer id's row whose dimensions take dims.
func (p pageAnswer) cell(t *testing.T, id string, dims map[string]string, measure string) int64 {
	t.Helper()
	answer := p.Answers[id]
	require.NotNil(t, answer.Result, id)
	cells := map[string]int{}
	for i, column := range answer.Result.Columns {
		cells[column.Name] = i
	}
	for _, row := range answer.Result.Rows {
		match := true
		for dim, value := range dims {
			match = match && row[cells[dim]] == value
		}
		if match {
			if answer.Result.Columns[cells[measure]].Unit == "money" {
				raw, ok := row[cells[measure]].(string)
				require.True(t, ok, "money cell %s must be a decimal string, got %T (%v)", measure, row[cells[measure]], row[cells[measure]])
				cur := "USD"
				if idx, ok := cells["currency"]; ok {
					if c, ok := row[idx].(string); ok && c != "" {
						cur = c
					}
				}
				return parseDec(t, catalog.Decimal(raw), knownScale(cur))
			}
			return whole(t, row[cells[measure]])
		}
	}
	t.Fatalf("%s has no row %v", id, dims)
	return 0
}

// metricsPage is a metrics batch over HTTP for a page narrowed to products:
// the products it offers, then each query's answer.
func metricsPage(t *testing.T, a *authorityWorld, products []string, queries ...billing.MetricsBatchQuery) pageAnswer {
	t.Helper()
	body := map[string]any{"page": map[string]any{"range": map[string]any{"last": "30d"}, "products": products}, "queries": queries}
	if queries == nil {
		body["queries"] = []billing.MetricsBatchQuery{}
	}
	status, raw := a.request(t, http.MethodPost, "/v1/metrics/batch", a.alphaKey.Secret, body)
	require.Equal(t, http.StatusOK, status, string(raw))
	out := pageAnswer{Answers: map[string]pageQueryAnswer{}}
	lines := bufio.NewScanner(bytes.NewReader(raw))
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var line struct {
			Page *struct {
				Products        []pageProduct `json:"products"`
				ClearedProducts []string      `json:"cleared_products"`
			} `json:"page"`
			ID *string `json:"id"`
			pageQueryAnswer
		}
		decoder := json.NewDecoder(bytes.NewReader(lines.Bytes()))
		decoder.UseNumber()
		require.NoError(t, decoder.Decode(&line))
		switch {
		case line.Page != nil:
			out.Products = line.Page.Products
			out.ClearedProducts = line.Page.ClearedProducts
		case line.ID != nil:
			out.Answers[*line.ID] = line.pageQueryAnswer
		}
	}
	require.NoError(t, lines.Err())
	require.NotNil(t, out.Products, string(raw))
	return out
}
