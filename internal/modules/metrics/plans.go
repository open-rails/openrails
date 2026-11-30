package metrics

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The plan measures read how existing customers move between prices and
// products: the opening base's expansion and contraction. Each read is the
// facts by their instant, bounded by the range and the as-of instant.

// compileExpansion is each period's opening base's expansion and
// contraction: the movements of the customers with MRR at its start (a
// movement is the base's unless its customer gained MRR from none earlier in
// the period, as compileMRRBase reads it) of kind expansion or contraction.
// New customers, reactivations, churn and openings are none of it. By
// product it is those movements' lines, each product's part, so the
// products sum to the whole.
func compileExpansion(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	b := &binder{}
	m := b.arg(merchantID)
	spec := families[FamExpansion]
	bucket, partition, start := "NULL::timestamptz", "m.customer_id, m.currency", plan.From
	if plan.HasTime {
		bucket = bucketExpr(spec, b.arg(plan.Grain), b.arg(plan.zone().String()))
		partition, start = partition+", "+bucket, plan.Buckets[0]
	}
	from, lo, to, asOf := b.arg(plan.From), b.arg(start), b.arg(plan.To), b.arg(plan.AsOf)
	bounds := func(a string) string {
		return a + ".merchant_id = " + m + " AND " + a + ".occurred_at >= " + lo + " AND " + a + ".occurred_at < " + to + " AND " + a + ".occurred_at <= " + asOf
	}
	currency := ""
	if f := plan.Filters["currency"]; f != nil {
		currency = " AND m.currency = ANY(" + b.arg(f) + ")"
	}
	sql := `WITH mv AS MATERIALIZED (
  SELECT m.id, m.currency, m.kind, m.delta, m.occurred_at >= ` + from + ` AS inr, ` + bucket + ` AS b,
         bool_or(m.logo_delta = 1) OVER (PARTITION BY ` + partition + ` ORDER BY m.occurred_at, m.id
           ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS fresh
  FROM billing.mrr_movements m
  WHERE ` + bounds("m") + currency + `
)`
	x := `
  SELECT mv.b, mv.currency, mv.kind, mv.delta FROM mv`
	if slices.Contains(plan.Dims, "product_id") || plan.Filters["product_id"] != nil {
		sql += `, ln AS MATERIALIZED (
  SELECT l.movement_id, l.product_id, l.delta FROM billing.mrr_movement_lines l
  WHERE ` + bounds("l") + ` AND l.movement_id IS NOT NULL
)`
		x = `
  SELECT mv.b, mv.currency, mv.kind, ln.delta, 'prod_' || ln.product_id::text AS product_id
  FROM mv JOIN ln ON ln.movement_id = mv.id`
	}
	sql += `, x AS (` + x + `
  WHERE mv.inr AND NOT mv.fresh AND mv.kind IN ('expansion', 'contraction')
)`
	sel, group, where := []string{}, []string{}, []string{}
	if plan.HasTime {
		sel, group = append(sel, "x.b AS bucket"), append(group, "x.b")
	}
	for _, d := range plan.Dims {
		expr, ok := spec.DimExprs[d]
		if !ok {
			return stmt{}, fmt.Errorf("metrics: %s lacks dimension %s (registry bug)", FamExpansion, d)
		}
		sel, group = append(sel, expr+" AS dim_"+d), append(group, expr)
	}
	for _, d := range sortedFilterDims(plan.Filters) {
		if d == "currency" {
			continue
		}
		expr, ok := spec.DimExprs[d]
		if !ok {
			return stmt{}, fmt.Errorf("metrics: %s lacks filter dimension %s (registry bug)", FamExpansion, d)
		}
		where = append(where, expr+" = ANY("+b.arg(plan.Filters[d])+")")
	}
	for _, l := range leaves {
		sel = append(sel, l.Expr+" AS m_"+l.Name)
	}
	sql += "\nSELECT " + strings.Join(sel, ", ") + "\nFROM x"
	if len(where) > 0 {
		sql += "\nWHERE " + strings.Join(where, " AND ")
	}
	if len(group) > 0 {
		sql += "\nGROUP BY " + strings.Join(group, ", ")
	}
	return stmt{family: FamExpansion, sql: sql, args: b.args, leaves: leaves, hasTime: plan.HasTime}, nil
}

// planLines is the CTEs every plan read starts from: each line to the range's
// end (by the as-of instant) with its plan (its price's product and price
// keys, product:price: a price's revisions are one plan), the plan its
// subscription held before it, its next line's instant, its subscription's
// first instant and whether no source recorded that start, the edge it
// follows (k, width_bucket of edges e) and its step: leave (MRR to none),
// enter (from none) or change (to another plan in place). At one instant a
// subscription's line adding MRR is its last.
func planLines(m, e, to, asOf string) string {
	return `WITH ln AS MATERIALIZED (
  SELECT l.id, l.subscription_id, l.movement_id, l.price_id, l.occurred_at, l.mrr_before, l.mrr_before + l.delta AS mrr_after, l.cause
  FROM billing.mrr_movement_lines l
  WHERE l.merchant_id = ` + m + ` AND l.occurred_at < ` + to + ` AND l.occurred_at <= ` + asOf + `
), pl AS MATERIALIZED (
  SELECT p.id, split_part(p.public_id, ':', 1) || ':' || split_part(p.public_id, ':', 2) AS plan
  FROM billing.prices p WHERE p.merchant_id = ` + m + `
), sl AS MATERIALIZED (
  SELECT ln.*, pl.plan, width_bucket(ln.occurred_at, ` + e + `::timestamptz[]) AS k,
         lag(pl.plan) OVER w AS prev_plan, lead(ln.occurred_at) OVER w AS until,
         min(ln.occurred_at) OVER (PARTITION BY ln.subscription_id) AS born,
         bool_or(ln.cause = 'opening') OVER (PARTITION BY ln.subscription_id) AS unknown_start,
         CASE WHEN ln.mrr_after = 0 THEN 'leave' WHEN ln.mrr_before = 0 THEN 'enter'
              WHEN pl.plan IS DISTINCT FROM lag(pl.plan) OVER w THEN 'change' END AS step
  FROM ln JOIN pl ON pl.id = ln.price_id
  WINDOW w AS (PARTITION BY ln.subscription_id ORDER BY ln.occurred_at, ln.mrr_after > 0, ln.id)
)`
}

// compilePlanMoves is each period's plan moves and the subscriptions they
// are of. A move is a subscription's change of plan in place, or a
// movement's one subscription leaving a plan and one entering another (an
// engine upgrade replacing it), an upgrade when MRR rose and a downgrade
// when it fell. Only the subscriptions holding a plan as the period began
// count (plan_holders), each's first step in it: a new subscription's move,
// a cancel, a move at an equal MRR (no movement) and a subscription whose
// start no source recorded are none.
func compilePlanMoves(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	b := &binder{}
	edges := []time.Time{plan.From}
	if plan.HasTime {
		edges = plan.Buckets
	}
	m, e := b.arg(merchantID), b.arg(edges)
	to, asOf, from := b.arg(plan.To), b.arg(plan.AsOf), b.arg(plan.From)
	var moveWhere, holderWhere []string
	for _, d := range sortedFilterDims(plan.Filters) {
		in := b.arg(plan.Filters[d])
		moveWhere = append(moveWhere, "x."+d+" = ANY("+in+")")
		if d == "from_plan" {
			holderWhere = append(holderWhere, "h.from_plan = ANY("+in+")")
		}
	}
	byFrom := slices.Contains(plan.Dims, "from_plan")
	mcols, hcols := []string{"x.k"}, []string{"h.k"}
	for _, d := range plan.Dims {
		if !slices.Contains([]string{"from_plan", "to_plan", "plan_move"}, d) {
			return stmt{}, fmt.Errorf("metrics: %s lacks dimension %s (registry bug)", FamPlanMoves, d)
		}
		mcols = append(mcols, "x."+d)
	}
	if byFrom {
		hcols = append(hcols, "h.from_plan")
	}
	where := func(w []string) string {
		if len(w) == 0 {
			return ""
		}
		return " WHERE " + strings.Join(w, " AND ")
	}
	moveWhere = append(moveWhere, "x.plan_move IS NOT NULL")
	at := "(" + e + "::timestamptz[])"
	sql := planLines(m, e, to, asOf) + `, st AS (
  SELECT sl.*, count(sl.step) OVER (PARTITION BY sl.subscription_id, sl.k ORDER BY sl.occurred_at, sl.mrr_after > 0, sl.id
           ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS earlier
  FROM sl WHERE sl.k >= 1 AND NOT sl.unknown_start
), mv AS (
  SELECT st.movement_id, max(st.k) AS k, max(st.occurred_at) AS at,
         count(*) FILTER (WHERE st.step = 'leave') AS leaves, count(*) FILTER (WHERE st.step = 'enter') AS enters,
         (array_agg(st.plan) FILTER (WHERE st.step = 'leave'))[1] AS from_plan,
         (array_agg(st.plan) FILTER (WHERE st.step = 'enter'))[1] AS to_plan,
         sum(st.mrr_before) FILTER (WHERE st.step = 'leave') AS before,
         sum(st.mrr_after) FILTER (WHERE st.step = 'enter') AS after,
         bool_and(st.born < ` + at + `[st.k] AND st.earlier = 0) FILTER (WHERE st.step = 'leave') AS based
  FROM st WHERE st.movement_id IS NOT NULL AND st.step IN ('leave', 'enter')
  GROUP BY st.movement_id
), x AS (
  SELECT mv.k, mv.from_plan, mv.to_plan, CASE WHEN mv.after > mv.before THEN 'upgrade' WHEN mv.after < mv.before THEN 'downgrade' END AS plan_move
  FROM mv WHERE mv.leaves = 1 AND mv.enters = 1 AND mv.based AND mv.from_plan <> mv.to_plan AND mv.at >= ` + from + `
  UNION ALL
  SELECT st.k, st.prev_plan, st.plan, CASE WHEN st.mrr_after > st.mrr_before THEN 'upgrade' ELSE 'downgrade' END
  FROM st WHERE st.step = 'change' AND st.occurred_at >= ` + from + ` AND st.born < ` + at + `[st.k] AND st.earlier = 0
), hv AS (
  SELECT sl.plan, v.k, sum(v.d) AS d
  FROM sl CROSS JOIN LATERAL (VALUES (sl.k, 1), (width_bucket(sl.until, ` + e + `::timestamptz[]), -1)) v(k, d)
  WHERE NOT sl.unknown_start AND sl.mrr_after > 0 AND (v.d = 1 OR sl.until IS NOT NULL)
  GROUP BY 1, 2
), h AS (
  SELECT ee.k, hv.plan AS from_plan, sum(hv.d) AS holders
  FROM generate_subscripts(` + e + `::timestamptz[], 1) ee(k) JOIN hv ON hv.k < ee.k
  GROUP BY 1, 2
), xm AS (
  SELECT ` + strings.Join(mcols, ", ") + `, count(*) AS moves FROM x` + where(moveWhere) + `
  GROUP BY ` + strings.Join(mcols, ", ") + `
), hh AS (
  SELECT ` + strings.Join(hcols, ", ") + `, sum(h.holders) AS holders FROM h` + where(holderWhere) + `
  GROUP BY ` + strings.Join(hcols, ", ") + `
)`
	on := "xm.k = hh.k"
	if byFrom {
		on += " AND xm.from_plan = hh.from_plan"
	}
	var sel []string
	if plan.HasTime {
		sel = append(sel, at+"[COALESCE(hh.k, xm.k)] AS bucket")
	}
	for _, d := range plan.Dims {
		expr := "xm." + d
		if d == "from_plan" {
			expr = "COALESCE(hh.from_plan, xm.from_plan)"
		}
		sel = append(sel, expr+" AS dim_"+d)
	}
	for _, l := range leaves {
		sel = append(sel, l.Expr+" AS m_"+l.Name)
	}
	sql += "\nSELECT " + strings.Join(sel, ", ") + "\nFROM hh FULL JOIN xm ON " + on
	return stmt{family: FamPlanMoves, sql: sql, args: b.args, leaves: leaves, hasTime: plan.HasTime}, nil
}
