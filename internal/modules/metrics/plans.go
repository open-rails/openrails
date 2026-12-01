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
// New customers, reactivations, churn and openings are none of it. Scoped to
// products it reads nrr's units (lineMovements): filtered, a customer's MRR on
// them; by product, a customer's holding of each, so a move between products
// is churn on one and new on the other.
func compileExpansion(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	b := &binder{}
	m := b.arg(merchantID)
	spec := families[FamExpansion]
	to, asOf := b.arg(plan.To), b.arg(plan.AsOf)
	source, unit, product := "billing.mrr_movements m", "m.customer_id", ""
	if byProducts(plan) {
		sc := bindProducts(plan, b)
		source = "(" + lineMovements(sc, m, to, asOf) + ") m"
		if sc.by != "" {
			unit, product = "m.customer_id, m.product", ", m.product"
		}
	}
	bucket, partition, start := "NULL::timestamptz", unit+", m.currency", plan.From
	if plan.HasTime {
		bucket = bucketExpr(spec, b.arg(plan.Grain), b.arg(plan.zone().String()))
		partition, start = partition+", "+bucket, plan.Buckets[0]
	}
	from, lo := b.arg(plan.From), b.arg(start)
	where := "m.merchant_id = " + m + " AND m.occurred_at >= " + lo + " AND m.occurred_at < " + to + " AND m.occurred_at <= " + asOf
	if f := plan.Filters["currency"]; f != nil {
		where += " AND m.currency = ANY(" + b.arg(f) + ")"
	}
	sql := `WITH mv AS MATERIALIZED (
  SELECT m.id, m.currency, m.kind, m.delta` + product + `, m.occurred_at >= ` + from + ` AS inr, ` + bucket + ` AS b,
         bool_or(m.logo_delta = 1) OVER (PARTITION BY ` + partition + ` ORDER BY m.occurred_at, m.id
           ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS fresh
  FROM ` + source + `
  WHERE ` + where + `
), x AS (
  SELECT mv.* FROM mv WHERE mv.inr AND NOT mv.fresh AND mv.kind IN ('expansion', 'contraction')
)`
	sel, group, filters := []string{}, []string{}, []string{}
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
		if d == "movement" {
			filters = append(filters, "x.kind = ANY("+b.arg(plan.Filters[d])+")")
		}
	}
	for _, l := range leaves {
		sel = append(sel, l.Expr+" AS m_"+l.Name)
	}
	sql += "\nSELECT " + strings.Join(sel, ", ") + "\nFROM x"
	if len(filters) > 0 {
		sql += "\nWHERE " + strings.Join(filters, " AND ")
	}
	if len(group) > 0 {
		sql += "\nGROUP BY " + strings.Join(group, ", ")
	}
	return stmt{family: FamExpansion, sql: sql, args: b.args, leaves: leaves, hasTime: plan.HasTime}, nil
}

// planPrices is each price's plan (id, plan): its product and price keys
// (product:price), a price's revisions one plan. A provider's price on the
// terms of another of its product is a variant of that one's plan, sold
// through another PSP: the plan of the merchant's own price on those terms,
// else of the first provider price on them by key. The dashboard profile's
// plan count (GetDashboardProfile) counts the same plans.
func planPrices(m string) string {
	return `SELECT p.id, split_part(r.public_id, ':', 1) || ':' || split_part(r.public_id, ':', 2) AS plan
  FROM billing.prices p
  CROSS JOIN LATERAL (
    SELECT o.public_id FROM billing.prices o
    WHERE o.merchant_id = p.merchant_id AND o.product_id = p.product_id
      AND (o.id = p.id OR p.provider_owned AND o.currency = p.currency AND o.amount = p.amount
        AND o.billing_interval_hours IS NOT DISTINCT FROM p.billing_interval_hours
        AND o.billing_interval_months IS NOT DISTINCT FROM p.billing_interval_months
        AND o.trial_unit_amount IS NOT DISTINCT FROM p.trial_unit_amount
        AND o.trial_duration_hours IS NOT DISTINCT FROM p.trial_duration_hours
        AND o.quantity IS NOT DISTINCT FROM p.quantity)
    ORDER BY o.provider_owned, o.key, o.revision LIMIT 1
  ) r
  WHERE p.merchant_id = ` + m
}

// planLines is the CTEs every plan read starts from: each line to the range's
// end (by the as-of instant) with its plan (its price's product and price
// keys, product:price: a price's revisions are one plan), the plan its
// subscription held before it, its next line's instant, its subscription's
// first instant and whether no source recorded that start, the edge it
// follows (k, width_bucket of edges e) and its step: leave (MRR to none),
// enter (from none) or change (to another plan in place). At one instant a
// subscription's line adding MRR is its last. scope keeps some products'
// lines; key selects a line's product as product.
func planLines(m, e, to, asOf, scope, key string) string {
	return `WITH ln AS MATERIALIZED (
  SELECT l.id, l.subscription_id, l.movement_id, l.price_id, l.currency, l.occurred_at, l.mrr_before, l.mrr_before + l.delta AS mrr_after, l.cause` + key + `
  FROM billing.mrr_movement_lines l
  WHERE l.merchant_id = ` + m + ` AND l.occurred_at < ` + to + ` AND l.occurred_at <= ` + asOf + scope + `
), pl AS MATERIALIZED (
  ` + planPrices(m) + `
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
	sql := planLines(m, e, to, asOf, "", "") + `, st AS (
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

// compileEntries is the customers new in each period (their first MRR, a
// new movement: an opening or a reactivation is none) and the MRR they began
// with; by plan the lines they entered with, a customer entering on two
// plans on each. Scoped to products it reads nrr's units (lineMovements): a
// customer new to a product while holding another is new on it.
func compileEntries(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	b := &binder{}
	m := b.arg(merchantID)
	spec := families[FamEntries]
	from, to, asOf := b.arg(plan.From), b.arg(plan.To), b.arg(plan.AsOf)
	source, product, sc := "billing.mrr_movements m", "", productScope{}
	if byProducts(plan) {
		sc = bindProducts(plan, b)
		source = "(" + lineMovements(sc, m, to, asOf) + ") m"
		if sc.by != "" {
			product = ", m.product"
		}
	}
	bucket := "NULL::timestamptz"
	if plan.HasTime {
		bucket = bucketExpr(spec, b.arg(plan.Grain), b.arg(plan.zone().String()))
	}
	bounds := func(a string) string {
		return a + ".merchant_id = " + m + " AND " + a + ".occurred_at >= " + from + " AND " + a + ".occurred_at < " + to + " AND " + a + ".occurred_at <= " + asOf
	}
	currency := ""
	if f := plan.Filters["currency"]; f != nil {
		currency = " AND m.currency = ANY(" + b.arg(f) + ")"
	}
	sql := `WITH mv AS MATERIALIZED (
  SELECT m.id, m.currency, m.delta` + product + `, ` + bucket + ` AS b FROM ` + source + `
  WHERE ` + bounds("m") + ` AND m.kind = 'new'` + currency + `
)`
	x := `SELECT mv.*, mv.id AS movement, mv.delta AS mrr FROM mv`
	if slices.Contains(plan.Dims, "plan") || plan.Filters["plan"] != nil {
		key, same := "", ""
		if sc.by != "" {
			key, same = sc.keyCol("l"), " AND ln.product = mv.product"
		}
		sql += `, ln AS MATERIALIZED (
  SELECT COALESCE(l.movement_id, l.id) AS attach, l.price_id, l.mrr_before + l.delta AS mrr` + key + ` FROM billing.mrr_movement_lines l
  WHERE ` + bounds("l") + ` AND l.mrr_before = 0` + sc.in("l") + `
), pl AS MATERIALIZED (
  ` + planPrices(m) + `
)`
		x = `SELECT mv.*, mv.id AS movement, ln.mrr, pl.plan
  FROM mv JOIN ln ON ln.attach = mv.id` + same + ` JOIN pl ON pl.id = ln.price_id`
	}
	sql += `, x AS (
  ` + x + `
)`
	sel, group, where := []string{}, []string{}, []string{}
	if plan.HasTime {
		sel, group = append(sel, "x.b AS bucket"), append(group, "x.b")
	}
	for _, d := range plan.Dims {
		expr, ok := spec.DimExprs[d]
		if !ok {
			return stmt{}, fmt.Errorf("metrics: %s lacks dimension %s (registry bug)", FamEntries, d)
		}
		sel, group = append(sel, expr+" AS dim_"+d), append(group, expr)
	}
	if f := plan.Filters["plan"]; f != nil {
		where = append(where, "x.plan = ANY("+b.arg(f)+")")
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
	return stmt{family: FamEntries, sql: sql, args: b.args, leaves: leaves, hasTime: plan.HasTime}, nil
}

// compileFirstUpgrade is the median time to a first upgrade: of the
// customers whose first upgrade (a plan move at a higher MRR, as plan_moves
// reads one, any subscription of theirs, new ones too) falls in the period,
// the days from their first line in its currency (when they first had MRR)
// to it. A customer with an opening line has no known start and counts in
// none, nor does a subscription whose start no source recorded. A period
// with none is unknown. Customers come from their subscriptions. Filtered to
// products, their lines alone (a move out of them is no upgrade in them); by
// product, each customer's holding of each.
func compileFirstUpgrade(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	b := &binder{}
	edges := []time.Time{plan.From}
	if plan.HasTime {
		edges = plan.Buckets
	}
	m, e := b.arg(merchantID), b.arg(edges)
	to, asOf, from := b.arg(plan.To), b.arg(plan.AsOf), b.arg(plan.From)
	scope, key, unit, same := "", "", "", ""
	if byProducts(plan) {
		sc := bindProducts(plan, b)
		scope = sc.in("l")
		if sc.by != "" {
			key, unit, same = sc.keyCol("l"), ", product", " AND cs.product = f.product"
		}
	}
	sel, group, keys, on := []string{}, []string{"e.k", "e.edge"}, "", ""
	if plan.HasTime {
		sel = append(sel, "e.edge AS bucket")
	}
	for _, d := range plan.Dims {
		sel = append(sel, "pk.product AS dim_"+d)
	}
	if unit != "" {
		group, keys, on = append(group, "pk.product"), "\nCROSS JOIN (SELECT DISTINCT cs.product FROM cs) pk", " AND y.product = pk.product"
	}
	for _, l := range leaves {
		sel = append(sel, l.Expr+" AS m_"+l.Name)
	}
	sql := planLines(m, e, to, asOf, scope, key) + `, sc AS MATERIALIZED (
  SELECT s.id, s.customer_id FROM billing.subscriptions s WHERE s.merchant_id = ` + m + `
), cl AS (
  SELECT sl.*, sc.customer_id FROM sl JOIN sc ON sc.id = sl.subscription_id
), cs AS (
  SELECT cl.customer_id, cl.currency` + unit + `, min(cl.occurred_at) AS began, bool_or(cl.cause = 'opening') AS unknown
  FROM cl GROUP BY cl.customer_id, cl.currency` + unit + `
), up AS (
  SELECT cl.customer_id, cl.currency` + unit + `, cl.occurred_at AS at FROM cl
  WHERE cl.step = 'change' AND cl.mrr_after > cl.mrr_before AND NOT cl.unknown_start
  UNION ALL
  SELECT (array_agg(cl.customer_id) FILTER (WHERE cl.step = 'leave'))[1], (array_agg(cl.currency) FILTER (WHERE cl.step = 'leave'))[1]` + unit + `, max(cl.occurred_at)
  FROM cl WHERE cl.movement_id IS NOT NULL AND cl.step IN ('leave', 'enter') AND NOT cl.unknown_start
  GROUP BY cl.movement_id` + unit + `
  HAVING count(*) FILTER (WHERE cl.step = 'leave') = 1 AND count(*) FILTER (WHERE cl.step = 'enter') = 1
     AND (array_agg(cl.plan) FILTER (WHERE cl.step = 'leave'))[1] <> (array_agg(cl.plan) FILTER (WHERE cl.step = 'enter'))[1]
     AND sum(cl.mrr_after) FILTER (WHERE cl.step = 'enter') > sum(cl.mrr_before) FILTER (WHERE cl.step = 'leave')
), f AS (
  SELECT up.customer_id, up.currency` + unit + `, min(up.at) AS at FROM up GROUP BY up.customer_id, up.currency` + unit + `
), y AS (
  SELECT width_bucket(f.at, ` + e + `::timestamptz[]) AS k` + strings.ReplaceAll(unit, "product", "f.product") + `, (EXTRACT(EPOCH FROM f.at - cs.began) / 86400)::float8 AS days
  FROM f JOIN cs ON cs.customer_id = f.customer_id AND cs.currency = f.currency` + same + `
  WHERE NOT cs.unknown AND f.at >= ` + from + `
)
SELECT ` + strings.Join(sel, ", ") + `
FROM unnest(` + e + `::timestamptz[]) WITH ORDINALITY AS e(edge, k)` + keys + `
LEFT JOIN y ON y.k = e.k` + on + `
GROUP BY ` + strings.Join(group, ", ")
	return stmt{family: FamFirstUpgrade, sql: sql, args: b.args, leaves: leaves, hasTime: plan.HasTime, unknownNull: true}, nil
}
