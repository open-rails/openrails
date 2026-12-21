package metrics

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// readsOnlyCohorts reports whether the query reads only FamCohort measures
// (cohort_retention, cohort_ltv).
func readsOnlyCohorts(measures []*Measure) bool {
	if len(measures) == 0 {
		return false
	}
	for _, m := range measures {
		for _, leaf := range m.components() {
			if leaf.Family != FamCohort {
				return false
			}
		}
	}
	return true
}

// alignCohortPlan snaps a cohort query's From bound to the 1st of its opening
// calendar month in plan.zone() so relative windows like Last:"12m" include the
// complete opening cohort instead of silently truncating earlier days of that month.
func alignCohortPlan(plan *Plan) *Plan {
	if plan == nil || !readsOnlyCohorts(plan.Measures) || plan.From.IsZero() {
		return plan
	}
	start := calendarutil.BucketStart(plan.From, "month", plan.zone()).UTC()
	if start.Equal(plan.From) {
		return plan
	}
	aligned := *plan
	aligned.From = start
	return &aligned
}

// compileCohortLTV computes cumulative settled net cash collected per cohort
// customer by cohort month and months since start, in the merchant's
// accounting timezone. Cohorts match cohort_retention (each customer's first
// MRR month in the range).
func compileCohortLTV(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	b := &binder{}
	zone := b.arg(plan.zone().String())
	cohortFrom := calendarutil.BucketStart(plan.From, "month", plan.zone()).UTC()
	merchant, from, to, asOf := b.arg(merchantID), b.arg(cohortFrom), b.arg(plan.To), b.arg(plan.AsOf)

	source, sc, with := "mrr_mv", productScope{}, ""
	groupA, groupP := "1, 2", "1, 2, 3"
	payJoin, payProduct := "", ""
	if byProducts(plan) {
		sc = bindProducts(plan, b)
		source = "lm"
		with = "lm AS MATERIALIZED (\n" + lineMovements(sc, merchant, to, asOf) + "\n), "
		payJoin = "\n\t" + paymentPriceJoin
		if sc.by != "" {
			groupA, groupP = "1, 2, 3", "1, 2, 3, 4"
			payProduct = " AND pr.product_id IS NOT NULL AND " + sc.key("pr") + " = ac.product"
		} else {
			payProduct = " AND pr.product_id IS NOT NULL" + sc.in("pr")
		}
	}

	var curFilter string
	if f := plan.Filters["currency"]; f != nil {
		curFilter = " AND m.currency = ANY(" + b.arg(f) + ")"
	}

	var filters []string
	for _, d := range sortedFilterDims(plan.Filters) {
		if d == "product_id" || d == "product_group" {
			continue
		}
		col, ok := map[string]string{
			"currency":           "g.currency",
			"cohort":             "g.cohort_label",
			"months_since_start": "g.n::text",
		}[d]
		if !ok {
			return stmt{}, fmt.Errorf("metrics: cohort_ltv lacks filter dimension %s (registry bug)", d)
		}
		filters = append(filters, fmt.Sprintf("%s = ANY(%s)", col, b.arg(plan.Filters[d])))
	}

	var sel []string
	for _, d := range plan.Dims {
		col, ok := map[string]string{
			"currency":           "g.currency",
			"cohort":             "g.cohort_label",
			"months_since_start": "g.n::text",
			"product_id":         "g.product",
			"product_group":      "g.product",
		}[d]
		if !ok {
			return stmt{}, fmt.Errorf("metrics: cohort_ltv lacks dimension %s (registry bug)", d)
		}
		sel = append(sel, col+" AS dim_"+d)
	}
	for _, m := range leaves {
		switch m.Name {
		case "cohort_cash":
			sel = append(sel, "g.cum_cash AS m_cohort_cash")
		case "cohort_size":
			sel = append(sel, "g.sub_size AS m_cohort_size")
		case "cohort_members":
			sel = append(sel, "g.sub_size AS m_cohort_members")
		default:
			return stmt{}, fmt.Errorf("metrics: cohort_ltv has no leaf %s (registry bug)", m.Name)
		}
	}

	part := "g.currency" + sc.unit("g") + ", g.cohort"
	sql := `WITH ` + with + `a_cust AS MATERIALIZED (
	SELECT DISTINCT m.customer_id, m.currency` + sc.unit("m") + `, date_trunc('month', m.cohort_at, ` + zone + `) AS cohort
	FROM ` + source + ` m
	WHERE m.merchant_id = ` + merchant + ` AND m.cohort_at >= ` + from + ` AND m.cohort_at < ` + to + ` AND m.occurred_at <= ` + asOf + curFilter + `
), a AS (
	SELECT ac.currency` + sc.unit("ac") + `, ac.cohort, count(*)::bigint AS members
	FROM a_cust ac
	GROUP BY ` + groupA + `
), p_monthly AS (
	SELECT ac.currency` + sc.unit("ac") + `, ac.cohort,
	       GREATEST(date_trunc('month', p.occurred_at, ` + zone + `), ac.cohort) AS month,
	       COALESCE(SUM(p.amount), 0)::bigint AS cash
	FROM a_cust ac
	JOIN billing.payments p
	  ON p.merchant_id = ` + merchant + ` AND p.customer_id = ac.customer_id AND p.currency = ac.currency` + payJoin + `
	WHERE p.deleted_at IS NULL AND ` + settledRow + `
	  AND NOT ` + moneyutil.ExcludedTestPSP("p.merchant_id", "p.psp_id") + `
	  AND p.occurred_at >= ac.cohort AND p.occurred_at < ` + to + ` AND p.occurred_at <= ` + asOf + payProduct + `
	GROUP BY ` + groupP + `
), g0 AS (
	SELECT k.currency` + sc.unit("k") + `, k.cohort, to_char(k.cohort AT TIME ZONE ` + zone + `, 'YYYY-MM') AS cohort_label, mm.n,
	       ((k.cohort AT TIME ZONE ` + zone + `) + make_interval(months => mm.n)) AT TIME ZONE ` + zone + ` AS month
	FROM a k
	CROSS JOIN LATERAL generate_series(0, LEAST(1200, GREATEST(0,
	       ((EXTRACT(YEAR FROM (` + to + `::timestamptz AT TIME ZONE ` + zone + `))::int - EXTRACT(YEAR FROM (k.cohort AT TIME ZONE ` + zone + `))::int) * 12
	        + (EXTRACT(MONTH FROM (` + to + `::timestamptz AT TIME ZONE ` + zone + `))::int - EXTRACT(MONTH FROM (k.cohort AT TIME ZONE ` + zone + `))::int) + 1)))) mm(n)
	WHERE ((k.cohort AT TIME ZONE ` + zone + `) + make_interval(months => mm.n)) AT TIME ZONE ` + zone + ` < ` + to + `
), g AS (
	SELECT g.currency` + sc.unit("g") + `, g.cohort, g.cohort_label, g.n, g.month,
	       SUM(COALESCE(p.cash, 0)) OVER (PARTITION BY ` + part + ` ORDER BY g.n ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)::bigint AS cum_cash,
	       COALESCE(a.members, 0)::bigint AS sub_size
	FROM g0 g
	LEFT JOIN p_monthly p ON p.currency = g.currency AND p.cohort = g.cohort` + sc.same("p", "g") + ` AND p.month = g.month
	LEFT JOIN a ON a.currency = g.currency AND a.cohort = g.cohort` + sc.same("a", "g") + `
)
SELECT ` + strings.Join(sel, ",\n       ") + `
FROM g`
	if len(filters) > 0 {
		sql += "\nWHERE " + strings.Join(filters, " AND ")
	}
	return stmt{family: FamCohort, sql: sql, args: b.args, leaves: leaves}, nil
}

func isCohortLTVLeaves(leaves []*Measure) bool {
	return slices.ContainsFunc(leaves, func(m *Measure) bool { return m.Name == "cohort_cash" })
}

func isCohortLTVMeasure(m *Measure) bool {
	return slices.ContainsFunc(m.components(), func(leaf *Measure) bool { return leaf.Name == "cohort_cash" })
}

// parseCohortStart parses a YYYY-MM cohort label into the opening instant of
// that calendar month in zone.
func parseCohortStart(label string, zone *time.Location) (time.Time, bool) {
	if len(label) != 7 || label[4] != '-' {
		return time.Time{}, false
	}
	year, err := strconv.Atoi(label[:4])
	if err != nil {
		return time.Time{}, false
	}
	month, err := strconv.Atoi(label[5:7])
	if err != nil || month < 1 || month > 12 {
		return time.Time{}, false
	}
	return calendarutil.DayStart(year, time.Month(month), 1, zone), true
}
