package metrics

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The MRR families read the facts: movements, their lines, and the at-risk
// cases and episodes, each by an index on the merchant and an instant, every
// read bounded above by the plan's as-of instant. One statement per family.

// binder numbers a statement's arguments.
type binder struct{ args []any }

func (b *binder) arg(v any) string {
	b.args = append(b.args, v)
	return fmt.Sprintf("$%d", len(b.args))
}

// churnTypeExpr is a churn movement's churn_type: involuntary needs failure
// evidence (a failed payment); an end no one recorded a reason for is unknown.
const churnTypeExpr = `CASE WHEN mv.voluntary THEN 'voluntary' WHEN mv.cause = 'chargeback' THEN 'chargeback' WHEN mv.cause = 'expired' THEN 'involuntary' ELSE 'unknown' END`

// movementChurnType is churnTypeExpr over the movements read as m.
var movementChurnType = strings.ReplaceAll(churnTypeExpr, "mv.", "m.")

// churnTypes joins every churn_type to each row (each type sees every
// subscriber), restricted to a churn_type filter.
func churnTypes(plan *Plan, b *binder) (join string, where []string) {
	if !slices.Contains(plan.Dims, "churn_type") && plan.Filters["churn_type"] == nil {
		return "", nil
	}
	join = "\nCROSS JOIN (VALUES ('voluntary'), ('involuntary'), ('chargeback'), ('unknown')) ct(churn_type)"
	if f := plan.Filters["churn_type"]; f != nil {
		where = append(where, "ct.churn_type = ANY("+b.arg(f)+")")
	}
	return join, where
}

// snapshotSource is the rows a snapshot sums before each edge.
type snapshotSource struct {
	from, merchant, at string
	dims               map[string]string
}

// snapshotSQL sums each leaf's expression over src's rows dated before each
// edge and by the as-of instant: one range scan up to the last edge, its rows
// numbered by the edges they precede (width_bucket) and summed per edge, so
// the work is the rows read, not edges times rows. Dimensions of the source
// group the rows; churn_type repeats every row for each type.
func snapshotSQL(plan *Plan, b *binder, merchant string, src snapshotSource, leaves []*Measure, exprOf func(*Measure) string, edges []time.Time) (string, error) {
	e := b.arg(edges)
	where := []string{src.merchant + " = " + merchant, src.at + " < " + b.arg(edges[len(edges)-1]), src.at + " <= " + b.arg(plan.AsOf)}
	for _, d := range sortedFilterDims(plan.Filters) {
		if d == "churn_type" {
			continue
		}
		expr, ok := src.dims[d]
		if !ok {
			return "", fmt.Errorf("metrics: snapshot lacks filter dimension %s (registry bug)", d)
		}
		where = append(where, expr+" = ANY("+b.arg(plan.Filters[d])+")")
	}
	var gsel, gby, dsel, on, osel, oby []string
	for _, d := range plan.Dims {
		if d == "churn_type" {
			osel = append(osel, "ct.churn_type AS dim_churn_type")
			oby = append(oby, "ct.churn_type")
			continue
		}
		expr, ok := src.dims[d]
		if !ok {
			return "", fmt.Errorf("metrics: snapshot lacks dimension %s (registry bug)", d)
		}
		n := len(dsel)
		gsel = append(gsel, fmt.Sprintf("%s AS d%d", expr, n))
		gby = append(gby, fmt.Sprint(n+1))
		dsel = append(dsel, fmt.Sprintf("d%d", n))
		on = append(on, fmt.Sprintf("g.d%d = d.d%d", n, n))
		osel = append(osel, fmt.Sprintf("d.d%d AS dim_%s", n, d))
		oby = append(oby, fmt.Sprintf("d.d%d", n))
	}
	gsel = append(gsel, "width_bucket("+src.at+", "+e+"::timestamptz[]) AS k")
	gby = append(gby, fmt.Sprint(len(dsel)+1))
	for i, m := range leaves {
		gsel = append(gsel, fmt.Sprintf("sum(%s) AS l%d", exprOf(m), i))
		osel = append(osel, fmt.Sprintf("COALESCE(sum(g.l%d), 0)::bigint AS m_%s", i, m.Name))
	}
	d := "(SELECT 1 AS one) d"
	if len(dsel) > 0 {
		d = "(SELECT DISTINCT " + strings.Join(dsel, ", ") + " FROM g) d"
	}
	join, ctWhere := churnTypes(plan, b)
	on = append(on, "g.k < e.k")
	sql := "WITH g AS (\n  SELECT " + strings.Join(gsel, ", ") +
		"\n  FROM " + src.from + "\n  WHERE " + strings.Join(where, " AND ") +
		"\n  GROUP BY " + strings.Join(gby, ", ") + "\n)" +
		"\nSELECT " + strings.Join(append([]string{"e.edge AS bucket"}, osel...), ", ") +
		"\nFROM unnest(" + e + "::timestamptz[]) WITH ORDINALITY AS e(edge, k)\nCROSS JOIN " + d + join +
		"\nLEFT JOIN g ON " + strings.Join(on, " AND ")
	if len(ctWhere) > 0 {
		sql += "\nWHERE " + strings.Join(ctWhere, " AND ")
	}
	return sql + "\nGROUP BY " + strings.Join(append([]string{"e.edge"}, oby...), ", "), nil
}

var (
	movementsSource = snapshotSource{from: "billing.mrr_movements m", merchant: "m.merchant_id", at: "m.occurred_at",
		dims: map[string]string{"currency": "m.currency"}}
	// pspLinesSource is the lines with their subscription's PSP.
	pspLinesSource = snapshotSource{from: "billing.mrr_movement_lines l\n  JOIN billing.subscriptions s ON s.merchant_id = l.merchant_id AND s.id = l.subscription_id",
		merchant: "l.merchant_id", at: "l.occurred_at",
		dims: map[string]string{"currency": "l.currency", "product_id": "'prod_' || l.product_id::text", "product_group": productGroupKey("l"), "psp": "'psp_' || s.psp_id::text"}}
)

// compileMRR is MRR, its customers and their values at a period's start: the
// movements before each edge; by PSP the lines, per subscription; by product
// the units' movements from the lines (lineMovements); without a currency a
// count of customers counts each once.
func compileMRR(plan *Plan, merchantID uuid.UUID, leaves []*Measure) ([]stmt, error) {
	edges := snapshotEdges(plan, leaves)
	one := func(srcOf func(*binder, string) snapshotSource, ls []*Measure, exprOf func(*Measure) string) (stmt, error) {
		b := &binder{}
		m := b.arg(merchantID)
		src, scoped := srcOf(b, m), plan
		if byProducts(plan) && !byPSP(plan) {
			scoped = withoutProducts(plan)
		}
		sql, err := snapshotSQL(scoped, b, m, src, ls, exprOf, edges)
		return stmt{family: FamMRR, sql: sql, args: b.args, leaves: ls, hasTime: true, snapshot: true}, err
	}
	if byPSP(plan) {
		st, err := one(func(*binder, string) snapshotSource { return pspLinesSource }, leaves, func(m *Measure) string { return m.ByLine })
		return []stmt{st}, err
	}
	movements := func(*binder, string) snapshotSource { return movementsSource }
	if byProducts(plan) {
		movements = func(b *binder, m string) snapshotSource { return lineSource(plan, b, m, edges[len(edges)-1]) }
	}
	perCurrency, distinct := leaves, []*Measure(nil)
	if !byCurrency(plan) {
		perCurrency = nil
		for _, m := range leaves {
			if m.ByCustomer != "" {
				distinct = append(distinct, m)
			} else {
				perCurrency = append(perCurrency, m)
			}
		}
	}
	var out []stmt
	if len(distinct) > 0 {
		st, err := one(movements, distinct, func(m *Measure) string { return m.ByCustomer })
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	if len(perCurrency) > 0 {
		st, err := one(movements, perCurrency, func(m *Measure) string { return m.Expr })
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// compileMRRBase is each period's opening base: the movements of the
// customers whose run of MRR began before the period, a movement being the
// base's unless its customer gained MRR from none earlier in the period. A
// period is a bucket, or the range without time; the read starts at the
// first bucket's start so a gain there is seen. By PSP the base is each
// PSP's subscriptions, from the lines: a line is the base's unless its
// subscription gained MRR from none earlier in the period, and a loss is
// churn unless its movement replaced it (on any PSP).
func compileMRRBase(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	b := &binder{}
	m := b.arg(merchantID)
	a, unit, gain := "m", "m.customer_id", "m.logo_delta = 1"
	cols, source := "m.currency, m.kind, m.delta, m.logo_delta, m.voluntary, m.cause, ", "billing.mrr_movements m"
	if byPSP(plan) {
		a, unit, gain = "l", "l.subscription_id", "l.subscriber_delta = 1"
		cols = `l.currency, CASE WHEN l.cause = 'prune' THEN 'correction'
           WHEN l.subscriber_delta = -1 AND l.movement_id IS NOT NULL
            AND NOT bool_or(l.subscriber_delta = 1) OVER (PARTITION BY l.movement_id) THEN 'churn' END AS kind,
         l.delta, l.subscriber_delta AS logo_delta, l.cause IN ('canceled', 'merchant_canceled') AS voluntary, l.cause,
         'psp_' || s.psp_id::text AS psp, `
		source = pspLinesSource.from
	}
	// By product, a PSP's subscriptions of the products; else the units'
	// movements from the lines.
	scope := ""
	if byProducts(plan) {
		sc := bindProducts(plan, b)
		if byPSP(plan) {
			scope = strings.TrimPrefix(sc.in("l"), " AND ")
		} else {
			source = "(" + lineMovements(sc, m, b.arg(plan.To), b.arg(plan.AsOf)) + ") m"
			if sc.by != "" {
				unit = "(m.customer_id, m.product)"
			}
		}
		switch {
		case sc.by == "":
		case byPSP(plan):
			cols += sc.key("l") + " AS product, "
		default:
			cols += "m.product, "
		}
	}
	spec := families[FamMRRBase]
	spec.TimeExpr = a + ".occurred_at"
	period, partition, start := "", unit+", "+a+".currency", plan.From
	if plan.HasTime {
		period = bucketExpr(spec, b.arg(plan.Grain), b.arg(plan.zone().String()))
		partition, start = partition+", "+period, plan.Buckets[0]
	}
	where := []string{a + ".merchant_id = " + m, a + ".occurred_at >= " + b.arg(start), a + ".occurred_at < " + b.arg(plan.To), a + ".occurred_at <= " + b.arg(plan.AsOf)}
	if f := plan.Filters["currency"]; f != nil {
		where = append(where, a+".currency = ANY("+b.arg(f)+")")
	}
	if scope != "" {
		where = append(where, scope)
	}
	from := b.arg(plan.From)
	join, ctWhere := churnTypes(plan, b)
	// A PSP filter applies past the movements' window: a replacement on
	// another PSP still clears a loss.
	if f := plan.Filters["psp"]; f != nil {
		ctWhere = append(ctWhere, "mv.psp = ANY("+b.arg(f)+")")
	}
	sel, group := []string{}, []string{}
	if plan.HasTime {
		sel, group = append(sel, "mv.b AS bucket"), append(group, "mv.b")
	}
	for _, d := range plan.Dims {
		expr, ok := families[FamMRRBase].DimExprs[d]
		if !ok {
			return stmt{}, fmt.Errorf("metrics: %s lacks dimension %s (registry bug)", FamMRRBase, d)
		}
		sel, group = append(sel, expr+" AS dim_"+d), append(group, expr)
	}
	typed := ""
	if join != "" {
		typed = "AND " + churnTypeExpr + " = ct.churn_type"
	}
	for _, l := range leaves {
		sel = append(sel, strings.ReplaceAll(l.Expr, "@churn_type", typed)+" AS m_"+l.Name)
	}
	bucket := ""
	if plan.HasTime {
		bucket = period + " AS b, "
	}
	// A unit's loss in a period is capped at its MRR at the period's start:
	// MRR it gained in the period was never the base's (lost_capped,
	// dropped_capped).
	upTo := "OVER (PARTITION BY y.unit, y.currency ORDER BY y.at, y.id ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)"
	if plan.HasTime {
		upTo = "OVER (PARTITION BY y.unit, y.currency, y.b ORDER BY y.at, y.id ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)"
	}
	sql := `WITH mv0 AS (
  SELECT ` + cols + bucket + a + `.occurred_at >= ` + from + ` AS inr, ` + unit + ` AS unit, ` + a + `.occurred_at AS at, ` + a + `.id AS id, ` + a + `.mrr_before AS before,
         bool_or(` + gain + `) OVER (PARTITION BY ` + partition + `
           ORDER BY ` + a + `.occurred_at, ` + a + `.id ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS fresh
  FROM ` + source + `
  WHERE ` + strings.Join(where, " AND ") + `
), mv AS (
  SELECT x.*, least(x.lost_to, x.held) - least(x.lost_to - x.lost, x.held) AS lost_capped,
         least(x.dropped_to, x.held) - least(x.dropped_to - x.dropped, x.held) AS dropped_capped
  FROM (SELECT y.*, sum(y.lost) ` + upTo + ` AS lost_to, sum(y.dropped) ` + upTo + ` AS dropped_to, first_value(y.before) ` + upTo + ` AS held
        FROM (SELECT mv0.*, CASE WHEN mv0.kind IN ('contraction', 'churn') THEN -mv0.delta ELSE 0 END AS lost,
                     CASE WHEN mv0.kind IN ('expansion', 'contraction', 'churn') THEN -mv0.delta ELSE 0 END AS dropped
              FROM mv0) y) x
)
SELECT ` + strings.Join(sel, ",\n       ") + `
FROM mv` + join + `
WHERE ` + strings.Join(append([]string{"mv.inr", "NOT mv.fresh"}, ctWhere...), " AND ")
	if len(group) > 0 {
		sql += "\nGROUP BY " + strings.Join(group, ", ")
	}
	return stmt{family: FamMRRBase, sql: sql, args: b.args, leaves: leaves, hasTime: plan.HasTime}, nil
}

// compileTrailing is churn over a window per bucket (the range's end
// without time): LTV's, the three months ending at the bucket's end, or a
// forecast's (prior), the three months before the range. The base is the
// customers with MRR at the window's start less those a correction took out
// in it, the churn the base's: an event counts when its run began before the
// window (its customer's latest gain from none within the rows read, none
// read being before them all).
func compileTrailing(plan *Plan, merchantID uuid.UUID, leaves []*Measure, prior bool) (stmt, error) {
	labels := []time.Time{plan.To}
	if plan.HasTime {
		labels = plan.Buckets
	}
	starts, ends := make([]time.Time, len(labels)), make([]time.Time, len(labels))
	for i, l := range labels {
		if prior {
			starts[i], ends[i] = priorWindow(plan)
		} else {
			starts[i], ends[i] = trailingWindow(plan, l)
		}
	}
	uniq := slices.Clone(starts)
	sort.Slice(uniq, func(i, j int) bool { return uniq[i].Before(uniq[j]) })
	uniq = slices.CompactFunc(uniq, func(x, y time.Time) bool { return x.Equal(y) })
	hi := ends[0]
	for _, e := range ends {
		if e.After(hi) {
			hi = e
		}
	}
	b := &binder{}
	m := b.arg(merchantID)
	currency := " AND m.occurred_at <= " + b.arg(plan.AsOf)
	if f := plan.Filters["currency"]; f != nil {
		currency += " AND m.currency = ANY(" + b.arg(f) + ")"
	}
	u := b.arg(uniq)
	sel := []string{"w.bucket AS bucket"}
	group := []string{"w.bucket", "s.currency", "s.subs"}
	for _, d := range plan.Dims {
		sel = append(sel, families[FamMRRTrailing].DimExprs[d]+" AS dim_"+d)
	}
	for _, l := range leaves {
		sel = append(sel, l.Expr+" AS m_"+l.Name)
	}
	from, upto := b.arg(uniq[0]), b.arg(hi)
	// By product, the units' movements from the lines, read once.
	src, lm, sc := "billing.mrr_movements", "", productScope{}
	if byProducts(plan) {
		sc = bindProducts(plan, b)
		src, lm = "lm", "lm AS MATERIALIZED (\n"+lineMovements(sc, m, upto, b.arg(plan.AsOf))+"\n), "
	}
	gGroup, sGroup := "1, 2", "1, 2"
	if sc.by != "" {
		gGroup, sGroup = "1, 2, 3", "1, 2, 3"
		group = append(group, "s.product")
	}
	// A forecast's churn knows by when its cancel was decided: the latest
	// open decision of a subscription it ended. Its lines and the decisions made by the window's end are each read
	// once, bounded by their instants.
	decided, joined := "NULL::timestamptz", ""
	if prior {
		decided, joined = "dd.decided_at", "\n  LEFT JOIN dd ON dd.movement_id = mv.id"
	}
	sql := `WITH ` + lm + `mv AS (
  SELECT m.id, m.currency` + sc.unit("m") + `, m.kind, m.logo_delta, m.voluntary, m.cause, m.occurred_at,
         max(m.occurred_at) FILTER (WHERE m.logo_delta = 1) OVER (PARTITION BY m.customer_id` + sc.unit("m") + `, m.currency ORDER BY m.occurred_at, m.id
           ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS began
  FROM ` + src + ` m
  WHERE m.merchant_id = ` + m + ` AND m.logo_delta <> 0 AND m.occurred_at >= ` + from + ` AND m.occurred_at < ` + upto + currency + `
),`
	if prior {
		asOf := b.arg(plan.AsOf)
		sql += ` dl AS MATERIALIZED (
  SELECT l.movement_id, l.subscription_id
  FROM billing.mrr_movement_lines l
  WHERE l.merchant_id = ` + m + ` AND l.delta < 0 AND l.occurred_at >= ` + from + ` AND l.occurred_at < ` + upto + ` AND l.occurred_at <= ` + asOf + sc.in("l") + `
), dc AS MATERIALIZED (
  SELECT sc.subscription_id, sc.decided_at, sc.reversed_at
  FROM billing.subscription_cancellations sc
  WHERE sc.merchant_id = ` + m + ` AND sc.decided_at < ` + upto + ` AND sc.decided_at <= ` + asOf + `
), dd AS (
  SELECT dl.movement_id, max(dc.decided_at) AS decided_at
  FROM dl JOIN dc ON dc.subscription_id = dl.subscription_id AND dc.reversed_at IS NULL
  GROUP BY 1
),`
	}
	sql += ` ev AS (
  SELECT mv.currency` + sc.unit("mv") + `, mv.kind, mv.logo_delta, mv.voluntary, mv.cause, mv.occurred_at, mv.began,
         CASE WHEN mv.kind = 'churn' THEN ` + decided + ` END AS decided_at
  FROM mv` + joined + ` WHERE mv.kind IN ('churn', 'correction')
), g AS (
  SELECT m.currency` + sc.unit("m") + `, width_bucket(m.occurred_at, ` + u + `::timestamptz[]) AS k, sum(m.logo_delta) AS d
  FROM ` + src + ` m
  WHERE m.merchant_id = ` + m + ` AND m.logo_delta <> 0 AND m.occurred_at < ` + b.arg(uniq[len(uniq)-1]) + currency + `
  GROUP BY ` + gGroup + `
), s AS (
  SELECT c.currency` + sc.unit("c") + `, uu.u, COALESCE(sum(g.d), 0) AS subs
  FROM unnest(` + u + `::timestamptz[]) WITH ORDINALITY AS uu(u, k)
  CROSS JOIN (SELECT DISTINCT g.currency` + sc.unit("g") + ` FROM g) c
  LEFT JOIN g ON g.currency = c.currency` + sc.same("g", "c") + ` AND g.k < uu.k
  GROUP BY ` + sGroup + `
)
SELECT ` + strings.Join(sel, ",\n       ") + `
FROM unnest(` + b.arg(labels) + `::timestamptz[], ` + b.arg(starts) + `::timestamptz[], ` + b.arg(ends) + `::timestamptz[]) AS w(bucket, starts_at, ends_at)
JOIN s ON s.u = w.starts_at
LEFT JOIN ev ON ev.currency = s.currency` + sc.same("ev", "s") + ` AND ev.occurred_at >= w.starts_at AND ev.occurred_at < w.ends_at
  AND (ev.began IS NULL OR ev.began < w.starts_at)
GROUP BY ` + strings.Join(group, ", ")
	return stmt{family: FamMRRTrailing, sql: sql, args: b.args, leaves: leaves, hasTime: true, snapshot: true}, nil
}

// compileScheduled is what is still to happen: the scheduled movements dated
// after the as-of instant (a cancellation at period end, churn whatever the
// customer keeps) and the scheduled changes a renewal will bill, priced now.
func compileScheduled(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	b := &binder{}
	m := b.arg(merchantID)
	from, to := b.arg(plan.From), b.arg(plan.To)
	sel, group := []string{}, []string{}
	if plan.HasTime {
		sel, group = append(sel, "date_trunc("+b.arg(plan.Grain)+", x.at, "+b.arg(plan.zone().String())+") AS bucket"), append(group, "1")
	}
	spec := families[FamScheduled]
	for _, d := range plan.Dims {
		sel = append(sel, spec.DimExprs[d]+" AS dim_"+d)
		group = append(group, fmt.Sprint(len(sel)))
	}
	for _, l := range leaves {
		sel = append(sel, l.Expr+" AS m_"+l.Name)
	}
	var where []string
	for _, d := range sortedFilterDims(plan.Filters) {
		if d == "product_id" || d == "product_group" {
			continue
		}
		where = append(where, spec.DimExprs[d]+" = ANY("+b.arg(plan.Filters[d])+")")
	}
	// By product, the lines dated ahead (only a scheduled movement's are)
	// and each change by its subscription's product.
	asOf := b.arg(plan.AsOf)
	ahead := `SELECT m.occurred_at AS at, m.currency, 'churn' AS kind, m.delta AS amount
  FROM billing.mrr_movements m
  WHERE m.merchant_id = ` + m + ` AND m.occurred_at >= ` + from + ` AND m.occurred_at < ` + to + ` AND m.occurred_at > ` + asOf + ` AND m.scheduled`
	changes := `SELECT c.effective_at, c.currency, CASE WHEN c.amount < 0 THEN 'contraction' ELSE 'expansion' END, c.amount
  FROM ` + scheduledChangesSQL(m) + ` c
  WHERE c.effective_at >= ` + from + ` AND c.effective_at < ` + to
	if byProducts(plan) {
		sc := bindProducts(plan, b)
		ahead = `SELECT l.occurred_at AS at, l.currency, 'churn' AS kind, l.delta AS amount` + sc.keyCol("l") + `
  FROM billing.mrr_movement_lines l
  WHERE l.merchant_id = ` + m + ` AND l.occurred_at >= ` + from + ` AND l.occurred_at < ` + to + ` AND l.occurred_at > ` + asOf + sc.in("l")
		changes = `SELECT c.effective_at, c.currency, CASE WHEN c.amount < 0 THEN 'contraction' ELSE 'expansion' END, c.amount` + sc.keyCol("sm") + `
  FROM ` + scheduledChangesSQL(m) + ` c
  JOIN billing.subscription_mrr sm ON sm.merchant_id = ` + m + ` AND sm.subscription_id = c.subscription_id
  WHERE c.effective_at >= ` + from + ` AND c.effective_at < ` + to + sc.in("sm")
	}
	sql := "SELECT " + strings.Join(sel, ",\n       ") + `
FROM (
  ` + ahead + `
  UNION ALL
  ` + changes + `
) x`
	if len(where) > 0 {
		sql += "\nWHERE " + strings.Join(where, " AND ")
	}
	if len(group) > 0 {
		sql += "\nGROUP BY " + strings.Join(group, ", ")
	}
	return stmt{family: FamScheduled, sql: sql, args: b.args, leaves: leaves, hasTime: plan.HasTime}, nil
}

// compileCommitted is what was scheduled by each edge to leave after it.
// While a cancel decision of a subscription is open (made by the edge, not
// reversed by it) its MRR there counts: its lines before the edge, summed as
// events (each line from the later of it and the decision, less at the
// reversal) before each edge. While a downgrade of it is pending (created
// before the edge, neither applied nor canceled before it) and no cancel is,
// what its MRR there exceeds the target's by counts, read at each edge; a
// price migration's move still pending counts from its rule's creation.
func compileCommitted(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	if len(leaves) != 1 || leaves[0].Name != "committed_loss" {
		return stmt{}, fmt.Errorf("metrics: committed compiles committed_loss alone (registry bug)")
	}
	edges := snapshotEdges(plan, leaves)
	b := &binder{}
	m, e := b.arg(merchantID), b.arg(edges)
	first, last, asOf := b.arg(edges[0]), b.arg(edges[len(edges)-1]), b.arg(plan.AsOf)
	lines, changes := "", ""
	if f := plan.Filters["currency"]; f != nil {
		in := b.arg(f)
		lines, changes = " AND l.currency = ANY("+in+")", " AND p.currency = ANY("+in+")"
	}
	sel, from, own := "e.edge AS bucket", "unnest("+e+"::timestamptz[]) WITH ORDINALITY AS e(edge, k)", ""
	if slices.Contains(plan.Dims, "currency") {
		sel += ", cur.currency AS dim_currency"
		from += "\nCROSS JOIN (SELECT currency FROM g UNION SELECT currency FROM d) cur"
		own = " AND x.currency = cur.currency"
	}
	sql := `WITH l AS MATERIALIZED (
  SELECT l.subscription_id, l.currency, l.occurred_at, l.delta
  FROM billing.mrr_movement_lines l
  WHERE l.merchant_id = ` + m + ` AND l.occurred_at < ` + last + ` AND l.occurred_at <= ` + asOf + lines + `
), c AS MATERIALIZED (
  SELECT sc.subscription_id, sc.decided_at - interval '1 microsecond' AS decided_at, sc.reversed_at - interval '1 microsecond' AS reversed_at
  FROM billing.subscription_cancellations sc
  WHERE sc.merchant_id = ` + m + ` AND sc.decided_at <= ` + last + ` AND sc.decided_at <= ` + asOf + `
), g AS (
  SELECT l.currency, width_bucket(v.at, ` + e + `::timestamptz[]) AS k, sum(v.amount) AS amount
  FROM c JOIN l ON l.subscription_id = c.subscription_id
  CROSS JOIN LATERAL (VALUES (greatest(c.decided_at, l.occurred_at), l.delta), (c.reversed_at, -l.delta)) v(at, amount)
  WHERE v.at IS NOT NULL AND v.at <= ` + asOf + ` AND (c.reversed_at IS NULL OR c.reversed_at > greatest(c.decided_at, l.occurred_at))
  GROUP BY 1, 2
), ch AS (
  SELECT x.id, x.subscription_id, x.created_at, COALESCE(x.applied_at, x.canceled_at) AS closed_at, p.currency,
         least(x.unit_mrr::numeric * greatest(COALESCE(x.quantity, s.quantity), 1), 1000000000000000)::bigint AS target
  FROM billing.scheduled_changes x
  JOIN billing.subscriptions s ON s.merchant_id = x.merchant_id AND s.id = x.subscription_id
  JOIN billing.prices p ON p.merchant_id = x.merchant_id AND p.id = x.price_id
  WHERE x.merchant_id = ` + m + ` AND x.created_at < ` + last + ` AND x.created_at <= ` + asOf + `
    AND (x.status = 'scheduled' OR COALESCE(x.applied_at, x.canceled_at) >= ` + first + `)` + changes + `
  UNION ALL
  SELECT mv.subscription_id, mv.subscription_id, mv.created_at, NULL::timestamptz, p.currency,
         least(mv.unit_mrr::numeric * mv.quantity, 1000000000000000)::bigint
  FROM ` + migrationMovesSQL(m) + ` mv
  JOIN billing.prices p ON p.merchant_id = ` + m + ` AND p.id = mv.price_id
  WHERE mv.created_at < ` + last + ` AND mv.created_at <= ` + asOf + changes + `
), d AS (
  SELECT v.k, v.currency, greatest(v.level - v.target, 0) AS amount
  FROM (
    SELECT e.k, ch.id, ch.currency, ch.target, sum(l.delta) AS level
    FROM unnest(` + e + `::timestamptz[]) WITH ORDINALITY AS e(edge, k)
    JOIN ch ON ch.created_at < e.edge AND (ch.closed_at IS NULL OR ch.closed_at >= e.edge)
    JOIN l ON l.subscription_id = ch.subscription_id AND l.currency = ch.currency AND l.occurred_at < e.edge
    WHERE NOT EXISTS (SELECT 1 FROM c WHERE c.subscription_id = ch.subscription_id AND c.decided_at < e.edge
      AND (c.reversed_at IS NULL OR c.reversed_at >= e.edge))
    GROUP BY e.k, ch.id, ch.currency, ch.target
  ) v
)
SELECT ` + sel + `,
       (COALESCE((SELECT sum(x.amount) FROM g x WHERE x.k < e.k` + own + `), 0)
        + COALESCE((SELECT sum(x.amount) FROM d x WHERE x.k = e.k` + own + `), 0))::bigint AS m_committed_loss
FROM ` + from
	return stmt{family: FamCommitted, sql: sql, args: b.args, leaves: leaves, hasTime: true, snapshot: true}, nil
}

// compileCohort reads the movements by the cohort month (their cohort_at)
// and the months since it, in the merchant's zone: a cohort's value at the
// end of month k is its movements through that month. Its size is its
// members for basis subscribers, its MRR at the end of its own month for
// basis mrr. The cohorts are the months the range starts.
func compileCohort(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	b := &binder{}
	zone := b.arg(plan.zone().String())
	merchant, from, to, asOf := b.arg(merchantID), b.arg(plan.From), b.arg(plan.To), b.arg(plan.AsOf)
	// By product, the units' movements from the lines; grouped, each
	// product's cohorts apart.
	source, sc, groupF, groupA, u := "billing.mrr_movements", productScope{}, "1, 2, 3", "1, 2", ""
	if byProducts(plan) {
		source, sc = "lm", bindProducts(plan, b)
		if sc.by != "" {
			groupF, groupA, u = "1, 2, 3, 4", "1, 2, 3", ", product"
		}
	}
	basis := `'subscribers'`
	bases := `(VALUES ('subscribers'))`
	if slices.Contains(plan.Dims, "basis") || plan.Filters["basis"] != nil {
		bases = `(VALUES ('subscribers'), ('mrr'))`
		basis = "b.basis"
	}
	var filters []string
	for _, d := range sortedFilterDims(plan.Filters) {
		if d == "product_id" || d == "product_group" {
			continue
		}
		col, ok := map[string]string{"currency": "g.currency", "cohort": "g.cohort_label", "months_since_start": "g.n::text", "basis": "b.basis"}[d]
		if !ok {
			return stmt{}, fmt.Errorf("metrics: cohort lacks filter dimension %s (registry bug)", d)
		}
		filters = append(filters, fmt.Sprintf("%s = ANY(%s)", col, b.arg(plan.Filters[d])))
	}
	sel := []string{}
	for _, d := range plan.Dims {
		col, ok := map[string]string{"currency": "g.currency", "cohort": "g.cohort_label", "months_since_start": "g.n::text", "basis": basis, "product_id": "g.product", "product_group": "g.product"}[d]
		if !ok {
			return stmt{}, fmt.Errorf("metrics: cohort lacks dimension %s (registry bug)", d)
		}
		sel = append(sel, col+" AS dim_"+d)
	}
	value := func(through string) string {
		return `(SELECT COALESCE(SUM(CASE WHEN ` + basis + ` = 'mrr' THEN f.amount ELSE f.logos END), 0)::bigint FROM f
			WHERE f.currency = g.currency AND f.cohort = g.cohort` + sc.same("f", "g") + ` AND f.month <= ` + through + `)`
	}
	for _, m := range leaves {
		switch m.Name {
		case "cohort_value":
			sel = append(sel, value("g.month")+" AS m_cohort_value")
		case "cohort_size":
			sel = append(sel, "CASE WHEN "+basis+" = 'mrr' THEN "+value("g.cohort")+
				" ELSE COALESCE((SELECT a.members FROM a WHERE a.currency = g.currency AND a.cohort = g.cohort"+sc.same("a", "g")+"), 0) END AS m_cohort_size")
		default:
			return stmt{}, fmt.Errorf("metrics: cohort has no leaf %s (registry bug)", m.Name)
		}
	}
	with := ""
	if source == "lm" {
		with = "lm AS MATERIALIZED (\n" + lineMovements(sc, merchant, to, asOf) + "\n), "
	}
	sql := `WITH ` + with + `f AS (
	SELECT m.currency` + sc.unit("m") + `, date_trunc('month', m.cohort_at, ` + zone + `) AS cohort, date_trunc('month', m.occurred_at, ` + zone + `) AS month,
	       SUM(m.logo_delta)::bigint AS logos, SUM(m.delta)::bigint AS amount
	FROM ` + source + ` m
	WHERE m.merchant_id = ` + merchant + ` AND m.cohort_at >= ` + from + ` AND m.cohort_at < ` + to + ` AND m.occurred_at < ` + to + ` AND m.occurred_at <= ` + asOf + `
	GROUP BY ` + groupF + `
), a AS (
	SELECT m.currency` + sc.unit("m") + `, date_trunc('month', m.cohort_at, ` + zone + `) AS cohort, count(DISTINCT m.customer_id)::bigint AS members
	FROM ` + source + ` m
	WHERE m.merchant_id = ` + merchant + ` AND m.cohort_at >= ` + from + ` AND m.cohort_at < ` + to + ` AND m.occurred_at <= ` + asOf + `
	GROUP BY ` + groupA + `
), g AS (
	SELECT k.currency` + sc.unit("k") + `, k.cohort, to_char(k.cohort AT TIME ZONE ` + zone + `, 'YYYY-MM') AS cohort_label, mm.n,
	       ((k.cohort AT TIME ZONE ` + zone + `) + make_interval(months => mm.n)) AT TIME ZONE ` + zone + ` AS month
	FROM (SELECT currency` + u + `, cohort FROM f UNION SELECT currency` + u + `, cohort FROM a) k
	CROSS JOIN LATERAL generate_series(0, 1200) mm(n)
	WHERE ((k.cohort AT TIME ZONE ` + zone + `) + make_interval(months => mm.n)) AT TIME ZONE ` + zone + ` < ` + to + `
)
SELECT ` + strings.Join(sel, ",\n       ") + `
FROM g CROSS JOIN ` + bases + ` b(basis)`
	if len(filters) > 0 {
		sql += "\nWHERE " + strings.Join(filters, " AND ")
	}
	return stmt{family: FamCohort, sql: sql, args: b.args, leaves: leaves}, nil
}

// riskCols are the columns of at-risk MRR's rows read now, by dimension.
var riskCols = map[string]string{"currency": "x.currency", "risk_reason": "x.reason", "product_id": "x.product_id", "product_group": "x.product_group"}

// compileRisk is at-risk MRR at each edge: before the as-of instant, the
// episodes open there (reason any counts a subscription once); from it on,
// what state says now. Grouped by risk_reason, each reason apart; filtered
// to reasons, each subscription once among them (its status reasons are
// exclusive, and card_expiring and delinquent are read now only).
func compileRisk(plan *Plan, merchantID uuid.UUID, leaves []*Measure, del delinquentSet) (stmt, error) {
	if len(leaves) != 1 || leaves[0].Name != "mrr_at_risk" {
		return stmt{}, fmt.Errorf("metrics: risk compiles mrr_at_risk alone (registry bug)")
	}
	byReason := slices.Contains(plan.Dims, "risk_reason") || plan.Filters["risk_reason"] != nil
	var past, now []time.Time
	for _, e := range snapshotEdges(plan, leaves) {
		if e.Before(plan.AsOf) {
			past = append(past, e)
		} else {
			now = append(now, e)
		}
	}
	b := &binder{}
	m := b.arg(merchantID)
	var parts []string
	if len(past) > 0 {
		reason := "e.reason = 'any'"
		if byReason {
			reason = "e.reason <> 'any'"
		}
		last := b.arg(past[len(past)-1])
		src := snapshotSource{
			from: `(SELECT e.merchant_id, e.subscription_id, e.currency, e.reason, e.entered_at AS at, e.mrr_at_entry AS amount FROM billing.mrr_risk_episodes e
    WHERE e.merchant_id = ` + m + ` AND e.entered_at < ` + last + ` AND ` + reason + `
    UNION ALL
    SELECT e.merchant_id, e.subscription_id, e.currency, e.reason, e.left_at, -e.mrr_at_entry FROM billing.mrr_risk_episodes e
    WHERE e.merchant_id = ` + m + ` AND e.left_at < ` + last + ` AND ` + reason + `) x`,
			merchant: "x.merchant_id", at: "x.at",
			dims: map[string]string{"currency": "x.currency", "risk_reason": "x.reason", "product_id": "'prod_' || sm.product_id::text", "product_group": productGroupKey("sm")},
		}
		// By product, each subscription's product.
		if byProducts(plan) {
			src.from += "\n  JOIN billing.subscription_mrr sm ON sm.merchant_id = x.merchant_id AND sm.subscription_id = x.subscription_id"
		}
		sql, err := snapshotSQL(plan, b, m, src, leaves, func(l *Measure) string { return l.Expr }, past)
		if err != nil {
			return stmt{}, err
		}
		parts = append(parts, sql)
	}
	if len(now) > 0 {
		at := b.arg(plan.AsOf)
		risk := riskNowSQL(m, at, b.arg(del.customers), b.arg(del.currencies))
		grouped := slices.Contains(plan.Dims, "risk_reason")
		cols, product := "r.currency", ""
		if byProducts(plan) {
			cols += ", 'prod_' || sm.product_id::text AS product_id, " + productGroupKey("sm") + " AS product_group"
			product = "\n    JOIN billing.subscription_mrr sm ON sm.merchant_id = r.merchant_id AND sm.subscription_id = r.subscription_id"
		}
		rows := `SELECT ` + cols + `, r.mrr AS amount FROM ` + risk + ` r` + product + ` WHERE r.merchant_id = ` + m
		switch {
		case grouped:
			rows = `SELECT ` + cols + `, x.reason, r.mrr AS amount FROM ` + risk + ` r` + product + `
    CROSS JOIN LATERAL unnest(r.reasons) AS x(reason) WHERE r.merchant_id = ` + m
		case byReason:
			rows += ` AND r.reasons && ` + b.arg(plan.Filters["risk_reason"]) + `::text[]`
		}
		sel, group, where := []string{"e.edge AS bucket"}, []string{"e.edge"}, []string{}
		for _, d := range plan.Dims {
			col := riskCols[d]
			sel, group = append(sel, col+" AS dim_"+d), append(group, col)
		}
		for _, d := range sortedFilterDims(plan.Filters) {
			if d == "risk_reason" && !grouped {
				continue
			}
			col := riskCols[d]
			where = append(where, col+" = ANY("+b.arg(plan.Filters[d])+")")
		}
		sel = append(sel, "COALESCE(sum(x.amount), 0)::bigint AS m_mrr_at_risk")
		on := "true"
		if len(where) > 0 {
			on = strings.Join(where, " AND ")
		}
		join := "LEFT JOIN"
		if len(plan.Dims) > 0 {
			join = "JOIN"
		}
		parts = append(parts, "SELECT "+strings.Join(sel, ", ")+"\nFROM unnest("+b.arg(now)+"::timestamptz[]) AS e(edge)\n"+
			join+" ("+rows+") x ON "+on+"\nGROUP BY "+strings.Join(group, ", "))
	}
	sql := "(" + strings.Join(parts, ")\nUNION ALL\n(") + ")"
	return stmt{family: FamRisk, sql: sql, args: b.args, leaves: leaves, hasTime: true, snapshot: true}, nil
}

// scheduledChangesSQL is the merchant's scheduled changes and price
// migration moves that move MRR, priced now: the target's MRR for its seats
// less the subscription's, from the renewal on or after the change's date
// (subscription_id, customer_id, currency, effective_at, amount).
func scheduledChangesSQL(m string) string {
	return `(SELECT x.subscription_id, x.customer_id, x.currency, x.effective_at, x.target - x.mrr AS amount
    FROM (SELECT sm.subscription_id, sm.customer_id, sm.currency, sm.mrr, greatest(s.current_period_ends_at, c.effective_at) AS effective_at,
                 least(c.unit_mrr::numeric * greatest(COALESCE(c.quantity, s.quantity), 1), 1000000000000000)::bigint AS target
          FROM billing.scheduled_changes c
          JOIN billing.subscription_mrr sm ON sm.merchant_id = c.merchant_id AND sm.subscription_id = c.subscription_id
          JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id
          JOIN billing.prices p ON p.merchant_id = c.merchant_id AND p.id = c.price_id
          WHERE c.merchant_id = ` + m + ` AND c.status = 'scheduled' AND sm.mrr > 0 AND sm.ends_at IS NULL AND p.currency = sm.currency
          UNION ALL
          SELECT sm.subscription_id, sm.customer_id, sm.currency, sm.mrr, greatest(s.current_period_ends_at, mv.effective_at),
                 least(mv.unit_mrr::numeric * mv.quantity, 1000000000000000)::bigint
          FROM ` + migrationMovesSQL(m) + ` mv
          JOIN billing.subscription_mrr sm ON sm.merchant_id = ` + m + ` AND sm.subscription_id = mv.subscription_id
          JOIN billing.subscriptions s ON s.merchant_id = ` + m + ` AND s.id = mv.subscription_id
          JOIN billing.prices p ON p.merchant_id = ` + m + ` AND p.id = mv.price_id
          WHERE sm.mrr > 0 AND sm.ends_at IS NULL AND p.currency = sm.currency) x
    WHERE x.target <> x.mrr)`
}

// riskNowSQL is what is at risk at at, from state: each subscription adding
// MRR then with its status reasons, card_expiring (the card OpenRails
// charges expires by its period's end: an engine subscription's own card or
// its customer's default, an NMI schedule's only when it names one, never an
// unverified provider-run one's, whose period end is its source's claim) or
// delinquent (its customer, in its currency: customers and currencies, the
// delinquency module's at at) (merchant_id, subscription_id, customer_id,
// currency, mrr, reasons).
func riskNowSQL(m, at, customers, currencies string) string {
	return `(SELECT sm.merchant_id, sm.subscription_id, sm.customer_id, sm.currency, sm.mrr, rr.reasons
    FROM billing.subscription_mrr sm
    JOIN billing.subscriptions s ON s.merchant_id = sm.merchant_id AND s.id = sm.subscription_id
    LEFT JOIN billing.money_settings ms ON ms.merchant_id = s.merchant_id AND ms.customer_id = s.customer_id AND ms.currency = sm.currency
     AND s.collection_policy = 'engine' AND s.payment_method_id IS NULL AND s.rail IN ('nmi', 'stripe')
    LEFT JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
     AND pm.id = CASE WHEN s.collection_policy IN ('engine', 'nmi_schedule') THEN COALESCE(s.payment_method_id, ms.default_payment_method_id) END
    LEFT JOIN unnest(` + customers + `::uuid[], ` + currencies + `::text[]) AS d (customer_id, currency)
     ON d.customer_id = sm.customer_id AND d.currency = sm.currency
    CROSS JOIN LATERAL (SELECT sm.risk
        || CASE WHEN (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at
                AND NOT (s.status = 'unverified' AND s.collection_policy IN ('nmi_schedule', 'provider')) THEN '{card_expiring}'::text[] ELSE '{}'::text[] END
        || CASE WHEN d.customer_id IS NOT NULL THEN '{delinquent}'::text[] ELSE '{}'::text[] END AS reasons) rr
    WHERE sm.merchant_id = ` + m + ` AND sm.mrr > 0 AND (sm.ends_at IS NULL OR sm.ends_at > ` + at + `) AND s.deleted_at IS NULL
      AND rr.reasons <> '{}')`
}
