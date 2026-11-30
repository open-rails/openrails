package dashboard

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/metrics"
)

// Profile is what the merchant's data shows it sells.
type Profile = billing.DashboardProfile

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
// layout, in sections, each its tiles then its charts. A subscription
// business's Revenue leads with the renewals it expects in the next 30 days,
// and its Members follow: who holds access now, in which state, and churn.
// Then a section of trend charts for each thing the profile shows it sells.
// Sections without data are left out; an empty merchant gets the tiles of a
// subscription business and no charts. Every widget follows the range the
// viewer picks (its saved range, the last 30 days, is the default) at a grain
// that fits it, but those that say now or a fixed window. basis picks the
// revenue tile and which view of revenue leads its charts: recognised
// revenue (accrual) or cash collected; the section shows both.
func DefaultWidgets(p Profile, basis billing.AccountingBasis) []Widget {
	empty := Empty(p)
	revenue := []string{"recognized_revenue", "cash"}
	if basis == billing.AccountingCash {
		revenue = []string{"cash", "recognized_revenue"}
	}
	subscriptions, cards := p.Subscriptions || empty, p.CardPayments || empty
	var l layout

	var tiles, charts []Widget
	if subscriptions {
		tiles = append(tiles, ExpectedRenewals(),
			kpi("kpi-at-risk", "At-risk MRR", "mrr_at_risk", map[string][]string{"risk_reason": AtRiskReasons}),
			kpi("kpi-unconfirmed-mrr", "Unconfirmed MRR", "unconfirmed_mrr", nil),
			kpi("kpi-net-new-mrr", "Net new MRR", "mrr_movements", nil),
			kpi("kpi-nrr", "Net revenue retention", "nrr", nil))
	}
	if revenue[0] == "cash" {
		tiles = append(tiles, kpi("kpi-cash", "Cash collected", "cash", nil))
	} else {
		tiles = append(tiles, kpi("kpi-revenue", "Recognised revenue", "recognized_revenue", nil))
	}
	if !empty {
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
		charts = append(append([]Widget{wide(fixed("revenue-vs-cash", "Recognised revenue against cash by month", "line", monthly(revenue)))}, accrual...), cash...)
		if p.Subscriptions {
			charts = append(charts,
				chart("mrr", "MRR", "line", series([]string{"mrr"})),
				fixed("mrr-movements", "MRR movements by month", "bar", monthly([]string{"mrr_movements"}, "movement")),
				fixed("scheduled-mrr", "Scheduled churn and contraction by effective week", "bar", metrics.Query{Measures: []string{"scheduled_mrr"},
					By: []string{"time", "movement"}, Grain: "week", Range: &metrics.QueryRange{Next: "12w"}}),
				chart("at-risk-by-reason", "At-risk MRR by reason", "area", series([]string{"mrr_at_risk"}, "risk_reason")),
			)
		}
	}
	l.section("revenue", "Revenue", tiles, charts...)

	if subscriptions {
		var members []Widget
		if !empty {
			members = []Widget{
				fixed("members-today", "Members by state today", "donut", metrics.Query{Measures: []string{"members"}, By: []string{"member_state"}, Range: today()}),
				fixed("members-by-day", "Members by state, each day of the last year", "area", metrics.Query{Measures: []string{"members"},
					By: []string{"time", "member_state"}, Grain: "day", Range: &metrics.QueryRange{Last: "12m"}}),
			}
		}
		l.section("members", "Members", []Widget{
			Members(),
			kpi("kpi-voluntary-churn", "Voluntary churn", "subscriber_churn_rate", map[string][]string{"churn_type": {"voluntary"}}),
			kpi("kpi-involuntary-churn", "Involuntary churn", "subscriber_churn_rate", map[string][]string{"churn_type": {"involuntary"}}),
		}, members...)
		if !empty {
			l.section("retention", "Retention", nil,
				wide(fixed("cohort-retention", "Retention by cohort", Cohort, metrics.Query{Measures: []string{"cohort_retention"},
					By: []string{"cohort", "months_since_start", "basis"}, Range: &metrics.QueryRange{Last: "12m"}})),
				fixed("revenue-retention", "Net and gross revenue retention by month", "line", monthly([]string{"nrr", "grr"})),
				fixed("rebill-rate", "Rebill rate by month", "line", monthly([]string{"rebill_rate"})),
			)
		}
	}

	tiles, charts = nil, nil
	if subscriptions {
		tiles = append(tiles, kpi("kpi-first-try-rebill", "First-try rebill approval", "first_try_rebill_approval_rate", nil))
	}
	if cards {
		tiles = append(tiles,
			kpi("kpi-authorization-rate", "Authorization rate", "authorization_rate", nil),
			kpi("kpi-issuer-discretion", "Issuer-discretion decline rate", "issuer_discretion_decline_rate", nil),
			kpi("kpi-chargeback-ratio", "Visa chargeback ratio (VAMP)", "vamp_ratio", nil),
			kpi("kpi-refund-rate", "Refund rate", "refund_rate", nil))
	}
	if p.Subscriptions {
		charts = append(charts,
			chart("rebills-by-outcome", "Renewals by outcome", "bar", series([]string{"rebills"}, "outcome")),
			chart("dunning-recovery", "Dunning recovery rate", "line", series([]string{"dunning_recovery_rate"})),
			chart("at-risk-recovery", "At-risk MRR recovered, by the reason it entered with", "line", series([]string{"at_risk_recovery_rate"}, "risk_reason")),
			fixed("first-try-rebill", "First-try rebill approval by month", "line", monthly([]string{"first_try_rebill_approval_rate"})),
		)
	}
	if p.CardPayments {
		rates := []string{"attempts", "authorization_rate", "issuer_discretion_decline_rate"}
		by := func(id, title, dim string) Widget {
			return chart(id, title, "table", metrics.Query{Measures: rates, By: []string{dim},
				Order: []metrics.OrderTerm{{Measure: "attempts", Dir: "desc"}}, Limit: intp(10)})
		}
		charts = append(charts,
			chart("vamp-ratio", "Visa VAMP ratio against its levels", "line", metrics.Query{Measures: []string{"vamp_ratio"}, By: []string{"time"}, Grain: "month"}),
			chart("ecm-ratio", "Mastercard ECM ratio against its levels", "line", metrics.Query{Measures: []string{"ecm_ratio"}, By: []string{"time"}, Grain: "month"}),
			chart("chargeback-rate", "Chargeback rate", "line", series([]string{"chargeback_rate"})),
			chart("refund-rate", "Refund rate", "line", series([]string{"refund_rate"})),
			Widget{ID: "dispute-programs", Title: "Dispute programs by PSP and network", Viz: Programs},
			chart("attempts-by-psp", "Attempts by PSP and outcome", "table", metrics.Query{Measures: []string{"attempts"}, By: []string{"psp", "outcome"}}),
			chart("authorization-rates", "Authorization and issuer-discretion decline rate", "line", series([]string{"authorization_rate", "issuer_discretion_decline_rate"})),
			chart("declines-by-cause", "Declines by cause", "bar", metrics.Query{Measures: []string{"attempts"}, By: []string{"time", "decline_cause"}, Grain: "auto",
				Filters: map[string][]string{"outcome": {"declined"}}}),
			by("authorization-by-psp", "Authorization by PSP", "psp"),
			by("authorization-by-brand", "Authorization by card brand", "card_brand"),
			by("authorization-by-bin", "Authorization by BIN", "card_bin"),
			by("authorization-by-token", "Authorization by token type", "token_type"),
			chart("disputes-by-reason", "Disputes by reason", "bar", series([]string{"disputes"}, "dispute_reason")),
			chart("dispute-win-rate", "Dispute win rate", "line", series([]string{"dispute_win_rate"})),
			chart("disputes-by-charge", "Disputes on initial charges and renewals", "bar", series([]string{"disputes"}, "kind")),
			chart("fraud-reports", "Fraud reports by what was done", "bar", series([]string{"fraud_reports"}, "outcome")),
		)
	}
	l.section("payment-health", "Payment health", tiles, charts...)

	if p.Checkouts {
		top := func(id, title, by string) Widget {
			return chart(id, title, "table", metrics.Query{Measures: []string{"sales", "cash"}, By: []string{by},
				Order: []metrics.OrderTerm{{Measure: "sales", Dir: "desc"}}, Limit: intp(10)})
		}
		l.section("checkouts", "Checkout and customers", []Widget{kpi("kpi-checkout-conversion", "Checkout conversion", "checkout_conversion_rate", nil)},
			chart("checkout-funnel", "Checkout funnel", Funnel, metrics.Query{Measures: []string{"checkouts"}, By: []string{"step"}}),
			chart("customers-by-type", "Customers by type", "bar", series([]string{"sales_customers"}, "customer_type")),
			chart("repeat-purchase-rate", "Repeat purchase rate", "line", series([]string{"repeat_purchase_rate"})),
			top("sales-by-country", "Sales and cash by country", "country"),
			top("sales-by-source", "Sales and cash by source", "attribution_source"),
		)
	}

	tiles, charts = nil, nil
	if p.Usage {
		tiles = append(tiles,
			kpi("kpi-usage-charged", "Usage charged", "usage_charged", map[string][]string{"charge": {"charged"}}),
			kpi("kpi-active-customers", "Active customers", "active_customers", nil))
	}
	if p.Credits {
		tiles = append(tiles, kpi("kpi-outstanding-credit", "Outstanding credit", "balance", map[string][]string{"account": {"customer_units"}}))
	}
	switch {
	case p.Usage && p.Credits:
		charts = append(charts, chart("usage-vs-credits", "Usage against credits sold", "line", series([]string{"usage_charged", "credits_sold"})))
	case p.Usage:
		charts = append(charts, chart("usage-by-charge", "Usage charged and forgiven", "bar", series([]string{"usage_charged"}, "charge")))
	case p.Credits:
		charts = append(charts, chart("credits-sold", "Credits sold", "line", series([]string{"credits_sold"})))
	}
	if p.Usage {
		charts = append(charts,
			chart("active-customers", "Active customers", "line", series([]string{"active_customers"})),
			chart("top-customers", "Top customers by usage", "table", metrics.Query{Measures: []string{"usage_charged"}, By: []string{"customer"},
				Filters: map[string][]string{"charge": {"charged"}},
				Order:   []metrics.OrderTerm{{Measure: "usage_charged", Dir: "desc"}}, Limit: intp(10)}),
		)
	}
	if p.Credits {
		charts = append(charts,
			chart("outstanding-credit", "Outstanding credit, in money and in units", "line", metrics.Query{Measures: []string{"balance"}, By: []string{"time", "account"}, Grain: "auto",
				Filters: map[string][]string{"account": {"deferred_revenue_credit", "customer_units"}}}),
			fixed("breakage", "Breakage by month: credit lapsed and revoked", "bar", metrics.Query{Measures: []string{"recognized_revenue"}, By: []string{"time", "transfer_type"},
				Grain: "month", Range: &metrics.QueryRange{Last: "12m"}, Filters: map[string][]string{"account": {"breakage_revenue"}}}),
			chart("depletion-risk", "Customers at depletion risk", "line", series([]string{"customers_at_depletion_risk"})),
		)
	}
	l.section("credits-usage", "Credits and usage", tiles, charts...)
	return l.widgets
}

// AtRiskReasons are the reasons the overview counts MRR at risk: dunning and
// a card expiring before its renewal. Unverified is unconfirmed, not risk.
var AtRiskReasons = []string{"past_due", "needs_payment_method", "delinquent", "card_expiring"}

// ExpectedRenewals is the forecast tile: the renewals expected in the next
// 30 days and the figures that reach them from MRR, each computed by the
// one query; the rates it assumes ride in the figure's tooltip.
func ExpectedRenewals() Widget {
	return Widget{ID: "kpi-expected-renewals", Title: "Expected renewal revenue, next 30 days", Viz: Forecast, FixedRange: true, Grid: Grid{W: 2 * tileW},
		Query: metrics.Query{Measures: []string{"expected_renewal_revenue", "mrr", "cmrr", "renewals_due", "expected_cancel_rate", "expected_rebill_rate"},
			Range: &metrics.QueryRange{Next: "30d"}}}
}

// Members is the members tile: everyone holding access now, then how many
// are in each state; the states sum to it.
func Members() Widget {
	return Widget{ID: "kpi-members", Title: "Premium members now", Viz: Breakdown, FixedRange: true, Grid: Grid{W: 2 * tileW},
		Query: metrics.Query{Measures: []string{"members"}, By: []string{"member_state"}, Range: today()}}
}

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

// today is a fixed range ending now: a snapshot of today reads the instant.
func today() *metrics.QueryRange { return &metrics.QueryRange{Last: "1d"} }

func intp(v int) *int { return &v }
