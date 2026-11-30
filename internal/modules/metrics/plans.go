package metrics

import (
	"fmt"
	"slices"
	"strings"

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
