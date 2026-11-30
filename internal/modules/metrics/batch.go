package metrics

import (
	"context"
	"encoding/json"
	"math/big"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// MaxBatch caps the queries one batch asks: a full board (80 widgets, a
// tile with its sparkline and companions) fits in one.
const MaxBatch = 256

// batchParallel is how many workers run a batch's queries, in order: a
// batch holds at most this many of the pool's connections.
const batchParallel = 4

// BatchAnswer is one query's answer, by its id: its result or why it has
// none. Currency is the page's currency when it was applied.
type BatchAnswer struct {
	ID       string
	Currency string
	Result   *Result
	Invalid  *ValidationError
	Err      error
}

// Page is a batch's page as the server settled it: the currencies with
// activity in its range, the most cash first, the one applied, the products
// its figures may be narrowed to, and the PSPs' known-through at the read.
type Page struct {
	Range      RangeOut
	Timezone   string
	Currencies []string
	Currency   string
	Products   []billing.MetricsPageProduct
	Freshness  []billing.PSPKnownThrough
}

// Batch answers queries, each as soon as it is computed (answer is called
// from one goroutine at a time). They start in order, a few at once, so the
// first asked are answered first; identical queries are computed once. A
// page's currency (page.Currency, or the range's most cash when empty) is
// applied to each query whose measures all take one and whose filters name
// none; its settlement is answered first. allow refuses a plan the
// deployment cannot read.
func (s *Service) Batch(ctx context.Context, now time.Time, page *billing.MetricsPage, queries []billing.MetricsBatchQuery,
	allow func(*Plan) error, settled func(Page), answer func(BatchAnswer)) error {
	zone, err := s.Zone(ctx)
	if err != nil {
		return err
	}
	currency := ""
	if page != nil {
		p, err := s.page(ctx, now, zone, page, allow)
		if err != nil {
			return err
		}
		currency = p.Currency
		settled(p)
	}
	type job struct {
		ids     []string
		plan    *Plan
		applied string
	}
	var jobs []*job
	byKey := map[string]*job{}
	for _, q := range queries {
		query := q.Query
		applied := ""
		if currency != "" && takesCurrency(&query) {
			query.Filters = withCurrency(query.Filters, currency)
			applied = currency
		}
		plan, invalid := ValidateIn(&query, now, zone)
		if invalid == nil {
			if err := allow(plan); err != nil {
				answer(BatchAnswer{ID: q.ID, Currency: applied, Err: err})
				continue
			}
		} else {
			answer(BatchAnswer{ID: q.ID, Currency: applied, Invalid: invalid})
			continue
		}
		key, _ := json.Marshal(query)
		if j, ok := byKey[string(key)]; ok {
			j.ids = append(j.ids, q.ID)
			continue
		}
		j := &job{ids: []string{q.ID}, plan: plan, applied: applied}
		byKey[string(key)] = j
		jobs = append(jobs, j)
	}
	// A few workers take the jobs in order, each answering its own as soon
	// as it is computed: a slow query holds one worker, never the others'
	// answers.
	queue := make(chan *job)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range min(batchParallel, len(jobs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range queue {
				res, err := s.Execute(ctx, j.plan)
				mu.Lock()
				for i, id := range j.ids {
					a := BatchAnswer{ID: id, Currency: j.applied, Err: err}
					if err == nil {
						a.Result = res
						if i > 0 {
							a.Result = clone(res)
						}
					}
					answer(a)
				}
				mu.Unlock()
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
// merchant's own units.
func (s *Service) page(ctx context.Context, now time.Time, zone *time.Location, page *billing.MetricsPage, allow func(*Plan) error) (Page, error) {
	measures := []string{"cash", "usage_charged", "credits_sold", "mrr"}
	activity := billing.QueryMetricsParams{Measures: measures, By: []string{"currency"}, Range: &page.Range}
	plan, invalid := ValidateIn(&activity, now, zone)
	if invalid == nil && allow(plan) != nil {
		activity.Measures = slices.DeleteFunc(slices.Clone(measures), func(m string) bool { return m == "usage_charged" })
		plan, invalid = ValidateIn(&activity, now, zone)
	}
	if invalid != nil {
		return Page{}, invalid
	}
	res, err := s.Execute(ctx, plan)
	if err != nil {
		return Page{}, err
	}
	type row struct {
		currency string
		cash     *big.Rat
	}
	cash := slices.IndexFunc(res.Columns, func(c Column) bool { return c.Name == "cash" })
	rows := make([]row, 0, len(res.Rows))
	for _, r := range res.Rows {
		code, _ := r[0].(string)
		amount := new(big.Rat)
		if cash >= 0 {
			amount.SetInt64(cellInt(r[cash]))
		}
		if scale, ok := moneyutil.CurrencyScale(code); ok {
			amount.Quo(amount, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)))
		}
		rows = append(rows, row{code, amount})
	}
	slices.SortStableFunc(rows, func(a, b row) int { return b.cash.Cmp(a.cash) })
	out := Page{Range: res.Range, Timezone: res.Timezone, Freshness: res.Freshness}
	for _, r := range rows {
		out.Currencies = append(out.Currencies, r.currency)
	}
	held := billing.QueryMetricsParams{Measures: []string{"balance"}, By: []string{"currency"}, Range: &page.Range,
		Filters: map[string][]string{"account": {"customer_units"}}}
	if plan, invalid := ValidateIn(&held, now, zone); invalid == nil {
		res, err := s.Execute(ctx, plan)
		if err != nil {
			return Page{}, err
		}
		for _, r := range res.Rows {
			if code, _ := r[0].(string); code != "" && !slices.Contains(out.Currencies, code) {
				out.Currencies = append(out.Currencies, code)
			}
		}
	}
	out.Currency = string(page.Currency)
	if out.Currency == "" || !slices.Contains(out.Currencies, out.Currency) {
		out.Currency = ""
		if len(out.Currencies) > 0 {
			out.Currency = out.Currencies[0]
		}
	}
	out.Products, err = s.products(ctx)
	return out, err
}

// products are the merchant's priced products, those on sale first.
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
	out := make([]billing.MetricsPageProduct, len(rows))
	for i, r := range rows {
		out[i] = billing.MetricsPageProduct{ID: billing.ProductID(r.ID), Name: r.DisplayName, Archived: r.Archived}
	}
	return out, err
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

func withCurrency(filters map[string][]string, currency string) map[string][]string {
	out := make(map[string][]string, len(filters)+1)
	for k, v := range filters {
		out[k] = v
	}
	out["currency"] = []string{currency}
	return out
}

// cellInt is a money or count cell's integer.
func cellInt(v any) int64 {
	switch c := v.(type) {
	case MoneyCell:
		return int64(c)
	case int64:
		return c
	case string:
		n, _ := strconv.ParseInt(c, 10, 64)
		return n
	}
	return 0
}
