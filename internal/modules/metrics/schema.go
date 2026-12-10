package metrics

import (
	"slices"

	"github.com/open-rails/openrails/billing"
)

// SchemaDoc is the GET /v1/metrics/schema payload: the registry as
// the LLM-legible context document. One source of truth — the same registry
// drives enforcement, so this cannot drift.
type SchemaDoc = billing.MetricsSchema

// SchemaMeasure is one requestable measure.
type SchemaMeasure = billing.MetricsMeasure

// SchemaDimension is one group-by/filter axis.
type SchemaDimension = billing.MetricsDimension

// SchemaExample pairs a natural-language intent with the query JSON that
// answers it.
type SchemaExample = billing.MetricsExample

// SchemaLimits are the engine clamps.
type SchemaLimits = billing.MetricsLimits

func intp(v int) *int { return &v }

// Schema builds the full registry dump (including operator-only GroupOps
// measures).
func Schema() SchemaDoc {
	return SchemaFor(true)
}

// SchemaFor builds the registry dump. When includeOps is false, operator-only
// (GroupOps) measures, examples referencing them, and dimensions referenced
// exclusively by GroupOps measures are omitted.
func SchemaFor(includeOps bool) SchemaDoc {
	doc := SchemaDoc{
		Grains:   Grains,
		Deferred: Deferred,
		Caveats:  Caveats,
		Limits:   SchemaLimits{MaxBuckets: MaxBuckets, MaxLimit: MaxLimit},
		QueryShape: `POST body: {"measures":[...], "by":[dims incl "time"], "grain":"auto|hour|day|week|month|quarter|year", ` +
			`"range":{"from":"YYYY-MM-DD","to":"YYYY-MM-DD"} or {"last":"7d"} / {"last":"P7D"}, "filters":{dim:[values]}, ` +
			`"order":[{"measure"|"dimension":name,"dir":"asc|desc"}], "limit":N, "compare":"previous_period|previous_year"}. ` +
			`Dates are inclusive days in the merchant's accounting timezone (RFC3339 accepted, [from,to)); "last" is a relative trailing window ending today ` +
			`(Nh|Nd|Nw|Nm|Ny or ISO 8601 such as "PT24H", "PT15M", "P7D", "P1W", "P1M", "P1Y", e.g. "24h"/"PT24H" = the 24 hours ending now, "7d"/"P7D" = past 7 days incl. today — prefer it for recurring/saved queries so they stay current). ` +
			`grain "auto" is day up to 45 days, week up to 26 weeks, then month. ` +
			`A funnel measure (attempts, rebills, checkouts, payments) splits by its outcome or kind dimension; its rates are ratio measures over it. ` +
			`Unknown keys/names are 400s with corrective errors. ` +
			`Response: {columns, rows, grain, range, compare_rows?, truncated}; time series zero-fill every bucket; truncated says rows past the limit were cut.`,
	}
	usedByIncluded := map[string]bool{}
	usedByOps := map[string]bool{}
	for i := range Measures {
		m := &Measures[i]
		if m.Internal {
			continue
		}
		if m.Group == GroupOps {
			for _, d := range m.Dims {
				usedByOps[d] = true
			}
			if !includeOps {
				continue
			}
		}
		for _, d := range m.Dims {
			usedByIncluded[d] = true
		}
		thresholds := m.Thresholds
		if thresholds == nil {
			thresholds = []billing.MetricsThreshold{}
		}
		var dimValues map[string][]string
		for _, d := range m.Dims {
			if v := m.valuesOf(d); v != nil && !slices.Equal(v, dimensionByName[d].Values) {
				if dimValues == nil {
					dimValues = map[string][]string{}
				}
				dimValues[d] = v
			}
		}
		doc.Measures = append(doc.Measures, SchemaMeasure{
			Name: m.Name, Class: m.Class, Unit: m.Unit,
			Group: m.Group, Direction: m.Direction, Thresholds: thresholds,
			Description: m.Description, Formula: m.Formula,
			Dims: m.Dims, DimValues: dimValues, Money: m.Money, UTCDays: m.utcDays(), Program: m.Program, Per: m.Per, PerProduct: m.PerProduct,
		})
	}
	for i := range Dimensions {
		d := &Dimensions[i]
		if !includeOps && usedByOps[d.Name] && !usedByIncluded[d.Name] {
			continue
		}
		doc.Dimensions = append(doc.Dimensions, SchemaDimension{Name: d.Name, Description: d.Description, Values: d.Values})
	}
	examples := []SchemaExample{
		{
			Intent: "count of users who canceled per day, for the past 7 days",
			Query: Query{
				Measures: []string{"cancellations"},
				By:       []string{"time"},
				Grain:    "day",
				Range:    &QueryRange{Last: "7d"},
			},
		},
		{
			Intent: "KPI row: MRR, cash collected and churn this month vs the same month last year",
			Query: Query{
				Measures: []string{"mrr", "cash", "subscriber_churn_rate"},
				Range:    &QueryRange{From: "2026-06-01", To: "2026-06-30"},
				Compare:  "previous_year",
			},
		},
		{
			Intent: "cash by kind over the last quarter: payments, refunds and chargebacks (signed), at a grain that fits",
			Query: Query{
				Measures: []string{"cash"},
				By:       []string{"time", "cash_kind"},
				Grain:    "auto",
				Range:    &QueryRange{Last: "90d"},
			},
		},
		{
			Intent: "revenue on both bases by month: recognised revenue (accrual) against cash collected, each by the revenue account it funds",
			Query: Query{
				Measures: []string{"recognized_revenue", "cash"},
				By:       []string{"time", "account"},
				Grain:    "month",
				Range:    &QueryRange{Last: "12m"},
			},
		},
		{
			Intent: "deferred revenue and prepaid credit liability as each month ends",
			Query: Query{
				Measures: []string{"balance"},
				By:       []string{"time", "account"},
				Grain:    "month",
				Range:    &QueryRange{Last: "6m"},
				Filters:  map[string][]string{"account": {"deferred_revenue", "deferred_revenue_credit"}},
			},
		},
		{
			Intent: "payment health per PSP: authorization, issuer-discretion decline, refund and chargeback rates",
			Query: Query{
				Measures: []string{"authorization_rate", "issuer_discretion_decline_rate", "refund_rate", "chargeback_rate"},
				By:       []string{"psp"},
				Range:    &QueryRange{From: "2026-06-01", To: "2026-06-30"},
			},
		},
		{
			Intent: "refund and chargeback rates by week",
			Query: Query{
				Measures: []string{"refund_rate", "chargeback_rate"},
				By:       []string{"time"},
				Grain:    "week",
				Range:    &QueryRange{Last: "12w"},
			},
		},
		{
			Intent: "top 10 customers by usage charged",
			Query: Query{
				Measures: []string{"usage_charged"},
				By:       []string{"customer"},
				Range:    &QueryRange{From: "2026-06-01", To: "2026-06-30"},
				Order:    []OrderTerm{{Measure: "usage_charged", Dir: "desc"}},
				Limit:    intp(10),
			},
		},
		{
			Intent: "one customer's usage this month by rate card",
			Query: Query{
				Measures: []string{"usage_charged"},
				By:       []string{"event_type"},
				Range:    &QueryRange{From: "2026-06-01", To: "2026-06-30"},
				Filters:  map[string][]string{"customer": {"0b9f6d3e-5c7a-4c1e-9f2a-6d8e1b2c3d4e"}},
			},
		},
		{
			Intent: "incidents that need a person now, by group",
			Query: Query{
				Measures: []string{"open_incidents"},
				By:       []string{"incident_group"},
				Range:    &QueryRange{Last: "1d"},
				Filters:  map[string][]string{"needs_person": {"true"}},
			},
		},
		{
			Intent: "new-card declines per day and PSP, by decline reason",
			Query: Query{
				Measures: []string{"attempts"},
				By:       []string{"time", "psp", "reason"},
				Grain:    "day",
				Range:    &QueryRange{From: "2026-06-26", To: "2026-07-03"},
				Filters:  map[string][]string{"kind": {"verify", "initial"}, "card_entry": {"new"}, "outcome": {"declined"}},
			},
		},
		{
			Intent: "renewals by outcome per month: first-try, recovered, lost and still in dunning",
			Query: Query{
				Measures: []string{"rebills"},
				By:       []string{"time", "outcome"},
				Grain:    "month",
				Range:    &QueryRange{Last: "6m"},
			},
		},
		{
			Intent: "rebill rate and dunning recovery by owner and PSP",
			Query: Query{
				Measures: []string{"rebill_rate", "dunning_recovery_rate"},
				By:       []string{"owner", "psp"},
				Range:    &QueryRange{From: "2026-06-01", To: "2026-06-30"},
			},
		},
		{
			Intent: "rebill rate and first-try approval by rebill number (1st, 2nd, 3rd, 4th, 5+ renewal)",
			Query: Query{
				Measures: []string{"rebills", "rebill_rate", "first_try_rebill_approval_rate"},
				By:       []string{"rebill_number"},
				Range:    &QueryRange{Last: "6m"},
			},
		},
		{
			Intent: "dunning recovery curve: cycles collected after a failed first rebill, by attempt",
			Query: Query{
				Measures: []string{"rebills"},
				By:       []string{"owner", "recovery_attempt"},
				Range:    &QueryRange{From: "2026-05-01", To: "2026-06-30"},
				Filters:  map[string][]string{"outcome": {"recovered"}},
			},
		},
		{
			Intent: "dunning recovery ROI: subscriptions saved and revenue recovered by recovery channel",
			Query: Query{
				Measures: []string{"recovered_subscriptions", "recovered_revenue"},
				By:       []string{"recovered_by"},
				Range:    &QueryRange{Last: "30d"},
			},
		},
		{
			Intent: "missed rebills by why they were missed",
			Query: Query{
				Measures: []string{"rebills"},
				By:       []string{"miss_reason", "psp"},
				Range:    &QueryRange{Last: "30d"},
				Filters:  map[string][]string{"first_outcome": {"missed"}},
			},
		},
		{
			Intent: "MRR movements per month: new, expansion, contraction, churn and reactivation; the total is net new MRR",
			Query: Query{
				Measures: []string{"mrr_movements"},
				By:       []string{"time", "movement"},
				Grain:    "month",
				Range:    &QueryRange{Last: "12m"},
			},
		},
		{
			Intent: "subscriber churn and net revenue retention by month",
			Query: Query{
				Measures: []string{"subscriber_churn_rate", "nrr", "grr"},
				By:       []string{"time"},
				Grain:    "month",
				Range:    &QueryRange{Last: "12m"},
			},
		},
		{
			Intent: "cohort retention: each month's new subscribers over the months since",
			Query: Query{
				Measures: []string{"cohort_retention"},
				By:       []string{"cohort", "months_since_start"},
				Range:    &QueryRange{Last: "12m"},
			},
		},
		{
			Intent: "MRR at risk now, by why",
			Query: Query{
				Measures: []string{"mrr_at_risk"},
				By:       []string{"risk_reason"},
				Range:    &QueryRange{Last: "1d"},
			},
		},
	}
	for _, ex := range examples {
		if !includeOps && exampleReadsOps(ex) {
			continue
		}
		doc.Examples = append(doc.Examples, ex)
	}
	return doc
}

func exampleReadsOps(ex SchemaExample) bool {
	for _, name := range ex.Query.Measures {
		if m := measureByName[name]; m != nil && m.Group == GroupOps {
			return true
		}
	}
	return false
}
