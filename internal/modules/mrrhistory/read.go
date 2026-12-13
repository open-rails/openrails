package mrrhistory

import (
	"slices"
	"strings"

	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// MRR reads query the 2 rebuildable projection tables (billing.mrr_movements
// and billing.mrr_movement_lines) plus partial covering indexes on
// billing.subscription_changes for cancel episodes and historical risk moves.
//
// WithProjection wraps sql with ONLY the CTE aliases that sql actually
// references:
//
//	mrr_mv         billing.mrr_movements filtered to merchant + stated_at <= asOf
//	mrr_ln         billing.mrr_movement_lines filtered to merchant + stated_at <= asOf
//	mrr_ep         cancel episodes from subscription_changes_cancel_episodes_idx
//	mrr_ep_items   cancel episodes for subscriptions that have MRR lines
//	mrr_now_items  each subscription item's MRR at asOf + scheduled end + risk
//	mrr_now        each subscription's aggregated MRR at asOf + scheduled end + risk
//	mrr_rk         at-risk MRR moves over subscriptions with risk history
//	mrr_cs         at-risk cases (open & closed)
//	mrr_rc         closed at-risk cases

var derivedTables = []string{
	"mrr_ep",
	"mrr_ep_items",
	"mrr_ln",
	"mrr_mv",
	"mrr_now",
	"mrr_now_items",
	"mrr_rc",
	"mrr_cs",
	"mrr_rk",
}

// ReferencedTables returns the MRR derived relations referenced as identifiers
// in sql, in deterministic order.
func ReferencedTables(sql string) []string {
	var out []string
	for _, name := range derivedTables {
		if containsIdent(sql, name) {
			out = append(out, name)
		}
	}
	return out
}

func containsIdent(sql, ident string) bool {
	for start := 0; start < len(sql); {
		i := strings.Index(sql[start:], ident)
		if i < 0 {
			return false
		}
		pos := start + i
		end := pos + len(ident)
		if (pos == 0 || !isIdentByte(sql[pos-1])) && (end == len(sql) || !isIdentByte(sql[end])) {
			return true
		}
		start = pos + 1
	}
	return false
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// WithProjection wraps sql with the minimal set of CTEs for the MRR relations
// sql references, scoped to merchant and asOf (SQL placeholders or literals).
func WithProjection(sql, merchant, asOf string) string {
	refs := ReferencedTables(sql)
	if len(refs) == 0 {
		return sql
	}
	has := func(name string) bool { return slices.Contains(refs, name) }

	var ctes []string
	if has("mrr_mv") {
		ctes = append(ctes, `mrr_mv AS NOT MATERIALIZED (
  SELECT m.merchant_id, m.id, m.customer_id, m.currency, m.occurred_at, m.delta, m.mrr_before, m.mrr_after,
         m.logo_delta, m.customer_logo_delta, m.cohort_at, m.cause, m.kind, m.voluntary, m.scheduled, m.stated_at
  FROM billing.mrr_movements m
  WHERE m.merchant_id = `+merchant+` AND m.stated_at <= `+asOf+`
)`)
	}
	if has("mrr_ln") {
		ctes = append(ctes, `mrr_ln AS NOT MATERIALIZED (
  SELECT l.merchant_id, l.id, l.movement_id, l.subscription_id, l.subscription_item_id, l.customer_id, l.psp_id,
         l.currency, l.product_id, l.price_id, l.occurred_at, l.mrr_before, l.mrr_after, l.delta,
         l.subscriber_delta, l.cause, l.scheduled, l.stated_at, l.seq
  FROM billing.mrr_movement_lines l
  WHERE l.merchant_id = `+merchant+` AND l.stated_at <= `+asOf+`
)`)
	}
	if has("mrr_ep") {
		ctes = append(ctes, "mrr_ep AS (\n  "+CancelEpisodesSQL(merchant, asOf, false)+"\n)")
	}
	if has("mrr_ep_items") {
		ctes = append(ctes, "mrr_ep_items AS (\n  "+CancelEpisodesSQL(merchant, asOf, true)+"\n)")
	}
	if has("mrr_now_items") {
		ctes = append(ctes, "mrr_now_items AS "+NowItemsSQL(merchant, "", asOf))
	}
	if has("mrr_now") {
		ctes = append(ctes, "mrr_now AS "+NowSQL(merchant, "", asOf))
	}
	needRisk := has("mrr_rk") || has("mrr_cs") || has("mrr_rc")
	if needRisk {
		ctes = append(ctes, riskChainCTEs(merchant, asOf, has("mrr_rk"), has("mrr_cs") || has("mrr_rc"), has("mrr_rc"))...)
	}
	joined := strings.Join(ctes, ",\n")
	if rest, ok := strings.CutPrefix(sql, "WITH "); ok {
		return "WITH " + joined + ",\n" + rest
	}
	return "WITH " + joined + "\n" + sql
}

// CancelEpisodesSQL builds the cancel-episodes query over
// billing.subscription_changes using subscription_changes_cancel_episodes_idx.
func CancelEpisodesSQL(merchant, asOf string, withItems bool) string {
	itemsFilter := ""
	if withItems {
		itemsFilter = ` AND EXISTS (SELECT 1 FROM billing.mrr_movement_lines l WHERE l.merchant_id = c.merchant_id AND l.subscription_id = c.subscription_id AND l.stated_at <= ` + asOf + `)`
	}
	return `SELECT c.merchant_id, c.subscription_id, c.customer_id,
         any_value(c.id) FILTER (WHERE c.cancel_action = 'decided') AS id,
         any_value(c.end_reason) FILTER (WHERE c.rn = c.st_rn) AS end_reason,
         any_value(c.to_canceled_at) FILTER (WHERE c.rn = c.st_rn) AS decided_at,
         any_value(CASE WHEN c.end_reason = 'upgrade' THEN c.to_canceled_at ELSE COALESCE(c.to_ended_at, c.to_canceled_at) END) FILTER (WHERE c.rn = c.st_rn) AS ends_at,
         any_value(CASE WHEN c.cancel_action = 'decided' AND c.to_canceled_at < c.occurred_at THEN c.to_canceled_at ELSE c.occurred_at END) FILTER (WHERE c.rn = c.st_rn) AS stated_at,
         any_value(c.occurred_at) FILTER (WHERE c.rn = c.rv_rn) AS reversed_at
  FROM (
    SELECT e.*,
           max(e.rn) FILTER (WHERE e.cancel_action <> 'reversed' AND (e.rv_rn IS NULL OR e.rn < e.rv_rn)) OVER w AS st_rn
    FROM (
      SELECT e.*,
             min(e.rn) FILTER (WHERE e.cancel_action = 'reversed') OVER w AS rv_rn
      FROM (
        SELECT c.merchant_id, c.subscription_id, s.customer_id, c.id, c.occurred_at,
               c.cancel_action, c.end_reason, c.to_canceled_at, c.to_ended_at,
               count(*) FILTER (WHERE c.cancel_action = 'decided') OVER w0 AS ep,
               row_number() OVER w0 AS rn
        FROM billing.subscription_changes c
        JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id
        WHERE c.merchant_id = ` + merchant + `
          AND c.kind = 'status' AND c.cancel_action IS NOT NULL
          AND (c.occurred_at <= ` + asOf + ` OR (c.cancel_action = 'decided' AND c.to_canceled_at <= ` + asOf + `))
          AND NOT ` + moneyutil.ExcludedTestPSP("s.merchant_id", "s.psp_id") + itemsFilter + `
        WINDOW w0 AS (PARTITION BY c.subscription_id ORDER BY c.occurred_at, c.id ROWS UNBOUNDED PRECEDING)
      ) e
      WHERE e.ep > 0
      WINDOW w AS (PARTITION BY e.subscription_id, e.merchant_id, e.customer_id, e.ep)
    ) e
    WINDOW w AS (PARTITION BY e.subscription_id, e.merchant_id, e.customer_id, e.ep)
  ) c
  GROUP BY c.subscription_id, c.merchant_id, c.customer_id, c.ep`
}

// riskEventsSQL returns deduplicated historical risk transitions from
// subscription_changes_risk_idx (touching only the ~2-5% of subscriptions that
// ever entered risk). Status transitions to 'ended' are ignored so a canceled
// past_due subscription keeps its risk reason until its MRR drops to zero.
func riskEventsSQL(merchant, subFilter, asOf string) string {
	subWhere := ""
	if subFilter != "" {
		subWhere = " AND c.subscription_id = ANY(" + subFilter + ")"
	}
	return `SELECT r.merchant_id, r.subscription_id, r.occurred_at, r.id, r.risk_reason,
         lag(r.risk_reason) OVER (PARTITION BY r.subscription_id ORDER BY r.occurred_at, r.id) AS risk_before
  FROM (
    SELECT r.merchant_id, r.subscription_id, r.occurred_at, r.id, r.risk_reason,
           lag(r.risk_reason) OVER (PARTITION BY r.subscription_id ORDER BY r.occurred_at, r.id) AS prev_reason,
           row_number() OVER (PARTITION BY r.subscription_id ORDER BY r.occurred_at, r.id) AS rn
    FROM (
      SELECT c.merchant_id, c.subscription_id, c.occurred_at, c.id,
             CASE
               WHEN c.kind = 'risk' THEN c.risk_reason
               WHEN c.to_status = 'past_due' AND c.to_dunning_state = 'awaiting_method' THEN 'needs_payment_method'
               WHEN c.to_status = 'past_due' THEN 'past_due'
               ELSE NULL
             END AS risk_reason
      FROM billing.subscription_changes c
      WHERE c.merchant_id = ` + merchant + subWhere + `
        AND (c.kind = 'risk' OR (c.kind = 'status' AND (c.from_status = 'past_due' OR c.to_status = 'past_due')))
        AND NOT (c.kind = 'status' AND c.to_status = 'ended')
        AND c.occurred_at <= ` + asOf + `
    ) r
  ) r
  WHERE (r.rn = 1 AND r.risk_reason IS NOT NULL)
     OR (r.rn > 1 AND r.risk_reason IS DISTINCT FROM r.prev_reason)`
}

func riskChainCTEs(merchant, asOf string, needRK, needCS, needRC bool) []string {
	ctes := []string{
		"mrr_rk_raw AS MATERIALIZED (\n  " + riskEventsSQL(merchant, "", asOf) + "\n)",
		`mrr_rk_lines AS MATERIALIZED (
  SELECT l.merchant_id, l.subscription_id, l.subscription_item_id, l.customer_id, l.occurred_at, l.seq, l.id,
         l.currency, l.product_id, l.price_id, l.mrr_before, l.mrr_after, l.cause
  FROM billing.mrr_movement_lines l
  WHERE l.merchant_id = ` + merchant + ` AND l.stated_at <= ` + asOf + `
    AND l.subscription_id IN (SELECT DISTINCT subscription_id FROM mrr_rk_raw)
)`,
		`mrr_rk_items AS (
  SELECT DISTINCT l.merchant_id, l.subscription_id, l.subscription_item_id, l.customer_id
  FROM mrr_rk_lines l
)`,
		`mrr_rk_ev AS (
  SELECT l.merchant_id, l.subscription_id, l.subscription_item_id, l.customer_id, l.occurred_at AS at,
         0 AS ord, l.seq, l.id, 'line'::text AS ty,
         l.currency, l.product_id, l.price_id, l.mrr_before, l.mrr_after, l.cause,
         NULL::text AS risk_reason, NULL::text AS risk_before
  FROM mrr_rk_lines l
  UNION ALL
  SELECT r.merchant_id, r.subscription_id, it.subscription_item_id, it.customer_id, r.occurred_at AS at,
         1 AS ord, 0::smallint AS seq, r.id, 'risk'::text AS ty,
         NULL, NULL, NULL, NULL, NULL, NULL,
         r.risk_reason, r.risk_before
  FROM mrr_rk_raw r
  JOIN mrr_rk_items it ON it.merchant_id = r.merchant_id AND it.subscription_id = r.subscription_id
)`,
		`mrr_rk_s1 AS (
  SELECT v.*,
         count(*) FILTER (WHERE v.ty = 'line') OVER w AS gl,
         count(*) FILTER (WHERE v.ty = 'risk') OVER w AS gr
  FROM mrr_rk_ev v
  WINDOW w AS (PARTITION BY v.subscription_id, v.subscription_item_id ORDER BY v.at, v.ord, v.seq, v.id ROWS UNBOUNDED PRECEDING)
)`,
		`mrr_rk_st AS (
  SELECT v.*,
         first_value(v.currency) OVER wl AS l_currency,
         first_value(v.product_id) OVER wl AS l_product,
         first_value(v.price_id) OVER wl AS l_price,
         COALESCE(first_value(v.mrr_after) OVER wl, 0) AS l_mrr,
         first_value(v.risk_reason) OVER wr AS r
  FROM mrr_rk_s1 v
  WINDOW wl AS (PARTITION BY v.subscription_id, v.subscription_item_id, v.gl ORDER BY v.at, v.ord, v.seq, v.id),
         wr AS (PARTITION BY v.subscription_id, v.subscription_item_id, v.gr ORDER BY v.at, v.ord, v.seq, v.id)
)`,
		`mrr_rk_lx AS (
  SELECT s.merchant_id, s.subscription_id, s.subscription_item_id, s.customer_id, s.at AS occurred_at, s.ord, s.seq, s.id, s.ty, s.cause,
         CASE WHEN s.ty = 'line' THEN s.currency ELSE s.l_currency END AS currency,
         CASE WHEN s.ty = 'line' THEN s.product_id ELSE s.l_product END AS product_id,
         CASE WHEN s.ty = 'line' THEN s.price_id ELSE s.l_price END AS price_id,
         CASE WHEN s.ty = 'line' THEN s.mrr_before ELSE s.l_mrr END AS mrr_before,
         CASE WHEN s.ty = 'line' THEN s.mrr_after ELSE s.l_mrr END AS mrr_after,
         s.r AS risk_after,
         CASE WHEN s.ty = 'risk' THEN s.risk_before ELSE s.r END AS risk_before
  FROM mrr_rk_st s
)`,
	}
	if needRK {
		ctes = append(ctes, `mrr_rk AS (
  SELECT y.merchant_id, y.subscription_id, y.customer_id, y.currency, y.product_id, y.reason, y.at, v.amount
  FROM (SELECT x.merchant_id, x.subscription_id, x.customer_id, x.currency, x.product_id, x.occurred_at AS at, w.reason, w.entering, w.leaving
        FROM mrr_rk_lx x
        CROSS JOIN LATERAL (SELECT CASE WHEN x.risk_after IS NOT NULL THEN x.mrr_after ELSE 0 END AS ra,
                                   CASE WHEN x.risk_before IS NOT NULL THEN x.mrr_before ELSE 0 END AS rb) r
        CROSS JOIN LATERAL (VALUES ('any', r.ra, r.rb),
                                   (x.risk_after, r.ra, CASE WHEN x.risk_before = x.risk_after THEN r.rb ELSE 0 END),
                                   (CASE WHEN x.risk_before IS DISTINCT FROM x.risk_after THEN x.risk_before END, 0, r.rb)) w(reason, entering, leaving)
        WHERE x.currency IS NOT NULL AND w.reason IS NOT NULL AND w.entering <> w.leaving) y
  CROSS JOIN LATERAL (VALUES (y.entering), (-y.leaving)) v(amount)
  WHERE v.amount <> 0
)`)
	}
	if needCS {
		ctes = append(ctes,
			`mrr_ri AS (
  SELECT k.*, sum(k.risk_delta) OVER w AS risk_after, sum(k.mrr_delta) OVER w AS mrr_after,
         count(*) FILTER (WHERE k.mrr_delta > 0) OVER (PARTITION BY k.subscription_id, k.at) - (k.mrr_delta > 0)::int AS entered_elsewhere
  FROM (SELECT x.merchant_id, x.subscription_id, x.currency, x.occurred_at AS at,
               sum(CASE WHEN x.risk_after IS NOT NULL THEN x.mrr_after ELSE 0 END - CASE WHEN x.risk_before IS NOT NULL THEN x.mrr_before ELSE 0 END) AS risk_delta,
               sum(x.mrr_after - x.mrr_before) AS mrr_delta,
               (array_agg(x.risk_after ORDER BY x.ord, x.seq, x.id) FILTER (WHERE x.risk_after IS NOT NULL))[1] AS reason,
               (array_agg(x.product_id ORDER BY x.ord DESC, x.seq DESC, x.id DESC, x.subscription_item_id))[1] AS product_id,
               bool_or(x.cause IN ('prune', 'upgrade')) AS superseded,
               bool_or(x.cause IN ('canceled', 'merchant_canceled')) AS voluntary
        FROM mrr_rk_lx x WHERE x.currency IS NOT NULL
        GROUP BY x.merchant_id, x.subscription_id, x.currency, x.occurred_at) k
  WINDOW w AS (PARTITION BY k.subscription_id, k.currency ORDER BY k.at ROWS UNBOUNDED PRECEDING)
)`,
			`mrr_cs AS (
  SELECT c.merchant_id, c.subscription_id, c.currency, min(c.at) AS opened_at,
         (array_agg(c.reason ORDER BY c.at))[1] AS entry_reason,
         min(c.at) FILTER (WHERE c.closes) AS closed_at,
         (array_agg(c.outcome ORDER BY c.at) FILTER (WHERE c.closes))[1] AS outcome,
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
)`,
		)
	}
	if needRC {
		ctes = append(ctes, `mrr_rc AS (SELECT * FROM mrr_cs WHERE closed_at IS NOT NULL)`)
	}
	return ctes
}

// NowItemsSQL returns each subscription item's MRR at instant at, joined with
// its subscription's scheduled future end (if any) and latest risk status:
// (merchant_id, subscription_id, subscription_item_id, customer_id, currency,
// product_id, price_id, level, mrr, ends_at, end_reason, risk_reason, risk_at).
// subFilter is optional (a uuid[] SQL expression when scoping to named subs).
func NowItemsSQL(merchant, subFilter, at string) string {
	subLineWhere, subChWhere := "", ""
	if subFilter != "" {
		subLineWhere = " AND l.subscription_id = ANY(" + subFilter + ")"
		subChWhere = " AND c.subscription_id = ANY(" + subFilter + ")"
	}
	return `(WITH latest_lines AS (
    SELECT DISTINCT ON (l.subscription_id, l.subscription_item_id)
           l.merchant_id, l.subscription_id, l.subscription_item_id, l.customer_id,
           l.currency, l.product_id, l.price_id, l.mrr_before, l.mrr_after AS mrr, l.cause
    FROM billing.mrr_movement_lines l
    WHERE l.merchant_id = ` + merchant + subLineWhere + `
      AND l.occurred_at <= ` + at + ` AND l.stated_at <= ` + at + `
    ORDER BY l.subscription_id, l.subscription_item_id, l.occurred_at DESC, l.seq DESC, l.id DESC
  ), latest_cancel AS (
    SELECT DISTINCT ON (c.subscription_id)
           c.subscription_id,
           CASE WHEN c.cancel_action <> 'reversed' THEN
             CASE WHEN c.end_reason = 'upgrade' THEN c.to_canceled_at ELSE COALESCE(c.to_ended_at, c.to_canceled_at) END
           END AS ends_at,
           CASE WHEN c.cancel_action <> 'reversed' THEN c.end_reason END AS end_reason
    FROM billing.subscription_changes c
    WHERE c.merchant_id = ` + merchant + subChWhere + `
      AND c.kind = 'status' AND c.cancel_action IS NOT NULL
      AND (c.occurred_at <= ` + at + ` OR (c.cancel_action = 'decided' AND c.to_canceled_at <= ` + at + `))
    ORDER BY c.subscription_id, c.occurred_at DESC, c.id DESC
  ), latest_risk AS (
    SELECT DISTINCT ON (r.subscription_id)
           r.subscription_id, r.risk_reason, r.occurred_at AS risk_at
    FROM (` + riskEventsSQL(merchant, subFilter, at) + `) r
    ORDER BY r.subscription_id, r.occurred_at DESC, r.id DESC
  )
  SELECT l.merchant_id, l.subscription_id, l.subscription_item_id, l.customer_id,
         l.currency, l.product_id, l.price_id,
         CASE
           WHEN COALESCE(l.mrr, 0) > 0 THEN l.mrr
           WHEN l.cause IN ('canceled', 'merchant_canceled', 'expired', 'chargeback', 'upgrade', 'unknown') THEN COALESCE(l.mrr_before, 0)
           ELSE 0
         END::bigint AS level,
         COALESCE(l.mrr, 0)::bigint AS mrr,
         CASE WHEN l.mrr > 0 AND c.ends_at > ` + at + ` THEN c.ends_at END AS ends_at,
         CASE WHEN l.mrr > 0 AND c.ends_at > ` + at + ` THEN c.end_reason END AS end_reason,
         rk.risk_reason, rk.risk_at
  FROM latest_lines l
  LEFT JOIN latest_cancel c ON c.subscription_id = l.subscription_id
  LEFT JOIN latest_risk rk ON rk.subscription_id = l.subscription_id)`
}

// NowSQL returns each subscription's aggregated MRR facts at instant at:
// (merchant_id, subscription_id, customer_id, currency, product_id, price_id,
// level, mrr, ends_at, end_reason, risk_reason, risk_at).
func NowSQL(merchant, subFilter, at string) string {
	return `(SELECT y.merchant_id, y.subscription_id, y.customer_id,
         (array_agg(y.currency ORDER BY (y.mrr > 0) DESC, y.subscription_item_id))[1] AS currency,
         (array_agg(y.product_id ORDER BY (y.mrr > 0) DESC, y.subscription_item_id))[1] AS product_id,
         (array_agg(y.price_id ORDER BY (y.mrr > 0) DESC, y.subscription_item_id))[1] AS price_id,
         sum(y.level)::bigint AS level,
         sum(y.mrr)::bigint AS mrr,
         max(y.ends_at) AS ends_at,
         max(y.end_reason) AS end_reason,
         max(y.risk_reason) AS risk_reason,
         max(y.risk_at) AS risk_at
  FROM ` + NowItemsSQL(merchant, subFilter, at) + ` y
  GROUP BY y.subscription_id, y.merchant_id, y.customer_id)`
}

// CaseSQL is each subscription's open at-risk case from
// subscription_changes_risk_idx by at: the reason it entered with and since
// when, its first reason since it was last healthy (subscription_id,
// entry_reason, since).
func CaseSQL(merchant, subFilter, at string) string {
	return `(SELECT DISTINCT ON (x.subscription_id) x.subscription_id, x.risk_reason AS entry_reason, x.occurred_at AS since
  FROM (SELECT r.subscription_id, r.risk_reason, r.occurred_at, r.id,
               count(*) FILTER (WHERE r.risk_reason IS NULL) OVER (PARTITION BY r.subscription_id ORDER BY r.occurred_at, r.id ROWS UNBOUNDED PRECEDING) AS g,
               count(*) FILTER (WHERE r.risk_reason IS NULL) OVER (PARTITION BY r.subscription_id) AS healthy
        FROM (` + riskEventsSQL(merchant, subFilter, at) + `) r) x
  WHERE x.g = x.healthy AND x.risk_reason IS NOT NULL
  ORDER BY x.subscription_id, x.occurred_at, x.id)`
}

// RiskNowSQL is what is at risk now, from state: each subscription of now
// (NowSQL's or NowItemsSQL's rows) adding MRR at its instant with its status
// risk reason, card_expiring, delinquent, or unverified.
func RiskNowSQL(now, customers, currencies, since string) string {
	return `(SELECT n.merchant_id, n.subscription_id, n.customer_id, n.currency, n.product_id, n.mrr, rr.reasons,
       COALESCE(least(CASE WHEN c.expiring THEN s.current_period_starts_at END, d.since, CASE WHEN u.id IS NOT NULL THEN s.current_period_ends_at END,
                      CASE WHEN pr.last_read_at IS NOT NULL AND pr.last_error IS NULL THEN pr.last_read_at END),
                n.risk_at, s.started_at) AS since
  FROM ` + now + ` n
  JOIN billing.subscriptions s ON s.merchant_id = n.merchant_id AND s.id = n.subscription_id
  LEFT JOIN billing.customers cust ON cust.merchant_id = s.merchant_id AND cust.id = s.customer_id
   AND s.collection_policy = 'engine' AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.rail IN ('nmi', 'stripe')
  LEFT JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
   AND pm.id = CASE WHEN s.collection_policy IN ('engine', 'nmi_schedule') THEN COALESCE(s.payment_method_id, cust.default_payment_method_id) END
  LEFT JOIN billing.prices price ON price.merchant_id = s.merchant_id AND price.id = s.price_id
  LEFT JOIN LATERAL ` + PriceCycleSQL("price") + ` pcy ON price.id IS NOT NULL
  LEFT JOIN billing.provider_schedules ps ON ps.merchant_id = s.merchant_id AND ps.psp_id = s.psp_id AND ps.rail_subscription_key = s.rail_subscription_key
  LEFT JOIN unnest(` + customers + `::uuid[], ` + currencies + `::text[], ` + since + `::timestamptz[]) AS d (customer_id, currency, since)
   ON d.customer_id = n.customer_id AND d.currency = n.currency
  LEFT JOIN billing.actions u ON u.merchant_id = s.merchant_id AND u.subscription_id = s.id AND s.collection_policy = 'engine'
   AND u.intent_type = 'subscription_collection' AND u.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
   AND u.status = 'unknown_needs_verify' AND (u.payload ->> 'previous_period_end')::timestamptz = s.current_period_ends_at
  LEFT JOIN billing.psp_reads pr ON pr.merchant_id = s.merchant_id AND pr.subscription_id = s.id
   AND s.collection_policy <> 'engine' AND 'unverified' = ANY(pr.reasons)
  CROSS JOIN LATERAL (SELECT (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' AS card_expires_at) exp
  CROSS JOIN LATERAL (
    SELECT CASE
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
  ) cad
  LEFT JOIN LATERAL (
    SELECT 1 AS ok WHERE
      (s.status = 'active' AND (
        (s.current_period_starts_at IS NOT NULL AND s.current_period_starts_at >= exp.card_expires_at)
        OR (COALESCE(s.current_period_ends_at, ps.next_billing_at) IS NOT NULL
            AND COALESCE(s.current_period_ends_at, ps.next_billing_at) >= exp.card_expires_at + cad.cadence)
      ))
      OR (ps.last_billed_at IS NOT NULL AND ps.last_billed_at >= exp.card_expires_at)
      OR EXISTS (
        SELECT 1 FROM billing.payments pay
        WHERE pay.merchant_id = s.merchant_id
          AND pay.subscription_id = s.id
          AND pay.deleted_at IS NULL
          AND pay.amount > 0
          AND pay.reversal_kind IS NULL
          AND pay.occurred_at >= exp.card_expires_at
      )
      OR EXISTS (
        SELECT 1 FROM billing.payments pay
        WHERE pay.merchant_id = s.merchant_id
          AND pay.payment_method_id = pm.id
          AND pay.deleted_at IS NULL
          AND pay.amount > 0
          AND pay.reversal_kind IS NULL
          AND pay.occurred_at >= exp.card_expires_at
      )
      OR (
        SELECT pa.attempted_at FROM billing.payment_attempts pa
        WHERE pa.merchant_id = s.merchant_id
          AND pa.subscription_id IS NOT NULL
          AND pa.subscription_id = s.id
          AND pa.outcome = 'approved'
          AND pa.kind <> 'verify'
          AND pa.attempted_at >= exp.card_expires_at
        ORDER BY pa.attempted_at LIMIT 1
      ) IS NOT NULL
      OR (
        SELECT pa.attempted_at FROM billing.payment_attempts pa
        WHERE pa.merchant_id = s.merchant_id
          AND pa.payment_method_id = pm.id
          AND pa.outcome = 'approved'
          AND pa.kind <> 'verify'
          AND pa.attempted_at >= exp.card_expires_at
        ORDER BY pa.attempted_at LIMIT 1
      ) IS NOT NULL
  ) pa_ok ON exp.card_expires_at <= GREATEST(COALESCE(s.current_period_ends_at, ps.next_billing_at), now())
   AND NOT (s.collection_policy IN ('nmi_schedule', 'provider') AND (s.provider_read_at IS NULL OR pr.subscription_id IS NOT NULL))
  CROSS JOIN LATERAL (SELECT exp.card_expires_at <= GREATEST(COALESCE(s.current_period_ends_at, ps.next_billing_at), now())
                             AND NOT (s.collection_policy IN ('nmi_schedule', 'provider') AND (s.provider_read_at IS NULL OR pr.subscription_id IS NOT NULL))
                             AND pa_ok.ok IS NULL AS expiring) c
  CROSS JOIN LATERAL (SELECT array_remove(ARRAY[n.risk_reason, CASE WHEN c.expiring THEN 'card_expiring' END,
                             CASE WHEN d.customer_id IS NOT NULL THEN 'delinquent' END,
                             CASE WHEN (u.id IS NOT NULL OR (pr.last_read_at IS NOT NULL AND pr.last_error IS NULL)) AND n.risk_reason IS DISTINCT FROM 'unverified' THEN 'unverified' END], NULL) AS reasons) rr
  WHERE n.mrr > 0 AND s.deleted_at IS NULL AND rr.reasons <> '{}')`
}

// ScheduledItemChangesSQL is merchant's pending item changes that move MRR,
// priced now: each item's target MRR less what that item of nowItems adds,
// from the renewal on or after the change's effective date, plus live price
// migration moves on primary items without a pending change.
func ScheduledItemChangesSQL(nowItems, merchant string) string {
	return ScheduledItemChangesForSQL(nowItems, merchant, "")
}

// ScheduledItemChangesForSQL is ScheduledItemChangesSQL scoped to subIDs (a
// uuid[] SQL expression) when non-empty.
func ScheduledItemChangesForSQL(nowItems, merchant, subIDs string) string {
	itemScope, subScope := "", ""
	if subIDs != "" {
		itemScope = " AND i.subscription_id = ANY(" + subIDs + ")"
		subScope = " AND s.id = ANY(" + subIDs + ")"
	}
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
        WHERE i.merchant_id = ` + merchant + itemScope + ` AND i.removed_at IS NULL AND i.pending_effective_at IS NOT NULL
          AND ni.mrr > 0 AND ni.ends_at IS NULL AND (i.pending_remove OR p.currency = ni.currency)
        UNION ALL
        SELECT ni.merchant_id, ni.subscription_id, ni.subscription_item_id, ni.customer_id, ni.currency, ni.product_id, ni.mrr,
               greatest(s.current_period_ends_at, greatest(g.effective_at, g.notice_ends_at)) AS effective_at,
               least(g.unit_mrr::numeric * (CASE WHEN tp.quantity IS NULL THEN 1 ELSE greatest(COALESCE(s.quantity, (tp.quantity->>'min')::integer), 1) END), 1000000000000000)::bigint AS target
        FROM billing.price_migrations g
        JOIN billing.prices sp ON sp.merchant_id = g.merchant_id
        JOIN billing.prices tp ON tp.merchant_id = g.merchant_id AND tp.id = g.to_price_id
        JOIN billing.subscriptions s ON s.merchant_id = sp.merchant_id AND s.price_id = sp.id
        JOIN billing.subscription_items i ON i.merchant_id = s.merchant_id AND i.subscription_id = s.id AND i.is_primary AND i.removed_at IS NULL AND i.pending_effective_at IS NULL
        JOIN ` + nowItems + ` ni ON ni.subscription_id = i.subscription_id AND ni.subscription_item_id = i.id
        WHERE g.merchant_id = ` + merchant + subScope + ` AND ` + migrationMovePending + `
          AND ni.mrr > 0 AND ni.ends_at IS NULL AND tp.currency = ni.currency) x
  WHERE x.target <> x.mrr)`
}

// ScheduledChangesSQL is merchant's net pending MRR change per subscription,
// aggregated over all live items of nowItems.
func ScheduledChangesSQL(nowItems, merchant string) string {
	return ScheduledChangesForSQL(nowItems, merchant, "")
}

// ScheduledChangesForSQL is ScheduledChangesSQL scoped to subIDs when non-empty.
func ScheduledChangesForSQL(nowItems, merchant, subIDs string) string {
	return `(SELECT c.subscription_id, c.customer_id, c.currency,
       (array_agg(c.product_id ORDER BY abs(c.amount) DESC, c.subscription_item_id))[1] AS product_id,
       min(c.effective_at) AS effective_at,
       sum(c.amount)::bigint AS amount
  FROM ` + ScheduledItemChangesForSQL(nowItems, merchant, subIDs) + ` c
  GROUP BY c.subscription_id, c.customer_id, c.currency
  HAVING sum(c.amount) <> 0)`
}
