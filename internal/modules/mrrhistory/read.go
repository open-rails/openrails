package mrrhistory

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Every MRR figure is computed from the log when read. A statement reads a
// merchant's rows once (mrr_rows, an index-only scan by subscription and
// time) and names what it needs of the relations derived from them:
//
//	mrr_ep   each cancel decision: decided, its end reason and end as last stated,
//	         and its reversal (merchant_id, subscription_id, customer_id, id,
//	         end_reason, decided_at, ends_at, reversed_at)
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

const mrrRowsCols = `r.merchant_id, r.subscription_id, r.subscription_item_id, r.customer_id, r.kind, r.occurred_at, r.id, r.change_id, r.currency, r.product_id, r.price_id,
         r.mrr_before, r.mrr, r.cause, r.imported, r.returned, r.action, r.end_reason, r.decided_at, r.ends_at, r.risk_reason`

// notTest leaves out the rows of a subscription on a test PSP of a merchant
// that has a live one: its MRR counts nowhere (livemoney).
var notTest = " AND NOT " + moneyutil.ExcludedTestSubscription("r.merchant_id", "r.subscription_id")

// Rows is the CTE mrr_rows: merchant's rows by asOf, read once.
func Rows(merchant, asOf string) string {
	return `mrr_rows AS MATERIALIZED (
  SELECT ` + mrrRowsCols + `
  FROM billing.mrr_log r
  WHERE r.merchant_id = ` + merchant + ` AND r.occurred_at <= ` + asOf + notTest + `
)`
}

// endOfRow is the end a decided or amended cancel row of alias states: an
// upgrade's or an undated one's is its decision.
func endOfRow(alias string) string {
	return "CASE WHEN " + alias + ".end_reason = 'upgrade' THEN " + alias + ".decided_at ELSE COALESCE(" + alias + ".ends_at, " + alias + ".decided_at) END"
}

// cancelEpisodesSQL builds the cancel-episodes query over mrr_rows (with
// optional extra predicate on r). Uses a single window pass + any_value
// instead of per-column ordered array_agg sorts.
func cancelEpisodesSQL(extraWhere string) string {
	return `SELECT c.merchant_id, c.subscription_id, c.customer_id,
         any_value(c.id) FILTER (WHERE c.action = 'decided') AS id,
         any_value(c.end_reason) FILTER (WHERE c.rn = c.st_rn) AS end_reason,
         any_value(c.decided_at) FILTER (WHERE c.rn = c.st_rn) AS decided_at,
         any_value(` + endOfRow("c") + `) FILTER (WHERE c.rn = c.st_rn) AS ends_at,
         any_value(c.occurred_at) FILTER (WHERE c.rn = c.st_rn) AS stated_at,
         any_value(c.change_id) FILTER (WHERE c.rn = c.st_rn) AS stated_change,
         any_value(c.occurred_at) FILTER (WHERE c.rn = c.rv_rn) AS reversed_at,
         any_value(c.id) FILTER (WHERE c.rn = c.rv_rn) AS reversed_id,
         any_value(c.change_id) FILTER (WHERE c.rn = c.rv_rn) AS reversed_change
  FROM (
    SELECT e.*,
           max(e.rn) FILTER (WHERE e.action <> 'reversed' AND (e.rv_rn IS NULL OR e.rn < e.rv_rn)) OVER w AS st_rn
    FROM (
      SELECT e.*,
             min(e.rn) FILTER (WHERE e.action = 'reversed') OVER w AS rv_rn
      FROM (
        SELECT r.merchant_id, r.subscription_id, r.customer_id, r.id, r.occurred_at, r.change_id, r.action, r.end_reason, r.decided_at, r.ends_at,
               count(*) FILTER (WHERE r.action = 'decided') OVER w0 AS ep,
               row_number() OVER w0 AS rn
        FROM mrr_rows r WHERE r.kind = 'cancel'` + extraWhere + `
        WINDOW w0 AS (PARTITION BY r.subscription_id ORDER BY r.occurred_at, r.id ROWS UNBOUNDED PRECEDING)
      ) e
      WHERE e.ep > 0
      WINDOW w AS (PARTITION BY e.subscription_id, e.merchant_id, e.customer_id, e.ep)
    ) e
    WINDOW w AS (PARTITION BY e.subscription_id, e.merchant_id, e.customer_id, e.ep)
  ) c
  GROUP BY c.subscription_id, c.merchant_id, c.customer_id, c.ep`
}

const (
	mrrItemsSQL = `SELECT DISTINCT r.merchant_id, r.subscription_id, r.subscription_item_id
  FROM mrr_rows r
  WHERE r.kind = 'level'`

	mrrEpItemsFilter = ` AND EXISTS (SELECT 1 FROM mrr_items it WHERE it.merchant_id = r.merchant_id AND it.subscription_id = r.subscription_id)`

	mrrEvSQL = `SELECT r.merchant_id, r.subscription_id, r.subscription_item_id, r.customer_id, r.occurred_at AS at, 0 AS ord, r.id,
         'level'::text AS ty, r.currency, r.product_id, r.price_id, r.mrr_before, r.mrr, r.cause, r.change_id AS change_key, r.imported, r.returned,
         0 AS c, NULL::text AS risk_reason, NULL::text AS risk_before
  FROM mrr_rows r WHERE r.kind = 'level'
  UNION ALL
  SELECT e.merchant_id, e.subscription_id, it.subscription_item_id, e.customer_id, e.ends_at, 1, e.id, 'end', NULL, NULL, NULL, NULL, NULL,
         CASE e.end_reason WHEN 'user' THEN 'canceled' WHEN 'merchant' THEN 'merchant_canceled' WHEN 'refund' THEN 'merchant_canceled' WHEN 'chargeback' THEN 'chargeback'
              WHEN 'upgrade' THEN 'upgrade' WHEN 'dunning_exhausted' THEN 'expired' WHEN 'unpaid_cutoff' THEN 'expired' WHEN 'abandoned' THEN 'expired' ELSE 'unknown' END,
         CASE WHEN e.ends_at <= e.stated_at THEN e.stated_change END, false, false, 1, NULL, NULL
  FROM mrr_ep_items e
  JOIN mrr_items it ON it.merchant_id = e.merchant_id AND it.subscription_id = e.subscription_id
  WHERE e.reversed_at IS NULL OR e.ends_at < e.reversed_at
  UNION ALL
  SELECT e.merchant_id, e.subscription_id, it.subscription_item_id, e.customer_id, e.reversed_at, 2, e.reversed_id, 'resume', NULL, NULL, NULL, NULL, NULL,
         'resumed', e.reversed_change, false, false, -1, NULL, NULL
  FROM mrr_ep_items e
  JOIN mrr_items it ON it.merchant_id = e.merchant_id AND it.subscription_id = e.subscription_id
  WHERE e.ends_at < e.reversed_at
  UNION ALL
  SELECT rk.merchant_id, rk.subscription_id, it.subscription_item_id, rk.customer_id, rk.occurred_at, 3, rk.id, 'risk', NULL, NULL, NULL, NULL, NULL, NULL, rk.change_id, false, false,
         0, rk.risk_reason, rk.risk_before
  FROM (SELECT r.merchant_id, r.subscription_id, r.customer_id, r.occurred_at, r.id, r.change_id, r.risk_reason,
               lag(r.risk_reason) OVER (PARTITION BY r.subscription_id ORDER BY r.occurred_at, r.id) AS risk_before
        FROM mrr_rows r WHERE r.kind = 'risk'
          AND EXISTS (SELECT 1 FROM mrr_items it WHERE it.merchant_id = r.merchant_id AND it.subscription_id = r.subscription_id)) rk
  JOIN mrr_items it ON it.merchant_id = rk.merchant_id AND it.subscription_id = rk.subscription_id`

	mrrS1SQL = `SELECT v.*, count(*) FILTER (WHERE v.ty = 'level') OVER w AS gl, count(*) FILTER (WHERE v.ty = 'risk') OVER w AS gr, sum(v.c) OVER w AS ended
  FROM mrr_ev v
  WINDOW w AS (PARTITION BY v.subscription_id, v.subscription_item_id ORDER BY v.at, v.ord, v.id ROWS UNBOUNDED PRECEDING)`

	mrrStSQL = `SELECT v.*, first_value(v.currency) OVER wl AS l_currency, first_value(v.product_id) OVER wl AS l_product,
         first_value(v.price_id) OVER wl AS l_price, COALESCE(first_value(v.mrr) OVER wl, 0) AS l_mrr, first_value(v.risk_reason) OVER wr AS r
  FROM mrr_s1 v
  WINDOW wl AS (PARTITION BY v.subscription_id, v.subscription_item_id, v.gl ORDER BY v.at, v.ord, v.id),
         wr AS (PARTITION BY v.subscription_id, v.subscription_item_id, v.gr ORDER BY v.at, v.ord, v.id)`

	mrrLxSQL = `SELECT s.merchant_id, s.subscription_id, s.subscription_item_id, s.customer_id, s.at AS occurred_at, s.ord, s.id, s.ty, s.cause, s.change_key, s.imported, s.returned,
         CASE WHEN s.ty = 'level' THEN s.currency ELSE s.l_currency END AS currency,
         CASE WHEN s.ty = 'level' THEN s.product_id ELSE s.l_product END AS product_id,
         CASE WHEN s.ty = 'level' THEN s.price_id ELSE s.l_price END AS price_id,
         CASE WHEN s.ended - s.c > 0 THEN 0 WHEN s.ty = 'level' THEN s.mrr_before ELSE s.l_mrr END AS mrr_before,
         CASE WHEN s.ended > 0 THEN 0 WHEN s.ty = 'level' THEN s.mrr ELSE s.l_mrr END AS mrr_after,
         s.r AS risk_after, CASE WHEN s.ty = 'risk' THEN s.risk_before ELSE s.r END AS risk_before
  FROM mrr_st s`

	mrrLkSQL = `SELECT x.*, CASE WHEN NOT x.imported THEN x.change_key
                   WHEN NOT bool_and(x.imported) OVER i THEN first_value(x.change_key) OVER (i ORDER BY x.imported, x.ord, x.id, x.subscription_item_id) END AS movement_key
  FROM mrr_lx x
  WHERE x.ty <> 'risk' AND x.mrr_before <> x.mrr_after
  WINDOW i AS (PARTITION BY x.customer_id, x.currency, x.occurred_at)`

	mrrLsSQL = `SELECT x.*,
         COALESCE(sum(x.mrr_after - x.mrr_before) OVER ws, 0)::bigint AS sub_mrr_before
  FROM mrr_lk x
  WINDOW ws AS (PARTITION BY x.subscription_id, x.currency ORDER BY x.occurred_at, x.ord, x.id, x.subscription_item_id ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)`

	mrrLnSQL = `SELECT x.merchant_id, x.id, x.subscription_id, x.subscription_item_id, x.customer_id, x.currency, x.product_id, x.price_id, x.occurred_at, x.mrr_before, x.mrr_after,
         x.mrr_after - x.mrr_before AS delta,
         ((x.sub_mrr_before + (x.mrr_after - x.mrr_before)) > 0)::int - (x.sub_mrr_before > 0)::int AS subscriber_delta,
         x.cause, x.imported,
         x.returned AND x.sub_mrr_before = 0 AS returned, x.change_key,
         CASE WHEN sum(x.mrr_after - x.mrr_before) OVER g <> 0 THEN first_value(x.id) OVER (g ORDER BY x.ord, x.id, x.subscription_item_id) END AS movement_id
  FROM mrr_ls x
  WINDOW g AS (PARTITION BY x.customer_id, x.currency, x.movement_key, x.occurred_at)`

	mrrM0SQL = `SELECT l.merchant_id, l.movement_id AS id, l.customer_id, l.currency, l.occurred_at, sum(l.delta)::bigint AS delta,
         (array_agg(l.cause ORDER BY l.cause = 'upgrade' DESC, abs(l.delta) DESC, l.subscription_id, l.subscription_item_id))[1] AS cause, bool_or(l.returned) AS returned,
         bool_and(l.change_key IS NULL) AS scheduled
  FROM mrr_ln l WHERE l.movement_id IS NOT NULL
  GROUP BY l.merchant_id, l.movement_id, l.customer_id, l.currency, l.occurred_at`

	mrrM1SQL = `SELECT m.*, COALESCE(sum(m.delta) OVER w, 0)::bigint AS mrr_before, count(*) OVER w AS earlier,
         min(m.occurred_at) OVER (PARTITION BY m.customer_id, m.currency) AS cohort_at
  FROM mrr_m0 m
  WINDOW w AS (PARTITION BY m.customer_id, m.currency ORDER BY m.occurred_at, m.id ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)`

	mrrM2SQL = `SELECT m.*, (m.mrr_before + m.delta > 0)::int - (m.mrr_before > 0)::int AS logo_delta FROM mrr_m1 m`

	mrrM3SQL = `SELECT m.*, sum(m.logo_delta) OVER (PARTITION BY m.customer_id ORDER BY m.occurred_at, m.id, m.currency ROWS UNBOUNDED PRECEDING) AS active
  FROM mrr_m2 m`

	mrrMvSQL = `SELECT m.merchant_id, m.id, m.customer_id, m.currency, m.occurred_at, m.delta, m.mrr_before, m.mrr_before + m.delta AS mrr_after, m.logo_delta,
         (m.active > 0)::int - (m.active - m.logo_delta > 0)::int AS customer_logo_delta, m.cohort_at, m.cause,
         CASE WHEN m.cause = 'prune' THEN 'correction'
              WHEN m.mrr_before = 0 THEN CASE WHEN m.earlier > 0 THEN 'reactivation' WHEN m.active - m.logo_delta > 0 THEN 'new'
                                              WHEN m.returned THEN 'reactivation' ELSE 'new' END
              WHEN m.mrr_before + m.delta = 0 THEN 'churn' WHEN m.delta > 0 THEN 'expansion' ELSE 'contraction' END AS kind,
         CASE WHEN m.mrr_before > 0 AND m.mrr_before + m.delta = 0 AND m.cause <> 'prune' THEN m.cause IN ('canceled', 'merchant_canceled') END AS voluntary,
         m.scheduled
  FROM mrr_m3 m`

	mrrRkSQL = `SELECT y.merchant_id, y.subscription_id, y.customer_id, y.currency, y.product_id, y.reason, y.at, v.amount
  FROM (SELECT x.merchant_id, x.subscription_id, x.customer_id, x.currency, x.product_id, x.occurred_at AS at, w.reason, w.entering, w.leaving
        FROM mrr_lx x
        CROSS JOIN LATERAL (SELECT CASE WHEN x.risk_after IS NOT NULL THEN x.mrr_after ELSE 0 END AS ra,
                                   CASE WHEN x.risk_before IS NOT NULL THEN x.mrr_before ELSE 0 END AS rb) r
        CROSS JOIN LATERAL (VALUES ('any', r.ra, r.rb),
                                   (x.risk_after, r.ra, CASE WHEN x.risk_before = x.risk_after THEN r.rb ELSE 0 END),
                                   (CASE WHEN x.risk_before IS DISTINCT FROM x.risk_after THEN x.risk_before END, 0, r.rb)) w(reason, entering, leaving)
        WHERE x.currency IS NOT NULL AND w.reason IS NOT NULL AND w.entering <> w.leaving) y
  CROSS JOIN LATERAL (VALUES (y.entering), (-y.leaving)) v(amount)
  WHERE v.amount <> 0`

	mrrRiSQL = `SELECT k.*, sum(k.risk_delta) OVER w AS risk_after, sum(k.mrr_delta) OVER w AS mrr_after,
         count(*) FILTER (WHERE k.mrr_delta > 0) OVER (PARTITION BY k.subscription_id, k.at) - (k.mrr_delta > 0)::int AS entered_elsewhere
  FROM (SELECT x.merchant_id, x.subscription_id, x.currency, x.occurred_at AS at,
               sum(CASE WHEN x.risk_after IS NOT NULL THEN x.mrr_after ELSE 0 END - CASE WHEN x.risk_before IS NOT NULL THEN x.mrr_before ELSE 0 END) AS risk_delta,
               sum(x.mrr_after - x.mrr_before) AS mrr_delta,
               (array_agg(x.risk_after ORDER BY x.ord, x.id) FILTER (WHERE x.risk_after IS NOT NULL))[1] AS reason,
               (array_agg(x.product_id ORDER BY x.ord DESC, x.id DESC, x.subscription_item_id))[1] AS product_id,
               bool_or(x.cause IN ('prune', 'upgrade')) AS superseded, bool_or(x.cause IN ('canceled', 'merchant_canceled')) AS voluntary
        FROM mrr_lx x WHERE x.currency IS NOT NULL
        GROUP BY x.merchant_id, x.subscription_id, x.currency, x.occurred_at) k
  WINDOW w AS (PARTITION BY k.subscription_id, k.currency ORDER BY k.at ROWS UNBOUNDED PRECEDING)`

	mrrCsSQL = `SELECT c.merchant_id, c.subscription_id, c.currency, min(c.at) AS opened_at, (array_agg(c.reason ORDER BY c.at))[1] AS entry_reason,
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
  GROUP BY c.merchant_id, c.subscription_id, c.currency, c.case_no`

	mrrRcSQL = `SELECT * FROM mrr_cs WHERE closed_at IS NOT NULL`
)

// Derived is the CTEs computed from mrr_rows (see the package's reads).
func Derived(asOf string) string {
	return "mrr_ep AS (\n  " + cancelEpisodesSQL("") + "\n),\n" +
		"mrr_items AS (\n  " + mrrItemsSQL + "\n),\n" +
		"mrr_ep_items AS (\n  " + cancelEpisodesSQL(mrrEpItemsFilter) + "\n),\n" +
		"mrr_ev AS (\n  " + mrrEvSQL + "\n),\n" +
		"mrr_s1 AS (\n  " + mrrS1SQL + "\n),\n" +
		"mrr_st AS (\n  " + mrrStSQL + "\n),\n" +
		"mrr_lx AS (\n  " + mrrLxSQL + "\n),\n" +
		"mrr_lk AS (\n  " + mrrLkSQL + "\n),\n" +
		"mrr_ls AS (\n  " + mrrLsSQL + "\n),\n" +
		"mrr_ln AS (\n  " + mrrLnSQL + "\n),\n" +
		"mrr_m0 AS (\n  " + mrrM0SQL + "\n),\n" +
		"mrr_m1 AS (\n  " + mrrM1SQL + "\n),\n" +
		"mrr_m2 AS (\n  " + mrrM2SQL + "\n),\n" +
		"mrr_m3 AS (\n  " + mrrM3SQL + "\n),\n" +
		"mrr_mv AS (\n  " + mrrMvSQL + "\n),\n" +
		"mrr_rk AS (\n  " + mrrRkSQL + "\n),\n" +
		"mrr_ri AS (\n  " + mrrRiSQL + "\n),\n" +
		"mrr_cs AS (\n  " + mrrCsSQL + "\n),\n" +
		"mrr_rc AS (\n  " + mrrRcSQL + "\n),\n" +
		"mrr_now_items AS " + NowItemsSQL("mrr_rows", "true", asOf) + ",\n" +
		"mrr_now AS " + NowSQL("mrr_rows", "true", asOf)
}

// derivedTables are the consumer relations a query over the MRR log may read,
// materialized on demand as ON COMMIT DROP temp tables inside a shared tx.
var derivedTables = []string{
	"mrr_ep",
	"mrr_ep_items",
	"mrr_ln",
	"mrr_mv",
	"mrr_now",
	"mrr_now_items",
	"mrr_rc",
	"mrr_rk",
}

// ReferencedTables returns the derived MRR relations referenced as identifiers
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

// ErrTempTableUnavailable reports that PostgreSQL refused to create or populate
// a transaction-local temp table (read-only transaction, missing TEMP
// privilege, or full temp tablespace) so callers can fall back cleanly to
// direct CTE execution.
var ErrTempTableUnavailable = errors.New("mrrhistory: temp tables unavailable")

func classifyTempErr(op string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "25006", // read_only_sql_transaction
			"42501", // insufficient_privilege
			"53100": // disk_full
			return fmt.Errorf("%s: %w: %w", op, ErrTempTableUnavailable, err)
		}
	}
	return fmt.Errorf("%s: %w", op, err)
}

// WithTemp wraps sql with non-materialized CTE aliases pointing each named
// derived relation at its transaction-local pg_temp table.
func WithTemp(sql string, tables ...string) string {
	return WithTempPrefix(sql, "", tables...)
}

// WithTempPrefix wraps sql with non-materialized CTE aliases pointing each
// named derived relation at pg_temp.<prefix><name>.
func WithTempPrefix(sql, prefix string, tables ...string) string {
	if len(tables) == 0 {
		return sql
	}
	parts := make([]string, len(tables))
	for i, name := range tables {
		parts[i] = name + " AS NOT MATERIALIZED (SELECT * FROM pg_temp." + prefix + name + ")"
	}
	ctes := strings.Join(parts, ",\n")
	if rest, ok := strings.CutPrefix(sql, "WITH "); ok {
		return "WITH " + ctes + ",\n" + rest
	}
	return "WITH " + ctes + "\n" + sql
}

// TempTables lazily materializes derived MRR relations into transaction-local
// ON COMMIT DROP temp tables inside a single MerchantTx. Each instance uses a
// unique table-name prefix so nested savepoints (BindMerchantTx) never collide,
// and every DDL and DML uses QueryExecModeDescribeExec so pgx never caches
// prepared statements or descriptions against ephemeral pg_temp OIDs, keeping
// it safe for pooled connections and PgBouncer transaction mode.
type TempTables struct {
	tx         pgx.Tx
	merchantID uuid.UUID
	asOf       time.Time
	prefix     string
	built      map[string]bool
	order      []string
}

// NewTempTables binds a transaction-local MRR temp-table set to tx for one
// merchant and as-of instant.
func NewTempTables(tx pgx.Tx, merchantID uuid.UUID, asOf time.Time) *TempTables {
	u := uuid.New()
	return &TempTables{
		tx:         tx,
		merchantID: merchantID,
		asOf:       asOf,
		prefix:     "or_mrr_" + hex.EncodeToString(u[:4]) + "_",
		built:      map[string]bool{},
	}
}

func (t *TempTables) tbl(name string) string    { return t.prefix + name }
func (t *TempTables) pgTemp(name string) string { return "pg_temp." + t.prefix + name }

// Wrap aliases each named derived relation in sql to this instance's prefixed
// pg_temp table.
func (t *TempTables) Wrap(sql string, tables ...string) string {
	return WithTempPrefix(sql, t.prefix, tables...)
}

// Drop explicitly drops all temp tables materialized by this instance in one
// statement so callers running inside a caller-owned transaction (BindMerchantTx
// savepoint) release temp storage immediately instead of waiting for top-level
// COMMIT.
func (t *TempTables) Drop(ctx context.Context) error {
	if len(t.order) == 0 {
		return nil
	}
	names := make([]string, len(t.order))
	for i := range t.order {
		names[i] = t.pgTemp(t.order[len(t.order)-1-i])
	}
	err := t.exec(ctx, "DROP TABLE IF EXISTS "+strings.Join(names, ", "))
	t.built = map[string]bool{}
	t.order = nil
	return err
}

// Ensure materializes each named relation (and its prerequisites) once inside
// the bound transaction.
func (t *TempTables) Ensure(ctx context.Context, names ...string) error {
	for _, name := range names {
		if err := t.ensureOne(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

func (t *TempTables) exec(ctx context.Context, sql string, args ...any) error {
	all := make([]any, 0, len(args)+1)
	all = append(all, pgx.QueryExecModeDescribeExec)
	all = append(all, args...)
	_, err := t.tx.Exec(ctx, sql, all...)
	return err
}

func (t *TempTables) ensureOne(ctx context.Context, name string) error {
	if t.built[name] {
		return nil
	}
	switch name {
	case "mrr_rows":
		ddl := "CREATE TEMP TABLE " + t.tbl("mrr_rows") + " ON COMMIT DROP AS\nSELECT " + mrrRowsCols + "\nFROM billing.mrr_log r WHERE false"
		if err := t.exec(ctx, ddl); err != nil {
			return classifyTempErr("mrr temp mrr_rows ddl", err)
		}
		ins := "INSERT INTO " + t.pgTemp("mrr_rows") + "\nSELECT " + mrrRowsCols + "\nFROM billing.mrr_log r\nWHERE r.merchant_id = $1::uuid AND r.occurred_at <= $2::timestamptz" + notTest
		if err := t.exec(ctx, ins, t.merchantID, t.asOf); err != nil {
			return classifyTempErr("mrr temp mrr_rows insert", err)
		}
	case "mrr_items":
		if err := t.ensureOne(ctx, "mrr_rows"); err != nil {
			return err
		}
		sql := "CREATE TEMP TABLE " + t.tbl("mrr_items") + " ON COMMIT DROP AS\n" +
			"WITH mrr_rows AS NOT MATERIALIZED (SELECT * FROM " + t.pgTemp("mrr_rows") + ")\n" + mrrItemsSQL
		if err := t.exec(ctx, sql); err != nil {
			return classifyTempErr("mrr temp mrr_items", err)
		}
	case "mrr_ep":
		if err := t.ensureOne(ctx, "mrr_rows"); err != nil {
			return err
		}
		sql := "CREATE TEMP TABLE " + t.tbl("mrr_ep") + " ON COMMIT DROP AS\n" +
			"WITH mrr_rows AS NOT MATERIALIZED (SELECT * FROM " + t.pgTemp("mrr_rows") + ")\n" + cancelEpisodesSQL("")
		if err := t.exec(ctx, sql); err != nil {
			return classifyTempErr("mrr temp mrr_ep", err)
		}
	case "mrr_ep_items":
		if err := t.ensureOne(ctx, "mrr_items"); err != nil {
			return err
		}
		sql := "CREATE TEMP TABLE " + t.tbl("mrr_ep_items") + " ON COMMIT DROP AS\n" +
			"WITH mrr_rows AS NOT MATERIALIZED (SELECT * FROM " + t.pgTemp("mrr_rows") + "),\n" +
			"mrr_items AS NOT MATERIALIZED (SELECT * FROM " + t.pgTemp("mrr_items") + ")\n" + cancelEpisodesSQL(mrrEpItemsFilter)
		if err := t.exec(ctx, sql); err != nil {
			return classifyTempErr("mrr temp mrr_ep_items", err)
		}
	case "mrr_lx":
		if err := t.ensureOne(ctx, "mrr_ep_items"); err != nil {
			return err
		}
		sql := "CREATE TEMP TABLE " + t.tbl("mrr_lx") + " ON COMMIT DROP AS\n" +
			"WITH mrr_rows AS NOT MATERIALIZED (SELECT * FROM " + t.pgTemp("mrr_rows") + "),\n" +
			"mrr_items AS NOT MATERIALIZED (SELECT * FROM " + t.pgTemp("mrr_items") + "),\n" +
			"mrr_ep_items AS NOT MATERIALIZED (SELECT * FROM " + t.pgTemp("mrr_ep_items") + "),\n" +
			"mrr_ev AS (\n  " + mrrEvSQL + "\n),\n" +
			"mrr_s1 AS (\n  " + mrrS1SQL + "\n),\n" +
			"mrr_st AS (\n  " + mrrStSQL + "\n)\n" + mrrLxSQL
		if err := t.exec(ctx, sql); err != nil {
			return classifyTempErr("mrr temp mrr_lx", err)
		}
	case "mrr_ln":
		if err := t.ensureOne(ctx, "mrr_lx"); err != nil {
			return err
		}
		sql := "CREATE TEMP TABLE " + t.tbl("mrr_ln") + " ON COMMIT DROP AS\n" +
			"WITH mrr_lx AS NOT MATERIALIZED (SELECT * FROM " + t.pgTemp("mrr_lx") + "),\n" +
			"mrr_lk AS (\n  " + mrrLkSQL + "\n),\n" +
			"mrr_ls AS (\n  " + mrrLsSQL + "\n)\n" + mrrLnSQL
		if err := t.exec(ctx, sql); err != nil {
			return classifyTempErr("mrr temp mrr_ln", err)
		}
	case "mrr_mv":
		if err := t.ensureOne(ctx, "mrr_ln"); err != nil {
			return err
		}
		sql := "CREATE TEMP TABLE " + t.tbl("mrr_mv") + " ON COMMIT DROP AS\n" +
			"WITH mrr_ln AS NOT MATERIALIZED (SELECT * FROM " + t.pgTemp("mrr_ln") + "),\n" +
			"mrr_m0 AS (\n  " + mrrM0SQL + "\n),\n" +
			"mrr_m1 AS (\n  " + mrrM1SQL + "\n),\n" +
			"mrr_m2 AS (\n  " + mrrM2SQL + "\n),\n" +
			"mrr_m3 AS (\n  " + mrrM3SQL + "\n)\n" + mrrMvSQL
		if err := t.exec(ctx, sql); err != nil {
			return classifyTempErr("mrr temp mrr_mv", err)
		}
	case "mrr_rk":
		if err := t.ensureOne(ctx, "mrr_lx"); err != nil {
			return err
		}
		sql := "CREATE TEMP TABLE " + t.tbl("mrr_rk") + " ON COMMIT DROP AS\n" +
			"WITH mrr_lx AS NOT MATERIALIZED (SELECT * FROM " + t.pgTemp("mrr_lx") + ")\n" + mrrRkSQL
		if err := t.exec(ctx, sql); err != nil {
			return classifyTempErr("mrr temp mrr_rk", err)
		}
	case "mrr_rc":
		if err := t.ensureOne(ctx, "mrr_lx"); err != nil {
			return err
		}
		sql := "CREATE TEMP TABLE " + t.tbl("mrr_rc") + " ON COMMIT DROP AS\n" +
			"WITH mrr_lx AS NOT MATERIALIZED (SELECT * FROM " + t.pgTemp("mrr_lx") + "),\n" +
			"mrr_ri AS (\n  " + mrrRiSQL + "\n),\n" +
			"mrr_cs AS (\n  " + mrrCsSQL + "\n)\n" + mrrRcSQL
		if err := t.exec(ctx, sql); err != nil {
			return classifyTempErr("mrr temp mrr_rc", err)
		}
	case "mrr_now_items":
		if err := t.ensureOne(ctx, "mrr_rows"); err != nil {
			return err
		}
		ddl := "CREATE TEMP TABLE " + t.tbl("mrr_now_items") + " ON COMMIT DROP AS\nSELECT * FROM " + NowItemsSQL(t.pgTemp("mrr_rows"), "false", "now()") + " t WHERE false"
		if err := t.exec(ctx, ddl); err != nil {
			return classifyTempErr("mrr temp mrr_now_items ddl", err)
		}
		ins := "INSERT INTO " + t.pgTemp("mrr_now_items") + "\nSELECT * FROM " + NowItemsSQL(t.pgTemp("mrr_rows"), "true", "$1::timestamptz") + " t"
		if err := t.exec(ctx, ins, t.asOf); err != nil {
			return classifyTempErr("mrr temp mrr_now_items insert", err)
		}
	case "mrr_now":
		if err := t.ensureOne(ctx, "mrr_rows"); err != nil {
			return err
		}
		ddl := "CREATE TEMP TABLE " + t.tbl("mrr_now") + " ON COMMIT DROP AS\nSELECT * FROM " + NowSQL(t.pgTemp("mrr_rows"), "false", "now()") + " t WHERE false"
		if err := t.exec(ctx, ddl); err != nil {
			return classifyTempErr("mrr temp mrr_now ddl", err)
		}
		ins := "INSERT INTO " + t.pgTemp("mrr_now") + "\nSELECT * FROM " + NowSQL(t.pgTemp("mrr_rows"), "true", "$1::timestamptz") + " t"
		if err := t.exec(ctx, ins, t.asOf); err != nil {
			return classifyTempErr("mrr temp mrr_now insert", err)
		}
	default:
		return fmt.Errorf("mrr temp: unknown derived relation %q", name)
	}
	t.built[name] = true
	t.order = append(t.order, name)
	return nil
}

// NowSQL is each subscription's aggregated facts at at, for subscriptions that
// have a level fact in from (aliased r) where where holds: (merchant_id,
// subscription_id, customer_id, currency, product_id, price_id, level: sum of
// live item levels, mrr: what it adds at at, ends_at: its MRR's end still
// ahead, end_reason, risk_reason and risk_at, its latest reason and when it
// was recorded).
func NowSQL(from, where, at string) string {
	return `(WITH now_subs AS MATERIALIZED (
    SELECT DISTINCT r.subscription_id
    FROM ` + from + ` r
    WHERE ` + where + ` AND r.kind = 'level' AND r.occurred_at <= ` + at + `
  )
  SELECT n.merchant_id, n.subscription_id, n.customer_id, n.currency, n.product_id, n.price_id, COALESCE(n.level, 0)::bigint AS level,
       CASE WHEN n.ends_at <= ` + at + ` THEN 0::bigint ELSE COALESCE(n.level, 0)::bigint END AS mrr,
       CASE WHEN n.ends_at > ` + at + ` THEN n.ends_at END AS ends_at, n.end_reason, n.risk_reason, n.risk_at
  FROM (SELECT y.merchant_id, y.subscription_id, y.customer_id,
               (array_agg(y.currency ORDER BY (y.mrr > 0) DESC, y.subscription_item_id) FILTER (WHERE y.kind = 'level'))[1] AS currency,
               (array_agg(y.product_id ORDER BY (y.mrr > 0) DESC, y.subscription_item_id) FILTER (WHERE y.kind = 'level'))[1] AS product_id,
               (array_agg(y.price_id ORDER BY (y.mrr > 0) DESC, y.subscription_item_id) FILTER (WHERE y.kind = 'level'))[1] AS price_id,
               sum(y.mrr) FILTER (WHERE y.kind = 'level') AS level,
               max(` + endOfRow("y") + `) FILTER (WHERE y.kind = 'cancel' AND y.action <> 'reversed') AS ends_at,
               max(y.end_reason) FILTER (WHERE y.kind = 'cancel' AND y.action <> 'reversed') AS end_reason,
               max(y.risk_reason) FILTER (WHERE y.kind = 'risk') AS risk_reason,
               max(y.occurred_at) FILTER (WHERE y.kind = 'risk') AS risk_at
        FROM (SELECT DISTINCT ON (r.subscription_id, r.kind, r.subscription_item_id) r.merchant_id, r.subscription_id, r.subscription_item_id, r.customer_id, r.kind, r.occurred_at, r.currency,
                     r.product_id, r.price_id, r.mrr, r.action, r.end_reason, r.decided_at, r.ends_at, r.risk_reason
              FROM ` + from + ` r
              JOIN now_subs ON now_subs.subscription_id = r.subscription_id
              WHERE ` + where + ` AND r.occurred_at <= ` + at + `
              ORDER BY r.subscription_id, r.kind, r.subscription_item_id, r.occurred_at DESC, r.id DESC) y
        GROUP BY y.subscription_id, y.merchant_id, y.customer_id) n)`
}

// NowItemsSQL is each subscription item's facts at at, joined with its
// subscription's latest cancel and risk facts: (merchant_id, subscription_id,
// subscription_item_id, customer_id, currency, product_id, price_id, level,
// mrr, ends_at, end_reason, risk_reason, risk_at).
func NowItemsSQL(from, where, at string) string {
	return `(WITH now_subs AS MATERIALIZED (
    SELECT DISTINCT r.subscription_id
    FROM ` + from + ` r
    WHERE ` + where + ` AND r.kind = 'level' AND r.occurred_at <= ` + at + `
  )
  SELECT y.merchant_id, y.subscription_id, y.subscription_item_id, y.customer_id, y.currency, y.product_id, y.price_id,
       COALESCE(y.mrr, 0)::bigint AS level,
       CASE WHEN y.s_ends_at <= ` + at + ` THEN 0::bigint ELSE COALESCE(y.mrr, 0)::bigint END AS mrr,
       CASE WHEN y.s_ends_at > ` + at + ` THEN y.s_ends_at END AS ends_at,
       y.s_end_reason AS end_reason, y.s_risk_reason AS risk_reason, y.s_risk_at AS risk_at
  FROM (SELECT y.*,
               max(` + endOfRow("y") + `) FILTER (WHERE y.kind = 'cancel' AND y.action <> 'reversed') OVER (PARTITION BY y.subscription_id) AS s_ends_at,
               max(y.end_reason) FILTER (WHERE y.kind = 'cancel' AND y.action <> 'reversed') OVER (PARTITION BY y.subscription_id) AS s_end_reason,
               max(y.risk_reason) FILTER (WHERE y.kind = 'risk') OVER (PARTITION BY y.subscription_id) AS s_risk_reason,
               max(y.occurred_at) FILTER (WHERE y.kind = 'risk') OVER (PARTITION BY y.subscription_id) AS s_risk_at
        FROM (SELECT DISTINCT ON (r.subscription_id, r.kind, r.subscription_item_id) r.merchant_id, r.subscription_id, r.subscription_item_id, r.customer_id, r.kind, r.occurred_at, r.currency,
                     r.product_id, r.price_id, r.mrr, r.action, r.end_reason, r.decided_at, r.ends_at, r.risk_reason
              FROM ` + from + ` r
              JOIN now_subs ON now_subs.subscription_id = r.subscription_id
              WHERE ` + where + ` AND r.occurred_at <= ` + at + `
              ORDER BY r.subscription_id, r.kind, r.subscription_item_id, r.occurred_at DESC, r.id DESC) y) y
  WHERE y.kind = 'level')`
}

// RiskNowSQL is what is at risk now, from state: each subscription of now
// (NowSQL's rows) adding MRR at its instant with its status reason, card_expiring (the
// card OpenRails charges expires by its period's end or is already expired: an engine
// subscription's own card or its customer's default, an NMI schedule's only
// when it names one, never an unverified provider-run one's, whose period
// end is its source's claim, and never an already-expired card with post-expiry
// billing continuity — a settled positive payment or approved non-verify charge
// attempt on the subscription or payment method, a provider schedule billed on or
// after expiry, or an active subscription whose current period started on or after
// expiry or whose next billing date is at least one billing cadence past expiry),
// delinquent (its customer in its currency: customers, currencies and since, the
// delinquency module's, bound as parallel arrays) or unverified for an engine renewal
// of its current period whose charge is unknown, which keeps no history (merchant_id,
// subscription_id, customer_id, currency, product_id, mrr, reasons, since:
// when the state reasons began, else when its status reason was recorded).
func RiskNowSQL(now, customers, currencies, since string) string {
	// An approved attempt since expiry is read as the first one, not EXISTS:
	// EXISTS drops the order, and with it the planner's reason to read an
	// attempted_at range.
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
	return ScheduledItemChangesForSQL(nowItems, merchant, "")
}

// ScheduledItemChangesForSQL is ScheduledItemChangesSQL scoped to subIDs (a
// uuid[] SQL expression) when non-empty, avoiding merchant-wide scans of
// pending items and live price migrations on paged reads.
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
// aggregated over all live items of nowItems (NowItemsSQL's rows)
// (subscription_id, customer_id, currency, product_id, effective_at, amount).
func ScheduledChangesSQL(nowItems, merchant string) string {
	return ScheduledChangesForSQL(nowItems, merchant, "")
}

// ScheduledChangesForSQL is ScheduledChangesSQL scoped to subIDs (a uuid[] SQL
// expression) when non-empty.
func ScheduledChangesForSQL(nowItems, merchant, subIDs string) string {
	return `(SELECT c.subscription_id, c.customer_id, c.currency,
       (array_agg(c.product_id ORDER BY abs(c.amount) DESC, c.subscription_item_id))[1] AS product_id,
       min(c.effective_at) AS effective_at,
       sum(c.amount)::bigint AS amount
  FROM ` + ScheduledItemChangesForSQL(nowItems, merchant, subIDs) + ` c
  GROUP BY c.subscription_id, c.customer_id, c.currency
  HAVING sum(c.amount) <> 0)`
}
