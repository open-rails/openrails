package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"golang.org/x/sync/errgroup"
)

// MaxBatch caps the queries one batch asks: a full board (80 widgets, a
// tile with its sparkline and companions) fits in one.
const MaxBatch = 256

// batchParallel is how many workers run a batch's queries, in order: a
// batch holds at most this many of the pool's connections (capped to the
// pool's MaxConns in batchWorkers).
const batchParallel = 8

func (s *Service) batchWorkers() int {
	if s.db != nil && s.db.Tx() != nil {
		return 1
	}
	workers := batchParallel
	if s.db != nil && s.db.ReadPool() != nil && s.db.ReadPool().Config() != nil {
		if maxConns := int(s.db.ReadPool().Config().MaxConns); maxConns > 0 && maxConns < workers {
			workers = maxConns
		}
	}
	return max(1, workers)
}

// BatchAnswer is one query's answer, by its id: its result or why it has
// none. Currency is the page's currency when it was applied, Products the
// page's products.
type BatchAnswer struct {
	ID       string
	Currency string
	Products []string
	Result   *Result
	Invalid  *ValidationError
	Err      error
}

// Page is a batch's page as the server settled it: the currencies with
// activity in its range, the most cash first, the one applied, the products
// its figures may be narrowed to, and the PSPs' known-through at the read.
type Page struct {
	Range           RangeOut
	Timezone        string
	ClearedProducts []string
	Currencies      []string
	Currency        string
	Products        []billing.MetricsPageProduct
	Freshness       []billing.PSPKnownThrough
}

// Batch answers queries, each as soon as it is computed (answer is called
// from one goroutine at a time). They start in order, a few at once, so the
// first asked are answered first; identical queries are computed once. A
// page's currency (page.Currency, or the range's most cash when empty) is
// applied to each query whose measures all take one and whose filters name
// none, and its products (page.Products) to each whose measures all take
// product_id and whose filters name no product. With more than one product
// in view (those picked, else all the page's), a query of measures counting
// customers per product is split by product_group, never summed. Its
// settlement is answered first. allow refuses a plan the deployment cannot
// read.
type batchJob struct {
	ids      []string
	plan     *Plan
	applied  string
	products []string
}

// batchMemo deduplicates identical per-batch freshness (knownAt) reads within
// a single Batch call without caching across HTTP requests.
type batchMemo struct {
	s *Service

	knownMu sync.Mutex
	knowns  map[knownKey]*knownFlight
}

type knownKey struct {
	from, to, asOf time.Time
}

type knownFlight struct {
	done chan struct{}
	k    *known
	err  error
}

func (m *batchMemo) knownOf(ctx context.Context, plan *Plan) (*known, error) {
	key := knownKey{from: plan.From.UTC(), to: plan.To.UTC(), asOf: plan.AsOf.UTC()}
	m.knownMu.Lock()
	if f, ok := m.knowns[key]; ok {
		m.knownMu.Unlock()
		select {
		case <-f.done:
			if f.err != nil && ctx.Err() == nil && (errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded)) {
				return m.s.knownAt(ctx, plan)
			}
			return f.k, f.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &knownFlight{done: make(chan struct{})}
	m.knowns[key] = f
	m.knownMu.Unlock()
	defer close(f.done)
	f.k, f.err = m.s.knownAt(ctx, plan)
	return f.k, f.err
}

func (m *batchMemo) figures(ctx context.Context, plan *Plan) (*Result, error) {
	return m.s.figuresWith(ctx, plan, true)
}

func (m *batchMemo) execute(ctx context.Context, plan *Plan) (*Result, error) {
	plan = alignCohortPlan(plan)
	k, err := m.knownOf(ctx, plan)
	if err != nil {
		return nil, err
	}
	figuresFn := m.figures
	if k.hasUndatedHeld(plan) {
		figuresFn = m.s.execute
	}
	res, err := figuresFn(ctx, plan)
	if err != nil {
		return nil, err
	}
	return m.s.finalizeFreshness(ctx, plan, k, res, figuresFn)
}

func (s *Service) Batch(ctx context.Context, now time.Time, page *billing.MetricsPage, queries []billing.MetricsBatchQuery,
	allow func(*Plan) error, settled func(Page), answer func(BatchAnswer)) error {
	zone, _, err := s.zoneAndRegistry(ctx)
	if err != nil {
		return err
	}
	memo := &batchMemo{
		s:      s,
		knowns: map[knownKey]*knownFlight{},
	}
	currency, picked, productIDs, inView := "", []string(nil), []string(nil), 0
	if page != nil {
		p, err := s.page(ctx, now, zone, page, allow, memo)
		if err != nil {
			return err
		}
		currency = p.Currency
		for _, product := range p.Products {
			if slices.Contains(page.Products, product.ID) {
				picked = append(picked, product.ID)
				for _, id := range product.ProductIDs {
					productIDs = append(productIDs, id.String())
				}
			}
		}
		inView = len(p.Products)
		if picked != nil {
			inView = len(picked)
		}
		p.ClearedProducts = make([]string, 0)
		for _, id := range page.Products {
			if !slices.Contains(picked, id) {
				p.ClearedProducts = append(p.ClearedProducts, id)
			}
		}
		settled(p)
	}
	selectionCleared := page != nil && len(page.Products) > 0 && len(picked) == 0
	var jobs []*batchJob
	byKey := map[string]*batchJob{}
	for _, q := range queries {
		query := q.Query
		applied, products, split := "", []string(nil), false
		if currency != "" && takesCurrency(&query) {
			query.Filters = withFilter(query.Filters, "currency", currency)
			applied = currency
		}
		if inView > 1 && splitsProducts(&query) {
			query.By, split = append(slices.Clone(query.By), "product_group"), true
		}
		if takesProducts(&query) {
			if selectionCleared {
				answer(BatchAnswer{ID: q.ID, Currency: applied, Invalid: singleError(FieldError{
					Code: "invalid_filter", Param: "page.products",
					Message: "the selected products are unavailable. Select other products or retry with the selection cleared.",
				})})
				continue
			}
			if productIDs != nil {
				query.Filters = withFilter(query.Filters, "product_id", productIDs...)
				products = picked
			}
		}
		plan, invalid := ValidateIn(&query, now, zone)
		if invalid == nil {
			plan = alignCohortPlan(plan)
		}
		if invalid == nil && split {
			// Its rows are each product's: the cap is each product's.
			plan.Limit *= inView
		}
		if invalid == nil {
			if err := allow(plan); err != nil {
				answer(BatchAnswer{ID: q.ID, Currency: applied, Products: products, Err: err})
				continue
			}
		} else {
			answer(BatchAnswer{ID: q.ID, Currency: applied, Products: products, Invalid: invalid})
			continue
		}
		key, _ := json.Marshal(query)
		if j, ok := byKey[string(key)]; ok {
			j.ids = append(j.ids, q.ID)
			continue
		}
		j := &batchJob{ids: []string{q.ID}, plan: plan, applied: applied, products: products}
		byKey[string(key)] = j
		jobs = append(jobs, j)
	}
	if len(jobs) == 0 {
		return nil
	}

	var mu sync.Mutex
	emit := func(j *batchJob, res *Result, err error) {
		mu.Lock()
		defer mu.Unlock()
		for i, id := range j.ids {
			a := BatchAnswer{ID: id, Currency: j.applied, Products: j.products, Err: err}
			if err == nil {
				a.Result = res
				if i > 0 {
					a.Result = clone(res)
				}
			}
			answer(a)
		}
	}

	forecastCtx, cancelForecast := context.WithTimeoutCause(ctx, renewalForecastBudget, errRenewalForecastBudget)
	defer cancelForecast()
	var wg sync.WaitGroup
	workers := s.batchWorkers()
	queue := make(chan *batchJob)
	for range min(workers, len(jobs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range queue {
				queryCtx := ctx
				if readsRenewalForecast(j.plan.Measures) {
					queryCtx = forecastCtx
				}
				if context.Cause(queryCtx) == errRenewalForecastBudget {
					emit(j, nil, errRenewalForecastBudget)
					continue
				}
				res, err := memo.execute(queryCtx, j.plan)
				if context.Cause(queryCtx) == errRenewalForecastBudget {
					res, err = nil, errRenewalForecastBudget
				}
				emit(j, res, err)
			}
		}()
	}
	for _, j := range jobs {
		queue <- j
	}
	close(queue)
	wg.Wait()
	return nil
}

// page settles a page: its range as resolved, and its currency, the one
// asked, else the range's with the most cash (major units); currencies with
// activity there come first by cash, then those customers hold in the
// merchant's own units. With the event store out of reach the currency asked
// is kept, listed last if missing: its activity may be usage alone.
func (s *Service) page(ctx context.Context, now time.Time, zone *time.Location, page *billing.MetricsPage, allow func(*Plan) error, memo *batchMemo) (Page, error) {
	withoutUsage := []string{"cash", "credits_sold", "mrr"}
	activity := billing.QueryMetricsParams{Measures: append(withoutUsage, "usage_charged"), By: []string{"currency"}, Range: &page.Range}
	plan, invalid := ValidateIn(&activity, now, zone)
	usageUnknown := false
	if invalid == nil {
		if err := allow(plan); err != nil {
			// A store known to be down refuses before it is asked.
			usageUnknown = errors.Is(err, eventstore.ErrUnavailable)
			activity.Measures = withoutUsage
			plan, invalid = ValidateIn(&activity, now, zone)
		}
	}
	if invalid != nil {
		return Page{}, invalid
	}
	held := billing.QueryMetricsParams{Measures: []string{"balance"}, By: []string{"currency"}, Range: &page.Range,
		Filters: map[string][]string{"account": {"customer_units"}}}
	heldPlan, heldInvalid := ValidateIn(&held, now, zone)

	execute := s.Execute
	if memo != nil {
		execute = memo.execute
	}

	var (
		activityRes *Result
		heldRes     *Result
		products    []billing.MetricsPageProduct
	)
	g, gctx := errgroup.WithContext(ctx)
	if s.db != nil && s.db.Tx() != nil {
		g.SetLimit(1)
	}
	g.Go(func() error {
		res, err := execute(gctx, plan)
		if errors.Is(err, eventstore.ErrUnavailable) {
			// The store out of reach fails only the usage lines: the page's
			// currencies are settled from what PostgreSQL holds.
			usageUnknown = true
			fallback := billing.QueryMetricsParams{Measures: withoutUsage, By: []string{"currency"}, Range: &page.Range}
			fallbackPlan, _ := ValidateIn(&fallback, now, zone)
			res, err = execute(gctx, fallbackPlan)
		}
		if err != nil {
			return err
		}
		activityRes = res
		return nil
	})
	if heldInvalid == nil {
		g.Go(func() error {
			res, err := execute(gctx, heldPlan)
			if err != nil {
				return err
			}
			heldRes = res
			return nil
		})
	}
	g.Go(func() error {
		prods, err := s.products(gctx)
		if err != nil {
			return err
		}
		products = prods
		return nil
	})
	if err := g.Wait(); err != nil {
		return Page{}, err
	}

	currencies, err := rankPageCurrencies(activityRes)
	if err != nil {
		return Page{}, err
	}
	out := Page{Range: activityRes.Range, Timezone: activityRes.Timezone, Freshness: activityRes.Freshness, Products: products, Currencies: currencies}
	if heldRes != nil {
		for _, r := range heldRes.Rows {
			if code, _ := r[0].(string); code != "" && !slices.Contains(out.Currencies, code) {
				out.Currencies = append(out.Currencies, code)
			}
		}
	}
	out.Currency = string(page.Currency)
	if asked, ok := moneyutil.LookupCurrency(out.Currency); ok && usageUnknown {
		out.Currency = asked.Code
		if !slices.Contains(out.Currencies, out.Currency) {
			out.Currencies = append(out.Currencies, out.Currency)
		}
	}
	if out.Currency == "" || !slices.Contains(out.Currencies, out.Currency) {
		out.Currency = ""
		if len(out.Currencies) > 0 {
			out.Currency = out.Currencies[0]
		}
	}
	return out, nil
}

// products are the merchant's priced products as customers hold them: a
// tier group once, else each product; those on sale first, by name.
func (s *Service) products(ctx context.Context) ([]billing.MetricsPageProduct, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var rows []gen.ListDashboardProductsRow
	err = s.readTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err = gen.New(tx).ListDashboardProducts(ctx, mid.UUID())
		return err
	})
	if err != nil {
		return nil, err
	}
	return GroupDashboardProducts(rows), nil
}

// GroupDashboardProducts groups priced products as customers hold them: a
// tier group once, else each product; those on sale first, by name.
func GroupDashboardProducts(rows []gen.ListDashboardProductsRow) []billing.MetricsPageProduct {
	out := []billing.MetricsPageProduct{}
	at := map[string]int{}
	for _, r := range rows {
		id, name := billing.ProductID(r.ID).String(), r.DisplayName
		if r.TierGroup != nil {
			id, name = "tier_group:"+*r.TierGroup, *r.TierGroup
		}
		i, ok := at[id]
		if !ok {
			i, at[id] = len(out), len(out)
			out = append(out, billing.MetricsPageProduct{ID: id, Name: name, Archived: true})
		}
		out[i].Archived = out[i].Archived && r.Archived
		out[i].ProductIDs = append(out[i].ProductIDs, billing.ProductID(r.ID))
	}
	slices.SortStableFunc(out, func(a, b billing.MetricsPageProduct) int {
		if a.Archived != b.Archived {
			if a.Archived {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// takesCurrency reports a query whose measures all take a currency filter
// and that names none.
func takesCurrency(q *billing.QueryMetricsParams) bool {
	if len(q.Measures) == 0 || q.Filters["currency"] != nil {
		return false
	}
	for _, name := range q.Measures {
		m, ok := measureByName[name]
		if !ok || !slices.Contains(m.Dims, "currency") {
			return false
		}
	}
	return true
}

// takesProducts reports a query whose measures all take a product_id filter
// and that names no product.
func takesProducts(q *billing.QueryMetricsParams) bool {
	if len(q.Measures) == 0 || q.Filters["product_id"] != nil || q.Filters["product_group"] != nil {
		return false
	}
	for _, name := range q.Measures {
		m, ok := measureByName[name]
		if !ok || !slices.Contains(m.Dims, "product_id") {
			return false
		}
	}
	return true
}

// splitsProducts reports a query whose measures all count customers per
// product and take product_group, and that neither groups nor filters by a
// product.
func splitsProducts(q *billing.QueryMetricsParams) bool {
	if len(q.Measures) == 0 {
		return false
	}
	for _, d := range []string{"product_id", "product_group"} {
		if slices.Contains(q.By, d) || q.Filters[d] != nil {
			return false
		}
	}
	for _, name := range q.Measures {
		m, ok := measureByName[name]
		if !ok || !m.PerProduct || !slices.Contains(m.Dims, "product_group") {
			return false
		}
	}
	return true
}

func withFilter(filters map[string][]string, dim string, values ...string) map[string][]string {
	out := make(map[string][]string, len(filters)+1)
	for k, v := range filters {
		out[k] = v
	}
	out[dim] = values
	return out
}

// rankPageCurrencies orders activityRes's currencies by descending cash in
// major units, handling both live MoneyCell values and JSON-cached decimal
// strings without double-scaling.
func rankPageCurrencies(activityRes *Result) ([]string, error) {
	type row struct {
		currency string
		cash     *big.Rat
	}
	cash := slices.IndexFunc(activityRes.Columns, func(c Column) bool { return c.Name == "cash" })
	rows := make([]row, 0, len(activityRes.Rows))
	for _, r := range activityRes.Rows {
		code, _ := r[0].(string)
		amount := new(big.Rat)
		if cash >= 0 {
			var err error
			amount, err = cellMajorAmount(r[cash], code)
			if err != nil {
				return nil, err
			}
		}
		rows = append(rows, row{code, amount})
	}
	slices.SortStableFunc(rows, func(a, b row) int { return b.cash.Cmp(a.cash) })
	var out []string
	if len(rows) > 0 {
		out = make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.currency)
		}
	}
	return out, nil
}

// cellMajorAmount is a money cell's exact major-unit amount: 0 for an empty
// cell, scaling native-unit MoneyCell/int64 values by their decimal scale and
// parsing JSON-cached decimal strings directly as major units.
func cellMajorAmount(v any, currency string) (*big.Rat, error) {
	switch c := v.(type) {
	case nil:
		return new(big.Rat), nil
	case MoneyCell:
		return scaleDownRat(new(big.Rat).SetInt64(c.Amount), c.Scale), nil
	case string:
		r, ok := new(big.Rat).SetString(c)
		if !ok {
			return nil, fmt.Errorf("metrics: cell %q is not a decimal", c)
		}
		return r, nil
	case int64:
		r := new(big.Rat).SetInt64(c)
		if scale, ok := moneyutil.CurrencyScale(currency); ok {
			return scaleDownRat(r, scale), nil
		}
		return r, nil
	case json.Number:
		r, ok := new(big.Rat).SetString(string(c))
		if !ok {
			return nil, fmt.Errorf("metrics: cell %q is not a number", c)
		}
		if scale, ok := moneyutil.CurrencyScale(currency); ok {
			return scaleDownRat(r, scale), nil
		}
		return r, nil
	}
	return nil, fmt.Errorf("metrics: cell of type %T is not a money amount", v)
}

func scaleDownRat(r *big.Rat, scale int) *big.Rat {
	if scale <= 0 {
		return r
	}
	denom := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
	return r.Quo(r, new(big.Rat).SetInt(denom))
}
