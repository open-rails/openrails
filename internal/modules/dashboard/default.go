package dashboard

import (
	"maps"
	"slices"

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
// layout. A subscription business's leads with the tiles its owner reads
// first, each over the page's range and against the period before it: the
// renewals it expects over as long again ahead, MRR, who holds access, who
// joined and came back, churn by its two causes, and what is at risk.
// Unconfirmed MRR is a widget to add, not a default: it reads stale or
// imported records, not the business. Then sections, each its tiles then its
// charts: Members (who holds access, in which state, today and each day of
// the range, and who joined or came back each day), Revenue (a subscription
// business's churn and contraction already scheduled; any other's revenue and
// cash), Retention, Plans (more than one recurring plan), Payment health and
// what else the profile shows it sells. Sections without data are left out;
// an empty merchant gets the tiles of a subscription business and no charts.
// A widget follows the range the viewer picks (its saved range, the last 30
// days, is the default) at a grain that fits it, but those that say now or a
// window of their own. basis picks which view of revenue leads a business
// without subscriptions' Revenue charts: recognised revenue (accrual) or cash
// collected; the section shows both.
func DefaultWidgets(p Profile, basis billing.AccountingBasis, products ...billing.MetricsPageProduct) []Widget {
	empty := Empty(p)
	revenue := []string{"recognized_revenue", "cash"}
	if basis == billing.AccountingCash {
		revenue = []string{"cash", "recognized_revenue"}
	}
	subscriptions, cards := p.Subscriptions || empty, p.CardPayments || empty
	var l layout

	if subscriptions {
		top := []Widget{
			ExpectedRenewals(),
			kpi("kpi-mrr", "MRR", "mrr", nil),
		}
		if mp := memberProducts(products); len(mp) == 0 {
			top = append(top, kpi("kpi-members", "Members", "members", nil))
		} else {
			for _, prod := range mp {
				top = append(top, kpi("kpi-members:"+prod.ID, "Members · "+prod.Name, "members", map[string][]string{"product_group": {prod.ID}}))
			}
		}
		top = append(top,
			kpi("kpi-new-customers", "New customers", "subscriber_movements", map[string][]string{"movement": {"new"}}),
			kpi("kpi-reactivated-customers", "Reactivated customers", "subscriber_movements", map[string][]string{"movement": {"reactivation"}}),
			charted(kpi("kpi-voluntary-churn", "Voluntary churn", "subscriber_churn_rate", map[string][]string{"churn_type": {"voluntary"}}), VoluntaryCancels),
			charted(kpi("kpi-involuntary-churn", "Involuntary churn", "subscriber_churn_rate", map[string][]string{"churn_type": {"involuntary"}}), FailedPaymentEnds),
			kpi("kpi-nrr", "Net revenue retention", "nrr", nil),
			charted(kpi("kpi-at-risk", "At-risk MRR", "mrr_at_risk", map[string][]string{"risk_reason": AtRiskReasons}), AtRiskByReason),
			kpi("kpi-members-at-risk", "Members at risk", "members", map[string][]string{"member_state": {"at_risk"}}),
		)
		l.row(top...)
		var members []Widget
		if !empty {
			members = []Widget{
				fixed("members-today", "Members by state today", "donut", metrics.Query{Measures: []string{"members"}, By: []string{"member_state"}, Range: today()}),
				chart("members-by-day", "Members by state over time", "area", series([]string{"members"}, "member_state")),
				wide(CustomersGained()),
			}
		}
		l.section("members", "Members", nil, members...)
	}

	var charts []Widget
	switch {
	case empty:
	case p.Subscriptions:
		charts = append(charts, fixed("scheduled-mrr", "Scheduled cancels and downgrades by week", "bar", metrics.Query{Measures: []string{"scheduled_mrr"},
			By: []string{"time", "movement"}, Grain: "week", Range: &metrics.QueryRange{Next: "12w"}}))
	default:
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
		charts = append(append(append(charts, wide(fixed("revenue-vs-cash", "Recognised revenue against cash by month", "line", monthly(revenue)))), accrual...), cash...)
	}
	l.section("revenue", "Revenue", nil, charts...)

	if subscriptions {
		if !empty {
			l.section("retention", "Retention", nil,
				wide(fixed("cohort-retention", "Retention by cohort", Cohort, metrics.Query{Measures: []string{"cohort_retention"},
					By: []string{"cohort", "months_since_start", "basis"}, Range: &metrics.QueryRange{Last: "12m"}})),
				fixed("revenue-retention", "Net revenue retention by month", "line", monthly([]string{"nrr"})),
			)
		}
	}

	if p.Plans {
		l.section("plans", "Plans", PlanTiles(), PlanCharts()...)
	}

	var tiles []Widget
	charts = nil
	if subscriptions {
		tiles = append(tiles, charted(kpi("kpi-first-try-rebill", "Renewals paid at the first try", "first_try_rebill_approval_rate", nil), RenewalsPaid))
	}
	if cards {
		tiles = append(tiles,
			kpi("kpi-failed-first-payments", "Failed first payments", "failed_first_payments", nil),
			kpi("kpi-customers-lost", "Customers lost at checkout", "buyers", map[string][]string{"checkout_outcome": {"lost"}}),
			kpi("kpi-checkout-loss-rate", "Checkout loss rate", "checkout_loss_rate", nil),
			kpi("kpi-card-testers", "Suspected card testers", "card_testers", nil),
			kpi("kpi-authorization-rate", "Authorization rate", "authorization_rate", nil),
			kpi("kpi-issuer-discretion", "Declines by the card's bank", "issuer_discretion_decline_rate", nil),
			kpi("kpi-chargeback-ratio", "Visa chargeback ratio (VAMP)", "vamp_ratio", nil),
			kpi("kpi-refund-rate", "Refund rate", "refund_rate", nil))
	}
	if p.Subscriptions {
		charts = append(charts,
			chart("rebills-by-outcome", "Renewals by outcome", "bar", series([]string{"rebills"}, "outcome")),
			chart("dunning-recovery", "Failed renewals recovered", "line", series([]string{"dunning_recovery_rate"})),
			chart("at-risk-recovery", "At-risk MRR recovered, by the reason it entered with", "line", series([]string{"at_risk_recovery_rate"}, "risk_reason")),
			fixed("renewals-paid", "Renewals paid by month: first try and after retries", "line", monthly(RenewalsPaid.Measures)),
		)
	}
	if p.CardPayments {
		rates := []string{"attempts", "authorization_rate", "issuer_discretion_decline_rate"}
		by := func(id, title, dim string) Widget {
			return chart(id, title, "table", metrics.Query{Measures: rates, By: []string{dim},
				Order: []metrics.OrderTerm{{Measure: "attempts", Dir: "desc"}}, Limit: intp(10)})
		}
		charts = append(charts,
			chart("failed-first-payments", "Failed first payments by cause", "bar", series([]string{"failed_first_payments"}, "decline_cause")),
			chart("checkout-outcomes", "Checkouts by outcome", "bar", series([]string{"buyers"}, "checkout_outcome")),
			chart("card-testing", "Card attempts: customers and suspected testers", "bar", series([]string{"card_trying_attempts", "card_test_attempts"})),
			chart("card-testers", "Customers trying cards and suspected testers", "line", series([]string{"card_trying_customers", "card_testers"})),
			chart("vamp-ratio", "Visa VAMP ratio against its levels", "line", metrics.Query{Measures: []string{"vamp_ratio"}, By: []string{"time"}, Grain: "month"}),
			chart("ecm-ratio", "Mastercard ECM ratio against its levels", "line", metrics.Query{Measures: []string{"ecm_ratio"}, By: []string{"time"}, Grain: "month"}),
			chart("chargeback-rate", "Chargeback rate", "line", series([]string{"chargeback_rate"})),
			chart("refund-rate", "Refund rate", "line", series([]string{"refund_rate"})),
			Widget{ID: "dispute-programs", Title: "Dispute programs by PSP and network", Viz: Programs},
			chart("attempts-by-psp", "Attempts by PSP and outcome", "table", metrics.Query{Measures: []string{"attempts"}, By: []string{"psp", "outcome"}}),
			chart("authorization-rates", "Authorization rate and declines by the card's bank", "line", series([]string{"authorization_rate", "issuer_discretion_decline_rate"})),
			by("authorization-by-psp", "Authorization by PSP", "psp"),
			by("authorization-by-brand", "Authorization by card brand", "card_brand"),
			by("authorization-by-bin", "Authorization by BIN", "card_bin"),
			by("authorization-by-token", "Authorization by token type", "token_type"),
			chart("disputes-by-reason", "Disputes by reason", "bar", series([]string{"disputes"}, "dispute_reason")),
			chart("dispute-win-rate", "Dispute win rate", "line", series([]string{"dispute_win_rate"})),
			chart("disputes-by-charge", "Disputes on initial charges and renewals", "bar", series([]string{"disputes"}, "kind")),
			chart("fraud-warnings", "Fraud warnings by what was done", "bar", series([]string{"fraud_warnings"}, "outcome")),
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
			kpi("kpi-usage-charged", "Usage charged", "usage_charged", nil),
			kpi("kpi-active-customers", "Active customers", "active_customers", nil))
	}
	if p.Credits {
		tiles = append(tiles, kpi("kpi-outstanding-credit", "Outstanding credit", "balance", map[string][]string{"account": {"customer_units"}}))
	}
	switch {
	case p.Usage && p.Credits:
		charts = append(charts, chart("usage-vs-credits", "Usage against credits sold", "line", series([]string{"usage_charged", "credits_sold"})))
	case p.Usage:
		charts = append(charts, chart("usage-by-rate-card", "Usage charged by event", "bar", series([]string{"usage_charged"}, "rate_card")))
	case p.Credits:
		charts = append(charts, chart("credits-sold", "Credits sold", "line", series([]string{"credits_sold"})))
	}
	if p.Usage {
		charts = append(charts,
			chart("active-customers", "Active customers", "line", series([]string{"active_customers"})),
			chart("top-customers", "Top customers by usage", "table", metrics.Query{Measures: []string{"usage_charged"}, By: []string{"customer"},
				Order: []metrics.OrderTerm{{Measure: "usage_charged", Dir: "desc"}}, Limit: intp(10)}),
		)
	}
	if p.Credits {
		charts = append(charts,
			chart("outstanding-credit", "Outstanding credit, in money and in units", "line", metrics.Query{Measures: []string{"balance"}, By: []string{"time", "account"}, Grain: "auto",
				Filters: map[string][]string{"account": {"deferred_revenue_credit", "customer_units"}}}),
			fixed("breakage", "Breakage from expired credit by month", "bar", metrics.Query{Measures: []string{"recognized_revenue"}, By: []string{"time"},
				Grain: "month", Range: &metrics.QueryRange{Last: "12m"}, Filters: map[string][]string{"account": {"breakage_revenue"}}}),
			chart("depletion-risk", "Customers at depletion risk", "line", series([]string{"customers_at_depletion_risk"})),
		)
	}
	l.section("credits-usage", "Credits and usage", tiles, charts...)
	return l.widgets
}

// PlanTiles are the Plans section's tiles, for a merchant with more than one
// recurring plan: what customers already paying as the range began added or
// gave up by changing plans, seats or products, without leaving; what new
// customers began with; and how long customers took to first upgrade.
func PlanTiles() []Widget {
	return []Widget{
		kpi("kpi-net-expansion", "Upgrades less downgrades", "net_expansion_mrr", nil),
		kpi("kpi-net-expansion-rate", "Growth from existing customers", "net_expansion_rate", nil),
		kpi("kpi-entry-arpa", "New customers' average MRR", "entry_arpa", nil),
		kpi("kpi-first-upgrade", "Time to first upgrade", "first_upgrade_days", nil),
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

// ExpectedRenewals is the forecast tile: the renewals expected over as long
// ahead as the page's range (30 days by default), what they are due, what
// scheduled and expected cancels and failed payments take off, and the rates
// assumed, each computed by the one query; the console compares it with the
// renewal revenue collected over the range.
func ExpectedRenewals() Widget {
	return Widget{ID: "kpi-expected-renewals", Title: "Expected renewal revenue", Viz: Forecast, Grid: Grid{W: 2 * tileW},
		Query: metrics.Query{Measures: ForecastMeasures, Range: &metrics.QueryRange{Next: "30d"}}}
}

// ForecastMeasures are the forecast tile's: the figure, then the amounts it
// is reached from and the rates it assumes.
var ForecastMeasures = []string{"expected_renewal_revenue", "renewals_due", "scheduled_renewal_loss", "expected_renewal_loss",
	"expected_cancel_rate", "expected_rebill_rate", "expected_involuntary_rate"}

// CustomersGained is the customers who joined and came back each day of the
// range: the new and reactivated tiles by day.
func CustomersGained() Widget {
	return chart("customers-gained-by-day", "New and reactivated customers by day", "bar", metrics.Query{Measures: []string{"subscriber_movements"},
		By: []string{"time", "movement"}, Grain: "day", Filters: map[string][]string{"movement": {"new", "reactivation"}}})
}

// VoluntaryCancels is what the voluntary churn tile draws each day: the
// customers' and the merchant's cancel decisions on the day they were made,
// not when access ends; a cancel a resume took back, or one no source dated,
// on none.
var VoluntaryCancels = billing.DashboardChart{Measures: []string{"cancellations"},
	Filters: map[string][]string{"cancel_type": {"user", "merchant"}, "reversed": {"false"}}, Label: "Cancellations each day"}

// FailedPaymentEnds is what the involuntary churn tile draws each day: the
// customers whose MRR went to none for a failed payment, on that day.
var FailedPaymentEnds = billing.DashboardChart{Measures: []string{"subscribers_lost"},
	Filters: map[string][]string{"churn_type": {"involuntary"}}, Label: "Ended for failed payment each day"}

// charted is w drawing chart by day in place of its figure.
func charted(w Widget, chart billing.DashboardChart) Widget {
	chart.Measures, chart.By, chart.Filters = slices.Clone(chart.Measures), slices.Clone(chart.By), maps.Clone(chart.Filters)
	w.Chart = &chart
	return w
}

// AtRiskByReason is the at-risk tile's chart: its MRR apart by why it is at
// risk (a subscription under each of its reasons).
var AtRiskByReason = billing.DashboardChart{Measures: []string{"mrr_at_risk"}, By: []string{"risk_reason"},
	Filters: map[string][]string{"risk_reason": AtRiskReasons}, Label: "At-risk MRR by reason"}

// RenewalsPaid is the first-try tile's chart: the renewals paid on their first
// attempt beside those paid by the end of their retries.
var RenewalsPaid = billing.DashboardChart{Measures: []string{"first_try_rebill_approval_rate", "rebill_rate"},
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

// today is a fixed range ending now: a snapshot of today reads the instant.
func today() *metrics.QueryRange { return &metrics.QueryRange{Last: "1d"} }

func intp(v int) *int { return &v }
