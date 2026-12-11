package metrics

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
)

// productScope is how a query reads products. By product_id or
// product_group (by) each customer's holding of each counts apart, its key
// the column product of the derived rows (key); a product_id filter (only)
// or product_group filter (groups), each a bound placeholder, keeps those
// products' facts alone.
type productScope struct {
	by, only, groups string
}

// productGroupKey is the product_group of alias's product_id: its tier group, whose
// tiers are one product, else the product.
func productGroupKey(alias string) string {
	return productGroupOf(alias+".merchant_id", alias+".product_id")
}

// productGroupOf is the product_group of the product the expressions name.
func productGroupOf(merchant, product string) string {
	return `(SELECT COALESCE('tier_group:' || p.tier_group, 'prod_' || p.id::text) FROM billing.products p WHERE p.merchant_id = ` +
		merchant + ` AND p.id = ` + product + `)`
}

// bindProducts is plan's product scope, its filters bound in b.
func bindProducts(plan *Plan, b *binder) productScope {
	sc := productScope{by: productDim(plan)}
	if ids := filteredProducts(plan); ids != nil {
		sc.only = b.arg(ids)
	}
	if f := plan.Filters["product_group"]; f != nil {
		sc.groups = b.arg(f)
	}
	return sc
}

// productDim is the product dimension plan groups by: product_id, else
// product_group, else none.
func productDim(plan *Plan) string {
	for _, d := range []string{"product_id", "product_group"} {
		if slices.Contains(plan.Dims, d) {
			return d
		}
	}
	return ""
}

// filteredProducts are the ids of plan's product_id filter, nil without one.
func filteredProducts(plan *Plan) []uuid.UUID {
	f := plan.Filters["product_id"]
	if f == nil {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(f))
	for _, v := range f {
		if id, err := billing.ParseProductID(v); err == nil {
			ids = append(ids, id.UUID())
		}
	}
	return ids
}

// key is the unit key of a table row alias (merchant_id, product_id).
func (sc productScope) key(alias string) string {
	if sc.by == "product_group" {
		return productGroupKey(alias)
	}
	return "'prod_' || " + alias + ".product_id::text"
}

// keyCol selects a table row's unit key as product when each counts apart.
func (sc productScope) keyCol(alias string) string {
	if sc.by == "" {
		return ""
	}
	return ", " + sc.key(alias) + " AS product"
}

// unit is a derived row's unit key column when each counts apart.
func (sc productScope) unit(alias string) string {
	if sc.by == "" {
		return ""
	}
	return ", " + alias + ".product"
}

// same matches two derived rows' unit keys when each counts apart.
func (sc productScope) same(a, b string) string {
	if sc.by == "" {
		return ""
	}
	return " AND " + a + ".product = " + b + ".product"
}

// in keeps a table row alias's rows of the filtered products.
func (sc productScope) in(alias string) string { return sc.inGroup(alias, productGroupKey(alias)) }

// inGroup is in with group the row's product_group.
func (sc productScope) inGroup(alias, group string) string {
	out := ""
	if sc.only != "" {
		out += " AND " + alias + ".product_id = ANY(" + sc.only + "::uuid[])"
	}
	if sc.groups != "" {
		out += " AND " + group + " = ANY(" + sc.groups + "::text[])"
	}
	return out
}

// byProducts reports a query grouping or filtering by product.
func byProducts(plan *Plan) bool { return byDim(plan, "product_id") || byDim(plan, "product_group") }

// withoutProducts is plan with no product filter: for a statement whose
// source applies it.
func withoutProducts(plan *Plan) *Plan {
	scoped := *plan
	scoped.Filters = maps.Clone(plan.Filters)
	delete(scoped.Filters, "product_id")
	delete(scoped.Filters, "product_group")
	return &scoped
}

// lineMovements is the MRR movements of units, read from the lines (mrr_ln)
// in mrr_mv's columns (and product by product). A unit is a customer
// in a currency, its MRR the lines of the scope's products, or by product a
// customer's holding of one product. Its lines at one instant are one
// movement of the kind a customer's would be: new the first time it gains
// MRR from none, reactivation after, churn to none, correction for a prune.
// A first gain is a reactivation too where its customer's first
// movement in the currency was one (it paid for an earlier subscription no
// MRR records). A move between products a unit holds both of is no movement. The lines are read from the first
// before hi and by asOf, so each unit's MRR before a movement and its cohort
// (its first MRR) are its own. Its id is the customer's movement it is part
// of (a line's own where it stands alone).
func lineMovements(sc productScope, merchant, hi, asOf string) string {
	unit := "x.merchant_id, x.customer_id" + sc.unit("x")
	// A line's product group from its product, joined once.
	key, products, in := sc.keyCol("l"), "", sc.in("l")
	if sc.by == "product_group" || sc.groups != "" {
		group := "COALESCE('tier_group:' || p.tier_group, 'prod_' || l.product_id::text)"
		products, in = "\n            LEFT JOIN billing.products p ON p.merchant_id = l.merchant_id AND p.id = l.product_id", sc.inGroup("l", group)
		if sc.by == "product_group" {
			key = ", " + group + " AS product"
		}
	}
	return `SELECT y.merchant_id, y.id, y.customer_id` + sc.unit("y") + `, y.currency, y.occurred_at, y.delta, y.mrr_before, y.logo_delta, y.cause, y.cohort_at,
       (y.active > 0)::int - (y.active - y.logo_delta > 0)::int AS customer_logo_delta,
       CASE WHEN y.cause = 'prune' THEN 'correction'
            WHEN y.mrr_before = 0 THEN CASE WHEN y.n > 1 OR y.returned THEN 'reactivation' ELSE 'new' END
            WHEN y.mrr_before + y.delta = 0 THEN 'churn' WHEN y.delta > 0 THEN 'expansion' ELSE 'contraction' END AS kind,
       CASE WHEN y.mrr_before > 0 AND y.mrr_before + y.delta = 0 AND y.cause <> 'prune'
            THEN y.cause IN ('canceled', 'merchant_canceled') END AS voluntary
  FROM (
    SELECT x.*, sum(x.logo_delta) OVER (PARTITION BY ` + unit + ` ORDER BY x.occurred_at, x.currency ROWS UNBOUNDED PRECEDING) AS active
    FROM (
      SELECT x.*, (x.mrr_before + x.delta > 0)::int - (x.mrr_before > 0)::int AS logo_delta
      FROM (
        SELECT x.*, COALESCE(sum(x.delta) OVER w, 0) AS mrr_before, row_number() OVER w AS n,
               min(x.occurred_at) OVER (PARTITION BY ` + unit + `, x.currency) AS cohort_at
        FROM (
          SELECT l.merchant_id, l.customer_id` + sc.unit("l") + `, l.currency, l.occurred_at, sum(l.delta) AS delta,
                 (array_agg(l.cause ORDER BY l.cause = 'upgrade' DESC, abs(l.delta) DESC, l.subscription_id))[1] AS cause,
                 COALESCE((array_agg(l.movement_id) FILTER (WHERE l.movement_id IS NOT NULL))[1], (array_agg(l.id ORDER BY l.id))[1]) AS id,
                 bool_or(rb.id IS NOT NULL) AS returned
          FROM (
            SELECT l.merchant_id, l.id, l.subscription_id, l.customer_id, l.movement_id, l.currency, l.occurred_at, l.delta, l.cause` + key + `
            FROM mrr_ln l` + products + `
            WHERE l.merchant_id = ` + merchant + ` AND l.occurred_at < ` + hi + ` AND l.occurred_at <= ` + asOf + in + `
          ) l
          LEFT JOIN (
            SELECT v.id FROM (
              SELECT v.id, v.kind, row_number() OVER (PARTITION BY v.customer_id, v.currency ORDER BY v.occurred_at, v.id) AS n
              FROM mrr_mv v
              WHERE v.merchant_id = ` + merchant + ` AND v.occurred_at < ` + hi + ` AND v.occurred_at <= ` + asOf + `
            ) v WHERE v.kind = 'reactivation' AND v.n = 1
          ) rb ON rb.id = l.movement_id
          GROUP BY l.merchant_id, l.customer_id` + sc.unit("l") + `, l.currency, l.occurred_at
          HAVING sum(l.delta) <> 0
        ) x
        WINDOW w AS (PARTITION BY ` + unit + `, x.currency ORDER BY x.occurred_at ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)
      ) x
    ) x
  ) y`
}

// placeholders binds a compiled statement's named placeholders at its end:
// for a family source built before its statement's arguments are numbered.
func placeholders(st stmt, named map[string]any) stmt {
	for _, name := range slices.Sorted(maps.Keys(named)) {
		st.args = append(st.args, named[name])
		st.sql = strings.ReplaceAll(st.sql, name, fmt.Sprintf("$%d", len(st.args)))
	}
	return st
}

// compileLineFlow is a flow of the MRR movements scoped by product: the
// units' movements read from the lines (lineMovements).
func compileLineFlow(plan *Plan, merchantID uuid.UUID, fam Family, spec familySpec, leaves []*Measure) (stmt, error) {
	sc, named := scopeNamed(plan), map[string]any{"@lm_merchant": merchantID, "@lm_hi": plan.To, "@lm_as_of": plan.AsOf}
	if ids := filteredProducts(plan); ids != nil {
		named["@lm_products"] = ids
	}
	if f := plan.Filters["product_group"]; f != nil {
		named["@lm_groups"] = f
	}
	spec.From = "(" + lineMovements(sc, "@lm_merchant", "@lm_hi", "@lm_as_of") + ") m"
	st, err := compileFlow(withoutProducts(plan), merchantID, fam, spec, leaves)
	if err != nil {
		return st, err
	}
	return placeholders(st, named), nil
}

// lineSource is the snapshot source of the units' movements scoped by
// plan's products, its arguments bound in b.
func lineSource(plan *Plan, b *binder, merchant string, hi any) snapshotSource {
	sc := bindProducts(plan, b)
	return snapshotSource{from: "(" + lineMovements(sc, merchant, b.arg(hi), b.arg(plan.AsOf)) + ") m", merchant: "m.merchant_id", at: "m.occurred_at",
		dims: map[string]string{"currency": "m.currency", "product_id": "m.product", "product_group": "m.product"}}
}

// pspUnitLines collapses item-level mrr_ln rows into one row per
// (customer, [product], currency, psp, occurred_at), carrying the customer's
// running mrr_before on that PSP and customer-scoped subscriber_delta (+1 when
// the customer gains recurring revenue from none on that PSP, -1 when they lose
// all recurring revenue on that PSP).
func pspUnitLines(sc productScope, merchant, hi, asOf string) string {
	key, products, in := sc.keyCol("l"), "", sc.in("l")
	if sc.by == "product_group" || sc.groups != "" {
		group := "COALESCE('tier_group:' || p.tier_group, 'prod_' || l.product_id::text)"
		products, in = "\n          LEFT JOIN billing.products p ON p.merchant_id = l.merchant_id AND p.id = l.product_id", sc.inGroup("l", group)
		if sc.by == "product_group" {
			key = ", " + group + " AS product"
		}
	}
	unit := "g.customer_id" + sc.unit("g")
	return `SELECT x.merchant_id, x.id, x.customer_id, x.movement_id, x.currency` + sc.unit("x") + `, x.occurred_at,
       x.delta, x.mrr_before,
       ((x.mrr_before + x.delta) > 0)::int - (x.mrr_before > 0)::int AS subscriber_delta,
       x.cause, x.psp_id
  FROM (
    SELECT g.*,
           COALESCE(sum(g.delta) OVER (PARTITION BY ` + unit + `, g.currency, g.psp_id ORDER BY g.occurred_at, g.id ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING), 0)::bigint AS mrr_before
    FROM (
      SELECT l.merchant_id,
             COALESCE((array_agg(l.movement_id ORDER BY l.movement_id) FILTER (WHERE l.movement_id IS NOT NULL))[1], (array_agg(l.id ORDER BY l.id))[1]) AS id,
             l.customer_id,
             (array_agg(l.movement_id ORDER BY l.movement_id) FILTER (WHERE l.movement_id IS NOT NULL))[1] AS movement_id,
             l.currency` + sc.unit("l") + `, l.occurred_at,
             sum(l.delta)::bigint AS delta,
             (array_agg(l.cause ORDER BY l.cause = 'upgrade' DESC, abs(l.delta) DESC, l.subscription_id, l.subscription_item_id))[1] AS cause,
             s.psp_id
      FROM (
        SELECT l.merchant_id, l.id, l.subscription_id, l.subscription_item_id, l.customer_id, l.movement_id, l.currency, l.occurred_at, l.delta, l.cause` + key + `
        FROM mrr_ln l` + products + `
        WHERE l.merchant_id = ` + merchant + ` AND l.occurred_at < ` + hi + ` AND l.occurred_at <= ` + asOf + in + `
      ) l
      JOIN billing.subscriptions s ON s.merchant_id = l.merchant_id AND s.id = l.subscription_id
      GROUP BY l.merchant_id, l.customer_id, l.currency` + sc.unit("l") + `, l.occurred_at, s.psp_id
      HAVING sum(l.delta) <> 0
    ) g
  ) x`
}

// pspLineSource is the snapshot source for by-PSP MRR queries, optionally
// scoped by product.
func pspLineSource(plan *Plan, b *binder, merchant string, hi any) snapshotSource {
	sc := productScope{}
	if byProducts(plan) {
		sc = bindProducts(plan, b)
	}
	return snapshotSource{
		from:     "(" + pspUnitLines(sc, merchant, b.arg(hi), b.arg(plan.AsOf)) + ") l",
		merchant: "l.merchant_id",
		at:       "l.occurred_at",
		dims:     map[string]string{"currency": "l.currency", "product_id": "l.product", "product_group": "l.product", "psp": "'psp_' || l.psp_id::text"},
	}
}

// scopeNamed is plan's product scope with its filters as the named
// placeholders @lm_products and @lm_groups (placeholders binds them).
func scopeNamed(plan *Plan) productScope {
	sc := productScope{by: productDim(plan)}
	if plan.Filters["product_id"] != nil {
		sc.only = "@lm_products"
	}
	if plan.Filters["product_group"] != nil {
		sc.groups = "@lm_groups"
	}
	return sc
}
