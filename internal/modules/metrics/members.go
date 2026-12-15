package metrics

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/modules/entitlements"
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
         CASE WHEN t.to_status = 'active' AND t.end_reason IS NOT NULL AND t.decision IS DISTINCT FROM 'notice_disputed' THEN 'ended'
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
func compileMembers(plan *Plan, merchantID uuid.UUID, leaves []*Measure, del delinquentSet, policy entitlements.DunningAccessPolicy) (stmt, error) {
	if len(leaves) != 1 || leaves[0].Name != "members" {
		return stmt{}, fmt.Errorf("metrics: members compiles members alone (registry bug)")
	}
	b := &binder{}
	m := b.arg(merchantID)
	edgeTimes := snapshotEdges(plan, leaves)
	loT, hiT := clampedBounds(edgeTimes, plan.AsOf)
	edges, asOf := b.arg(edgeTimes), b.arg(plan.AsOf)
	lo, hi := b.arg(loT), b.arg(hiT)
	suspDunning, suspHeld := b.arg(policy.SuspendDuringDunning), b.arg(policy.SuspendWhenHeld)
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
		sql = memberRuns(edges, asOf, lo, hi, suspDunning, suspHeld, sc) + `, dl AS (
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
		sql = memberSegments(edges, asOf, lo, hi, suspDunning, suspHeld, sc, b.arg(del.customers), b.arg(del.since)) + `, dl AS (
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
// window of a product granting a key overlapping them, of sc's products,
// unioned across persisted grants/purchases/book_history, paid subscription
// invoices, and live/canceling/grace/book-bridged subscriptions.
func memberWindows(edges, asOf, lo, hi, suspDunning, suspHeld string, sc productScope) string {
	return `WITH e AS (
  SELECT u.k, least(u.edge, ` + asOf + `) AS at FROM unnest(` + edges + `::timestamptz[]) WITH ORDINALITY AS u(edge, k)
), g AS (
  SELECT array_agg(DISTINCT e.at ORDER BY e.at) AS edges, ` + lo + `::timestamptz AS lo, ` + hi + `::timestamptz AS hi FROM e
), w AS MATERIALIZED (
  SELECT x.customer_id` + sc.unit("x") + `, x.source_type, x.subscription_id, x.starts_at AS a, x.closes_at AS b, x.ends_at AS renews
  FROM (
    SELECT pa.customer_id, pa.product_id` + sc.keyCol("pa") + `, pa.source_type, pa.starts_at, pa.ends_at,
           CASE WHEN pa.source_type = 'book_history' THEN pa.source_id::uuid END AS subscription_id,
           least(COALESCE(pa.ends_at, 'infinity'), COALESCE(pa.revoked_at, 'infinity')) AS closes_at
    FROM billing.product_access pa
    WHERE pa.merchant_id = @m AND pa.deleted_at IS NULL AND pa.starts_at <= ` + hi + `::timestamptz AND (pa.ends_at IS NOT NULL OR pa.revoked_at IS NOT NULL)` + sc.in("pa") + `
      AND least(COALESCE(pa.ends_at, 'infinity'), COALESCE(pa.revoked_at, 'infinity')) > ` + lo + `::timestamptz
    UNION ALL
    SELECT pa.customer_id, pa.product_id` + sc.keyCol("pa") + `, pa.source_type, pa.starts_at, pa.ends_at,
           CASE WHEN pa.source_type = 'book_history' THEN pa.source_id::uuid END, 'infinity'::timestamptz
    FROM billing.product_access pa
    WHERE pa.merchant_id = @m AND pa.deleted_at IS NULL AND pa.ends_at IS NULL AND pa.revoked_at IS NULL AND pa.starts_at <= ` + hi + `::timestamptz` + sc.in("pa") + `
    UNION ALL
    SELECT b.customer_id, b.product_id` + sc.unit("b") + `, 'subscription'::text AS source_type,
           b.win_start AS starts_at, b.renews_at AS ends_at, b.subscription_id,
           COALESCE(LEAST(b.raw_end, b.service_ended_at, b.ended_clamp, sup.superseded_at, b.access_revoked_at), 'infinity'::timestamptz) AS closes_at
    FROM (
      SELECT o.customer_id, l.product_id` + sc.keyCol("l") + `, s.id AS subscription_id,
             COALESCE(l.service_starts_at, o.period_starts_at, o.completed_at) AS win_start,
             COALESCE(o.period_ends_at, l.service_ends_at) AS renews_at,
             l.service_ended_at, pay.access_revoked_at,
             CASE WHEN s.status = 'ended' AND s.ended_at IS NOT NULL AND COALESCE(s.end_reason, '') <> 'upgrade' THEN s.ended_at END AS ended_clamp,
             billing.derive_invoice_line_end(
               o.subscription_bill_kind,
               COALESCE(l.service_starts_at, o.period_starts_at, o.completed_at),
               o.period_ends_at,
               l.service_ends_at,
               COALESCE(l.billing_interval_months, pr.billing_interval_months),
               COALESCE(l.billing_interval_hours, pr.billing_interval_hours),
               COALESCE(l.access_duration_hours, s.access_duration_hours_snapshot),
               s.provider_access_default_snapshot,
               s.calendar_anchor_at,
               NULL::timestamptz,
               o.due_at
             ) AS raw_end
      FROM billing.invoices o
      JOIN billing.invoice_lines l
        ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
       AND l.product_id IS NOT NULL AND l.source IS NULL
      JOIN billing.subscriptions s
        ON s.merchant_id = o.merchant_id
       AND s.id = COALESCE(o.subscription_id, l.subscription_id)
       AND s.deleted_at IS NULL
      LEFT JOIN billing.prices pr
        ON pr.merchant_id = o.merchant_id AND pr.id = COALESCE(l.price_id, s.price_id)
      LEFT JOIN billing.payments pay
        ON pay.merchant_id = o.merchant_id AND pay.id = o.payment_id AND pay.deleted_at IS NULL
      WHERE o.merchant_id = @m
        AND o.status = 'paid'
        AND (o.period_ends_at > ` + lo + `::timestamptz OR l.service_ends_at > ` + lo + `::timestamptz OR (o.period_ends_at IS NULL AND l.service_ends_at IS NULL) OR (COALESCE(l.access_duration_hours, s.access_duration_hours_snapshot) IS NOT NULL AND COALESCE(l.service_starts_at, o.period_starts_at, o.completed_at) + make_interval(hours => COALESCE(l.access_duration_hours, s.access_duration_hours_snapshot)) > ` + lo + `::timestamptz))
        AND COALESCE(l.service_starts_at, o.period_starts_at, o.completed_at) IS NOT NULL
        AND COALESCE(l.service_starts_at, o.period_starts_at, o.completed_at) <= ` + hi + `::timestamptz
        AND (l.service_ended_at IS NULL OR l.service_ended_at > ` + lo + `::timestamptz)
        AND (s.ended_at IS NULL OR COALESCE(s.end_reason, '') = 'upgrade' OR s.ended_at > ` + lo + `::timestamptz)
        AND pay.reversal_kind IS DISTINCT FROM 'chargeback'` + sc.in("l") + `
    ) b
    LEFT JOIN LATERAL (
      SELECT MIN(ch.occurred_at) AS superseded_at
      FROM billing.subscription_changes ch
      JOIN billing.prices tp ON tp.merchant_id = ch.merchant_id AND tp.id = ch.to_price_id
      WHERE ch.merchant_id = @m
        AND ch.subscription_id = b.subscription_id
        AND ch.kind IN ('price', 'item_updated')
        AND tp.product_id <> b.product_id
        AND ch.occurred_at >= b.win_start
    ) sup ON true
    WHERE NOT (b.ended_clamp IS NOT NULL AND b.win_start >= b.ended_clamp)
      AND COALESCE(LEAST(b.raw_end, b.service_ended_at, b.ended_clamp, b.access_revoked_at), 'infinity'::timestamptz) > ` + lo + `::timestamptz
      AND (sup.superseded_at IS NULL OR sup.superseded_at > ` + lo + `::timestamptz)
    UNION ALL
    SELECT c.customer_id, c.product_id` + sc.unit("c") + `,
           CASE WHEN c.is_grace THEN 'grace'::text ELSE 'subscription'::text END AS source_type,
           c.win_start AS starts_at, c.renews_at AS ends_at, c.subscription_id,
           COALESCE(c.base_end, 'infinity'::timestamptz) AS closes_at
    FROM (
      SELECT s.customer_id, si.product_id` + sc.keyCol("si") + `, s.id AS subscription_id,
             s.current_period_ends_at AS renews_at,
             (s.status = 'ended' OR (s.status = 'active' AND s.current_period_ends_at IS NULL AND bk.as_of IS NOT NULL)) AS is_grace,
             CASE WHEN bk.as_of IS NOT NULL
                       AND (s.status = 'ended' OR s.current_period_starts_at IS NULL OR s.current_period_ends_at IS NULL)
                  THEN GREATEST(bk.as_of, s.started_at)
                  ELSE billing.derive_sub_item_window_start(
               s.status, s.collection_policy, s.cancel_at_period_end, s.canceled_at,
               si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
               s.current_period_starts_at, s.current_period_ends_at,
               s.started_at, s.created_at,
               pr.billing_interval_months, pr.billing_interval_hours,
               bk.as_of, ` + asOf + `::timestamptz
             ) END AS win_start,
             LEAST(s.grace_cutoff_at, CASE
               WHEN s.current_period_ends_at IS NULL AND bk.as_of IS NOT NULL AND NOT bk.keeps_book_access THEN bk.as_of
               WHEN s.status = 'active' AND s.current_period_ends_at IS NOT NULL THEN
                 COALESCE(
                   billing.derive_sub_period_end(
                     si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                     s.calendar_anchor_at, s.current_period_starts_at, s.current_period_ends_at
                   ),
                   s.current_period_ends_at
                 )
               ELSE billing.derive_sub_item_window_end(
                 s.status, s.collection_policy, s.cancel_at_period_end, s.canceled_at,
                 s.end_reason, s.ended_at, s.provider_read_at,
                 si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                 s.calendar_anchor_at, si.is_primary,
                 s.current_period_starts_at, s.current_period_ends_at,
                 pr.billing_interval_months, pr.billing_interval_hours,
                 bk.as_of, bk.keeps_book_access, inf.in_flight, false,
                 ` + suspDunning + `::boolean, ` + suspHeld + `::boolean, ` + asOf + `::timestamptz
               )
             END) AS base_end
      FROM (
        SELECT s.merchant_id, s.id, s.customer_id, s.status, s.collection_policy,
               s.cancel_at_period_end, s.canceled_at, s.end_reason, s.ended_at,
               s.provider_read_at, s.calendar_anchor_at, s.current_period_starts_at,
               s.current_period_ends_at, s.started_at, s.created_at, s.grace_cutoff_at,
               s.price_id
        FROM billing.subscriptions s
        WHERE s.merchant_id = @m AND s.deleted_at IS NULL
          AND s.status <> 'ended' AND s.status IN ('active', 'past_due')
        UNION ALL
        SELECT s.merchant_id, s.id, s.customer_id, s.status, s.collection_policy,
               s.cancel_at_period_end, s.canceled_at, s.end_reason, s.ended_at,
               s.provider_read_at, s.calendar_anchor_at, s.current_period_starts_at,
               s.current_period_ends_at, s.started_at, s.created_at, s.grace_cutoff_at,
               s.price_id
        FROM billing.subscriptions s
        WHERE s.merchant_id = @m AND s.deleted_at IS NULL
          AND s.status = 'ended' AND s.provider_read_at IS NULL
          AND s.collection_policy <> 'engine'
          AND s.ended_at IS NOT NULL AND s.ended_at > ` + lo + `::timestamptz
      ) s
      JOIN billing.subscription_items si
        ON si.merchant_id = s.merchant_id AND si.subscription_id = s.id AND si.removed_at IS NULL` + sc.in("si") + `
      LEFT JOIN billing.prices pr
        ON pr.merchant_id = s.merchant_id AND pr.id = COALESCE(si.price_id, s.price_id)
      LEFT JOIN LATERAL (
        SELECT COALESCE(ir_agg.imp_as_of, bh_agg.max_end) AS as_of,
               CASE WHEN s.collection_policy <> 'engine' AND s.current_period_ends_at IS NULL THEN
                 (NOT bh_agg.has_any OR bh_agg.has_keep)
               ELSE true END AS keeps_book_access
        FROM (
          SELECT COALESCE(min(ir.first_active_as_of), max(ir.applied_as_of)) AS imp_as_of
          FROM billing.import_records ir
          WHERE ir.merchant_id = s.merchant_id AND ir.kind = 'subscription' AND ir.object_id = s.id
        ) ir_agg
        LEFT JOIN LATERAL (
          SELECT MAX(bh.ends_at) AS max_end,
                 count(*) > 0 AS has_any,
                 COALESCE(bool_or(bh.revoked_at IS NULL AND (bh.ends_at IS NULL OR bh.ends_at >= COALESCE(ir_agg.imp_as_of, bh.ends_at))), false) AS has_keep
          FROM billing.product_access bh
          WHERE bh.merchant_id = s.merchant_id AND bh.source_type = 'book_history'
            AND bh.source_id = s.id::text AND bh.deleted_at IS NULL
        ) bh_agg ON true
      ) bk ON s.collection_policy <> 'engine' AND (s.current_period_ends_at IS NULL OR s.current_period_starts_at IS NULL OR s.status = 'ended')
      LEFT JOIN LATERAL (
        SELECT (s.collection_policy = 'engine' AND s.status = 'active' AND EXISTS (
          SELECT 1 FROM billing.actions a
          WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
            AND a.intent_type = 'subscription_collection'
            AND a.status IN ('in_flight', 'unknown_needs_verify')
            AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
        )) AS in_flight
      ) inf ON true
      WHERE (s.status <> 'ended' OR bk.as_of IS NOT NULL)
    ) c
    WHERE c.win_start IS NOT NULL
      AND c.win_start <= ` + hi + `::timestamptz
      AND COALESCE(c.base_end, 'infinity'::timestamptz) > ` + lo + `::timestamptz
    UNION ALL
    SELECT g2.customer_id, g2.product_id` + sc.unit("g2") + `, 'grace'::text AS source_type,
           g2.grace_start AS starts_at, g2.grace_end AS ends_at, g2.subscription_id,
           COALESCE(g2.grace_end, 'infinity'::timestamptz) AS closes_at
    FROM (
      SELECT g1.customer_id, g1.product_id` + sc.unit("g1") + `, g1.subscription_id,
             g1.grace_start,
             LEAST(g1.grace_cutoff_at, billing.derive_sub_item_window_end(
               g1.status, g1.collection_policy, g1.cancel_at_period_end, g1.canceled_at,
               g1.end_reason, g1.ended_at, g1.provider_read_at,
               g1.provider_access_default_snapshot, g1.access_duration_hours_snapshot,
               g1.calendar_anchor_at, g1.is_primary,
               g1.current_period_starts_at, g1.current_period_ends_at,
               pr.billing_interval_months, pr.billing_interval_hours,
               NULL::timestamptz, true, inf.in_flight, false,
               ` + suspDunning + `::boolean, ` + suspHeld + `::boolean, ` + asOf + `::timestamptz
             )) AS grace_end
      FROM (
        SELECT s.merchant_id, s.customer_id, si.product_id` + sc.keyCol("si") + `, s.id AS subscription_id,
               s.status, s.collection_policy, s.cancel_at_period_end, s.canceled_at,
               s.end_reason, s.ended_at, s.provider_read_at,
               si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
               s.calendar_anchor_at, si.is_primary,
               s.current_period_starts_at, s.current_period_ends_at, s.grace_cutoff_at,
               COALESCE(si.price_id, s.price_id) AS price_id,
               COALESCE(
                 billing.derive_sub_period_end(
                   si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                   s.calendar_anchor_at, s.current_period_starts_at, s.current_period_ends_at
                 ),
                 s.current_period_ends_at
               ) AS grace_start
        FROM billing.subscription_items si
        JOIN billing.subscriptions s
          ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id AND s.deleted_at IS NULL
        WHERE si.merchant_id = @m
          AND si.removed_at IS NULL
          AND s.status = 'active'
          AND NOT s.cancel_at_period_end
          AND s.current_period_ends_at IS NOT NULL` + sc.in("si") + `
      ) g1
      LEFT JOIN billing.prices pr
        ON pr.merchant_id = g1.merchant_id AND pr.id = g1.price_id
      LEFT JOIN LATERAL (
        SELECT (g1.collection_policy = 'engine' AND EXISTS (
          SELECT 1 FROM billing.actions a
          WHERE a.merchant_id = g1.merchant_id AND a.subscription_id = g1.subscription_id
            AND a.intent_type = 'subscription_collection'
            AND a.status IN ('in_flight', 'unknown_needs_verify')
            AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
        )) AS in_flight
      ) inf ON true
      WHERE g1.grace_start IS NOT NULL
        AND g1.grace_start <= ` + hi + `::timestamptz
    ) g2
    WHERE COALESCE(g2.grace_end, 'infinity'::timestamptz) > g2.grace_start
      AND COALESCE(g2.grace_end, 'infinity'::timestamptz) > ` + lo + `::timestamptz
    UNION ALL
    SELECT s.customer_id, si.product_id` + sc.keyCol("si") + `, 'subscription'::text AS source_type,
           s.current_period_starts_at AS starts_at,
           LEAST(s.ended_at, s.current_period_ends_at, s.grace_cutoff_at) AS ends_at,
           s.id AS subscription_id,
           LEAST(s.ended_at, s.current_period_ends_at, s.grace_cutoff_at) AS closes_at
    FROM billing.subscription_items si
    JOIN billing.subscriptions s
      ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id AND s.deleted_at IS NULL
    WHERE si.merchant_id = @m
      AND si.removed_at IS NULL
      AND s.status = 'ended'
      AND s.ended_at IS NOT NULL
      AND s.ended_at > ` + lo + `::timestamptz
      AND s.current_period_starts_at IS NOT NULL
      AND s.current_period_starts_at <= ` + hi + `::timestamptz
      AND s.current_period_starts_at < s.ended_at
      AND COALESCE(s.end_reason, '') NOT IN ('chargeback', 'refund')
      AND NOT EXISTS (
        SELECT 1 FROM billing.invoices o
        JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
        WHERE o.merchant_id = s.merchant_id AND o.status = 'paid' AND o.subscription_id = s.id AND l.source IS NULL
      )
      AND NOT EXISTS (
        SELECT 1 FROM billing.invoice_lines l
        JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id
        WHERE l.merchant_id = s.merchant_id AND l.subscription_id = s.id AND l.source IS NULL AND o.status = 'paid' AND o.subscription_id IS NULL
      )` + sc.in("si") + `
  ) x
  WHERE x.starts_at < x.closes_at
    AND x.product_id = ANY(ARRAY(SELECT p.id FROM billing.products p WHERE p.merchant_id = @m AND p.entitlements <> '{}'))
)`
}

// memberRuns merges overlapping or touching access windows from memberWindows
// into disjoint half-open [a, b) runs per member unit.
func memberRuns(edges, asOf, lo, hi, suspDunning, suspHeld string, sc productScope) string {
	unit := "w.customer_id" + sc.unit("w")
	return memberWindows(edges, asOf, lo, hi, suspDunning, suspHeld, sc) + `, o AS (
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
func memberSegments(edges, asOf, lo, hi, suspDunning, suspHeld string, sc productScope, delinquent, since string) string {
	unitGroup := ""
	if sc.by != "" {
		unitGroup = ", 2"
	}
	return memberWindows(edges, asOf, lo, hi, suspDunning, suspHeld, sc) + `, s AS MATERIALIZED (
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
    JOIN (
      SELECT w.subscription_id, max(w.renews) AS max_renews
      FROM w
      WHERE w.subscription_id IS NOT NULL AND w.source_type = 'subscription'
      GROUP BY w.subscription_id
      HAVING max(w.renews) IS NOT NULL
    ) wr ON wr.subscription_id = s.id
    JOIN cards cv ON cv.method = s.method AND cv.expires_at <= wr.max_renews
    LEFT JOIN billing.prices price ON price.merchant_id = @m AND price.id = s.price_id
    LEFT JOIN LATERAL ` + mrrhistory.PriceCycleSQL("price") + ` pcy ON price.id IS NOT NULL
    LEFT JOIN billing.provider_schedules ps ON ps.merchant_id = @m AND ps.psp_id = s.psp_id AND ps.rail_subscription_key = s.rail_subscription_key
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
func compileMemberMoves(plan *Plan, merchantID uuid.UUID, leaves []*Measure, del delinquentSet, policy entitlements.DunningAccessPolicy) (stmt, error) {
	if len(leaves) != 1 || leaves[0].Name != "net_new_members" {
		return stmt{}, fmt.Errorf("metrics: member moves compile net_new_members alone (registry bug)")
	}
	b := &binder{}
	m := b.arg(merchantID)
	edgeTimes := []time.Time{plan.From.Add(-time.Microsecond), plan.To}
	loT, hiT := clampedBounds(edgeTimes, plan.AsOf)
	edges, asOf := b.arg(edgeTimes), b.arg(plan.AsOf)
	lo, hi := b.arg(loT), b.arg(hiT)
	suspDunning, suspHeld := b.arg(policy.SuspendDuringDunning), b.arg(policy.SuspendWhenHeld)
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
	sql := memberRuns(edges, asOf, lo, hi, suspDunning, suspHeld, sc) + `, x AS (
  SELECT runs.a AS at, 1 AS d` + sc.unit("runs") + ` FROM runs WHERE runs.a > ` + lo + `::timestamptz
  UNION ALL
  SELECT runs.b, -1` + sc.unit("runs") + ` FROM runs WHERE runs.b <> 'infinity'
)`
	if byState {
		unit := "st.customer_id" + sc.unit("st")
		sql = memberSegments(edges, asOf, lo, hi, suspDunning, suspHeld, sc, b.arg(del.customers), b.arg(del.since)) + `, run AS (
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
