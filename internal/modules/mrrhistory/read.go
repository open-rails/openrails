package mrrhistory

import "strings"

// Every MRR figure is computed from the log when read. A statement reads a
// merchant's rows once (mrr_rows, an index-only scan by subscription and
// time) and names what it needs of the relations derived from them:
//
//	mrr_ep   each cancel decision: decided, its type and end as last stated,
//	         and its reversal (merchant_id, subscription_id, customer_id, id,
//	         cancel_type, decided_at, ends_at, reversed_at)
//	mrr_ln   each change of a subscription's MRR: its level while live times
//	         whether it is, an end ending it and a resume after its end
//	         re-entering (merchant_id, id, movement_id, subscription_id,
//	         customer_id, currency, product_id, price_id, occurred_at,
//	         mrr_before, mrr_after, delta, subscriber_delta, cause, imported)
//	mrr_mv   each movement: a customer's changes in one currency of one
//	         transaction at one instant, or its ends falling due at one
//	         instant; history a read wrote has no transaction and joins its
//	         customer's other changes at its instant. Of the kind its MRR
//	         then makes it, its customer logo counted in the order the
//	         movements were made across currencies (merchant_id, id,
//	         customer_id, currency, occurred_at, delta, mrr_before,
//	         mrr_after, logo_delta, customer_logo_delta, cohort_at, cause,
//	         kind, voluntary, scheduled: ends dated after their decision)
//	mrr_rk   at-risk MRR's moves, by reason and of reason any: what enters at
//	         risk (positive) and what leaves (negative), a change of what is
//	         at risk both (merchant_id, subscription_id, customer_id,
//	         currency, product_id, reason, at, amount)
//	mrr_cs   at-risk cases: a subscription's stretch at risk in one currency,
//	         entered with the first reason recorded as it opened
//	         (merchant_id, subscription_id, currency, opened_at,
//	         entry_reason, closed_at, outcome, mrr_at_exit, voluntary,
//	         product_id); mrr_rc those closed: recovered (healthy again while
//	         adding MRR), churned (its MRR ended) or superseded (a prune, an
//	         upgrade, a move to another currency)
//	mrr_now  each subscription at the as-of instant (NowSQL's columns)
//
// An end is the cancel row's ends_at (an upgrade's or an undated one's, its
// decision): nothing is written then.

// With is sql (a statement, with its own WITH or none) after the CTEs
// reading merchant's log by asOf, both placeholders or literals.
func With(sql, merchant, asOf string) string {
	ctes := Rows(merchant, asOf) + ",\n" + Derived(asOf)
	if rest, ok := strings.CutPrefix(sql, "WITH "); ok {
		return "WITH " + ctes + ",\n" + rest
	}
	return "WITH " + ctes + "\n" + sql
}

// Rows is the CTE mrr_rows: merchant's rows by asOf, read once.
func Rows(merchant, asOf string) string {
	return `mrr_rows AS MATERIALIZED (
  SELECT r.merchant_id, r.subscription_id, r.subscription_item_id, r.customer_id, r.kind, r.occurred_at, r.id, r.change_id, r.currency, r.product_id, r.price_id,
         r.mrr_before, r.mrr, r.cause, r.imported, r.returned, r.action, r.cancel_type, r.decided_at, r.ends_at, r.risk_reason
  FROM billing.mrr_log r
  WHERE r.merchant_id = ` + merchant + ` AND r.occurred_at <= ` + asOf + `
)`
}

// endOfRow is the end a decided or amended cancel row of alias states: an
// upgrade's or an undated one's is its decision.
func endOfRow(alias string) string {
	return "CASE WHEN " + alias + ".cancel_type = 'upgrade' THEN " + alias + ".decided_at ELSE COALESCE(" + alias + ".ends_at, " + alias + ".decided_at) END"
}

// Derived is the CTEs computed from mrr_rows (see the package's reads).
func Derived(asOf string) string {
	return `mrr_ep AS (
  SELECT c.merchant_id, c.subscription_id, c.customer_id,
         (array_agg(c.id ORDER BY c.occurred_at, c.id) FILTER (WHERE c.action = 'decided'))[1] AS id,
         (array_agg(c.cancel_type ORDER BY c.occurred_at DESC, c.id DESC) FILTER (WHERE c.action <> 'reversed'))[1] AS cancel_type,
         (array_agg(c.decided_at ORDER BY c.occurred_at DESC, c.id DESC) FILTER (WHERE c.action <> 'reversed'))[1] AS decided_at,
         (array_agg(` + endOfRow("c") + ` ORDER BY c.occurred_at DESC, c.id DESC) FILTER (WHERE c.action <> 'reversed'))[1] AS ends_at,
         (array_agg(c.occurred_at ORDER BY c.occurred_at DESC, c.id DESC) FILTER (WHERE c.action <> 'reversed'))[1] AS stated_at,
         (array_agg(c.change_id ORDER BY c.occurred_at DESC, c.id DESC) FILTER (WHERE c.action <> 'reversed'))[1] AS stated_change,
         min(c.occurred_at) FILTER (WHERE c.action = 'reversed') AS reversed_at,
         (array_agg(c.id ORDER BY c.occurred_at, c.id) FILTER (WHERE c.action = 'reversed'))[1] AS reversed_id,
         (array_agg(c.change_id ORDER BY c.occurred_at, c.id) FILTER (WHERE c.action = 'reversed'))[1] AS reversed_change
  FROM (SELECT r.*, count(*) FILTER (WHERE r.action = 'decided') OVER (PARTITION BY r.subscription_id ORDER BY r.occurred_at, r.id ROWS UNBOUNDED PRECEDING) AS ep
        FROM mrr_rows r WHERE r.kind = 'cancel') c
  WHERE c.ep > 0
  GROUP BY c.merchant_id, c.subscription_id, c.customer_id, c.ep
),
mrr_items AS (
  SELECT DISTINCT r.merchant_id, r.subscription_id, r.subscription_item_id
  FROM mrr_rows r
  WHERE r.kind = 'level'
),
mrr_ev AS (
  SELECT r.merchant_id, r.subscription_id, r.subscription_item_id, r.customer_id, r.occurred_at AS at, 0 AS ord, r.id,
         'level'::text AS ty, r.currency, r.product_id, r.price_id, r.mrr_before, r.mrr, r.cause, r.change_id AS change_key, r.imported, r.returned,
         0 AS c, NULL::text AS risk_reason, NULL::text AS risk_before
  FROM mrr_rows r WHERE r.kind = 'level'
  UNION ALL
  SELECT e.merchant_id, e.subscription_id, it.subscription_item_id, e.customer_id, e.ends_at, 1, e.id, 'end', NULL, NULL, NULL, NULL, NULL,
         CASE e.cancel_type WHEN 'user' THEN 'canceled' WHEN 'merchant' THEN 'merchant_canceled' WHEN 'chargeback' THEN 'chargeback'
              WHEN 'upgrade' THEN 'upgrade' WHEN 'expired' THEN 'expired' WHEN 'abandoned' THEN 'expired' ELSE 'unknown' END,
         CASE WHEN e.ends_at <= e.stated_at THEN e.stated_change END, false, false, 1, NULL, NULL
  FROM mrr_ep e
  JOIN mrr_items it ON it.merchant_id = e.merchant_id AND it.subscription_id = e.subscription_id
  WHERE e.reversed_at IS NULL OR e.ends_at < e.reversed_at
  UNION ALL
  SELECT e.merchant_id, e.subscription_id, it.subscription_item_id, e.customer_id, e.reversed_at, 2, e.reversed_id, 'resume', NULL, NULL, NULL, NULL, NULL,
         'resumed', e.reversed_change, false, false, -1, NULL, NULL
  FROM mrr_ep e
  JOIN mrr_items it ON it.merchant_id = e.merchant_id AND it.subscription_id = e.subscription_id
  WHERE e.ends_at < e.reversed_at
  UNION ALL
  SELECT rk.merchant_id, rk.subscription_id, it.subscription_item_id, rk.customer_id, rk.occurred_at, 3, rk.id, 'risk', NULL, NULL, NULL, NULL, NULL, NULL, rk.change_id, false, false,
         0, rk.risk_reason, rk.risk_before
  FROM (SELECT r.merchant_id, r.subscription_id, r.customer_id, r.occurred_at, r.id, r.change_id, r.risk_reason,
               lag(r.risk_reason) OVER (PARTITION BY r.subscription_id ORDER BY r.occurred_at, r.id) AS risk_before
        FROM mrr_rows r WHERE r.kind = 'risk') rk
  JOIN mrr_items it ON it.merchant_id = rk.merchant_id AND it.subscription_id = rk.subscription_id
),
mrr_s1 AS (
  SELECT v.*, count(*) FILTER (WHERE v.ty = 'level') OVER w AS gl, count(*) FILTER (WHERE v.ty = 'risk') OVER w AS gr, sum(v.c) OVER w AS ended
  FROM mrr_ev v
  WINDOW w AS (PARTITION BY v.subscription_id, v.subscription_item_id ORDER BY v.at, v.ord, v.id ROWS UNBOUNDED PRECEDING)
),
mrr_st AS (
  SELECT v.*, first_value(v.currency) OVER wl AS l_currency, first_value(v.product_id) OVER wl AS l_product,
         first_value(v.price_id) OVER wl AS l_price, COALESCE(first_value(v.mrr) OVER wl, 0) AS l_mrr, first_value(v.risk_reason) OVER wr AS r
  FROM mrr_s1 v
  WINDOW wl AS (PARTITION BY v.subscription_id, v.subscription_item_id, v.gl ORDER BY v.at, v.ord, v.id),
         wr AS (PARTITION BY v.subscription_id, v.subscription_item_id, v.gr ORDER BY v.at, v.ord, v.id)
),
mrr_lx AS (
  SELECT s.merchant_id, s.subscription_id, s.subscription_item_id, s.customer_id, s.at AS occurred_at, s.ord, s.id, s.ty, s.cause, s.change_key, s.imported, s.returned,
         CASE WHEN s.ty = 'level' THEN s.currency ELSE s.l_currency END AS currency,
         CASE WHEN s.ty = 'level' THEN s.product_id ELSE s.l_product END AS product_id,
         CASE WHEN s.ty = 'level' THEN s.price_id ELSE s.l_price END AS price_id,
         CASE WHEN s.ended - s.c > 0 THEN 0 WHEN s.ty = 'level' THEN s.mrr_before ELSE s.l_mrr END AS mrr_before,
         CASE WHEN s.ended > 0 THEN 0 WHEN s.ty = 'level' THEN s.mrr ELSE s.l_mrr END AS mrr_after,
         s.r AS risk_after, CASE WHEN s.ty = 'risk' THEN s.risk_before ELSE s.r END AS risk_before
  FROM mrr_st s
),
mrr_lk AS (
  SELECT x.*, CASE WHEN NOT x.imported THEN x.change_key
                   WHEN NOT bool_and(x.imported) OVER i THEN first_value(x.change_key) OVER (i ORDER BY x.imported, x.ord, x.id, x.subscription_item_id) END AS movement_key
  FROM mrr_lx x
  WHERE x.ty <> 'risk' AND x.mrr_before <> x.mrr_after
  WINDOW i AS (PARTITION BY x.customer_id, x.currency, x.occurred_at)
),
mrr_ls AS (
  SELECT x.*,
         COALESCE(sum(x.mrr_after - x.mrr_before) OVER ws, 0)::bigint AS sub_mrr_before
  FROM mrr_lk x
  WINDOW ws AS (PARTITION BY x.subscription_id, x.currency ORDER BY x.occurred_at, x.ord, x.id, x.subscription_item_id ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)
),
mrr_ln AS (
  SELECT x.merchant_id, x.id, x.subscription_id, x.subscription_item_id, x.customer_id, x.currency, x.product_id, x.price_id, x.occurred_at, x.mrr_before, x.mrr_after,
         x.mrr_after - x.mrr_before AS delta,
         ((x.sub_mrr_before + (x.mrr_after - x.mrr_before)) > 0)::int - (x.sub_mrr_before > 0)::int AS subscriber_delta,
         x.cause, x.imported,
         x.returned AND x.sub_mrr_before = 0 AS returned, x.change_key,
         CASE WHEN sum(x.mrr_after - x.mrr_before) OVER g <> 0 THEN first_value(x.id) OVER (g ORDER BY x.ord, x.id, x.subscription_item_id) END AS movement_id
  FROM mrr_ls x
  WINDOW g AS (PARTITION BY x.customer_id, x.currency, x.movement_key, x.occurred_at)
),
mrr_m0 AS (
  SELECT l.merchant_id, l.movement_id AS id, l.customer_id, l.currency, l.occurred_at, sum(l.delta)::bigint AS delta,
         (array_agg(l.cause ORDER BY l.cause = 'upgrade' DESC, abs(l.delta) DESC, l.subscription_id, l.subscription_item_id))[1] AS cause, bool_or(l.returned) AS returned,
         bool_and(l.change_key IS NULL) AS scheduled
  FROM mrr_ln l WHERE l.movement_id IS NOT NULL
  GROUP BY l.merchant_id, l.movement_id, l.customer_id, l.currency, l.occurred_at
),
mrr_m1 AS (
  SELECT m.*, COALESCE(sum(m.delta) OVER w, 0)::bigint AS mrr_before, count(*) OVER w AS earlier,
         min(m.occurred_at) OVER (PARTITION BY m.customer_id, m.currency) AS cohort_at
  FROM mrr_m0 m
  WINDOW w AS (PARTITION BY m.customer_id, m.currency ORDER BY m.occurred_at, m.id ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)
),
mrr_m2 AS (
  SELECT m.*, (m.mrr_before + m.delta > 0)::int - (m.mrr_before > 0)::int AS logo_delta FROM mrr_m1 m
),
mrr_m3 AS (
  SELECT m.*, sum(m.logo_delta) OVER (PARTITION BY m.customer_id ORDER BY m.occurred_at, m.id ROWS UNBOUNDED PRECEDING) AS active
  FROM mrr_m2 m
),
mrr_mv AS (
  SELECT m.merchant_id, m.id, m.customer_id, m.currency, m.occurred_at, m.delta, m.mrr_before, m.mrr_before + m.delta AS mrr_after, m.logo_delta,
         (m.active > 0)::int - (m.active - m.logo_delta > 0)::int AS customer_logo_delta, m.cohort_at, m.cause,
         CASE WHEN m.cause = 'prune' THEN 'correction'
              WHEN m.mrr_before = 0 THEN CASE WHEN m.earlier > 0 THEN 'reactivation' WHEN m.active - m.logo_delta > 0 THEN 'new'
                                              WHEN m.returned THEN 'reactivation' ELSE 'new' END
              WHEN m.mrr_before + m.delta = 0 THEN 'churn' WHEN m.delta > 0 THEN 'expansion' ELSE 'contraction' END AS kind,
         CASE WHEN m.mrr_before > 0 AND m.mrr_before + m.delta = 0 AND m.cause <> 'prune' THEN m.cause IN ('canceled', 'merchant_canceled') END AS voluntary,
         m.scheduled
  FROM mrr_m3 m
),
mrr_rk AS (
  SELECT y.merchant_id, y.subscription_id, y.customer_id, y.currency, y.product_id, y.reason, y.at, v.amount
  FROM (SELECT x.merchant_id, x.subscription_id, x.customer_id, x.currency, x.product_id, x.occurred_at AS at, w.reason, w.entering, w.leaving
        FROM mrr_lx x
        CROSS JOIN LATERAL (SELECT CASE WHEN x.risk_after IS NOT NULL THEN x.mrr_after ELSE 0 END AS ra,
                                   CASE WHEN x.risk_before IS NOT NULL THEN x.mrr_before ELSE 0 END AS rb) r
        CROSS JOIN LATERAL (VALUES ('any', r.ra, r.rb),
                                   (x.risk_after, r.ra, CASE WHEN x.risk_before = x.risk_after THEN r.rb ELSE 0 END),
                                   (CASE WHEN x.risk_before IS DISTINCT FROM x.risk_after THEN x.risk_before END, 0, r.rb)) w(reason, entering, leaving)
        WHERE x.currency IS NOT NULL AND w.reason IS NOT NULL AND w.entering <> w.leaving) y
  CROSS JOIN LATERAL (VALUES (y.entering), (-y.leaving)) v(amount)
  WHERE v.amount <> 0
),
mrr_ri AS (
  SELECT k.*, sum(k.risk_delta) OVER w AS risk_after, sum(k.mrr_delta) OVER w AS mrr_after,
         count(*) FILTER (WHERE k.mrr_delta > 0) OVER (PARTITION BY k.subscription_id, k.at) - (k.mrr_delta > 0)::int AS entered_elsewhere
  FROM (SELECT x.merchant_id, x.subscription_id, x.currency, x.occurred_at AS at,
               sum(CASE WHEN x.risk_after IS NOT NULL THEN x.mrr_after ELSE 0 END - CASE WHEN x.risk_before IS NOT NULL THEN x.mrr_before ELSE 0 END) AS risk_delta,
               sum(x.mrr_after - x.mrr_before) AS mrr_delta,
               (array_agg(x.risk_after ORDER BY x.ord, x.id) FILTER (WHERE x.risk_after IS NOT NULL))[1] AS reason,
               (array_agg(x.product_id ORDER BY x.ord DESC, x.id DESC, x.subscription_item_id))[1] AS product_id,
               bool_or(x.cause IN ('prune', 'upgrade')) AS superseded, bool_or(x.cause IN ('canceled', 'merchant_canceled')) AS voluntary
        FROM mrr_lx x WHERE x.currency IS NOT NULL
        GROUP BY x.merchant_id, x.subscription_id, x.currency, x.occurred_at) k
  WINDOW w AS (PARTITION BY k.subscription_id, k.currency ORDER BY k.at ROWS UNBOUNDED PRECEDING)
),
mrr_cs AS (
  SELECT c.merchant_id, c.subscription_id, c.currency, min(c.at) AS opened_at, (array_agg(c.reason ORDER BY c.at))[1] AS entry_reason,
         min(c.at) FILTER (WHERE c.closes) AS closed_at, (array_agg(c.outcome ORDER BY c.at) FILTER (WHERE c.closes))[1] AS outcome,
         (array_agg(c.exit_mrr ORDER BY c.at) FILTER (WHERE c.closes))[1] AS mrr_at_exit,
         (array_agg(c.voluntary ORDER BY c.at) FILTER (WHERE c.closes AND c.outcome = 'churned'))[1] AS voluntary,
         (array_agg(c.product_id ORDER BY c.at DESC) FILTER (WHERE c.risk_after > 0 OR c.closes))[1] AS product_id
  FROM (SELECT i.*, i.risk_after - i.risk_delta > 0 AND i.risk_after = 0 AS closes,
               CASE WHEN i.mrr_after > 0 THEN 'recovered' WHEN i.superseded OR i.entered_elsewhere > 0 THEN 'superseded' ELSE 'churned' END AS outcome,
               CASE WHEN i.mrr_after > 0 THEN i.mrr_after ELSE i.risk_after - i.risk_delta END AS exit_mrr
        FROM (SELECT i.*, count(*) FILTER (WHERE i.risk_after - i.risk_delta = 0 AND i.risk_after > 0)
                            OVER (PARTITION BY i.subscription_id, i.currency ORDER BY i.at ROWS UNBOUNDED PRECEDING) AS case_no
              FROM mrr_ri i) i) c
  WHERE c.case_no > 0
  GROUP BY c.merchant_id, c.subscription_id, c.currency, c.case_no
),
mrr_rc AS (
  SELECT * FROM mrr_cs WHERE closed_at IS NOT NULL
),
mrr_now_items AS ` + NowItemsSQL("mrr_rows", "true", asOf) + `,
mrr_now AS ` + NowSQL("mrr_rows", "true", asOf)
}

// NowSQL is each subscription's aggregated facts at at, from the mrr_log rows
// of from (aliased r) where where holds: (merchant_id, subscription_id,
// customer_id, currency, product_id, price_id, level: sum of live item levels,
// mrr: what it adds at at, ends_at: its MRR's end still ahead, cancel_type,
// risk_reason and risk_at, its latest reason and when it was recorded).
func NowSQL(from, where, at string) string {
	return `(SELECT n.merchant_id, n.subscription_id, n.customer_id, n.currency, n.product_id, n.price_id, COALESCE(n.level, 0)::bigint AS level,
       CASE WHEN n.ends_at <= ` + at + ` THEN 0::bigint ELSE COALESCE(n.level, 0)::bigint END AS mrr,
       CASE WHEN n.ends_at > ` + at + ` THEN n.ends_at END AS ends_at, n.cancel_type, n.risk_reason, n.risk_at
  FROM (SELECT y.merchant_id, y.subscription_id, y.customer_id,
               (array_agg(y.currency ORDER BY (y.mrr > 0) DESC, y.subscription_item_id) FILTER (WHERE y.kind = 'level'))[1] AS currency,
               (array_agg(y.product_id ORDER BY (y.mrr > 0) DESC, y.subscription_item_id) FILTER (WHERE y.kind = 'level'))[1] AS product_id,
               (array_agg(y.price_id ORDER BY (y.mrr > 0) DESC, y.subscription_item_id) FILTER (WHERE y.kind = 'level'))[1] AS price_id,
               sum(y.mrr) FILTER (WHERE y.kind = 'level') AS level,
               max(` + endOfRow("y") + `) FILTER (WHERE y.kind = 'cancel' AND y.action <> 'reversed') AS ends_at,
               max(y.cancel_type) FILTER (WHERE y.kind = 'cancel' AND y.action <> 'reversed') AS cancel_type,
               max(y.risk_reason) FILTER (WHERE y.kind = 'risk') AS risk_reason,
               max(y.occurred_at) FILTER (WHERE y.kind = 'risk') AS risk_at
        FROM (SELECT DISTINCT ON (r.subscription_id, r.kind, r.subscription_item_id) r.merchant_id, r.subscription_id, r.subscription_item_id, r.customer_id, r.kind, r.occurred_at, r.currency,
                     r.product_id, r.price_id, r.mrr, r.action, r.cancel_type, r.decided_at, r.ends_at, r.risk_reason
              FROM ` + from + ` r
              WHERE ` + where + ` AND r.occurred_at <= ` + at + `
              ORDER BY r.subscription_id, r.kind, r.subscription_item_id, r.occurred_at DESC, r.id DESC) y
        GROUP BY y.merchant_id, y.subscription_id, y.customer_id) n)`
}

// NowItemsSQL is each subscription item's facts at at, joined with its
// subscription's latest cancel and risk facts: (merchant_id, subscription_id,
// subscription_item_id, customer_id, currency, product_id, price_id, level,
// mrr, ends_at, cancel_type, risk_reason, risk_at).
func NowItemsSQL(from, where, at string) string {
	return `(SELECT n.merchant_id, n.subscription_id, n.subscription_item_id, n.customer_id, n.currency, n.product_id, n.price_id,
       COALESCE(n.level, 0)::bigint AS level,
       CASE WHEN n.ends_at <= ` + at + ` THEN 0::bigint ELSE COALESCE(n.level, 0)::bigint END AS mrr,
       CASE WHEN n.ends_at > ` + at + ` THEN n.ends_at END AS ends_at, n.cancel_type, n.risk_reason, n.risk_at
  FROM (SELECT l.merchant_id, l.subscription_id, l.subscription_item_id, l.customer_id,
               l.currency, l.product_id, l.price_id, l.mrr AS level,
               c.ends_at, c.cancel_type, rk.risk_reason, rk.risk_at
        FROM (SELECT DISTINCT ON (r.subscription_id, r.subscription_item_id) r.merchant_id, r.subscription_id, r.subscription_item_id, r.customer_id,
                     r.currency, r.product_id, r.price_id, r.mrr
              FROM ` + from + ` r
              WHERE ` + where + ` AND r.kind = 'level' AND r.occurred_at <= ` + at + `
              ORDER BY r.subscription_id, r.subscription_item_id, r.occurred_at DESC, r.id DESC) l
        LEFT JOIN (SELECT DISTINCT ON (r.subscription_id) r.subscription_id,
                          CASE WHEN r.action <> 'reversed' THEN ` + endOfRow("r") + ` END AS ends_at,
                          CASE WHEN r.action <> 'reversed' THEN r.cancel_type END AS cancel_type
                   FROM ` + from + ` r
                   WHERE ` + where + ` AND r.kind = 'cancel' AND r.occurred_at <= ` + at + `
                   ORDER BY r.subscription_id, r.occurred_at DESC, r.id DESC) c
          ON c.subscription_id = l.subscription_id
        LEFT JOIN (SELECT DISTINCT ON (r.subscription_id) r.subscription_id, r.risk_reason, r.occurred_at AS risk_at
                   FROM ` + from + ` r
                   WHERE ` + where + ` AND r.kind = 'risk' AND r.occurred_at <= ` + at + `
                   ORDER BY r.subscription_id, r.occurred_at DESC, r.id DESC) rk
          ON rk.subscription_id = l.subscription_id) n)`
}

// RiskNowSQL is what is at risk now, from state: each subscription of now
// (NowSQL's rows) adding MRR at its instant with its status reason, card_expiring (the
// card OpenRails charges expires by its period's end: an engine
// subscription's own card or its customer's default, an NMI schedule's only
// when it names one, never an unverified provider-run one's, whose period
// end is its source's claim), delinquent (its customer in its currency:
// customers, currencies and since, the delinquency module's, bound as
// parallel arrays) or unverified for an engine renewal of its current period
// whose charge is unknown, which keeps no history (merchant_id,
// subscription_id, customer_id, currency, product_id, mrr, reasons, since:
// when the state reasons began, else when its status reason was recorded).
func RiskNowSQL(now, customers, currencies, since string) string {
	return `(SELECT n.merchant_id, n.subscription_id, n.customer_id, n.currency, n.product_id, n.mrr, rr.reasons,
       COALESCE(least(CASE WHEN c.expiring THEN s.current_period_starts_at END, d.since, CASE WHEN u.id IS NOT NULL THEN s.current_period_ends_at END),
                n.risk_at, s.started_at) AS since
  FROM ` + now + ` n
  JOIN billing.subscriptions s ON s.merchant_id = n.merchant_id AND s.id = n.subscription_id
  LEFT JOIN billing.customers cust ON cust.merchant_id = s.merchant_id AND cust.id = s.customer_id
   AND s.collection_policy = 'engine' AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.rail IN ('nmi', 'stripe')
  LEFT JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
   AND pm.id = CASE WHEN s.collection_policy IN ('engine', 'nmi_schedule') THEN COALESCE(s.payment_method_id, cust.default_payment_method_id) END
  LEFT JOIN unnest(` + customers + `::uuid[], ` + currencies + `::text[], ` + since + `::timestamptz[]) AS d (customer_id, currency, since)
   ON d.customer_id = n.customer_id AND d.currency = n.currency
  LEFT JOIN billing.actions u ON u.merchant_id = s.merchant_id AND u.subscription_id = s.id AND s.collection_policy = 'engine'
   AND u.intent_type = 'subscription_collection' AND u.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
   AND u.status = 'unknown_needs_verify' AND (u.payload ->> 'previous_period_end')::timestamptz = s.current_period_ends_at
  CROSS JOIN LATERAL (SELECT (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at
                             AND NOT (s.status = 'unverified' AND s.collection_policy IN ('nmi_schedule', 'provider')) AS expiring) c
  CROSS JOIN LATERAL (SELECT array_remove(ARRAY[n.risk_reason, CASE WHEN c.expiring THEN 'card_expiring' END,
                             CASE WHEN d.customer_id IS NOT NULL THEN 'delinquent' END,
                             CASE WHEN u.id IS NOT NULL AND n.risk_reason IS DISTINCT FROM 'unverified' THEN 'unverified' END], NULL) AS reasons) rr
  WHERE n.mrr > 0 AND s.deleted_at IS NULL AND rr.reasons <> '{}')`
}

// CaseSQL is each subscription's open at-risk case from the mrr_log rows of
// from (aliased r) where where holds, by at: the reason it entered with and
// since when, its first reason since it was last healthy
// (subscription_id, entry_reason, since).
func CaseSQL(from, where, at string) string {
	return `(SELECT DISTINCT ON (x.subscription_id) x.subscription_id, x.risk_reason AS entry_reason, x.occurred_at AS since
  FROM (SELECT r.subscription_id, r.risk_reason, r.occurred_at, r.id,
               count(*) FILTER (WHERE r.risk_reason IS NULL) OVER (PARTITION BY r.subscription_id ORDER BY r.occurred_at, r.id ROWS UNBOUNDED PRECEDING) AS g,
               count(*) FILTER (WHERE r.risk_reason IS NULL) OVER (PARTITION BY r.subscription_id) AS healthy
        FROM ` + from + ` r
        WHERE ` + where + ` AND r.kind = 'risk' AND r.occurred_at <= ` + at + `) x
  WHERE x.g = x.healthy AND x.risk_reason IS NOT NULL
  ORDER BY x.subscription_id, x.occurred_at, x.id)`
}

// ScheduledItemChangesSQL is merchant's pending item changes that move MRR,
// priced now: each item's target MRR (0 for a scheduled removal, else its
// pending/current price times its pending/current seats) less what that item
// of nowItems (NowItemsSQL's rows) adds, from the renewal on or after the
// change's effective date, plus live price migration moves on primary items
// without a pending change (merchant_id, subscription_id, subscription_item_id,
// customer_id, currency, product_id, effective_at, amount).
func ScheduledItemChangesSQL(nowItems, merchant string) string {
	return `(SELECT x.merchant_id, x.subscription_id, x.subscription_item_id, x.customer_id, x.currency, x.product_id, x.effective_at, x.target - x.mrr AS amount
  FROM (SELECT ni.merchant_id, ni.subscription_id, ni.subscription_item_id, ni.customer_id, ni.currency, ni.product_id, ni.mrr,
               greatest(s.current_period_ends_at, i.pending_effective_at) AS effective_at,
               CASE WHEN i.pending_remove THEN 0::bigint
                    ELSE least(` + UnitMRRSQL("p", "cy") + ` * greatest(COALESCE(i.pending_quantity, i.quantity), 1), 1000000000000000)::bigint END AS target
        FROM billing.subscription_items i
        JOIN billing.subscriptions s ON s.merchant_id = i.merchant_id AND s.id = i.subscription_id
        JOIN ` + nowItems + ` ni ON ni.subscription_id = i.subscription_id AND ni.subscription_item_id = i.id
        LEFT JOIN billing.prices p ON p.merchant_id = i.merchant_id AND p.id = COALESCE(i.pending_price_id, i.price_id)
        LEFT JOIN LATERAL ` + PriceCycleSQL("p") + ` cy ON p.id IS NOT NULL
        WHERE i.merchant_id = ` + merchant + ` AND i.removed_at IS NULL AND i.pending_effective_at IS NOT NULL
          AND ni.mrr > 0 AND ni.ends_at IS NULL AND (i.pending_remove OR p.currency = ni.currency)
        UNION ALL
        SELECT ni.merchant_id, ni.subscription_id, ni.subscription_item_id, ni.customer_id, ni.currency, ni.product_id, ni.mrr,
               greatest(s.current_period_ends_at, mv.effective_at) AS effective_at,
               least(mv.unit_mrr::numeric * mv.quantity, 1000000000000000)::bigint AS target
        FROM ` + MigrationMovesSQL(merchant) + ` mv
        JOIN billing.subscriptions s ON s.merchant_id = ` + merchant + ` AND s.id = mv.subscription_id
        JOIN billing.subscription_items i ON i.merchant_id = s.merchant_id AND i.subscription_id = s.id AND i.is_primary AND i.removed_at IS NULL AND i.pending_effective_at IS NULL
        JOIN ` + nowItems + ` ni ON ni.subscription_id = i.subscription_id AND ni.subscription_item_id = i.id
        JOIN billing.prices p ON p.merchant_id = ` + merchant + ` AND p.id = mv.price_id
        WHERE ni.mrr > 0 AND ni.ends_at IS NULL AND p.currency = ni.currency) x
  WHERE x.target <> x.mrr)`
}

// ScheduledChangesSQL is merchant's net pending MRR change per subscription,
// aggregated over all live items of nowItems (NowItemsSQL's rows)
// (subscription_id, customer_id, currency, product_id, effective_at, amount).
func ScheduledChangesSQL(nowItems, merchant string) string {
	return `(SELECT c.subscription_id, c.customer_id, c.currency,
       (array_agg(c.product_id ORDER BY abs(c.amount) DESC, c.subscription_item_id))[1] AS product_id,
       min(c.effective_at) AS effective_at,
       sum(c.amount)::bigint AS amount
  FROM ` + ScheduledItemChangesSQL(nowItems, merchant) + ` c
  GROUP BY c.subscription_id, c.customer_id, c.currency
  HAVING sum(c.amount) <> 0)`
}
