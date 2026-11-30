package metrics

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
)

// MemberStates are the member_state values, in the order a breakdown shows
// them.
var MemberStates = []string{"new", "stable", "leaving", "at_risk", "unknown", "no_subscription"}

// memberRanks is the state of each rank memberSegments assigns, in precedence
// order: a member is in the first that holds. at_risk: dunning, a card
// expiring before the renewal, or delinquent. leaving: a decided cancel.
// unknown: an unverified subscription. new: a subscription's first period,
// first ever or returning. unknown: a first period that cannot be told. stable:
// a later period. no_subscription: grants, comps and one-off purchases.
var memberRanks = []string{"at_risk", "leaving", "unknown", "new", "new", "unknown", "stable", "no_subscription"}

// memberStateRanks are the ranks of the states in f, every rank when f is nil.
func memberStateRanks(f []string) []int {
	var ranks []int
	for i, s := range memberRanks {
		if f == nil || slices.Contains(f, s) {
			ranks = append(ranks, i+1)
		}
	}
	return ranks
}

// subscriptionHistory is each named subscription's status over time from its
// recorded transitions. Before its first record it reads its own dates: the
// first recorded status, a cancel only from its decision when recorded.
const subscriptionHistory = `tr AS MATERIALIZED (
  SELECT t.subscription_id, t.occurred_at AS a, t.to_status AS status,
         COALESCE(lead(t.occurred_at) OVER (PARTITION BY t.subscription_id ORDER BY t.occurred_at, t.id), 'infinity') AS b,
         row_number() OVER (PARTITION BY t.subscription_id ORDER BY t.occurred_at, t.id) AS n
  FROM billing.subscription_status_transitions t
  WHERE t.merchant_id = @m AND t.subscription_id IN (SELECT s.id FROM s)
), hist AS MATERIALIZED (
  SELECT tr.subscription_id, tr.a, tr.b, tr.status FROM tr
  UNION ALL
  SELECT tr.subscription_id, '-infinity', CASE WHEN tr.status = 'canceled' AND s.canceled_at < tr.a THEN s.canceled_at ELSE tr.a END,
         CASE WHEN tr.status <> 'canceled' THEN tr.status WHEN s.canceled_at IS NULL THEN 'canceled' ELSE 'active' END
  FROM tr JOIN s ON s.id = tr.subscription_id WHERE tr.n = 1
  UNION ALL
  SELECT tr.subscription_id, s.canceled_at, tr.a, 'canceled'
  FROM tr JOIN s ON s.id = tr.subscription_id WHERE tr.n = 1 AND tr.status = 'canceled' AND s.canceled_at < tr.a
)`

// compileMembers counts the customers holding access at each edge (an edge
// after the query's instant reads it), each in one member_state. A member's
// state changes only where one of its facts does: a window opens or closes,
// a subscription's status moves, its card's version changes, it becomes
// delinquent. Between those points the state holds, so each stretch is read
// once and counted at the edges it covers by its start and end. By product,
// each customer's holding of each product is a member of its own.
func compileMembers(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	if len(leaves) != 1 || leaves[0].Name != "members" {
		return stmt{}, fmt.Errorf("metrics: members compiles members alone (registry bug)")
	}
	b := &binder{}
	m := b.arg(merchantID)
	edges, asOf := b.arg(snapshotEdges(plan, leaves)), b.arg(plan.AsOf)
	sc := bindProducts(plan, b)
	var ranks []string
	for _, r := range memberStateRanks(plan.Filters["member_state"]) {
		ranks = append(ranks, fmt.Sprint(r))
	}
	sel, group := []string{"u.edge AS bucket"}, []string{"1"}
	for _, d := range plan.Dims {
		switch d {
		case "member_state":
			sel = append(sel, "("+b.arg(memberRanks)+"::text[])[grid.rank] AS dim_member_state")
		case "product_id":
			sel = append(sel, "'prod_' || grid.product_id::text AS dim_product_id")
		default:
			return stmt{}, fmt.Errorf("metrics: members lacks dimension %s (registry bug)", d)
		}
		group = append(group, fmt.Sprint(len(sel)))
	}
	pr, prJoin, prOn, prGroup := "", "", "", ""
	if sc.by {
		pr, prJoin, prOn, prGroup = ", pr.product_id", "\n  CROSS JOIN (SELECT DISTINCT st.product_id FROM st) pr", " AND a.product_id = pr.product_id", ", 3"
	}
	sql := memberSegments(edges, asOf, sc) + `, dl AS (
  SELECT width_bucket(st.p - interval '1 microsecond', g.edges) + 1 AS i, st.rank` + sc.unit("st") + `, 1 AS d FROM st, g
  UNION ALL
  SELECT width_bucket(st.q - interval '1 microsecond', g.edges) + 1, st.rank` + sc.unit("st") + `, -1 FROM st, g WHERE st.q <> 'infinity'
), grid AS (
  SELECT n.m, rk.rank` + pr + `, sum(COALESCE(a.d, 0)) OVER (PARTITION BY rk.rank` + pr + ` ORDER BY n.m) AS n
  FROM g CROSS JOIN generate_series(1, cardinality(g.edges)) n(m) CROSS JOIN unnest(ARRAY[` + strings.Join(ranks, ", ") + `]::int[]) rk(rank)` + prJoin + `
  LEFT JOIN (SELECT dl.i, dl.rank` + sc.unit("dl") + `, sum(dl.d) AS d FROM dl GROUP BY 1, 2` + prGroup + `) a ON a.i = n.m AND a.rank = rk.rank` + prOn + `
)
SELECT ` + strings.Join(sel, ", ") + `, COALESCE(sum(grid.n), 0)::bigint AS m_members
FROM unnest(` + edges + `::timestamptz[]) WITH ORDINALITY AS u(edge, k)
JOIN e ON e.k = u.k
CROSS JOIN g
LEFT JOIN grid ON grid.m = array_position(g.edges, e.at)
GROUP BY ` + strings.Join(group, ", ")
	return stmt{family: FamMembers, sql: strings.ReplaceAll(sql, "@m", m), args: b.args, leaves: leaves, hasTime: true, snapshot: true}, nil
}

// memberSegments is the CTEs through st: each customer's stretches between
// the edges' first and last instant (an edge after the query's instant reads
// it) over which its member_state holds, its rank (memberRanks' order, from
// 1), and opening: the windows beginning at its start all have no recorded
// start. sc scopes the windows read to its products and, by product, makes
// each customer's holding of each product a member of its own: its state
// from that product's windows and subscriptions.
func memberSegments(edges, asOf string, sc productScope) string {
	return `WITH e AS (
  SELECT u.k, least(u.edge, ` + asOf + `) AS at FROM unnest(` + edges + `::timestamptz[]) WITH ORDINALITY AS u(edge, k)
), g AS (
  SELECT array_agg(DISTINCT e.at ORDER BY e.at) AS edges, min(e.at) AS lo, max(e.at) AS hi FROM e
), w AS MATERIALIZED (
  SELECT x.customer_id` + sc.unit("x") + `, x.source_type, x.subscription_id, x.starts_at AS a, x.closes_at AS b, x.ends_at AS renews, x.start_unknown
  FROM (
    SELECT pa.customer_id, pa.product_id, pa.source_type, pa.starts_at, pa.ends_at,
           CASE WHEN pa.source_type IN ('subscription', 'grace') THEN pa.source_id::uuid END AS subscription_id,
           least(COALESCE(pa.ends_at, 'infinity'), COALESCE(pa.revoked_at, 'infinity')) AS closes_at,
           (SELECT gr.starts_at IS NULL FROM billing.grants gr WHERE gr.merchant_id = pa.merchant_id AND gr.customer_id = pa.customer_id AND gr.id = pa.grant_id) AS start_unknown
    FROM billing.product_access pa, g
    WHERE pa.merchant_id = @m AND pa.deleted_at IS NULL AND pa.starts_at <= g.hi AND (pa.ends_at IS NOT NULL OR pa.revoked_at IS NOT NULL)` + sc.in("pa") + `
      AND least(COALESCE(pa.ends_at, 'infinity'), COALESCE(pa.revoked_at, 'infinity')) > g.lo
    UNION ALL
    SELECT pa.customer_id, pa.product_id, pa.source_type, pa.starts_at, pa.ends_at,
           CASE WHEN pa.source_type IN ('subscription', 'grace') THEN pa.source_id::uuid END, 'infinity',
           (SELECT gr.starts_at IS NULL FROM billing.grants gr WHERE gr.merchant_id = pa.merchant_id AND gr.customer_id = pa.customer_id AND gr.id = pa.grant_id)
    FROM billing.product_access pa, g
    WHERE pa.merchant_id = @m AND pa.deleted_at IS NULL AND pa.ends_at IS NULL AND pa.revoked_at IS NULL AND pa.starts_at <= g.hi` + sc.in("pa") + `
  ) x
  WHERE x.starts_at < x.closes_at
    AND EXISTS (SELECT 1 FROM billing.product_entitlements pe WHERE pe.merchant_id = @m AND pe.product_id = x.product_id)
), s AS MATERIALIZED (
  SELECT x.id, x.started_at, x.canceled_at, x.collection_policy,
         CASE WHEN x.collection_policy IN ('engine', 'nmi_schedule') THEN COALESCE(x.payment_method_id, ms.default_payment_method_id) END AS method
  FROM billing.subscriptions x
  LEFT JOIN billing.prices pr ON pr.merchant_id = x.merchant_id AND pr.id = x.price_id
  LEFT JOIN billing.money_settings ms ON ms.merchant_id = x.merchant_id AND ms.customer_id = x.customer_id AND ms.currency = pr.currency
   AND x.collection_policy = 'engine' AND x.payment_method_id IS NULL AND x.rail IN ('nmi', 'stripe')
  WHERE x.merchant_id = @m AND x.id IN (SELECT w.subscription_id FROM w)
), rd AS MATERIALIZED (
  SELECT d.subscription_id, d.declined_at AS a, COALESCE(d.settled_at, 'infinity') AS b
  FROM billing.renewal_declines d
  WHERE d.merchant_id = @m AND d.subscription_id IN (SELECT w.subscription_id FROM w)
), ` + subscriptionHistory + `, cards AS MATERIALIZED (
  SELECT v.payment_method_id AS method, v.effective_at AS a,
         COALESCE(lead(v.effective_at) OVER (PARTITION BY v.payment_method_id ORDER BY v.effective_at, v.id), 'infinity') AS b,
         (make_date(v.card_exp_year, v.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' AS expires_at
  FROM billing.payment_method_versions v
  WHERE v.merchant_id = @m AND v.payment_method_id IN (SELECT s.method FROM s)
), c AS MATERIALIZED (
  SELECT m.customer_id` + sc.unit("m") + `, least(fa.first_at, fs.first_at) AS first_at, COALESCE(fs.unknown_start, false) AS unknown_start, d.entered_at AS delinquent_at
  FROM (SELECT DISTINCT w.customer_id` + sc.unit("w") + ` FROM w) m
  CROSS JOIN LATERAL (SELECT min(pa.starts_at) AS first_at FROM billing.product_access pa
    WHERE pa.merchant_id = @m AND pa.customer_id = m.customer_id AND pa.deleted_at IS NULL` + sc.same("pa", "m") + sc.in("pa") + `) fa
  CROSS JOIN LATERAL (SELECT min(x.started_at) AS first_at, bool_or(x.started_at IS NULL) AS unknown_start FROM billing.subscriptions x
    WHERE x.merchant_id = @m AND x.customer_id = m.customer_id AND x.deleted_at IS NULL` + sc.same("x", "m") + sc.in("x") + `) fs
  LEFT JOIN LATERAL (SELECT min(d.entered_at) AS entered_at FROM billing.customer_delinquency d
    WHERE d.merchant_id = @m AND d.customer_id = m.customer_id AND d.state = 'delinquent') d ON true
), pts AS (
  SELECT DISTINCT p.customer_id` + sc.unit("p") + `, greatest(p.at, g.lo) AS at
  FROM (
    SELECT w.customer_id` + sc.unit("w") + `, w.a AS at FROM w
    UNION ALL SELECT w.customer_id` + sc.unit("w") + `, w.b FROM w
    UNION ALL SELECT w.customer_id` + sc.unit("w") + `, h.a FROM w JOIN hist h ON h.subscription_id = w.subscription_id AND h.a > w.a AND h.a < w.b
    UNION ALL SELECT w.customer_id` + sc.unit("w") + `, cv.a FROM w JOIN s ON s.id = w.subscription_id JOIN cards cv ON cv.method = s.method AND cv.a > w.a AND cv.a < w.b
    UNION ALL SELECT w.customer_id` + sc.unit("w") + `, x.at FROM w JOIN rd ON rd.subscription_id = w.subscription_id CROSS JOIN LATERAL (VALUES (rd.a), (rd.b)) x(at)
      WHERE x.at > w.a AND x.at < w.b
    UNION ALL SELECT c.customer_id` + sc.unit("c") + `, c.delinquent_at FROM c WHERE c.delinquent_at IS NOT NULL
  ) p, g
  WHERE p.at <= g.hi
), seg AS (
  SELECT pts.customer_id` + sc.unit("pts") + `, pts.at AS p, COALESCE(lead(pts.at) OVER (PARTITION BY pts.customer_id` + sc.unit("pts") + ` ORDER BY pts.at), 'infinity') AS q FROM pts
), st AS (
  SELECT seg.customer_id` + sc.unit("seg") + `, seg.p, seg.q,
         COALESCE(bool_and(w.start_unknown) FILTER (WHERE w.a = seg.p), false) AS opening,
         least(min(CASE
      WHEN h.status IN ('past_due', 'awaiting_method') THEN 1
      WHEN w.source_type = 'subscription' AND h.status <> 'canceled' AND cv.expires_at <= w.renews
        AND NOT (h.status = 'unverified' AND s.collection_policy IN ('nmi_schedule', 'provider')) THEN 1
      WHEN w.source_type = 'subscription' AND h.status IN ('active', 'unverified')
        AND EXISTS (SELECT 1 FROM rd WHERE rd.subscription_id = w.subscription_id AND rd.a <= seg.p AND rd.b > seg.p) THEN 1
      WHEN h.status = 'canceled' THEN 2
      WHEN h.status = 'unverified' THEN 3
      WHEN w.source_type = 'subscription' AND w.start_unknown THEN 6
      WHEN w.source_type = 'subscription' AND w.a <= s.started_at THEN
        CASE WHEN c.first_at < s.started_at THEN 5 WHEN c.unknown_start THEN 6 ELSE 4 END
      WHEN w.subscription_id IS NOT NULL THEN 7
      ELSE 8 END), CASE WHEN c.delinquent_at <= seg.p THEN 1 END) AS rank
  FROM seg
  JOIN w ON w.customer_id = seg.customer_id` + sc.same("w", "seg") + ` AND w.a <= seg.p AND w.b > seg.p
  JOIN c ON c.customer_id = seg.customer_id` + sc.same("c", "seg") + `
  LEFT JOIN s ON s.id = w.subscription_id
  LEFT JOIN hist h ON h.subscription_id = w.subscription_id AND h.a <= seg.p AND h.b > seg.p
  LEFT JOIN cards cv ON cv.method = s.method AND cv.a <= seg.p AND cv.b > seg.p
  GROUP BY seg.customer_id` + sc.unit("seg") + `, seg.p, seg.q, c.delinquent_at
)`
}

// compileMemberStateMoves is net_new_members by member_state: each
// customer's entries into a state less its leaves of it in the range, from
// its stretches. A run of access beginning is an entry into its first state,
// unless it opens on windows of unrecorded start (an opening, no entry); a
// change of state within a run is a leave of one and an entry into the next;
// a run ending is a leave. The stretches start a microsecond before the
// range, so its first instant's changes are its own.
func compileMemberStateMoves(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	if len(leaves) != 1 || leaves[0].Name != "net_new_members" {
		return stmt{}, fmt.Errorf("metrics: member moves compile net_new_members alone (registry bug)")
	}
	b := &binder{}
	m := b.arg(merchantID)
	edges, asOf := b.arg([]time.Time{plan.From.Add(-time.Microsecond), plan.To}), b.arg(plan.AsOf)
	from, to := b.arg(plan.From), b.arg(plan.To)
	sc := bindProducts(plan, b)
	var sel, group, where []string
	if plan.HasTime {
		sel, group = append(sel, "date_trunc("+b.arg(plan.Grain)+", x.at, "+b.arg(plan.zone().String())+") AS bucket"), append(group, "1")
	}
	for _, d := range plan.Dims {
		switch d {
		case "member_state":
			sel = append(sel, "("+b.arg(memberRanks)+"::text[])[x.rank] AS dim_member_state")
		case "product_id":
			sel = append(sel, "'prod_' || x.product_id::text AS dim_product_id")
		default:
			return stmt{}, fmt.Errorf("metrics: member moves lack dimension %s (registry bug)", d)
		}
		group = append(group, fmt.Sprint(len(sel)))
	}
	if f := plan.Filters["member_state"]; f != nil {
		where = append(where, "x.rank = ANY("+b.arg(memberStateRanks(f))+"::int[])")
	}
	sel = append(sel, "COALESCE(sum(x.d), 0)::bigint AS m_net_new_members")
	where = append(where, "x.at >= "+from, "x.at < "+to, "x.at <= "+asOf)
	unit := "st.customer_id" + sc.unit("st")
	sql := memberSegments(edges, asOf, sc) + `, run AS (
  SELECT st.p, st.q, st.rank, st.opening, g.lo` + sc.unit("st") + `,
         lag(st.q) OVER (PARTITION BY ` + unit + ` ORDER BY st.p) AS prev_q,
         lag(st.rank) OVER (PARTITION BY ` + unit + ` ORDER BY st.p) AS prev_rank,
         lead(st.p) OVER (PARTITION BY ` + unit + ` ORDER BY st.p) AS next_p
  FROM st, g
), x AS (
  SELECT run.p AS at, run.rank, 1 AS d` + sc.unit("run") + ` FROM run
   WHERE run.p > run.lo AND (CASE WHEN run.prev_q = run.p THEN run.prev_rank <> run.rank ELSE NOT run.opening END)
  UNION ALL
  SELECT run.p, run.prev_rank, -1` + sc.unit("run") + ` FROM run WHERE run.p > run.lo AND run.prev_q = run.p AND run.prev_rank <> run.rank
  UNION ALL
  SELECT run.q, run.rank, -1` + sc.unit("run") + ` FROM run WHERE run.q <> 'infinity' AND run.next_p IS DISTINCT FROM run.q
)
SELECT ` + strings.Join(sel, ", ") + `
FROM x
WHERE ` + strings.Join(where, " AND ")
	if len(group) > 0 {
		sql += "\nGROUP BY " + strings.Join(group, ", ")
	}
	return stmt{family: FamMemberMoves, sql: strings.ReplaceAll(sql, "@m", m), args: b.args, leaves: leaves, hasTime: plan.HasTime}, nil
}

// compileUnconfirmed is the MRR at each edge of the subscriptions unverified
// there, awaiting their provider or unconfirmed by a read (any ever recorded
// unverified: a record dated after the query's instant by another clock still
// says what it was before): each one's movement
// lines before the edge while its status history has it unverified, summed as
// events (each line from the later of it and the stretch's start, less at the
// stretch's end) before each edge, as committed MRR sums its cancels.
func compileUnconfirmed(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	if len(leaves) != 1 || leaves[0].Name != "unconfirmed_mrr" {
		return stmt{}, fmt.Errorf("metrics: unconfirmed compiles unconfirmed_mrr alone (registry bug)")
	}
	edges := snapshotEdges(plan, leaves)
	b := &binder{}
	m, e := b.arg(merchantID), b.arg(edges)
	last, asOf := b.arg(edges[len(edges)-1]), b.arg(plan.AsOf)
	lines := ""
	if f := plan.Filters["currency"]; f != nil {
		lines = " AND l.currency = ANY(" + b.arg(f) + ")"
	}
	sel, from, own := "e.edge AS bucket", "unnest("+e+"::timestamptz[]) WITH ORDINALITY AS e(edge, k)", ""
	if slices.Contains(plan.Dims, "currency") {
		sel += ", cur.currency AS dim_currency"
		from += "\nCROSS JOIN (SELECT DISTINCT currency FROM ev) cur"
		own = " AND x.currency = cur.currency"
	}
	sql := `WITH s AS MATERIALIZED (
  SELECT DISTINCT t.subscription_id AS id, x.canceled_at
  FROM billing.subscription_status_transitions t
  JOIN billing.subscriptions x ON x.merchant_id = t.merchant_id AND x.id = t.subscription_id
  WHERE t.merchant_id = @m AND t.to_status = 'unverified'
), ` + subscriptionHistory + `, u AS (
  SELECT h.subscription_id, h.a, CASE WHEN h.b > ` + asOf + ` THEN 'infinity' ELSE h.b END AS b
  FROM hist h WHERE h.status = 'unverified' AND h.a <= ` + asOf + `
), ev AS (
  SELECT l.currency, width_bucket(v.at, ` + e + `::timestamptz[]) AS k, sum(v.amount) AS amount
  FROM u JOIN billing.mrr_movement_lines l ON l.merchant_id = @m AND l.subscription_id = u.subscription_id
    AND l.occurred_at < ` + last + ` AND l.occurred_at <= ` + asOf + lines + `
  CROSS JOIN LATERAL (VALUES (greatest(u.a, l.occurred_at), l.delta), (u.b, -l.delta)) v(at, amount)
  WHERE greatest(u.a, l.occurred_at) < u.b AND v.at <> 'infinity'
  GROUP BY 1, 2
)
SELECT ` + sel + `,
       COALESCE((SELECT sum(x.amount) FROM ev x WHERE x.k < e.k` + own + `), 0)::bigint AS m_unconfirmed_mrr
FROM ` + from
	return stmt{family: FamUnconfirmed, sql: strings.ReplaceAll(sql, "@m", m), args: b.args, leaves: leaves, hasTime: true, snapshot: true}, nil
}

// memberMovesSQL is each customer's joins and leaves of holding access: the
// runs of the union of its live windows of products granting a key. A run's
// start is an opening when no window of a recorded start begins there.
var memberMovesSQL = memberMoves(productScope{})

// memberMoves is memberMovesSQL scoped by sc: by product, each customer's
// runs of holding each product; filtered, of holding any of its products
// (sc.only, a placeholder bound by the caller).
func memberMoves(sc productScope) string {
	return `SELECT r.merchant_id, r.customer_id` + sc.unit("r") + `, x.at, x.delta, x.opening
  FROM (
    SELECT pa.merchant_id, pa.customer_id` + sc.unit("pa") + `,
           range_agg(tstzrange(pa.starts_at, least(COALESCE(pa.ends_at, 'infinity'), COALESCE(pa.revoked_at, 'infinity')), '[)')) AS held
    FROM billing.product_access pa
    WHERE pa.deleted_at IS NULL` + sc.in("pa") + `
      AND pa.starts_at < least(COALESCE(pa.ends_at, 'infinity'), COALESCE(pa.revoked_at, 'infinity'))
      AND EXISTS (SELECT 1 FROM billing.product_entitlements pe WHERE pe.merchant_id = pa.merchant_id AND pe.product_id = pa.product_id)
    GROUP BY pa.merchant_id, pa.customer_id` + sc.unit("pa") + `
  ) r
  CROSS JOIN LATERAL unnest(r.held) AS run(span)
  CROSS JOIN LATERAL (VALUES
    (lower(run.span), 1, NOT EXISTS (SELECT 1 FROM billing.product_access k
       JOIN billing.grants g ON g.merchant_id = k.merchant_id AND g.customer_id = k.customer_id AND g.id = k.grant_id
       WHERE k.merchant_id = r.merchant_id AND k.customer_id = r.customer_id AND k.deleted_at IS NULL` + sc.same("k", "r") + sc.in("k") + `
         AND k.starts_at = lower(run.span) AND g.starts_at IS NOT NULL)),
    (upper(run.span), -1, false)) AS x(at, delta, opening)
  WHERE x.at < 'infinity'`
}

// productScope is how a query reads products: by product_id (by) each
// customer's holding of each product counts apart; a product_id filter
// (only, the bound placeholder of its ids) keeps those products' facts alone.
type productScope struct {
	by   bool
	only string
}

// bindProducts is plan's product scope, its filter bound in b.
func bindProducts(plan *Plan, b *binder) productScope {
	sc := productScope{by: slices.Contains(plan.Dims, "product_id")}
	if ids := filteredProducts(plan); ids != nil {
		sc.only = b.arg(ids)
	}
	return sc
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

// unit is alias's product column when each product counts apart.
func (sc productScope) unit(alias string) string {
	if !sc.by {
		return ""
	}
	return ", " + alias + ".product_id"
}

// same matches a's product to b's when each product counts apart.
func (sc productScope) same(a, b string) string {
	if !sc.by {
		return ""
	}
	return " AND " + a + ".product_id = " + b + ".product_id"
}

// in keeps alias's rows of the filtered products.
func (sc productScope) in(alias string) string {
	if sc.only == "" {
		return ""
	}
	return " AND " + alias + ".product_id = ANY(" + sc.only + "::uuid[])"
}

// compileMemberMoves is net_new_members scoped by product: the member runs
// of each product or of the filtered ones, as a flow.
func compileMemberMoves(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	scoped := *plan
	scoped.Filters = maps.Clone(plan.Filters)
	delete(scoped.Filters, "product_id")
	sc, ids := productScope{by: slices.Contains(plan.Dims, "product_id")}, filteredProducts(plan)
	if ids != nil {
		sc.only = "@products"
	}
	spec := families[FamMemberMoves]
	spec.From = "(" + memberMoves(sc) + ") mm"
	spec.DimExprs = map[string]string{"product_id": `'prod_' || mm.product_id::text`}
	st, err := compileFlow(&scoped, merchantID, FamMemberMoves, spec, leaves)
	if err != nil || ids == nil {
		return st, err
	}
	st.args = append(st.args, ids)
	st.sql = strings.ReplaceAll(st.sql, "@products", fmt.Sprintf("$%d", len(st.args)))
	return st, nil
}
