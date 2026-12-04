package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// QueryMetricsParams asks the merchant's metrics: measures, grouped By dimensions
// (and "time" at Grain; "auto" picks day, week or month from the range), over
// Range, filtered and ordered. GET /v1/metrics/schema lists every measure,
// dimension and grain.
type QueryMetricsParams struct {
	Measures []string            `json:"measures"`
	By       []string            `json:"by"`
	Grain    string              `json:"grain"`
	Range    *MetricsRange       `json:"range"`
	Filters  map[string][]string `json:"filters"`
	Order    []MetricsOrder      `json:"order"`
	Limit    *int                `json:"limit"`
	// Compare adds the same query over the window before ("previous_period")
	// or a year before ("previous_year").
	Compare string `json:"compare"`
}

// MetricsRange bounds a query. Date-only values are calendar days in the
// merchant's accounting timezone, From and To both inclusive; RFC 3339
// instants are taken as [From, To). Last is a trailing window ending today
// there ("7d", "12w", "6m", "1y"), and Next one starting today (what is
// scheduled ahead), instead of From/To.
type MetricsRange struct {
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	Last string `json:"last,omitempty"`
	Next string `json:"next,omitempty"`
}

// MetricsOrder orders rows by a requested measure or dimension; Dir is asc
// (default) or desc.
type MetricsOrder struct {
	Measure   string `json:"measure,omitempty"`
	Dimension string `json:"dimension,omitempty"`
	Dir       string `json:"dir,omitempty"`
}

// MetricsResult is a query's table. A money cell is a decimal string of its
// currency's native units, a count an integer, a ratio a number (null when
// its denominator is zero). A time cell is the instant its bucket starts:
// days, weeks, months, quarters and years begin at midnight in Timezone, the
// merchant's accounting timezone.
type MetricsResult struct {
	Grain        string              `json:"grain,omitempty"`
	Timezone     string              `json:"timezone"`
	Range        MetricsResultRange  `json:"range"`
	Columns      []MetricsColumn     `json:"columns"`
	Rows         [][]any             `json:"rows"`
	CompareRange *MetricsResultRange `json:"compare_range,omitempty"`
	CompareRows  [][]any             `json:"compare_rows,omitempty"`
	// Truncated reports that the query held more rows than its limit (1000
	// at most), in rows or compare_rows: they hold the first limit in the
	// query's order. Narrow the range, coarsen the grain or filter to read
	// the rest.
	Truncated bool `json:"truncated"`
	// Freshness is each PSP's known-through at the read. A figure or a
	// series point summing several PSPs is known only through the earliest
	// known-through of the stale PSPs holding records in the range that it
	// sums (under the psp and rail filters, and its row's psp or rail). A
	// series reads null past it, never zero nor carried forward; a figure
	// with no time is its last known value, read at it. A stale PSP with no
	// known-through leaves what it sums unknown throughout.
	Freshness []PSPKnownThrough `json:"freshness"`
	// KnownThrough is, when the result is incomplete before its range's
	// end, the earliest instant it is known through: a figure's as-of, and
	// where a series' total turns unknown. Null when complete.
	KnownThrough *time.Time `json:"known_through"`
}

// QueryMetricsBatchParams asks several metrics queries at once (a page's
// widgets): each is answered as soon as it is computed, the first asked
// first, on its own line.
type QueryMetricsBatchParams struct {
	// Page is the page the queries are shown on: its currency is applied to
	// each query whose measures all take one and whose filters name none.
	Page *MetricsPage `json:"page"`
	// Queries are at most 256, each with an id unique in the batch; none
	// asks the page alone.
	Queries []MetricsBatchQuery `json:"queries"`
}

// MetricsPage is a page of metrics: its range, and the currency it shows;
// empty, the range's with the most cash.
type MetricsPage struct {
	Range    MetricsRange     `json:"range"`
	Currency catalog.Currency `json:"currency"`
	// Products narrows the page to these of its products (their ids): each
	// query whose measures all take product_id and whose filters name no
	// product reads their products alone.
	Products []string `json:"products"`
}

// MetricsBatchQuery is one query of a batch, answered by its id.
type MetricsBatchQuery struct {
	ID    string             `json:"id"`
	Query QueryMetricsParams `json:"query"`
}

// MetricsBatchAnswer is one line of a batch's answer: the page, first, when
// one was asked; then each query's result or error by its id.
type MetricsBatchAnswer struct {
	Page *MetricsPageAnswer `json:"page"`
	ID   *string            `json:"id"`
	// Currency is the page's currency when it was applied to the query.
	Currency *catalog.Currency `json:"currency"`
	// Products are the page's products applied to the query, empty when none
	// (every list is [] on the wire).
	Products []string       `json:"products"`
	Result   *MetricsResult `json:"result"`
	Error    *ErrorDetails  `json:"error"`
}

// MetricsPageAnswer is a page as the server settled it: its range as
// resolved in the merchant's timezone, the currencies with activity there,
// the most cash first (with the event store out of reach, also the one
// asked, whose activity may be usage alone), the one applied (null when none
// has activity), the products its product picker offers and each PSP's
// known-through at the read.
type MetricsPageAnswer struct {
	Range      MetricsResultRange   `json:"range"`
	Timezone   string               `json:"timezone"`
	Currencies []catalog.Currency   `json:"currencies"`
	Currency   *catalog.Currency    `json:"currency"`
	Products   []MetricsPageProduct `json:"products"`
	Freshness  []PSPKnownThrough    `json:"freshness"`
}

// MetricsPageProduct is a product a page's figures may be narrowed to, as a
// customer holds it: a tier group, whose tiers are one product, named by the
// group, else a product the merchant priced. ID is its product_group value
// (tier_group:<name> or prod_<uuid>), ProductIDs its products; it is archived
// when they all are. Those on sale come first, then the archived, by name.
type MetricsPageProduct struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Archived   bool        `json:"archived"`
	ProductIDs []ProductID `json:"product_ids"`
}

// MetricsResultRange is the [From, To) a result covers.
type MetricsResultRange struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// MetricsColumn names a result column: Kind is time, dimension or measure.
// Period is what a measure's rates read when not the result's range: the
// expected rates read the three months before it.
type MetricsColumn struct {
	Name   string              `json:"name"`
	Kind   string              `json:"kind"`
	Unit   string              `json:"unit,omitempty"`
	Period *MetricsResultRange `json:"period,omitempty"`
}

// MetricsClass is how a measure aggregates: additive, distinct, ratio,
// difference, product, snapshot or median.
type MetricsClass string

// MetricsGroup is the view a measure belongs to: business (the health
// overview) or ops (operator signals).
type MetricsGroup string

// MetricsDirection is which way a change of a measure is good news:
// up_is_good, down_is_good or neutral.
type MetricsDirection string

// MetricsThreshold is a level drawn across a measure's chart: Value in the
// measure's unit (a ratio as a fraction), Label naming it. From and Until
// bound the months it is in force (Until excluded); nil is open.
type MetricsThreshold struct {
	Value float64    `json:"value"`
	Label string     `json:"label"`
	From  *time.Time `json:"from,omitempty"`
	Until *time.Time `json:"until,omitempty"`
}

// MetricsSchema is every measure, dimension and grain a query may use, with
// examples: the document a client or a model writes queries from.
type MetricsSchema struct {
	Measures   []MetricsMeasure   `json:"measures"`
	Dimensions []MetricsDimension `json:"dimensions"`
	Grains     []string           `json:"grains"`
	Deferred   []string           `json:"deferred"`
	Caveats    []string           `json:"caveats"`
	Examples   []MetricsExample   `json:"examples"`
	Limits     MetricsLimits      `json:"limits"`
	QueryShape string             `json:"query_shape"`
}

// MetricsMeasure is one measure a query may request. DimValues lists the
// values a dimension takes on this measure where they differ from the
// dimension's own list (outcome, kind).
type MetricsMeasure struct {
	Name        string              `json:"name"`
	Class       MetricsClass        `json:"class"`
	Unit        string              `json:"unit"`
	Group       MetricsGroup        `json:"group"`
	Direction   MetricsDirection    `json:"direction"`
	Thresholds  []MetricsThreshold  `json:"thresholds"`
	Description string              `json:"description"`
	Formula     string              `json:"formula"`
	Dims        []string            `json:"dims"`
	DimValues   map[string][]string `json:"dim_values,omitempty"`
	Money       bool                `json:"money,omitempty"`
	// UTCDays: the measure reads a rollup kept per UTC date, so its days are
	// UTC dates, grouped as the accounting timezone's days of the same date.
	UTCDays bool `json:"utc_days,omitempty"`
	// Program is the dispute monitoring program whose ratio this is: its
	// standing (ListDisputePrograms) says which level is reached, minimum
	// counts applied, which the ratio alone does not.
	Program DisputeProgram `json:"program,omitempty"`
	// Per is a dimension a query groups the measure by or filters to one
	// value of (balance by account): its sum across it means nothing.
	Per string `json:"per,omitempty"`
	// PerProduct: the measure counts customers, so by product_id each
	// product's figure stands alone (a customer holding two products counts
	// in each) and products' figures are never summed.
	PerProduct bool `json:"per_product,omitempty"`
}

// MetricsDimension is one axis to group or filter by.
type MetricsDimension struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Values      []string `json:"values,omitempty"`
}

// MetricsExample pairs an intent with the query that answers it.
type MetricsExample struct {
	Intent string             `json:"intent"`
	Query  QueryMetricsParams `json:"query"`
}

// MetricsLimits are the most buckets and rows a query returns.
type MetricsLimits struct {
	MaxBuckets int `json:"max_buckets"`
	MaxLimit   int `json:"max_limit"`
}

// Dashboard is the merchant's widget layout.
type Dashboard struct {
	Widgets []DashboardWidget `json:"widgets"`
	// IsDefault marks the starting layout of a merchant that saved none;
	// Profile is what that layout was built for, nil on a saved one.
	IsDefault bool              `json:"is_default"`
	Profile   *DashboardProfile `json:"profile"`
	UpdatedAt *time.Time        `json:"updated_at"`
	UpdatedBy *string           `json:"updated_by"`
}

// DashboardProfile is what the merchant's data shows it sells: subscriptions,
// card payments, metered usage and prepaid credits. All false is a merchant
// with no activity yet.
type DashboardProfile struct {
	Subscriptions bool `json:"subscriptions"`
	CardPayments  bool `json:"card_payments"`
	Usage         bool `json:"usage"`
	Credits       bool `json:"credits"`
	// Checkouts: the merchant's customers pay checkouts OpenRails records.
	Checkouts bool `json:"checkouts"`
	// Plans: the merchant sells more than one recurring plan (a product's
	// recurring price; its revisions are one plan), so customers can move
	// between them.
	Plans bool `json:"plans"`
}

// DashboardWidget is one tile: a metrics query, how to draw it, and where.
// A dashboard shows every widget over the range its viewer picks; a
// FixedRange widget keeps its query's own range. A heading widget is a
// section title with an empty query. A kpi draws its query by day unless
// Chart names what it draws instead.
type DashboardWidget struct {
	ID         string             `json:"id"`
	Title      string             `json:"title"`
	Viz        string             `json:"viz"`
	Query      QueryMetricsParams `json:"query"`
	Chart      *DashboardChart    `json:"chart"`
	Grid       DashboardGrid      `json:"grid"`
	FixedRange bool               `json:"fixed_range"`
}

// DashboardChart is what a kpi tile draws over its range, by day (a rate by
// week), when that is not its own figure: a count beside a rate
// (cancellations each day beside voluntary churn), its figure apart by a
// dimension (at-risk MRR by reason) or beside a related measure. Opened
// large the tile draws it; its sparkline draws it when it is one series.
type DashboardChart struct {
	Measures []string `json:"measures"`
	// By are the dimensions it draws apart, besides time.
	By      []string            `json:"by"`
	Filters map[string][]string `json:"filters"`
	// Label says what it draws.
	Label string `json:"label"`
}

// DashboardGrid places a widget on the dashboard's grid.
type DashboardGrid struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// SetDashboardParams replaces the merchant's layout.
type SetDashboardParams struct {
	Widgets []DashboardWidget `json:"widgets"`
}

// GetRevenueReportParams names the accounting month a revenue report covers.
type GetRevenueReportParams struct {
	// Month is YYYY-MM, a month in the merchant's accounting timezone.
	Month string `form:"month"`
}

// RevenueFigure is what one line of a revenue report counts.
type RevenueFigure string

const (
	// The month's recognised revenue by account. Refunds, chargebacks and
	// revenue adjustments are contra revenue: negative, a won dispute's
	// return positive.
	RevenueFigureSubscriptionRevenue RevenueFigure = "subscription_revenue"
	RevenueFigureOneTimeRevenue      RevenueFigure = "one_time_revenue"
	RevenueFigureUsageRevenue        RevenueFigure = "usage_revenue"
	RevenueFigureBreakageRevenue     RevenueFigure = "breakage_revenue"
	RevenueFigureRefunds             RevenueFigure = "refunds"
	RevenueFigureChargebacks         RevenueFigure = "chargebacks"
	RevenueFigureRevenueAdjustments  RevenueFigure = "revenue_adjustments"
	// Paid service not yet delivered, as the month opens and closes.
	RevenueFigureDeferredRevenueOpening RevenueFigure = "deferred_revenue_opening"
	RevenueFigureDeferredRevenueClosing RevenueFigure = "deferred_revenue_closing"
	// Unspent prepaid credit, in money at each grant's rate, as the month
	// opens and closes.
	RevenueFigureCreditOpening RevenueFigure = "credit_opening"
	RevenueFigureCreditClosing RevenueFigure = "credit_closing"
	// What paid wallet grants cost in the month.
	RevenueFigureCreditsSold RevenueFigure = "credits_sold"
	// Usage owed as the month opens and closes.
	RevenueFigureUsageOwedOpening RevenueFigure = "usage_owed_opening"
	RevenueFigureUsageOwedClosing RevenueFigure = "usage_owed_closing"
)

// RevenueReport is an accounting month's revenue figures for an accountant's
// books: [From, To) in Timezone, one line per currency, product and figure
// that is not zero. A line with no product is money no product names (usage
// owed, a wallet grant's consumed share a reversal took). The figures are
// computed from append-only facts, so a past month reads the same every
// time; closing it is the accounting system's.
type RevenueReport struct {
	Month    string              `json:"month"`
	Timezone string              `json:"timezone"`
	From     time.Time           `json:"from"`
	To       time.Time           `json:"to"`
	Lines    []RevenueReportLine `json:"lines"`
}

// RevenueReportLine is one figure of a revenue report.
type RevenueReportLine struct {
	Currency  catalog.Currency `json:"currency"`
	ProductID *ProductID       `json:"product_id"`
	Figure    RevenueFigure    `json:"figure"`
	Amount    int64            `json:"amount,string"`
}
