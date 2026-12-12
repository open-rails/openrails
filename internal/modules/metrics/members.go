package metrics

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/modules/mrrhistory"
)

// MemberStates are the member_state values, in the order a breakdown shows
// them.
var MemberStates = []string{"new", "returning", "stable", "leaving", "at_risk", "unknown", "no_subscription"}

// memberRanks is the state of each rank memberSegments assigns, in precedence
// order: a member is in the first that holds. at_risk: dunning, a card
// expiring before the renewal (without post-expiry billing continuity), or
// delinquent. leaving: a decided cancel. unknown: an unverified subscription.
// new: a customer's first subscription period. returning: a returning
// customer's first period on a new subscription. stable: a later period.
// no_subscription: grants, comps and one-off purchases.
var memberRanks = []string{"at_risk", "leaving", "unknown", "new", "returning", "stable", "no_subscription"}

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
// recorded status changes. Before its first record it reads its own dates: an
// unverified import was active before it landed, a cancel runs from its
// decision (or its recorded end when decided earlier without a decision date),
// and other statuses hold before their first record.
const subscriptionHistory = `tr AS MATERIALIZED (
  SELECT t.subscription_id, t.occurred_at AS a,
         CASE WHEN t.to_status = 'active' AND t.cancel_type IS NOT NULL AND t.decision IS DISTINCT FROM 'notice_disputed' THEN 'ended'
              ELSE t.to_status END AS status,
         COALESCE(lead(t.occurred_at) OVER (PARTITION BY t.subscription_id ORDER BY t.occurred_at, t.id), 'infinity') AS b,
         row_number() OVER (PARTITION BY t.subscription_id ORDER BY t.occurred_at, t.id) AS n
  FROM billing.subscription_changes t
  WHERE t.merchant_id = @m AND t.kind = 'status' AND t.subscription_id IN (SELECT s.id FROM s)
), hist AS MATERIALIZED (
  SELECT tr.subscription_id, tr.a, tr.b, tr.status FROM tr
  UNION ALL
  SELECT tr.subscription_id, '-infinity',
         CASE WHEN tr.status = 'ended' AND COALESCE(s.canceled_at, s.ended_at) < tr.a THEN COALESCE(s.canceled_at, s.ended_at) ELSE tr.a END,
         CASE WHEN tr.status <> 'ended' THEN tr.status
              WHEN s.canceled_at IS NOT NULL THEN 'active'
              WHEN s.ended_at IS NOT NULL AND s.ended_at < tr.a THEN 'active'
              ELSE 'ended' END
  FROM tr JOIN s ON s.id = tr.subscription_id WHERE tr.n = 1
  UNION ALL
  SELECT tr.subscription_id, COALESCE(s.canceled_at, s.ended_at), tr.a, 'ended'
  FROM tr JOIN s ON s.id = tr.subscription_id
  WHERE tr.n = 1 AND tr.status = 'ended' AND COALESCE(s.canceled_at, s.ended_at) < tr.a
)`

// clampedBounds returns the min and max of least(edge, asOf) across edges,
// or nil when edges is empty (matching SQL min/max over an empty set).
func clampedBounds(edges []time.Time, asOf time.Time) (lo, hi *time.Time) {
	if len(edges) == 0 {
		return nil, nil
	}
	clamp := func(t time.Time) time.Time {
		if t.After(asOf) {
			return asOf
		}
		return t
	}
	minT := clamp(edges[0])
	maxT := minT
	for _, t := range edges[1:] {
		c := clamp(t)
		if c.Before(minT) {
			minT = c
		}
		if c.After(maxT) {
			maxT = c
		}
	}
	return &minT, &maxT
}

// compileMembers counts the customers holding access at each edge (an edge
// after the query's instant reads it), each in one member_state. A member's
// state changes only where one of its facts does: a window opens or closes,
// a subscription's status moves, its card is saved, it becomes
// delinquent. Between those points the state holds, so each stretch is read
// once and counted at the edges it covers by its start and end. By product,
// each customer's holding of each product is a member of its own. When
// member_state is neither a dimension nor a filter, merged access runs suffice
// without reading subscriptions, status history, cards, or delinquency.
func compileMembers(plan *Plan, merchantID uuid.UUID, leaves []*Measure, del delinquentSet) (stmt, error) {
	if len(leaves) != 1 || leaves[0].Name != "members" {
		return stmt{}, fmt.Errorf("metrics: members compiles members alone (registry bug)")
	}
	b := &binder{}
	m := b.arg(merchantID)
	edgeTimes := snapshotEdges(plan, leaves)
	loT, hiT := clampedBounds(edgeTimes, plan.AsOf)
	edges, asOf := b.arg(edgeTimes), b.arg(plan.AsOf)
	lo, hi := b.arg(loT), b.arg(hiT)
	sc := bindProducts(plan, b)
	byState := byDim(plan, "member_state")
	sel, group := []string{"u.edge AS bucket"}, []string{"1"}
	for _, d := range plan.Dims {
		switch d {
		case "member_state":
			sel = append(sel, "("+b.arg(memberRanks)+"::text[])[grid.rank] AS dim_member_state")
		case "product_id", "product_group":
			sel = append(sel, "grid.product AS dim_"+d)
		default:
			return stmt{}, fmt.Errorf("metrics: members lacks dimension %s (registry bug)", d)
		}
		group = append(group, fmt.Sprint(len(sel)))
	}
	var sql string
	if !byState {
		pr, prJoin, prOn, prGroup, prPart := "", "", "", "", ""
		if sc.by != "" {
			pr, prJoin, prOn, prGroup, prPart = ", pr.product", "\n  CROSS JOIN (SELECT DISTINCT runs.product FROM runs) pr", " AND a.product = pr.product", ", 2", "PARTITION BY pr.product "
		}
		sql = memberRuns(edges, asOf, lo, hi, sc) + `, dl AS (
  SELECT width_bucket(greatest(runs.a, ` + lo + `::timestamptz) - interval '1 microsecond', g.edges) + 1 AS i` + sc.unit("runs") + `, 1 AS d FROM runs, g
  UNION ALL
  SELECT width_bucket(runs.b - interval '1 microsecond', g.edges) + 1` + sc.unit("runs") + `, -1 FROM runs, g WHERE runs.b <= ` + hi + `::timestamptz
), grid AS (
  SELECT n.m` + pr + `, sum(COALESCE(a.d, 0)) OVER (` + prPart + `ORDER BY n.m) AS n
  FROM g CROSS JOIN generate_series(1, cardinality(g.edges)) n(m)` + prJoin + `
  LEFT JOIN (SELECT dl.i` + sc.unit("dl") + `, sum(dl.d) AS d FROM dl GROUP BY 1` + prGroup + `) a ON a.i = n.m` + prOn + `
)`
	} else {
		var ranks []string
		for _, r := range memberStateRanks(plan.Filters["member_state"]) {
			ranks = append(ranks, fmt.Sprint(r))
		}
		pr, prJoin, prOn, prGroup := "", "", "", ""
		if sc.by != "" {
			pr, prJoin, prOn, prGroup = ", pr.product", "\n  CROSS JOIN (SELECT DISTINCT st.product FROM st) pr", " AND a.product = pr.product", ", 3"
		}
		sql = memberSegments(edges, asOf, lo, hi, sc, b.arg(del.customers), b.arg(del.since)) + `, dl AS (
  SELECT width_bucket(st.p - interval '1 microsecond', g.edges) + 1 AS i, st.rank` + sc.unit("st") + `, 1 AS d FROM st, g
  UNION ALL
  SELECT width_bucket(st.q - interval '1 microsecond', g.edges) + 1, st.rank` + sc.unit("st") + `, -1 FROM st, g WHERE st.q <> 'infinity'
), grid AS (
  SELECT n.m, rk.rank` + pr + `, sum(COALESCE(a.d, 0)) OVER (PARTITION BY rk.rank` + pr + ` ORDER BY n.m) AS n
  FROM g CROSS JOIN generate_series(1, cardinality(g.edges)) n(m) CROSS JOIN unnest(ARRAY[` + strings.Join(ranks, ", ") + `]::int[]) rk(rank)` + prJoin + `
  LEFT JOIN (SELECT dl.i, dl.rank` + sc.unit("dl") + `, sum(dl.d) AS d FROM dl GROUP BY 1, 2` + prGroup + `) a ON a.i = n.m AND a.rank = rk.rank` + prOn + `
)`
	}
	sql += `
SELECT ` + strings.Join(sel, ", ") + `, COALESCE(sum(grid.n), 0)::bigint AS m_members
FROM unnest(` + edges + `::timestamptz[]) WITH ORDINALITY AS u(edge, k)
JOIN e ON e.k = u.k
CROSS JOIN g
LEFT JOIN grid ON grid.m = array_position(g.edges, e.at)
GROUP BY ` + strings.Join(group, ", ")
	return stmt{family: FamMembers, sql: strings.ReplaceAll(sql, "@m", m), args: b.args, leaves: leaves, hasTime: true, snapshot: true}, nil
}

// memberWindows is the CTEs through w: the edges (an edge after the query's
// instant reads it), their first and last instant, and each live access
// window of a product granting a key overlapping them, of sc's products.
func memberWindows(edges, asOf, lo, hi string, sc productScope) string {
	return `WITH e AS (
  SELECT u.k, least(u.edge, ` + asOf + `) AS at FROM unnest(` + edges + `::timestamptz[]) WITH ORDINALITY AS u(edge, k)
), g AS (
  SELECT array_agg(DISTINCT e.at ORDER BY e.at) AS edges, ` + lo + `::timestamptz AS lo, ` + hi + `::timestamptz AS hi FROM e
), w AS MATERIALIZED (
  SELECT x.customer_id` + sc.unit("x") + `, x.source_type, x.subscription_id, x.starts_at AS a, x.closes_at AS b, x.ends_at AS renews
  FROM (
    SELECT pa.customer_id, pa.product_id` + sc.keyCol("pa") + `, pa.source_type, pa.starts_at, pa.ends_at,
           CASE WHEN pa.source_type IN ('subscription', 'grace', 'book_history') THEN pa.source_id::uuid END AS subscription_id,
           least(COALESCE(pa.ends_at, 'infinity'), COALESCE(pa.revoked_at, 'infinity')) AS closes_at
    FROM billing.product_access pa
    WHERE pa.merchant_id = @m AND pa.deleted_at IS NULL AND pa.starts_at <= ` + hi + `::timestamptz AND (pa.ends_at IS NOT NULL OR pa.revoked_at IS NOT NULL)` + sc.in("pa") + `
      AND least(COALESCE(pa.ends_at, 'infinity'), COALESCE(pa.revoked_at, 'infinity')) > ` + lo + `::timestamptz
    UNION ALL
    SELECT pa.customer_id, pa.product_id` + sc.keyCol("pa") + `, pa.source_type, pa.starts_at, pa.ends_at,
           CASE WHEN pa.source_type IN ('subscription', 'grace', 'book_history') THEN pa.source_id::uuid END, 'infinity'
    FROM billing.product_access pa
    WHERE pa.merchant_id = @m AND pa.deleted_at IS NULL AND pa.ends_at IS NULL AND pa.revoked_at IS NULL AND pa.starts_at <= ` + hi + `::timestamptz` + sc.in("pa") + `
  ) x
  WHERE x.starts_at < x.closes_at
    AND x.product_id = ANY(ARRAY(SELECT p.id FROM billing.products p WHERE p.merchant_id = @m AND p.entitlements <> '{}'))
)`
}

// memberRuns merges overlapping or touching access windows from memberWindows
// into disjoint half-open [a, b) runs per member unit.
func memberRuns(edges, asOf, lo, hi string, sc productScope) string {
	unit := "w.customer_id" + sc.unit("w")
	return memberWindows(edges, asOf, lo, hi, sc) + `, o AS (
  SELECT w.customer_id` + sc.unit("w") + `, w.a, w.b,
         max(w.b) OVER (PARTITION BY ` + unit + ` ORDER BY w.a, w.b ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS reach
  FROM w
), r AS (
  SELECT o.*, count(*) FILTER (WHERE o.reach IS NULL OR o.reach < o.a) OVER (PARTITION BY o.customer_id` + sc.unit("o") + ` ORDER BY o.a, o.b) AS run FROM o
), runs AS MATERIALIZED (
  SELECT r.customer_id` + sc.unit("r") + `, min(r.a) AS a, max(r.b) AS b FROM r GROUP BY r.customer_id` + sc.unit("r") + `, r.run
)`
}

// memberSegments is the CTEs through st, after memberWindows: each member's
// stretches between the edges' first and last instant over which its
// member_state holds, and its rank (memberRanks' order, from 1). By product (sc), each
// customer's holding of each product is a member of its own: its state from
// that product's windows and subscriptions.
func memberSegments(edges, asOf, lo, hi string, sc productScope, delinquent, since string) string {
	unitGroup := ""
	if sc.by != "" {
		unitGroup = ", 2"
	}
	return memberWindows(edges, asOf, lo, hi, sc) + `, s AS MATERIALIZED (
  SELECT x.id, x.status, x.price_id, x.psp_id, x.rail_subscription_key, x.started_at, x.canceled_at, x.ended_at, x.collection_policy,
         x.current_period_starts_at, x.current_period_ends_at,
         x.terms_price_id, x.terms_amount, x.terms_currency, x.terms_cadence_months, x.terms_cadence_hours,
         CASE WHEN x.collection_policy <> 'engine' AND x.status <> 'ended' AND x.deleted_at IS NULL THEN
           CASE WHEN x.provider_read_at IS NULL THEN x.created_at
                WHEN pr.unverified_at IS NOT NULL THEN pr.unverified_at END
         END AS unverified_from,
         CASE WHEN x.collection_policy IN ('engine', 'nmi_schedule') THEN
           COALESCE(x.payment_method_id,
             CASE WHEN x.collection_policy = 'engine' AND x.price_id IS NOT NULL AND x.rail IN ('nmi', 'stripe') THEN
               (SELECT cust.default_payment_method_id FROM billing.customers cust WHERE cust.merchant_id = x.merchant_id AND cust.id = x.customer_id)
             END)
         END AS method
  FROM billing.subscriptions x
  LEFT JOIN (
    SELECT r.subscription_id, LEAST(r.due_at, COALESCE(r.last_read_at, r.due_at)) AS unverified_at
    FROM billing.psp_reads r
    WHERE r.merchant_id = @m AND 'unverified' = ANY(r.reasons)
  ) pr ON pr.subscription_id = x.id
  WHERE x.merchant_id = @m AND x.id IN (SELECT w.subscription_id FROM w WHERE w.subscription_id IS NOT NULL)
), ` + subscriptionHistory + `, cards AS MATERIALIZED (
  SELECT pm.id AS method,
         (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' AS expires_at
  FROM billing.payment_methods pm
  WHERE pm.merchant_id = @m AND pm.id IN (SELECT s.method FROM s WHERE s.method IS NOT NULL)
), card_ok AS MATERIALIZED (
  SELECT sc.id AS subscription_id
  FROM (
    SELECT s.id, s.method, s.status, s.current_period_starts_at, s.current_period_ends_at,
           ps.next_billing_at, ps.last_billed_at, cv.expires_at,
           CASE
             WHEN s.terms_price_id IS NOT NULL AND s.terms_price_id = s.price_id AND s.terms_amount IS NOT NULL AND s.terms_currency IS NOT NULL
              AND COALESCE(NULLIF(s.terms_cadence_months, 0), CASE s.terms_cadence_hours WHEN 720 THEN 1 WHEN 2160 THEN 3 WHEN 4320 THEN 6 WHEN 8760 THEN 12 END) > 0
             THEN make_interval(months => COALESCE(NULLIF(s.terms_cadence_months, 0), CASE s.terms_cadence_hours WHEN 720 THEN 1 WHEN 2160 THEN 3 WHEN 4320 THEN 6 WHEN 8760 THEN 12 END))
             WHEN s.terms_price_id IS NOT NULL AND s.terms_price_id = s.price_id AND s.terms_amount IS NOT NULL AND s.terms_currency IS NOT NULL
              AND s.terms_cadence_hours > 0
             THEN make_interval(hours => s.terms_cadence_hours)
             WHEN pcy.months > 0 THEN make_interval(months => pcy.months)
             WHEN pcy.hours > 0 THEN make_interval(hours => pcy.hours)
             WHEN ps.interval_months > 0 THEN make_interval(months => ps.interval_months)
             WHEN ps.interval_days > 0 THEN make_interval(days => ps.interval_days)
             ELSE interval '1 month'
           END AS cadence
    FROM s
    JOIN cards cv ON cv.method = s.method
    LEFT JOIN billing.prices price ON price.merchant_id = @m AND price.id = s.price_id
    LEFT JOIN LATERAL ` + mrrhistory.PriceCycleSQL("price") + ` pcy ON price.id IS NOT NULL
    LEFT JOIN billing.provider_schedules ps ON ps.merchant_id = @m AND ps.psp_id = s.psp_id AND ps.rail_subscription_key = s.rail_subscription_key
    WHERE cv.expires_at <= (SELECT max(w.renews) FROM w WHERE w.subscription_id = s.id AND w.source_type = 'subscription')
  ) sc
  WHERE (sc.status = 'active' AND (
          (sc.current_period_starts_at IS NOT NULL AND sc.current_period_starts_at >= sc.expires_at)
          OR (COALESCE(sc.current_period_ends_at, sc.next_billing_at) IS NOT NULL
              AND COALESCE(sc.current_period_ends_at, sc.next_billing_at) >= sc.expires_at + sc.cadence)
        ))
     OR (sc.last_billed_at IS NOT NULL AND sc.last_billed_at >= sc.expires_at)
     OR EXISTS (
          SELECT 1 FROM billing.payments pay
          WHERE pay.merchant_id = @m
            AND pay.subscription_id = sc.id
            AND pay.deleted_at IS NULL
            AND pay.amount > 0
            AND pay.reversal_kind IS NULL
            AND pay.occurred_at >= sc.expires_at
        )
     OR EXISTS (
          SELECT 1 FROM billing.payments pay
          WHERE pay.merchant_id = @m
            AND pay.payment_method_id = sc.method
            AND pay.deleted_at IS NULL
            AND pay.amount > 0
            AND pay.reversal_kind IS NULL
            AND pay.occurred_at >= sc.expires_at
        )
     OR (
          SELECT pa.attempted_at FROM billing.payment_attempts pa
          WHERE pa.merchant_id = @m
            AND pa.subscription_id IS NOT NULL
            AND pa.subscription_id = sc.id
            AND pa.outcome = 'approved'
            AND pa.kind <> 'verify'
            AND pa.attempted_at >= sc.expires_at
          ORDER BY pa.attempted_at LIMIT 1
        ) IS NOT NULL
     OR (
          SELECT pa.attempted_at FROM billing.payment_attempts pa
          WHERE pa.merchant_id = @m
            AND pa.payment_method_id = sc.method
            AND pa.outcome = 'approved'
            AND pa.kind <> 'verify'
            AND pa.attempted_at >= sc.expires_at
          ORDER BY pa.attempted_at LIMIT 1
        ) IS NOT NULL
), m AS MATERIALIZED (
  SELECT DISTINCT w.customer_id` + sc.unit("w") + ` FROM w
), c AS MATERIALIZED (
  SELECT m.customer_id` + sc.unit("m") + `, least(fa.first_at, fs.first_at) AS first_at, d.entered_at AS delinquent_at
  FROM m
  LEFT JOIN (
    SELECT pa.customer_id` + sc.keyCol("pa") + `, min(pa.starts_at) AS first_at
    FROM billing.product_access pa
    WHERE pa.merchant_id = @m AND pa.deleted_at IS NULL AND pa.source_type NOT IN ('subscription', 'grace', 'book_history')` + sc.in("pa") + `
      AND pa.customer_id IN (SELECT m.customer_id FROM m)
    GROUP BY 1` + unitGroup + `
  ) fa ON fa.customer_id = m.customer_id` + sc.same("fa", "m") + `
  LEFT JOIN (
    SELECT x.customer_id` + sc.keyCol("x") + `, min(x.started_at) AS first_at
    FROM billing.subscriptions x
    WHERE x.merchant_id = @m AND x.deleted_at IS NULL` + sc.in("x") + `
      AND x.customer_id IN (SELECT m.customer_id FROM m)
    GROUP BY 1` + unitGroup + `
  ) fs ON fs.customer_id = m.customer_id` + sc.same("fs", "m") + `
  LEFT JOIN (
    SELECT d.customer_id, min(d.since) AS entered_at
    FROM unnest(` + delinquent + `::uuid[], ` + since + `::timestamptz[]) AS d (customer_id, since)
    GROUP BY 1
  ) d ON d.customer_id = m.customer_id
), pts AS (
  SELECT DISTINCT p.customer_id` + sc.unit("p") + `, greatest(p.at, ` + lo + `::timestamptz) AS at
  FROM (
    SELECT w.customer_id` + sc.unit("w") + `, w.a AS at FROM w
    UNION ALL SELECT w.customer_id` + sc.unit("w") + `, w.b FROM w
    UNION ALL SELECT w.customer_id` + sc.unit("w") + `, h.a FROM w JOIN hist h ON h.subscription_id = w.subscription_id AND h.a > w.a AND h.a < w.b
    UNION ALL SELECT w.customer_id` + sc.unit("w") + `, s.unverified_from FROM w JOIN s ON s.id = w.subscription_id WHERE s.unverified_from IS NOT NULL AND s.unverified_from > w.a AND s.unverified_from < w.b
    UNION ALL SELECT c.customer_id` + sc.unit("c") + `, c.delinquent_at FROM c WHERE c.delinquent_at IS NOT NULL
  ) p
  WHERE p.at <= ` + hi + `::timestamptz
), seg AS (
  SELECT pts.customer_id` + sc.unit("pts") + `, pts.at AS p, COALESCE(lead(pts.at) OVER (PARTITION BY pts.customer_id` + sc.unit("pts") + ` ORDER BY pts.at), 'infinity') AS q FROM pts
), st AS (
  SELECT seg.customer_id` + sc.unit("seg") + `, seg.p, seg.q,
         least(min(CASE
      WHEN COALESCE(h.status, s.status) = 'past_due' THEN 1
      WHEN w.source_type = 'subscription' AND COALESCE(h.status, CASE WHEN s.status = 'ended' AND COALESCE(s.canceled_at, s.ended_at) <= seg.p THEN 'ended' ELSE s.status END) <> 'ended' AND cv.expires_at <= w.renews AND co.subscription_id IS NULL
        AND NOT (s.unverified_from IS NOT NULL AND s.unverified_from <= seg.p AND s.collection_policy IN ('nmi_schedule', 'provider')) THEN 1
      WHEN COALESCE(h.status, CASE WHEN s.status = 'ended' AND COALESCE(s.canceled_at, s.ended_at) <= seg.p THEN 'ended' ELSE 'active' END) = 'ended' THEN 2
      WHEN s.unverified_from IS NOT NULL AND s.unverified_from <= seg.p THEN 3
      WHEN w.source_type = 'subscription' AND w.a <= s.started_at THEN
        CASE WHEN c.first_at < s.started_at THEN 5 ELSE 4 END
      WHEN w.subscription_id IS NOT NULL THEN 6
      ELSE 7 END), CASE WHEN c.delinquent_at <= seg.p THEN 1 END) AS rank
  FROM seg
  JOIN w ON w.customer_id = seg.customer_id` + sc.same("w", "seg") + ` AND w.a <= seg.p AND w.b > seg.p
  JOIN c ON c.customer_id = seg.customer_id` + sc.same("c", "seg") + `
  LEFT JOIN s ON s.id = w.subscription_id
  LEFT JOIN hist h ON h.subscription_id = w.subscription_id AND h.a <= seg.p AND h.b > seg.p
  LEFT JOIN cards cv ON cv.method = s.method
  LEFT JOIN card_ok co ON co.subscription_id = s.id
  GROUP BY seg.customer_id` + sc.unit("seg") + `, seg.p, seg.q, c.delinquent_at
)`
}

// compileMemberMoves is net_new_members: each member's runs of access
// (memberWindows, joined where they meet) in the range, a join at a run's
// start less a leave at its end; by product, each customer's runs of each
// product. By member_state it reads the stretches: a run's start is an entry into its
// first state, a change of state within a run a leave of one and an entry
// into the next. The windows start a microsecond before the range, so its
// first instant's moves are its own.
func compileMemberMoves(plan *Plan, merchantID uuid.UUID, leaves []*Measure, del delinquentSet) (stmt, error) {
	if len(leaves) != 1 || leaves[0].Name != "net_new_members" {
		return stmt{}, fmt.Errorf("metrics: member moves compile net_new_members alone (registry bug)")
	}
	b := &binder{}
	m := b.arg(merchantID)
	edgeTimes := []time.Time{plan.From.Add(-time.Microsecond), plan.To}
	loT, hiT := clampedBounds(edgeTimes, plan.AsOf)
	edges, asOf := b.arg(edgeTimes), b.arg(plan.AsOf)
	lo, hi := b.arg(loT), b.arg(hiT)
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
		case "product_id", "product_group":
			sel = append(sel, "x.product AS dim_"+d)
		default:
			return stmt{}, fmt.Errorf("metrics: member moves lack dimension %s (registry bug)", d)
		}
		group = append(group, fmt.Sprint(len(sel)))
	}
	byState := slices.Contains(plan.Dims, "member_state")
	if f := plan.Filters["member_state"]; f != nil {
		byState = true
		where = append(where, "x.rank = ANY("+b.arg(memberStateRanks(f))+"::int[])")
	}
	sel = append(sel, "COALESCE(sum(x.d), 0)::bigint AS m_net_new_members")
	where = append(where, "x.at >= "+from, "x.at < "+to, "x.at <= "+asOf)
	sql := memberRuns(edges, asOf, lo, hi, sc) + `, x AS (
  SELECT runs.a AS at, 1 AS d` + sc.unit("runs") + ` FROM runs WHERE runs.a > ` + lo + `::timestamptz
  UNION ALL
  SELECT runs.b, -1` + sc.unit("runs") + ` FROM runs WHERE runs.b <> 'infinity'
)`
	if byState {
		unit := "st.customer_id" + sc.unit("st")
		sql = memberSegments(edges, asOf, lo, hi, sc, b.arg(del.customers), b.arg(del.since)) + `, run AS (
  SELECT st.p, st.q, st.rank, ` + lo + `::timestamptz AS lo` + sc.unit("st") + `,
         lag(st.q) OVER (PARTITION BY ` + unit + ` ORDER BY st.p) AS prev_q,
         lag(st.rank) OVER (PARTITION BY ` + unit + ` ORDER BY st.p) AS prev_rank,
         lead(st.p) OVER (PARTITION BY ` + unit + ` ORDER BY st.p) AS next_p
  FROM st
), x AS (
  SELECT run.p AS at, run.rank, 1 AS d` + sc.unit("run") + ` FROM run
   WHERE run.p > run.lo AND (run.prev_q IS DISTINCT FROM run.p OR run.prev_rank <> run.rank)
  UNION ALL
  SELECT run.p, run.prev_rank, -1` + sc.unit("run") + ` FROM run WHERE run.p > run.lo AND run.prev_q = run.p AND run.prev_rank <> run.rank
  UNION ALL
  SELECT run.q, run.rank, -1` + sc.unit("run") + ` FROM run WHERE run.q <> 'infinity' AND run.next_p IS DISTINCT FROM run.q
)`
	}
	sql += `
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
	sql := `WITH u AS (
  SELECT x.id AS subscription_id,
         CASE WHEN x.provider_read_at IS NULL THEN x.created_at
              ELSE LEAST(r.due_at, COALESCE(r.last_read_at, r.due_at)) END AS a
  FROM billing.subscriptions x
  LEFT JOIN billing.psp_reads r ON r.merchant_id = x.merchant_id AND r.subscription_id = x.id AND 'unverified' = ANY(r.reasons)
  WHERE x.merchant_id = @m AND x.deleted_at IS NULL AND x.collection_policy <> 'engine' AND x.status <> 'ended'
    AND (x.provider_read_at IS NULL OR r.subscription_id IS NOT NULL)
), ev AS (
  SELECT l.currency, width_bucket(greatest(u.a, l.occurred_at), ` + e + `::timestamptz[]) AS k, sum(l.delta) AS amount
  FROM u JOIN mrr_ln l ON l.merchant_id = @m AND l.subscription_id = u.subscription_id
    AND l.occurred_at < ` + last + ` AND l.occurred_at <= ` + asOf + lines + `
  WHERE u.a <= ` + asOf + `
  GROUP BY 1, 2
)
SELECT ` + sel + `,
       COALESCE((SELECT sum(x.amount) FROM ev x WHERE x.k < e.k` + own + `), 0)::bigint AS m_unconfirmed_mrr
FROM ` + from
	return stmt{family: FamUnconfirmed, sql: strings.ReplaceAll(sql, "@m", m), args: b.args, leaves: leaves, hasTime: true, snapshot: true}, nil
}
