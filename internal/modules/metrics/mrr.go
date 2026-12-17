package metrics

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// The MRR families read what the MRR log derives (mrrhistory.Derived):
// movements, their lines, cancel decisions and at-risk MRR, each statement
// reading the merchant's log once, bounded above by the plan's as-of instant
// (onLog). One statement per family.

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
	movementsSource = snapshotSource{from: "mrr_mv m", merchant: "m.merchant_id", at: "m.occurred_at",
		dims: map[string]string{"currency": "m.currency"}}
)

// compileMRR is MRR, its customers and their values at a period's start: the
// movements before each edge; by PSP the collapsed per-subscription (or
// subscription-product) lines; by product the units' movements from the lines
// (lineMovements); without a currency a count of customers counts each once.
func compileMRR(plan *Plan, merchantID uuid.UUID, leaves []*Measure, subscriberUnion bool) (stmt, error) {
	edges := snapshotEdges(plan, leaves)
	b := &binder{}
	m := b.arg(merchantID)
	hi := edges[len(edges)-1]
	src, scoped := movementsSource, plan
	expr := func(m *Measure) string { return m.Expr }
	if byProducts(plan) || subscriberUnion {
		scoped = withoutProducts(plan)
	}
	switch {
	case subscriberUnion:
		source := subscriberMovements(plan, b, bindProducts(plan, b), m, b.arg(hi), b.arg(plan.AsOf))
		src = snapshotSource{from: "(" + source + ") m", merchant: "m.merchant_id", at: "m.occurred_at",
			dims: map[string]string{"product_id": "m.product", "product_group": "m.product", "psp": "m.psp"}}
		delete(scoped.Filters, "currency")
	case byPSP(plan):
		src = pspLineSource(plan, b, m, hi)
		expr = func(m *Measure) string { return m.ByLine }
	case byProducts(plan):
		src = lineSource(plan, b, m, hi)
	}
	sql, err := snapshotSQL(scoped, b, m, src, leaves, expr, edges)
	return stmt{family: FamMRR, sql: sql, args: b.args, leaves: leaves, hasTime: true, snapshot: true}, err
}

const pspMovementKind = `CASE WHEN l.cause = 'prune' THEN 'correction'
           WHEN l.subscriber_delta = -1
            AND NOT (l.movement_id IS NOT NULL AND bool_or(l.subscriber_delta = 1) OVER (PARTITION BY l.movement_id)) THEN 'churn'
           WHEN l.mrr_before > 0 AND l.delta > 0 THEN 'expansion'
           WHEN l.mrr_before > 0 AND l.delta < 0 THEN 'contraction' END`

// compileMRRBase is each period's opening base: the customers whose MRR was
// positive at period start, evaluated customer-centrically at period end so
// within-period churn+reactivation counts as retained at ending MRR and GRR
// compares LEAST(MRR_end, effective_start) without double-penalizing
// expand+contract swings. A period is a bucket, or the range without time; the
// read starts at the first bucket's start so the opening balance is exact. By
// PSP the base is each PSP's customers from the lines, and a loss is churn only
// when the customer's MRR on that PSP drops to zero and was not replaced on
// another PSP.
func compileMRRBase(plan *Plan, merchantID uuid.UUID, leaves []*Measure, subscriberUnion bool) (stmt, error) {
	b := &binder{}
	m := b.arg(merchantID)
	a, unit := "m", "m.customer_id"
	cols, source := "m.currency, m.kind, m.delta, m.logo_delta, m.voluntary, m.cause, ", "mrr_mv m"
	var mvExtraCols []string
	before := "m.mrr_before"
	if subscriberUnion {
		source = "(" + subscriberMovements(plan, b, bindProducts(plan, b), m, b.arg(plan.To), b.arg(plan.AsOf)) + ") m"
		cols = "m.currency, m.kind, m.logo_delta AS delta, m.logo_delta, m.voluntary, m.cause, "
		before = "m.active_before"
		if byPSP(plan) {
			unit = "(m.customer_id, m.psp)"
			cols += "m.psp, "
			mvExtraCols = append(mvExtraCols, "mv1.psp")
		}
		if productDim(plan) != "" {
			unit = "(m.customer_id, m.product)"
			if byPSP(plan) {
				unit = "(m.customer_id, m.psp, m.product)"
			}
			cols += "m.product, "
			mvExtraCols = append(mvExtraCols, "mv1.product")
		}
	} else if byPSP(plan) {
		sc := productScope{}
		if byProducts(plan) {
			sc = bindProducts(plan, b)
		}
		a, unit = "l", "(l.customer_id, l.psp_id)"
		before = "l.mrr_before"
		cols = `l.currency, ` + pspMovementKind + ` AS kind,
         l.delta, l.subscriber_delta AS logo_delta, l.cause IN ('canceled', 'merchant_canceled') AS voluntary, l.cause,
         'psp_' || l.psp_id::text AS psp, `
		mvExtraCols = append(mvExtraCols, "mv1.psp")
		source = "(" + pspUnitLines(sc, m, b.arg(plan.To), b.arg(plan.AsOf)) + ") l"
		if sc.by != "" {
			unit = "(l.customer_id, l.psp_id, l.product)"
			cols += "l.product, "
			mvExtraCols = append(mvExtraCols, "mv1.product")
		}
	} else if byProducts(plan) {
		sc := bindProducts(plan, b)
		source = "(" + lineMovements(sc, m, b.arg(plan.To), b.arg(plan.AsOf)) + ") m"
		if sc.by != "" {
			unit = "(m.customer_id, m.product)"
			cols += "m.product, "
			mvExtraCols = append(mvExtraCols, "mv1.product")
		}
	}
	spec := families[FamMRRBase]
	spec.TimeExpr = a + ".occurred_at"
	period, start := "", plan.From
	mvPart := "mv0.unit"
	if !subscriberUnion {
		mvPart += ", mv0.currency"
	}
	if plan.HasTime {
		period = bucketExpr(spec, b.arg(plan.Grain), b.arg(plan.zone().String()))
		start = plan.Buckets[0]
		mvPart += ", mv0.b"
		mvExtraCols = append(mvExtraCols, "mv1.b")
	}
	where := []string{a + ".merchant_id = " + m, a + ".occurred_at >= " + b.arg(start), a + ".occurred_at < " + b.arg(plan.To), a + ".occurred_at <= " + b.arg(plan.AsOf)}
	if f := plan.Filters["currency"]; f != nil && !subscriberUnion {
		where = append(where, a+".currency = ANY("+b.arg(f)+")")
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
		typed = "AND mv.churn_type = ct.churn_type"
	}
	for _, l := range leaves {
		sel = append(sel, strings.ReplaceAll(l.Expr, "@churn_type", typed)+" AS m_"+l.Name)
	}
	bucket := ""
	if plan.HasTime {
		bucket = period + " AS b, "
	}
	extraSel := ""
	if len(mvExtraCols) > 0 {
		extraSel = ", " + strings.Join(mvExtraCols, ", ")
	}
	sql := `WITH mv0 AS (
  SELECT ` + cols + bucket + a + `.occurred_at >= ` + from + ` AS inr, ` + unit + ` AS unit, ` + a + `.occurred_at AS at, ` + a + `.id AS id, ` + before + ` AS before
  FROM ` + source + `
  WHERE ` + strings.Join(where, " AND ") + `
), mv1 AS (
  SELECT mv0.*,
         first_value(mv0.before) OVER (PARTITION BY ` + mvPart + ` ORDER BY mv0.at, mv0.id) AS held,
         row_number() OVER (PARTITION BY ` + mvPart + ` ORDER BY mv0.at DESC, mv0.id DESC) AS rev_rn,
         sum(CASE WHEN mv0.kind = 'correction' AND mv0.inr THEN -mv0.delta ELSE 0 END) OVER (PARTITION BY ` + mvPart + `) AS corr_mrr,
         bool_or(mv0.inr) OVER (PARTITION BY ` + mvPart + `) AS has_inr
  FROM mv0
), mv AS (
  SELECT mv1.currency` + extraSel + `,
         CASE WHEN mv1.before + mv1.delta = 0 AND mv1.kind = 'correction' THEN 1::bigint ELSE 0::bigint END AS pruned,
         CASE WHEN mv1.before + mv1.delta = 0 AND mv1.kind = 'correction' THEN mv1.held
              ELSE least(greatest(mv1.corr_mrr, 0), mv1.held) END AS corrected,
         CASE WHEN mv1.before + mv1.delta = 0 AND mv1.kind = 'correction' THEN 0::bigint
              ELSE (mv1.held - least(greatest(mv1.corr_mrr, 0), mv1.held)) - (mv1.before + mv1.delta) END AS dropped_capped,
         CASE WHEN mv1.before + mv1.delta = 0 AND mv1.kind = 'correction' THEN 0::bigint
              ELSE greatest((mv1.held - least(greatest(mv1.corr_mrr, 0), mv1.held)) - (mv1.before + mv1.delta), 0) END AS lost_capped,
         CASE WHEN mv1.before + mv1.delta = 0 AND mv1.kind = 'churn' AND mv1.inr THEN 1::bigint ELSE 0::bigint END AS churned,
         CASE WHEN mv1.voluntary THEN 'voluntary' WHEN mv1.cause = 'chargeback' THEN 'chargeback' WHEN mv1.cause = 'expired' THEN 'involuntary' ELSE 'unknown' END AS churn_type
  FROM mv1
  WHERE mv1.rev_rn = 1 AND mv1.held > 0 AND mv1.has_inr
)
SELECT ` + strings.Join(sel, ",\n       ") + `
FROM mv` + join
	if len(ctWhere) > 0 {
		sql += "\nWHERE " + strings.Join(ctWhere, " AND ")
	}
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
	src, lm, sc := "mrr_mv", "", productScope{}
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
		decided, joined = "dd.decided_at", "\n  LEFT JOIN dd ON dd.movement_id = ev0.id"
	}
	sql := `WITH ` + lm + `w AS MATERIALIZED (
  SELECT w.bucket, w.starts_at, w.ends_at
  FROM unnest(` + b.arg(labels) + `::timestamptz[], ` + b.arg(starts) + `::timestamptz[], ` + b.arg(ends) + `::timestamptz[]) AS w(bucket, starts_at, ends_at)
), mv AS (
  SELECT m.id, m.customer_id, m.currency` + sc.unit("m") + `, m.kind, m.logo_delta, m.voluntary, m.cause, m.occurred_at
  FROM ` + src + ` m
  WHERE m.merchant_id = ` + m + ` AND m.logo_delta <> 0 AND m.occurred_at >= ` + from + ` AND m.occurred_at < ` + upto + currency + `
),`
	if prior {
		asOf := b.arg(plan.AsOf)
		sql += ` dl AS MATERIALIZED (
  SELECT l.movement_id, l.subscription_id
  FROM mrr_ln l
  WHERE l.merchant_id = ` + m + ` AND l.delta < 0 AND l.occurred_at >= ` + from + ` AND l.occurred_at < ` + upto + ` AND l.occurred_at <= ` + asOf + sc.in("l") + `
), dc AS MATERIALIZED (
  SELECT sc.subscription_id, sc.decided_at, sc.reversed_at
  FROM mrr_ep_items sc
  WHERE sc.merchant_id = ` + m + ` AND sc.decided_at < ` + upto + ` AND sc.decided_at <= ` + asOf + `
), dd AS (
  SELECT dl.movement_id, max(dc.decided_at) AS decided_at
  FROM dl JOIN dc ON dc.subscription_id = dl.subscription_id AND dc.reversed_at IS NULL
  GROUP BY 1
),`
	}
	sql += ` ev0 AS (
  SELECT w.bucket, mv.id, mv.customer_id, mv.currency` + sc.unit("mv") + `, mv.kind, mv.logo_delta, mv.voluntary, mv.cause,
         first_value(mv.logo_delta) OVER (PARTITION BY w.bucket, mv.customer_id` + sc.unit("mv") + `, mv.currency ORDER BY mv.occurred_at, mv.id) AS first_logo_delta,
         row_number() OVER (PARTITION BY w.bucket, mv.customer_id` + sc.unit("mv") + `, mv.currency ORDER BY mv.occurred_at DESC, mv.id DESC) AS rev_rn
  FROM w
  JOIN mv ON mv.occurred_at >= w.starts_at AND mv.occurred_at < w.ends_at
), ev AS (
  SELECT ev0.bucket, ev0.currency` + sc.unit("ev0") + `, ev0.kind, ev0.logo_delta, ev0.voluntary, ev0.cause,
         CASE WHEN ev0.kind = 'churn' THEN ` + decided + ` END AS decided_at
  FROM ev0` + joined + `
  WHERE ev0.rev_rn = 1 AND ev0.first_logo_delta = -1 AND ev0.logo_delta = -1 AND ev0.kind IN ('churn', 'correction')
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
FROM w
JOIN s ON s.u = w.starts_at
LEFT JOIN ev ON ev.bucket = w.bucket AND ev.currency = s.currency` + sc.same("ev", "s") + `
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
	// By product, the lines dated ahead (only an end's are) and each change
	// by its subscription's product.
	asOf := b.arg(plan.AsOf)
	ahead := `SELECT m.occurred_at AS at, m.currency, 'churn' AS kind, m.delta AS amount
  FROM mrr_mv m
  WHERE m.merchant_id = ` + m + ` AND m.occurred_at >= ` + from + ` AND m.occurred_at < ` + to + ` AND m.occurred_at > ` + asOf + ` AND m.scheduled`
	changes := `SELECT c.effective_at, c.currency, CASE WHEN sum(c.amount) < 0 THEN 'contraction' ELSE 'expansion' END, sum(c.amount)::bigint
  FROM ` + mrrhistory.ScheduledItemChangesSQL("mrr_now_items", m) + ` c
  WHERE c.effective_at >= ` + from + ` AND c.effective_at < ` + to + `
  GROUP BY c.subscription_id, c.customer_id, c.currency, c.effective_at
  HAVING sum(c.amount) <> 0`
	if byProducts(plan) {
		sc := bindProducts(plan, b)
		ahead = `SELECT l.occurred_at AS at, l.currency, 'churn' AS kind, l.delta AS amount` + sc.keyCol("l") + `
  FROM mrr_ln l
  WHERE l.merchant_id = ` + m + ` AND l.occurred_at >= ` + from + ` AND l.occurred_at < ` + to + ` AND l.occurred_at > ` + asOf + ` AND l.scheduled` + sc.in("l")
		changes = `SELECT c.effective_at, c.currency, CASE WHEN c.amount < 0 THEN 'contraction' ELSE 'expansion' END, c.amount` + sc.keyCol("c") + `
  FROM ` + mrrhistory.ScheduledItemChangesSQL("mrr_now_items", m) + ` c
  WHERE c.effective_at >= ` + from + ` AND c.effective_at < ` + to + sc.in("c")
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
	sql := `WITH c AS MATERIALIZED (
  SELECT sc.subscription_id, sc.decided_at - interval '1 microsecond' AS decided_at, sc.reversed_at - interval '1 microsecond' AS reversed_at
  FROM mrr_ep_items sc
  WHERE sc.merchant_id = ` + m + ` AND sc.decided_at <= ` + last + ` AND sc.decided_at <= ` + asOf + `
), ch AS MATERIALIZED (
  SELECT x.id, x.subscription_id, x.subscription_item_id, x.created_at, x.closed_at, p.currency,
         CASE WHEN x.to_price_id IS NULL AND x.to_quantity IS NULL THEN 0::bigint
              ELSE least(` + mrrhistory.UnitMRRSQL("p", "cy") + ` * greatest(COALESCE(x.to_quantity, si.quantity), 1), 1000000000000000)::bigint END AS target
  FROM (SELECT c.id, c.subscription_id, COALESCE(c.subscription_item_id, pi.id) AS subscription_item_id,
               c.occurred_at AS created_at, c.to_price_id, c.to_quantity, c.to_due_at,
               lead(c.occurred_at) OVER (PARTITION BY c.subscription_id, COALESCE(c.subscription_item_id, pi.id) ORDER BY c.id) AS closed_at
        FROM billing.subscription_changes c
        JOIN billing.subscription_items pi ON pi.merchant_id = c.merchant_id AND pi.subscription_id = c.subscription_id AND pi.is_primary AND pi.removed_at IS NULL
        WHERE c.merchant_id = ` + m + ` AND c.kind = 'pending_change') x
  JOIN billing.subscription_items si ON si.merchant_id = ` + m + ` AND si.id = x.subscription_item_id
  JOIN billing.prices p ON p.merchant_id = ` + m + ` AND p.id = COALESCE(x.to_price_id, si.price_id)
  CROSS JOIN LATERAL ` + mrrhistory.PriceCycleSQL("p") + ` cy
  WHERE x.to_due_at IS NOT NULL
    AND x.created_at < ` + last + ` AND x.created_at <= ` + asOf + ` AND (x.closed_at IS NULL OR x.closed_at >= ` + first + `)` + changes + `
  UNION ALL
  SELECT mv.subscription_id, mv.subscription_id, pi.id, mv.created_at, NULL::timestamptz, p.currency,
         least(mv.unit_mrr::numeric * mv.quantity, 1000000000000000)::bigint
  FROM ` + mrrhistory.MigrationMovesSQL(m) + ` mv
  JOIN billing.subscription_items pi ON pi.merchant_id = ` + m + ` AND pi.subscription_id = mv.subscription_id AND pi.is_primary AND pi.removed_at IS NULL
  JOIN billing.prices p ON p.merchant_id = ` + m + ` AND p.id = mv.price_id
  WHERE mv.created_at < ` + last + ` AND mv.created_at <= ` + asOf + changes + `
), l AS MATERIALIZED (
  SELECT l.subscription_id, l.subscription_item_id, l.currency, l.occurred_at, l.delta
  FROM mrr_ln l
  WHERE l.merchant_id = ` + m + ` AND l.occurred_at < ` + last + ` AND l.occurred_at <= ` + asOf + lines + `
    AND l.subscription_id IN (SELECT subscription_id FROM c UNION SELECT subscription_id FROM ch)
), g AS MATERIALIZED (
  SELECT l.currency, width_bucket(v.at, ` + e + `::timestamptz[]) AS k, sum(v.amount) AS amount
  FROM c JOIN l ON l.subscription_id = c.subscription_id
  CROSS JOIN LATERAL (VALUES (greatest(c.decided_at, l.occurred_at), l.delta), (c.reversed_at, -l.delta)) v(at, amount)
  WHERE v.at IS NOT NULL AND v.at <= ` + asOf + ` AND (c.reversed_at IS NULL OR c.reversed_at > greatest(c.decided_at, l.occurred_at))
  GROUP BY 1, 2
), dl AS (
  SELECT l.subscription_id, l.subscription_item_id, l.currency, width_bucket(l.occurred_at, ` + e + `::timestamptz[]) AS k, sum(l.delta) AS delta
  FROM l
  WHERE EXISTS (SELECT 1 FROM ch WHERE ch.subscription_id = l.subscription_id AND ch.subscription_item_id = l.subscription_item_id AND ch.currency = l.currency)
  GROUP BY 1, 2, 3, 4
), d AS MATERIALIZED (
  SELECT v.k, v.currency, sum(greatest(v.level - v.target, 0)) AS amount
  FROM (
    SELECT e.k, ch.id, ch.currency, ch.target, sum(dl.delta) AS level
    FROM unnest(` + e + `::timestamptz[]) WITH ORDINALITY AS e(edge, k)
    JOIN ch ON ch.created_at < e.edge AND (ch.closed_at IS NULL OR ch.closed_at >= e.edge)
    JOIN dl ON dl.subscription_id = ch.subscription_id AND dl.subscription_item_id = ch.subscription_item_id AND dl.currency = ch.currency AND dl.k < e.k
    WHERE NOT EXISTS (SELECT 1 FROM c WHERE c.subscription_id = ch.subscription_id AND c.decided_at < e.edge
      AND (c.reversed_at IS NULL OR c.reversed_at >= e.edge))
    GROUP BY e.k, ch.id, ch.currency, ch.target
  ) v
  GROUP BY 1, 2
)
SELECT ` + sel + `,
       (COALESCE((SELECT sum(x.amount) FROM g x WHERE x.k < e.k` + own + `), 0)
        + COALESCE((SELECT sum(x.amount) FROM d x WHERE x.k = e.k` + own + `), 0))::bigint AS m_committed_loss
FROM ` + from
	return stmt{family: FamCommitted, sql: sql, args: b.args, leaves: leaves, hasTime: true, snapshot: true}, nil
}

// rolling30dStart returns the instant 30 calendar days before end in zone when
// end is a local midnight, or 30*24h before end otherwise, so a rolling 30d
// daily series ending on plan.To aligns exactly with a Last:"30d" headline.
func rolling30dStart(end time.Time, zone *time.Location) time.Time {
	if end.Equal(calendarutil.DateStart(end, zone)) {
		y, m, d := end.In(zone).Date()
		return calendarutil.DayStart(y, m, d-30, zone).UTC()
	}
	return end.Add(-30 * 24 * time.Hour).UTC()
}

// compileCommittedNRR computes customer-level cohort-to-end Committed MRR
// retention (SUM(COALESCE(cmrr_end, 0)) / SUM(cmrr_start) over all customers
// with cmrr_start > 0 at window start, including within-window reactivations).
// Headline queries (no time grouping) evaluate [plan.From, plan.To); daily,
// hourly, and weekly time series evaluate a rolling 30-day window ending at
// each bucket's end (matching the 30-day headline on plan.To); monthly,
// quarterly, and yearly series evaluate each period [bucket_start, bucket_end).
// Uses a single width_bucket pass over persisted Layer-2 tables, collapsing
// customers untouched across all window edges into one per-currency scalar.
func compileCommittedNRR(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	if len(leaves) == 0 {
		return stmt{}, fmt.Errorf("metrics: committed_nrr has no leaves (registry bug)")
	}
	for _, l := range leaves {
		if l.Name != "committed_nrr_base" && l.Name != "committed_nrr_retained" {
			return stmt{}, fmt.Errorf("metrics: committed_nrr has no leaf %s (registry bug)", l.Name)
		}
	}
	var labels, starts, ends []time.Time
	if !plan.HasTime {
		labels = []time.Time{plan.To}
		starts = []time.Time{plan.From}
		ends = []time.Time{plan.To}
	} else {
		labels = plan.Buckets
		ends = bucketEnds(plan)
		starts = make([]time.Time, len(labels))
		rolling := plan.Grain == "day" || plan.Grain == "hour" || plan.Grain == "week"
		zone := plan.zone()
		for i := range labels {
			if rolling {
				starts[i] = rolling30dStart(ends[i], zone)
			} else {
				starts[i] = labels[i]
			}
		}
	}
	if len(labels) == 0 {
		return stmt{}, fmt.Errorf("metrics: committed_nrr has no window")
	}

	edges := make([]time.Time, 0, len(starts)+len(ends))
	edges = append(edges, starts...)
	edges = append(edges, ends...)
	sort.Slice(edges, func(i, j int) bool { return edges[i].Before(edges[j]) })
	edges = slices.CompactFunc(edges, func(x, y time.Time) bool { return x.Equal(y) })
	edgeIdx := make(map[int64]int32, len(edges))
	for i, t := range edges {
		edgeIdx[t.UnixMicro()] = int32(i + 1)
	}
	ks := make([]int32, len(labels))
	ke := make([]int32, len(labels))
	for i := range labels {
		ks[i] = edgeIdx[starts[i].UnixMicro()]
		ke[i] = edgeIdx[ends[i].UnixMicro()]
	}

	b := &binder{}
	m, e := b.arg(merchantID), b.arg(edges)
	first, last, asOf := b.arg(edges[0]), b.arg(edges[len(edges)-1]), b.arg(plan.AsOf)
	mvCur, linesCur, changesCur := "", "", ""
	if f := plan.Filters["currency"]; f != nil {
		in := b.arg(f)
		mvCur = " AND m.currency = ANY(" + in + ")"
		linesCur = " AND l.currency = ANY(" + in + ")"
		changesCur = " AND p.currency = ANY(" + in + ")"
	}
	byCur := slices.Contains(plan.Dims, "currency")
	var outSel []string
	outSel = append(outSel, "w.bucket AS bucket")
	if byCur {
		outSel = append(outSel, "cur.currency AS dim_currency")
	}
	for _, l := range leaves {
		var expr string
		if l.Name == "committed_nrr_base" {
			if byCur {
				expr = "(COALESCE(sc.cmrr, 0) + COALESCE(dyn.base, 0))::bigint"
			} else {
				expr = "COALESCE(sum(COALESCE(sc.cmrr, 0) + COALESCE(dyn.base, 0)), 0)::bigint"
			}
		} else {
			if byCur {
				expr = "(COALESCE(sc.cmrr, 0) + COALESCE(dyn.retained, 0))::bigint"
			} else {
				expr = "COALESCE(sum(COALESCE(sc.cmrr, 0) + COALESCE(dyn.retained, 0)), 0)::bigint"
			}
		}
		outSel = append(outSel, expr+" AS m_"+l.Name)
	}

	sql := `WITH c AS MATERIALIZED (
  SELECT sc.subscription_id, sc.decided_at - interval '1 microsecond' AS decided_at, sc.reversed_at - interval '1 microsecond' AS reversed_at
  FROM mrr_ep_items sc
  WHERE sc.merchant_id = ` + m + ` AND sc.decided_at <= ` + last + ` AND sc.decided_at <= ` + asOf + `
), ch AS MATERIALIZED (
  SELECT x.id, x.subscription_id, x.subscription_item_id, x.created_at, x.closed_at, p.currency,
         CASE WHEN x.to_price_id IS NULL AND x.to_quantity IS NULL THEN 0::bigint
              ELSE least(` + mrrhistory.UnitMRRSQL("p", "cy") + ` * greatest(COALESCE(x.to_quantity, si.quantity), 1), 1000000000000000)::bigint END AS target
  FROM (SELECT c.id, c.subscription_id, COALESCE(c.subscription_item_id, pi.id) AS subscription_item_id,
               c.occurred_at AS created_at, c.to_price_id, c.to_quantity, c.to_due_at,
               lead(c.occurred_at) OVER (PARTITION BY c.subscription_id, COALESCE(c.subscription_item_id, pi.id) ORDER BY c.id) AS closed_at
        FROM billing.subscription_changes c
        JOIN billing.subscription_items pi ON pi.merchant_id = c.merchant_id AND pi.subscription_id = c.subscription_id AND pi.is_primary AND pi.removed_at IS NULL
        WHERE c.merchant_id = ` + m + ` AND c.kind = 'pending_change') x
  JOIN billing.subscription_items si ON si.merchant_id = ` + m + ` AND si.id = x.subscription_item_id
  JOIN billing.prices p ON p.merchant_id = ` + m + ` AND p.id = COALESCE(x.to_price_id, si.price_id)
  CROSS JOIN LATERAL ` + mrrhistory.PriceCycleSQL("p") + ` cy
  WHERE x.to_due_at IS NOT NULL
    AND x.created_at < ` + last + ` AND x.created_at <= ` + asOf + ` AND (x.closed_at IS NULL OR x.closed_at >= ` + first + `)` + changesCur + `
  UNION ALL
  SELECT mv.subscription_id, mv.subscription_id, pi.id, mv.created_at, NULL::timestamptz, p.currency,
         least(mv.unit_mrr::numeric * mv.quantity, 1000000000000000)::bigint
  FROM ` + mrrhistory.MigrationMovesSQL(m) + ` mv
  JOIN billing.subscription_items pi ON pi.merchant_id = ` + m + ` AND pi.subscription_id = mv.subscription_id AND pi.is_primary AND pi.removed_at IS NULL
  JOIN billing.prices p ON p.merchant_id = ` + m + ` AND p.id = mv.price_id
  WHERE mv.created_at < ` + last + ` AND mv.created_at <= ` + asOf + changesCur + `
), l AS MATERIALIZED (
  SELECT l.subscription_id, l.subscription_item_id, l.customer_id, l.currency, l.occurred_at, l.delta
  FROM mrr_ln l
  WHERE l.merchant_id = ` + m + ` AND l.occurred_at < ` + last + ` AND l.occurred_at <= ` + asOf + linesCur + `
    AND l.subscription_id IN (SELECT subscription_id FROM c UNION SELECT subscription_id FROM ch)
), ev_b AS MATERIALIZED (
  SELECT raw.customer_id, raw.currency, raw.k, sum(raw.delta)::bigint AS delta
  FROM (
    SELECT m.customer_id, m.currency, width_bucket(m.occurred_at, ` + e + `::timestamptz[]) AS k, m.delta
    FROM mrr_mv m
    WHERE m.merchant_id = ` + m + ` AND m.occurred_at < ` + last + ` AND m.occurred_at <= ` + asOf + mvCur + `
    UNION ALL
    SELECT l.customer_id, l.currency, width_bucket(v.at, ` + e + `::timestamptz[]) AS k, -v.amount AS delta
    FROM c JOIN l ON l.subscription_id = c.subscription_id
    CROSS JOIN LATERAL (VALUES (greatest(c.decided_at, l.occurred_at), l.delta), (c.reversed_at, -l.delta)) v(at, amount)
    WHERE v.at IS NOT NULL AND v.at < ` + last + ` AND v.at <= ` + asOf + `
      AND (c.reversed_at IS NULL OR c.reversed_at > greatest(c.decided_at, l.occurred_at))
  ) raw
  GROUP BY 1, 2, 3
  HAVING sum(raw.delta) <> 0
), dl AS (
  SELECT l.subscription_id, l.subscription_item_id, l.customer_id, l.currency,
         width_bucket(l.occurred_at, ` + e + `::timestamptz[]) AS k, sum(l.delta)::bigint AS delta
  FROM l
  WHERE EXISTS (SELECT 1 FROM ch WHERE ch.subscription_id = l.subscription_id AND ch.subscription_item_id = l.subscription_item_id AND ch.currency = l.currency)
  GROUP BY 1, 2, 3, 4, 5
), d_b AS MATERIALIZED (
  SELECT v.customer_id, v.currency, v.k, sum(greatest(v.level - v.target, 0))::bigint AS loss
  FROM (
    SELECT e.k, dl.customer_id, ch.id, ch.currency, ch.target, sum(dl.delta) AS level
    FROM unnest(` + e + `::timestamptz[]) WITH ORDINALITY AS e(edge, k)
    JOIN ch ON ch.created_at < e.edge AND (ch.closed_at IS NULL OR ch.closed_at >= e.edge)
    JOIN dl ON dl.subscription_id = ch.subscription_id AND dl.subscription_item_id = ch.subscription_item_id AND dl.currency = ch.currency AND dl.k < e.k
    WHERE NOT EXISTS (SELECT 1 FROM c WHERE c.subscription_id = ch.subscription_id AND c.decided_at < e.edge
      AND (c.reversed_at IS NULL OR c.reversed_at >= e.edge))
    GROUP BY e.k, dl.customer_id, ch.id, ch.currency, ch.target
  ) v
  GROUP BY 1, 2, 3
  HAVING sum(greatest(v.level - v.target, 0)) > 0
), touched AS MATERIALIZED (
  SELECT customer_id, currency FROM ev_b WHERE k >= 1
  UNION
  SELECT customer_id, currency FROM d_b
), static_cur AS MATERIALIZED (
  SELECT ev.currency, sum(ev.delta)::bigint AS cmrr
  FROM ev_b ev
  WHERE ev.k = 0 AND ev.delta > 0
    AND NOT EXISTS (SELECT 1 FROM touched t WHERE t.customer_id = ev.customer_id AND t.currency = ev.currency)
  GROUP BY ev.currency
), t_runs AS MATERIALIZED (
  SELECT r.customer_id, r.currency,
         r.k + 1 AS k_from,
         COALESCE(lead(r.k + 1) OVER (PARTITION BY r.customer_id, r.currency ORDER BY r.k), ` + fmt.Sprint(len(edges)+1) + `) AS k_to,
         sum(r.delta) OVER (PARTITION BY r.customer_id, r.currency ORDER BY r.k ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)::bigint AS base_cmrr
  FROM ev_b r
  JOIN touched t ON t.customer_id = r.customer_id AND t.currency = r.currency
), w AS MATERIALIZED (
  SELECT bucket, ks, ke
  FROM unnest(` + b.arg(labels) + `::timestamptz[], ` + b.arg(ks) + `::int4[], ` + b.arg(ke) + `::int4[]) AS w(bucket, ks, ke)
), dyn AS (
  SELECT w.bucket, rs.currency,
         sum(greatest(rs.base_cmrr - COALESCE(ds.loss, 0), 0))::bigint AS base,
         sum(greatest(COALESCE(re.base_cmrr, 0) - COALESCE(de.loss, 0), 0))::bigint AS retained
  FROM w
  JOIN t_runs rs ON rs.k_from <= w.ks AND w.ks < rs.k_to AND rs.base_cmrr > 0
  LEFT JOIN d_b ds ON ds.customer_id = rs.customer_id AND ds.currency = rs.currency AND ds.k = w.ks
  LEFT JOIN t_runs re ON re.customer_id = rs.customer_id AND re.currency = rs.currency AND re.k_from <= w.ke AND w.ke < re.k_to
  LEFT JOIN d_b de ON de.customer_id = rs.customer_id AND de.currency = rs.currency AND de.k = w.ke
  WHERE rs.base_cmrr - COALESCE(ds.loss, 0) > 0
  GROUP BY 1, 2
), cur AS (
  SELECT currency FROM static_cur UNION SELECT currency FROM dyn
)
SELECT ` + strings.Join(outSel, ",\n       ") + `
FROM w`
	if byCur {
		sql += `
CROSS JOIN cur
LEFT JOIN static_cur sc ON sc.currency = cur.currency
LEFT JOIN dyn ON dyn.bucket = w.bucket AND dyn.currency = cur.currency`
	} else {
		sql += `
LEFT JOIN cur ON true
LEFT JOIN static_cur sc ON sc.currency = cur.currency
LEFT JOIN dyn ON dyn.bucket = w.bucket AND dyn.currency = cur.currency
GROUP BY w.bucket`
	}
	return stmt{family: FamCommittedNRR, sql: sql, args: b.args, leaves: leaves, hasTime: true, snapshot: true}, nil
}

// compileCohort reads the movements by the cohort month (their cohort_at)
// and the months since it, in the merchant's zone: a cohort's value at the
// end of month k is its movements through that month. Its size is its
// gross starting members for basis subscribers, and the gross starting MRR of
// cohort starters at cohort_at for basis mrr. The cohorts are the months the
// range starts.
func compileCohort(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	if isCohortLTVLeaves(leaves) {
		return compileCohortLTV(plan, merchantID, leaves)
	}
	b := &binder{}
	zone := b.arg(plan.zone().String())
	merchant, from, to, asOf := b.arg(merchantID), b.arg(plan.From), b.arg(plan.To), b.arg(plan.AsOf)
	// By product, the units' movements from the lines; grouped, each
	// product's cohorts apart.
	source, sc, groupF, groupA, u := "mrr_mv", productScope{}, "1, 2, 3", "1, 2", ""
	union := !byCurrency(plan)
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
		if d == "product_id" || d == "product_group" || (union && d == "currency") {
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
	for _, m := range leaves {
		switch m.Name {
		case "cohort_value":
			sel = append(sel, "CASE WHEN "+basis+" = 'mrr' THEN g.cum_amount ELSE g.cum_logos END AS m_cohort_value")
		case "cohort_size":
			sel = append(sel, "CASE WHEN "+basis+" = 'mrr' THEN g.mrr_size ELSE g.sub_size END AS m_cohort_size")
		case "cohort_members":
			sel = append(sel, "g.sub_size AS m_cohort_members")
		default:
			return stmt{}, fmt.Errorf("metrics: cohort has no leaf %s (registry bug)", m.Name)
		}
	}
	with, amount := "", "SUM(m.delta)::bigint"
	startMRR := "COALESCE(SUM(m.delta) FILTER (WHERE m.occurred_at = m.cohort_at), 0)::bigint"
	if union {
		source = "lm"
		with = "lm AS MATERIALIZED (\n" + subscriberMovements(plan, b, sc, merchant, to, asOf) + "\n), "
		amount = "0::bigint"
		startMRR = "0::bigint"
	} else if source == "lm" {
		with = "lm AS MATERIALIZED (\n" + lineMovements(sc, merchant, to, asOf) + "\n), "
	}
	part := "g.currency" + sc.unit("g") + ", g.cohort"
	sql := `WITH ` + with + `f AS (
	SELECT m.currency` + sc.unit("m") + `, date_trunc('month', m.cohort_at, ` + zone + `) AS cohort,
	       GREATEST(date_trunc('month', m.occurred_at, ` + zone + `), date_trunc('month', m.cohort_at, ` + zone + `)) AS month,
	       SUM(m.logo_delta)::bigint AS logos, ` + amount + ` AS amount
	FROM ` + source + ` m
	WHERE m.merchant_id = ` + merchant + ` AND m.cohort_at >= ` + from + ` AND m.cohort_at < ` + to + ` AND m.occurred_at < ` + to + ` AND m.occurred_at <= ` + asOf + `
	GROUP BY ` + groupF + `
), a AS (
	SELECT m.currency` + sc.unit("m") + `, date_trunc('month', m.cohort_at, ` + zone + `) AS cohort,
	       count(DISTINCT m.customer_id)::bigint AS members,
	       ` + startMRR + ` AS start_mrr
	FROM ` + source + ` m
	WHERE m.merchant_id = ` + merchant + ` AND m.cohort_at >= ` + from + ` AND m.cohort_at < ` + to + ` AND m.occurred_at <= ` + asOf + `
	GROUP BY ` + groupA + `
), g0 AS (
	SELECT k.currency` + sc.unit("k") + `, k.cohort, to_char(k.cohort AT TIME ZONE ` + zone + `, 'YYYY-MM') AS cohort_label, mm.n,
	       ((k.cohort AT TIME ZONE ` + zone + `) + make_interval(months => mm.n)) AT TIME ZONE ` + zone + ` AS month
	FROM (SELECT currency` + u + `, cohort FROM f UNION SELECT currency` + u + `, cohort FROM a) k
	CROSS JOIN LATERAL generate_series(0, LEAST(1200, GREATEST(0,
	       ((EXTRACT(YEAR FROM (` + to + `::timestamptz AT TIME ZONE ` + zone + `))::int - EXTRACT(YEAR FROM (k.cohort AT TIME ZONE ` + zone + `))::int) * 12
	        + (EXTRACT(MONTH FROM (` + to + `::timestamptz AT TIME ZONE ` + zone + `))::int - EXTRACT(MONTH FROM (k.cohort AT TIME ZONE ` + zone + `))::int) + 1)))) mm(n)
	WHERE ((k.cohort AT TIME ZONE ` + zone + `) + make_interval(months => mm.n)) AT TIME ZONE ` + zone + ` < ` + to + `
), g AS (
	SELECT g.currency` + sc.unit("g") + `, g.cohort, g.cohort_label, g.n, g.month,
	       SUM(COALESCE(f.logos, 0)) OVER (PARTITION BY ` + part + ` ORDER BY g.n ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)::bigint AS cum_logos,
	       SUM(COALESCE(f.amount, 0)) OVER (PARTITION BY ` + part + ` ORDER BY g.n ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)::bigint AS cum_amount,
	       COALESCE(a.start_mrr, 0)::bigint AS mrr_size,
	       COALESCE(a.members, 0)::bigint AS sub_size
	FROM g0 g
	LEFT JOIN f ON f.currency = g.currency AND f.cohort = g.cohort` + sc.same("f", "g") + ` AND f.month = g.month
	LEFT JOIN a ON a.currency = g.currency AND a.cohort = g.cohort` + sc.same("a", "g") + `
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

// compileRisk is at-risk MRR and at-risk subscribers at each edge: before the
// as-of instant, the episodes open there (reason any counts a subscription
// once); from it on, what state says now. Grouped by risk_reason, each reason
// apart; filtered to reasons, each subscription/customer once among them (its
// status reasons are exclusive, and card_expiring and delinquent are read now
// only).
func compileRisk(plan *Plan, merchantID uuid.UUID, leaves []*Measure, del delinquentSet) (stmt, error) {
	if len(leaves) == 0 {
		return stmt{}, fmt.Errorf("metrics: risk has no leaves (registry bug)")
	}
	hasSubs := false
	for _, l := range leaves {
		switch l.Name {
		case "mrr_at_risk":
		case "subscribers_at_risk":
			hasSubs = true
		default:
			return stmt{}, fmt.Errorf("metrics: risk has no leaf %s (registry bug)", l.Name)
		}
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
		pastDims := map[string]string{"currency": "x.currency", "risk_reason": "x.reason", "product_id": "'prod_' || x.product_id::text", "product_group": productGroupKey("x")}
		fromSub := `(SELECT e.merchant_id, e.subscription_id, e.customer_id, e.currency, e.product_id, e.reason, e.at, e.amount FROM mrr_rk e
    WHERE e.merchant_id = ` + m + ` AND e.at < ` + last + ` AND ` + reason + `) x`
		if !hasSubs {
			src := snapshotSource{
				from:     fromSub,
				merchant: "x.merchant_id", at: "x.at",
				dims: pastDims,
			}
			sql, err := snapshotSQL(plan, b, m, src, leaves, func(l *Measure) string { return l.Expr }, past)
			if err != nil {
				return stmt{}, err
			}
			parts = append(parts, sql)
		} else {
			sql, err := compileRiskPastWithSubscribers(plan, b, m, fromSub, pastDims, leaves, past)
			if err != nil {
				return stmt{}, err
			}
			parts = append(parts, sql)
		}
	}
	if len(now) > 0 {
		risk := mrrhistory.RiskNowSQL("mrr_now_items", b.arg(del.customers), b.arg(del.currencies), b.arg(del.since))
		grouped := slices.Contains(plan.Dims, "risk_reason")
		cols, product := "r.customer_id, r.currency", ""
		if byProducts(plan) {
			cols += ", 'prod_' || r.product_id::text AS product_id, " + productGroupKey("r") + " AS product_group"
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
		for _, l := range leaves {
			switch l.Name {
			case "mrr_at_risk":
				sel = append(sel, "COALESCE(sum(x.amount), 0)::bigint AS m_mrr_at_risk")
			case "subscribers_at_risk":
				sel = append(sel, "COUNT(DISTINCT x.customer_id)::bigint AS m_subscribers_at_risk")
			}
		}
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
	if len(parts) == 0 {
		return stmt{}, fmt.Errorf("metrics: risk has no edge")
	}
	// One part stays bare: onLog folds its WITH into the log's, where a
	// parenthesized one would be a second WITH.
	sql := parts[0]
	if len(parts) > 1 {
		sql = "(" + strings.Join(parts, ")\nUNION ALL\n(") + ")"
	}
	return stmt{family: FamRisk, sql: sql, args: b.args, leaves: leaves, hasTime: true, snapshot: true}, nil
}

// compileRiskPastWithSubscribers evaluates past risk edges at customer grain so
// subscribers_at_risk counts distinct customers with net positive at-risk MRR
// at each edge (and mrr_at_risk sums their MRR when requested alongside it).
func compileRiskPastWithSubscribers(plan *Plan, b *binder, merchant, fromSub string, dims map[string]string, leaves []*Measure, edges []time.Time) (string, error) {
	e := b.arg(edges)
	where := []string{"x.merchant_id = " + merchant, "x.at < " + b.arg(edges[len(edges)-1]), "x.at <= " + b.arg(plan.AsOf)}
	for _, d := range sortedFilterDims(plan.Filters) {
		expr, ok := dims[d]
		if !ok {
			return "", fmt.Errorf("metrics: risk lacks filter dimension %s (registry bug)", d)
		}
		where = append(where, expr+" = ANY("+b.arg(plan.Filters[d])+")")
	}
	gsel := []string{"x.customer_id"}
	gby := []string{"1"}
	csel := []string{"e.edge", "g.customer_id"}
	cby := []string{"1", "2"}
	var dsel, cOn, osel, oby []string
	cOn = append(cOn, "c.edge = e.edge")
	for _, d := range plan.Dims {
		expr, ok := dims[d]
		if !ok {
			return "", fmt.Errorf("metrics: risk lacks dimension %s (registry bug)", d)
		}
		n := len(dsel)
		col := fmt.Sprintf("d%d", n)
		gsel = append(gsel, fmt.Sprintf("%s AS %s", expr, col))
		gby = append(gby, fmt.Sprint(len(gsel)))
		csel = append(csel, "g."+col)
		cby = append(cby, fmt.Sprint(len(csel)))
		dsel = append(dsel, col)
		cOn = append(cOn, fmt.Sprintf("c.%s = d.%s", col, col))
		osel = append(osel, fmt.Sprintf("d.%s AS dim_%s", col, d))
		oby = append(oby, "d."+col)
	}
	gsel = append(gsel, "width_bucket(x.at, "+e+"::timestamptz[]) AS k")
	gby = append(gby, fmt.Sprint(len(gsel)))
	gsel = append(gsel, "sum(x.amount) AS amt")
	csel = append(csel, "sum(g.amt) AS mrr")
	for _, l := range leaves {
		switch l.Name {
		case "mrr_at_risk":
			osel = append(osel, "COALESCE(sum(c.mrr), 0)::bigint AS m_mrr_at_risk")
		case "subscribers_at_risk":
			osel = append(osel, "COUNT(c.customer_id)::bigint AS m_subscribers_at_risk")
		}
	}
	d := "(SELECT 1 AS one) d"
	if len(dsel) > 0 {
		d = "(SELECT DISTINCT " + strings.Join(dsel, ", ") + " FROM g) d"
	}
	return "WITH g AS (\n  SELECT " + strings.Join(gsel, ", ") +
		"\n  FROM " + fromSub +
		"\n  WHERE " + strings.Join(where, " AND ") +
		"\n  GROUP BY " + strings.Join(gby, ", ") +
		"\n), c AS (\n  SELECT " + strings.Join(csel, ", ") +
		"\n  FROM unnest(" + e + "::timestamptz[]) WITH ORDINALITY AS e(edge, k)" +
		"\n  JOIN g ON g.k < e.k" +
		"\n  GROUP BY " + strings.Join(cby, ", ") +
		"\n  HAVING sum(g.amt) > 0\n)" +
		"\nSELECT " + strings.Join(append([]string{"e.edge AS bucket"}, osel...), ", ") +
		"\nFROM unnest(" + e + "::timestamptz[]) AS e(edge)\nCROSS JOIN " + d +
		"\nLEFT JOIN c ON " + strings.Join(cOn, " AND ") +
		"\nGROUP BY " + strings.Join(append([]string{"e.edge"}, oby...), ", "), nil
}
