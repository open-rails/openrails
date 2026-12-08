package dashboard

import (
	"maps"
	"slices"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/internal/modules/metrics"
)

// Profile is what the merchant's data shows it sells.
type Profile = ops.DashboardProfile

// Empty reports a merchant with no activity yet.
func Empty(p Profile) bool { return p == Profile{} }

// Grid sizes: tiles four to a row, charts two, headings and wide charts
// across.
const (
	cols     = 12
	tileW    = 3
	tileH    = 3
	chartW   = 6
	chartH   = 4
	wideH    = 6
	headingH = 1
)

// DefaultWidgets is the health overview served while a merchant has saved no
// layout. A subscription business's leads with eight current and historical
// executive tiles in two rows of four, each over the page's past range and
// against the period before it: MRR, members, new customers, primary revenue
// (recognised revenue or cash according to basis), voluntary and involuntary
// churn, net revenue retention, and at-risk MRR. Unconfirmed MRR and finer
// breakdown tiles remain available via Add widget. Then balanced historical
// sections, each its tiles then its charts: Members and revenue (members by
// state over time beside MRR movements over time; any non-subscription
// business gets Revenue with recognised revenue and cash), Retention (cohort
// retention heatmap), Plans (more than one recurring plan), Payment health,
// Checkout and customers, and Credits and usage. Forward-looking projections
// live in their own Forecast section at the end (expected renewal revenue,
// renewals due, scheduled renewal loss, revenue still to recognise, renewals
// due over time, and scheduled cancels and downgrades), driven by an
// independent forward horizon rather than the historical date selector.
// Sections without data are left out; an empty merchant gets the four core
// historical preview tiles in one row plus the Forecast preview section.
// A historical widget follows the range the viewer picks (its saved range, the
// last 30 days, is the default) at a grain that fits it, unless fixed_range is
// set. basis picks which view of revenue leads both the primary revenue tile
// and a non-subscription business's Revenue charts: recognised revenue
// (accrual) or cash collected.
func DefaultWidgets(p Profile, basis billing.AccountingBasis, products ...billing.MetricsPageProduct) []Widget {
	var l layout
	memberTiles := func() []Widget {
		mp := memberProducts(products)
		if len(mp) == 0 {
			return []Widget{kpi("kpi-members", "Members", "members", nil)}
		}
		out := make([]Widget, 0, len(mp))
		for _, prod := range mp {
			out = append(out, kpi("kpi-members:"+prod.ID, "Members · "+prod.Name, "members", map[string][]string{"product_group": {prod.ID}}))
		}
		return out
	}
	if Empty(p) {
		top := []Widget{kpi("kpi-mrr", "MRR", "mrr", nil)}
		top = append(top, memberTiles()...)
		top = append(top,
			kpi("kpi-new-customers", "New customers", "subscriber_movements", map[string][]string{"movement": {"new"}}),
			revenueKPI(basis),
		)
		l.row(top...)
		l.section("forecast", "Forecast", []Widget{ExpectedRenewals()})
		return l.widgets
	}
	revenue := []string{"recognized_revenue", "cash"}
	if basis == billing.AccountingCash {
		revenue = []string{"cash", "recognized_revenue"}
	}

	if p.Subscriptions {
		top := []Widget{
			kpi("kpi-mrr", "MRR", "mrr", nil),
		}
		top = append(top, memberTiles()...)
		top = append(top,
			kpi("kpi-new-customers", "New customers", "subscriber_movements", map[string][]string{"movement": {"new"}}),
			revenueKPI(basis),
			charted(kpi("kpi-voluntary-churn", "Voluntary churn", "subscriber_churn_rate", map[string][]string{"churn_type": {"voluntary"}}), VoluntaryCancels),
			charted(kpi("kpi-involuntary-churn", "Involuntary churn", "subscriber_churn_rate", map[string][]string{"churn_type": {"involuntary"}}), FailedPaymentEnds),
			kpi("kpi-nrr", "Net revenue retention", "nrr", nil),
			charted(kpi("kpi-at-risk", "At-risk MRR", "mrr_at_risk", map[string][]string{"risk_reason": AtRiskReasons}), AtRiskByReason),
		)
		l.row(top...)
		l.section("members-revenue", "Members and revenue", nil,
			chart("members-by-day", "Members by state over time", "area", series([]string{"members"}, "member_state")),
			chart("mrr-movements", "MRR movements over time", "bar", series([]string{"mrr_movements"}, "movement")),
		)
	} else {
		accrual := []Widget{
			chart("revenue-by-account", "Recognised revenue by account", "area", series([]string{"recognized_revenue"}, "account")),
			chart("deferred-revenue", "Deferred revenue", "line", metrics.Query{Measures: []string{"balance"}, By: []string{"time", "account"}, Grain: "auto",
				Filters: map[string][]string{"account": {"deferred_revenue", "deferred_revenue_credit"}}}),
		}
		cash := []Widget{
			chart("cash-by-kind", "Cash by kind", "bar", series([]string{"cash"}, "cash_kind")),
			chart("cash-by-psp", "Cash by PSP", "donut", metrics.Query{Measures: []string{"cash"}, By: []string{"psp"}}),
		}
		if revenue[0] == "cash" {
			accrual, cash = cash, accrual
		}
		charts := append(append([]Widget{wide(fixed("revenue-vs-cash", "Recognised revenue against cash by month", "line", monthly(revenue)))}, accrual...), cash...)
		l.section("revenue", "Revenue", nil, charts...)
	}

	if p.Subscriptions {
		l.section("retention", "Retention", nil,
			wide(fixed("cohort-retention", "Retention by cohort", Cohort, metrics.Query{Measures: []string{"cohort_retention"},
				By: []string{"cohort", "months_since_start", "basis"}, Range: &metrics.QueryRange{Last: "12m"}})),
		)
	}

	if p.Plans {
		l.section("plans", "Plans", PlanTiles(), PlanCharts()...)
	}

	var tiles []Widget
	if p.CardPayments {
		tiles = append(tiles,
			kpi("kpi-authorization-rate", "Authorization rate", "authorization_rate", nil),
			kpi("kpi-chargeback-ratio", "Visa chargeback ratio (VAMP)", "vamp_ratio", nil),
		)
	} else if p.Subscriptions {
		tiles = append(tiles, charted(kpi("kpi-first-try-rebill", "Renewals paid at the first try", "first_try_rebill_approval_rate", nil), RenewalsPaid))
	}
	l.section("payment-health", "Payment health", tiles)

	if p.Checkouts {
		l.section("checkouts", "Checkout and customers", []Widget{kpi("kpi-checkout-conversion", "Checkout conversion", "checkout_conversion_rate", nil)},
			chart("checkout-funnel", "Checkout funnel", Funnel, metrics.Query{Measures: []string{"checkouts"}, By: []string{"step"}}),
			chart("customers-by-type", "Customers by type", "bar", series([]string{"sales_customers"}, "customer_type")),
		)
	}

	var charts []Widget
	tiles = nil
	if p.Usage {
		tiles = append(tiles,
			kpi("kpi-usage-charged", "Usage charged", "usage_charged", nil),
			kpi("kpi-active-customers", "Active customers", "active_customers", nil))
	}
	if p.Credits {
		tiles = append(tiles, kpi("kpi-outstanding-credit", "Outstanding credit", "balance", map[string][]string{"account": {"customer_units"}}))
	}
	switch {
	case p.Usage && p.Credits:
		charts = append(charts, wide(chart("usage-vs-credits", "Usage against credits sold", "line", series([]string{"usage_charged", "credits_sold"}))))
	case p.Usage:
		charts = append(charts, chart("usage-by-event-type", "Usage charged by event", "bar", series([]string{"usage_charged"}, "event_type")))
	case p.Credits:
		charts = append(charts, chart("credits-sold", "Credits sold", "line", series([]string{"credits_sold"})))
	}
	if p.Usage {
		charts = append(charts,
			chart("top-customers", "Top customers by usage", "table", metrics.Query{Measures: []string{"usage_charged"}, By: []string{"customer"},
				Order: []metrics.OrderTerm{{Measure: "usage_charged", Dir: "desc"}}, Limit: intp(10)}),
		)
	}
	if p.Credits {
		charts = append(charts,
			chart("outstanding-credit", "Outstanding credit, in money and in units", "line", metrics.Query{Measures: []string{"balance"}, By: []string{"time", "account"}, Grain: "auto",
				Filters: map[string][]string{"account": {"deferred_revenue_credit", "customer_units"}}}),
		)
	}
	l.section("credits-usage", "Credits and usage", tiles, charts...)

	if p.Subscriptions {
		l.section("forecast", "Forecast",
			[]Widget{
				ExpectedRenewals(),
				forecastStat("kpi-renewals-due", "Renewals due", "renewals_due"),
				forecastStat("kpi-scheduled-loss", "Scheduled renewal loss", "scheduled_renewal_loss"),
				forecastStat("kpi-scheduled-revenue", "Revenue still to recognise", "scheduled_revenue"),
			},
			forecastChart("renewals-due", "Renewals due over time", "bar", series([]string{"renewals_due"})),
			forecastChart("scheduled-mrr", "Scheduled cancels and downgrades", "bar", series([]string{"scheduled_mrr"}, "movement")),
		)
	}
	return l.widgets
}

// PlanTiles are the Plans section's tiles, for a merchant with more than one
// recurring plan: what customers already paying as the range began added or
// gave up by changing plans, seats or products, without leaving; and what new
// customers began with.
func PlanTiles() []Widget {
	return []Widget{
		kpi("kpi-net-expansion", "Upgrades less downgrades", "net_expansion_mrr", nil),
		kpi("kpi-entry-arpa", "New customers' average MRR", "entry_arpa", nil),
	}
}

// PlanCharts are the Plans section's charts: the plan movement matrix over
// the range (of the subscriptions on each plan as it began, the share that
// moved to each other), the plans new customers began on, and each month's
// expansion and contraction of the customers paying as it began, their net
// drawn across.
func PlanCharts() []Widget {
	return []Widget{
		wide(PlanMoves()),
		chart("entry-plans", "Plans new customers began on", "donut", metrics.Query{Measures: []string{"entries"}, By: []string{"plan"}}),
		fixed("net-expansion", "Net expansion by month", "bar", monthly([]string{"net_expansion_mrr"}, "movement")),
	}
}

// PlanMoves is the plan movement matrix: a row per plan subscriptions held as
// the range began, a column per plan they moved to, each cell the share that
// moved there, with its moves in its title.
func PlanMoves() Widget {
	return chart("plan-moves", "Moves between plans", Matrix, metrics.Query{Measures: []string{"plan_move_rate", "plan_moves"},
		By: []string{"from_plan", "to_plan"}})
}

// AtRiskReasons are the reasons the overview counts MRR at risk: dunning,
// delinquency and a card expiring before its renewal. Unverified is
// unconfirmed, not risk.
var AtRiskReasons = []string{"past_due", "needs_payment_method", "delinquent", "card_expiring"}

// ExpectedRenewals is the forecast tile: the renewals expected over the
// forecast section's forward horizon (30 days by default), what they are due,
// what scheduled and expected cancels and failed payments take off, and the
// rates assumed, each computed by the one query; the console compares it with
// the renewal revenue collected over an equal trailing window.
func ExpectedRenewals() Widget {
	return Widget{ID: "kpi-expected-renewals", Title: "Expected renewal revenue", Viz: Forecast, Grid: Grid{W: tileW},
		Query: metrics.Query{Measures: ForecastMeasures, Range: &metrics.QueryRange{Next: "30d"}}}
}

// revenueKPI is the primary historical revenue tile for a subscription or empty
// overview, matching the merchant's accounting basis.
func revenueKPI(basis billing.AccountingBasis) Widget {
	if basis == billing.AccountingCash {
		return kpi("kpi-cash", "Cash", "cash", nil)
	}
	return kpi("kpi-recognized-revenue", "Recognised revenue", "recognized_revenue", nil)
}

// forecastStat is a forward-looking single-figure tile following the forecast
// section's horizon (next 30 days by default).
func forecastStat(id, title, measure string) Widget {
	return Widget{ID: id, Title: title, Viz: "stat", Grid: Grid{W: tileW},
		Query: metrics.Query{Measures: []string{measure}, Range: &metrics.QueryRange{Next: "30d"}}}
}

// forecastChart is a forward-looking chart following the forecast section's
// horizon (next 30 days by default).
func forecastChart(id, title, viz string, q metrics.Query) Widget {
	q.Range = &metrics.QueryRange{Next: "30d"}
	return Widget{ID: id, Title: title, Viz: viz, Query: q}
}

// ForecastMeasures are the forecast tile's: the figure, then the amounts it
// is reached from and the rates it assumes.
var ForecastMeasures = []string{"expected_renewal_revenue", "renewals_due", "scheduled_renewal_loss", "expected_renewal_loss",
	"expected_cancel_rate", "expected_rebill_rate", "expected_involuntary_rate"}

// VoluntaryCancels is what the voluntary churn tile draws each day: the
// customers' and the merchant's cancel decisions on the day they were made,
// not when access ends; a cancel a resume took back, or one no source dated,
// on none.
var VoluntaryCancels = ops.DashboardChart{Measures: []string{"cancellations"},
	Filters: map[string][]string{"cancel_type": {"user", "merchant"}, "reversed": {"false"}}, Label: "Cancellations each day"}

// FailedPaymentEnds is what the involuntary churn tile draws each day: the
// customers whose MRR went to none for a failed payment, on that day.
var FailedPaymentEnds = ops.DashboardChart{Measures: []string{"subscribers_lost"},
	Filters: map[string][]string{"churn_type": {"involuntary"}}, Label: "Ended for failed payment each day"}

// charted is w drawing chart by day in place of its figure.
func charted(w Widget, chart ops.DashboardChart) Widget {
	chart.Measures, chart.By, chart.Filters = slices.Clone(chart.Measures), slices.Clone(chart.By), maps.Clone(chart.Filters)
	w.Chart = &chart
	return w
}

// AtRiskByReason is the at-risk tile's chart: its MRR apart by why it is at
// risk (a subscription under each of its reasons).
var AtRiskByReason = ops.DashboardChart{Measures: []string{"mrr_at_risk"}, By: []string{"risk_reason"},
	Filters: map[string][]string{"risk_reason": AtRiskReasons}, Label: "At-risk MRR by reason"}

// RenewalsPaid is the first-try tile's chart: the renewals paid on their first
// attempt beside those paid by the end of their retries.
var RenewalsPaid = ops.DashboardChart{Measures: []string{"first_try_rebill_approval_rate", "rebill_rate"},
	Label: "Renewals paid: first try and after retries"}

// memberProducts keeps non-archived products, falling back to all when every
// product is archived.
func memberProducts(products []billing.MetricsPageProduct) []billing.MetricsPageProduct {
	if len(products) == 0 {
		return nil
	}
	var active []billing.MetricsPageProduct
	for _, prod := range products {
		if !prod.Archived {
			active = append(active, prod)
		}
	}
	if len(active) > 0 {
		return active
	}
	return products
}

// kpi is a tile following the page's range, compared with the period
// before: a flow's total or rate over it, a level at its end.
func kpi(id, title, measure string, filters map[string][]string) Widget {
	return Widget{ID: id, Title: title, Viz: "kpi", Grid: Grid{W: tileW},
		Query: metrics.Query{Measures: []string{measure}, Filters: filters, Range: saved(), Compare: "previous_period"}}
}

// layout places widgets row by row.
type layout struct {
	widgets []Widget
	y       int
	tiles   int // tile slots taken in the current row of tiles
}

// row places tiles in rows of four, under no heading.
func (l *layout) row(tiles ...Widget) {
	for _, t := range tiles {
		l.place(t)
	}
}

// place puts w in the row of tiles, as wide as its grid says.
func (l *layout) place(w Widget) {
	slots := w.Grid.W / tileW
	if l.tiles+slots > cols/tileW {
		l.y, l.tiles = l.y+tileH, 0
	}
	w.Grid = Grid{X: l.tiles * tileW, Y: l.y, W: slots * tileW, H: tileH}
	l.widgets = append(l.widgets, w)
	l.tiles += slots
}

// section is a heading over its tiles, four to a row, then its charts, two
// to a row, a wide one across; nothing is no section.
func (l *layout) section(id, title string, tiles []Widget, charts ...Widget) {
	if len(tiles) == 0 && len(charts) == 0 {
		return
	}
	if l.tiles > 0 {
		l.y, l.tiles = l.y+tileH, 0
	}
	l.widgets = append(l.widgets, Widget{ID: "section-" + id, Title: title, Viz: Heading, Grid: Grid{X: 0, Y: l.y, W: cols, H: headingH}})
	l.y += headingH
	for _, t := range tiles {
		l.place(t)
	}
	if l.tiles > 0 {
		l.y, l.tiles = l.y+tileH, 0
	}
	x := 0
	for _, c := range charts {
		if c.Grid.W == cols || x+chartW > cols {
			if x > 0 {
				l.y, x = l.y+chartH, 0
			}
		}
		if c.Grid.W == cols {
			c.Grid = Grid{X: 0, Y: l.y, W: cols, H: wideH}
			l.widgets = append(l.widgets, c)
			l.y += wideH
			continue
		}
		c.Grid = Grid{X: x, Y: l.y, W: chartW, H: chartH}
		l.widgets = append(l.widgets, c)
		x += chartW
	}
	if x > 0 {
		l.y += chartH
	}
}

func chart(id, title, viz string, q metrics.Query) Widget {
	q.Range = saved()
	return Widget{ID: id, Title: title, Viz: viz, Query: q}
}

// fixed is a chart that keeps its own range, whatever the page's.
func fixed(id, title, viz string, q metrics.Query) Widget {
	return Widget{ID: id, Title: title, Viz: viz, Query: q, FixedRange: true}
}

// wide spans the dashboard.
func wide(w Widget) Widget {
	w.Grid.W = cols
	return w
}

// monthly is measures by month over the last twelve, split by the given
// dimensions.
func monthly(measures []string, by ...string) metrics.Query {
	return metrics.Query{Measures: measures, By: append([]string{"time"}, by...), Grain: "month", Range: &metrics.QueryRange{Last: "12m"}}
}

// series is measures over time at the grain that fits the range, split by
// the given dimensions.
func series(measures []string, by ...string) metrics.Query {
	return metrics.Query{Measures: measures, By: append([]string{"time"}, by...), Grain: "auto"}
}

func saved() *metrics.QueryRange { return &metrics.QueryRange{Last: "30d"} }

func intp(v int) *int { return &v }
