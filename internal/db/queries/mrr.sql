-- MRR facts: subscription_mrr, movements and their lines, risk cases and
-- episodes. internal/modules/mrrhistory alone writes them.

-- name: ListSubscriptionMRR :many
-- A page of subscriptions' MRR rows, each with its risk case at at: open, or
-- closed at an end still ahead.
SELECT m.subscription_id, m.customer_id, m.currency, m.mrr, m.ends_at, c.entry_reason AS risk_entry_reason, c.opened_at AS risk_since
FROM billing.subscription_mrr m
LEFT JOIN billing.mrr_risk_cases c ON c.merchant_id = m.merchant_id AND c.subscription_id = m.subscription_id
    AND (c.closed_at IS NULL OR c.closed_at > sqlc.arg(at)::timestamptz)
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[]);

-- name: ListScheduledMRRChanges :many
-- A page of subscriptions' pending changes that move MRR, priced now: the
-- target's MRR for its seats less the subscription's, from the renewal on or
-- after the change's date. A change of its own, else a live price
-- migration's move (price_migrations.sql).
SELECT x.subscription_id, x.effective_at::timestamptz AS effective_at, (x.target - x.mrr)::bigint AS amount
FROM (SELECT m.subscription_id, m.mrr, greatest(s.current_period_ends_at, c.effective_at) AS effective_at,
             least(c.unit_mrr::numeric * greatest(COALESCE(c.quantity, s.quantity), 1), 1000000000000000)::bigint AS target
      FROM billing.scheduled_changes c
      JOIN billing.subscription_mrr m ON m.merchant_id = c.merchant_id AND m.subscription_id = c.subscription_id
      JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id
      JOIN billing.prices p ON p.merchant_id = c.merchant_id AND p.id = c.price_id
      WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
        AND c.status = 'scheduled' AND m.mrr > 0 AND m.ends_at IS NULL AND p.currency = m.currency
      UNION ALL
      SELECT m.subscription_id, m.mrr, greatest(s.current_period_ends_at, g.effective_at, g.notice_ends_at),
             least(g.unit_mrr::numeric * CASE WHEN tp.quantity IS NULL THEN 1 ELSE greatest(COALESCE(s.quantity, (tp.quantity->>'min')::integer), 1) END, 1000000000000000)::bigint
      FROM billing.subscriptions s
      JOIN billing.prices sp ON sp.merchant_id = s.merchant_id AND sp.id = s.price_id
      JOIN billing.price_migrations g ON g.merchant_id = s.merchant_id AND g.canceled_at IS NULL AND g.created_at >= s.created_at
        AND (g.from_price_id = sp.id OR (g.from_product_id = sp.product_id AND g.from_price_key = sp.key AND g.to_price_id <> sp.id AND g.created_at >= sp.created_at))
      JOIN billing.prices tp ON tp.merchant_id = g.merchant_id AND tp.id = g.to_price_id
      JOIN billing.subscription_mrr m ON m.merchant_id = s.merchant_id AND m.subscription_id = s.id
      WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = ANY(sqlc.arg(subscription_ids)::uuid[])
        AND s.status IN ('active', 'past_due', 'awaiting_method') AND s.deleted_at IS NULL AND s.rail NOT IN ('ccbill', 'solana')
        AND m.mrr > 0 AND m.ends_at IS NULL AND tp.currency = m.currency AND NOT tp.archived
        AND NOT (s.collection_policy = 'engine' AND (sp.billing_interval_months IS NOT NULL OR tp.billing_interval_months IS NOT NULL))
        AND NOT EXISTS (SELECT 1 FROM billing.scheduled_changes c WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.status = 'scheduled')
        AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = s.merchant_id
          AND i.idempotency_key = 'price_migration_push:' || g.id::text || ':' || s.id::text AND i.status IN ('failed_terminal', 'superseded', 'expired'))) x
WHERE x.target <> x.mrr;

-- name: ListMRRRiskNow :many
-- A page of subscriptions' reasons at risk at at, as state says, and since
-- when state says they hold: the status reasons, card_expiring (the card
-- OpenRails charges expires by the period's end; an unverified provider-run
-- subscription's end is its source's claim and dates none) and delinquent
-- (the delinquency module's customers and currencies, since their onsets).
SELECT m.subscription_id, r.reasons::text[] AS reasons,
       COALESCE(least(CASE WHEN c.expiring THEN s.current_period_starts_at END, d.since), m.risk_changed_at, s.started_at)::timestamptz AS since
FROM billing.subscription_mrr m
JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
LEFT JOIN billing.money_settings ms ON ms.merchant_id = s.merchant_id AND ms.customer_id = s.customer_id AND ms.currency = m.currency
    AND s.collection_policy = 'engine' AND s.payment_method_id IS NULL AND s.rail IN ('nmi', 'stripe')
LEFT JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
    AND pm.id = CASE WHEN s.collection_policy IN ('engine', 'nmi_schedule') THEN COALESCE(s.payment_method_id, ms.default_payment_method_id) END
LEFT JOIN unnest(sqlc.arg(delinquent_customer_ids)::uuid[], sqlc.arg(delinquent_currencies)::text[], sqlc.arg(delinquent_since)::timestamptz[])
    AS d (customer_id, currency, since) ON d.customer_id = m.customer_id AND d.currency = m.currency
CROSS JOIN LATERAL (SELECT (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at
                           AND NOT (s.status = 'unverified' AND s.collection_policy IN ('nmi_schedule', 'provider')) AS expiring) c
CROSS JOIN LATERAL (SELECT m.risk || CASE WHEN c.expiring THEN '{card_expiring}'::text[] ELSE '{}'::text[] END
                           || CASE WHEN d.customer_id IS NOT NULL THEN '{delinquent}'::text[] ELSE '{}'::text[] END AS reasons) r
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND m.mrr > 0 AND (m.ends_at IS NULL OR m.ends_at > sqlc.arg(at)::timestamptz) AND s.deleted_at IS NULL AND r.reasons <> '{}';

-- name: ListMRRSubscriptions :many
-- The named subscriptions as their MRR writer reads them, pruned ones too.
SELECT * FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY id;

-- name: ListMRRPrices :many
-- The prices MRR values, deleted ones too: a subscription keeps its price.
SELECT * FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]);

-- name: ListSubscriptionMRRForUpdate :many
-- The named subscriptions' MRR rows, locked for their writer.
SELECT * FROM billing.subscription_mrr
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
ORDER BY subscription_id
FOR UPDATE;

-- name: PutSubscriptionMRR :exec
-- The rows' MRR as their writer computed it.
INSERT INTO billing.subscription_mrr (merchant_id, subscription_id, customer_id, currency, product_id, price_id, mrr, ends_at, changed_at, cause,
    recorded_currency, recorded_product_id, recorded_price_id, recorded_mrr, recorded_ends_at, risk, recorded_risk, risk_changed_at)
SELECT sqlc.arg(merchant_id)::uuid, r.subscription_id, r.customer_id, r.currency, r.product_id, r.price_id, r.mrr, r.ends_at, r.changed_at, r.cause,
    r.recorded_currency, r.recorded_product_id, r.recorded_price_id, r.recorded_mrr, r.recorded_ends_at, r.risk, r.recorded_risk, r.risk_changed_at
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(subscription_id uuid, customer_id uuid, currency text, product_id uuid, price_id uuid,
    mrr bigint, ends_at timestamptz, changed_at timestamptz, cause text, recorded_currency text, recorded_product_id uuid,
    recorded_price_id uuid, recorded_mrr bigint, recorded_ends_at timestamptz, risk text[], recorded_risk text[], risk_changed_at timestamptz)
ON CONFLICT (merchant_id, subscription_id) DO UPDATE SET
    currency = EXCLUDED.currency, product_id = EXCLUDED.product_id, price_id = EXCLUDED.price_id, mrr = EXCLUDED.mrr,
    ends_at = EXCLUDED.ends_at, changed_at = EXCLUDED.changed_at, cause = EXCLUDED.cause,
    recorded_currency = EXCLUDED.recorded_currency, recorded_product_id = EXCLUDED.recorded_product_id,
    recorded_price_id = EXCLUDED.recorded_price_id, recorded_mrr = EXCLUDED.recorded_mrr, recorded_ends_at = EXCLUDED.recorded_ends_at,
    risk = EXCLUDED.risk, recorded_risk = EXCLUDED.recorded_risk, risk_changed_at = EXCLUDED.risk_changed_at;

-- name: LockCustomerMRR :exec
-- One writer of a customer's MRR at a time; the merchant's lock is shared.
SELECT pg_advisory_xact_lock_shared(hashtextextended('openrails.mrr:' || sqlc.arg(merchant_id)::uuid::text, 0)),
       pg_advisory_xact_lock(hashtextextended('openrails.mrr:' || sqlc.arg(merchant_id)::uuid::text || ':' || sqlc.arg(customer_id)::uuid::text, 0));

-- name: ListCustomersMRR :many
-- The customers' MRR rows, each with its subscription's cancel type and
-- prune.
SELECT sqlc.embed(m), s.cancel_type AS subscription_cancel_type, s.deleted_at AS subscription_deleted_at
FROM billing.subscription_mrr m
JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY m.customer_id, m.subscription_id;

-- name: ListCustomersMRRMovements :many
-- The customers' movements, in time order.
SELECT id, customer_id, currency, occurred_at, delta, cohort_at, scheduled, imported
FROM billing.mrr_movements
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, occurred_at, id;

-- name: DeleteRewrittenMRRLines :exec
-- The lines of the customers' movements their writer writes again: the
-- scheduled ones dated after at and, with imported, those a history wrote,
-- with its lines that moved no MRR.
DELETE FROM billing.mrr_movement_lines l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (l.movement_id IN (SELECT v.id FROM billing.mrr_movements v
                         WHERE v.merchant_id = sqlc.arg(merchant_id)::uuid AND v.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
                           AND (v.scheduled AND v.occurred_at > sqlc.arg(at)::timestamptz OR sqlc.arg(imported)::boolean AND v.imported))
       OR sqlc.arg(imported)::boolean AND l.movement_id IS NULL AND l.imported
          AND l.subscription_id IN (SELECT s.id FROM billing.subscriptions s
                                    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])));

-- name: DeleteRewrittenMRRMovements :exec
-- The movements whose lines DeleteRewrittenMRRLines deleted.
DELETE FROM billing.mrr_movements v
WHERE v.merchant_id = sqlc.arg(merchant_id)::uuid AND v.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND (v.scheduled AND v.occurred_at > sqlc.arg(at)::timestamptz OR sqlc.arg(imported)::boolean AND v.imported);

-- name: InsertMRRMovements :exec
INSERT INTO billing.mrr_movements (merchant_id, id, customer_id, currency, kind, delta, mrr_before, mrr_after, logo_delta,
    customer_logo_delta, cohort_at, cause, voluntary, occurred_at, scheduled, imported)
SELECT sqlc.arg(merchant_id)::uuid, r.id, r.customer_id, r.currency, r.kind, r.delta, r.mrr_before, r.mrr_after, r.logo_delta,
    r.customer_logo_delta, r.cohort_at, r.cause, r.voluntary, r.occurred_at, r.scheduled, r.imported
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(id uuid, customer_id uuid, currency text, kind text, delta bigint, mrr_before bigint,
    mrr_after bigint, logo_delta integer, customer_logo_delta integer, cohort_at timestamptz, cause text, voluntary boolean,
    occurred_at timestamptz, scheduled boolean, imported boolean);

-- name: InsertMRRMovementLines :exec
INSERT INTO billing.mrr_movement_lines (merchant_id, id, movement_id, subscription_id, product_id, price_id, delta, mrr_before, mrr_after,
    subscriber_delta, cause, occurred_at, currency, imported)
SELECT sqlc.arg(merchant_id)::uuid, r.id, r.movement_id, r.subscription_id, r.product_id, r.price_id, r.mrr_after - r.mrr_before,
    r.mrr_before, r.mrr_after, (r.mrr_after > 0)::integer - (r.mrr_before > 0)::integer, r.cause, r.occurred_at, r.currency, r.imported
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(id uuid, movement_id uuid, subscription_id uuid, product_id uuid, price_id uuid,
    mrr_before bigint, mrr_after bigint, cause text, occurred_at timestamptz, currency text, imported boolean);

-- name: MarkMRRRecorded :exec
-- The named rows' MRR as their movements now count it, and with risk their
-- reasons as their episodes record them.
UPDATE billing.subscription_mrr
SET recorded_currency = currency, recorded_product_id = product_id, recorded_price_id = price_id, recorded_mrr = mrr,
    recorded_ends_at = ends_at, recorded_risk = CASE WHEN sqlc.arg(risk)::boolean THEN risk ELSE recorded_risk END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[]);

-- name: PaidBefore :one
-- Whether the customer paid for a subscription, other than those moving,
-- before at: a paid bill, its paid checkout, a payment or an approved charge.
SELECT EXISTS (
    SELECT 1 FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid AND s.deleted_at IS NULL
      AND s.started_at < sqlc.arg(at)::timestamptz AND s.id <> ALL (sqlc.arg(moving)::uuid[])
      AND (EXISTS (SELECT 1 FROM billing.invoices b WHERE b.merchant_id = s.merchant_id AND b.subscription_id = s.id AND b.origin = 'subscription'
                      AND b.status = 'complete' AND b.total > 0)
           OR EXISTS (SELECT 1 FROM billing.invoices b WHERE b.merchant_id = s.merchant_id AND b.id = s.checkout_invoice_id
                      AND b.status = 'complete' AND b.total > 0)
           OR EXISTS (SELECT 1 FROM billing.payments y WHERE y.merchant_id = s.merchant_id AND y.subscription_id = s.id
                      AND y.status IN ('succeeded', 'refunded') AND y.amount > 0)
           OR EXISTS (SELECT 1 FROM billing.payment_attempts a WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id AND a.outcome = 'approved'))
)::boolean;

-- name: GetMRRRiskCaseAt :many
-- A subscription's case at at: open, or closed at an end still ahead, which
-- a change before that end reopens.
SELECT * FROM billing.mrr_risk_cases
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND (closed_at IS NULL OR closed_at > sqlc.arg(at)::timestamptz)
ORDER BY opened_at DESC
LIMIT 1;

-- name: ReopenMRRRiskCase :exec
-- A case closed at an end still ahead opens again, with the episodes that
-- ended with it.
WITH episodes AS (
    UPDATE billing.mrr_risk_episodes SET left_at = NULL, mrr_at_exit = NULL
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND case_id = sqlc.arg(id)::uuid AND left_at = sqlc.arg(closed_at)::timestamptz
    RETURNING id
)
UPDATE billing.mrr_risk_cases SET closed_at = NULL, outcome = NULL, mrr_at_exit = NULL, voluntary = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: CloseMRRRiskEpisodes :exec
-- A case's open episodes end at at (never before they began) at
-- mrr_at_exit: all of them, or the reasons left (not any, not kept).
UPDATE billing.mrr_risk_episodes SET left_at = greatest(sqlc.arg(at)::timestamptz, entered_at), mrr_at_exit = sqlc.arg(mrr_at_exit)::bigint
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND case_id = sqlc.arg(case_id)::uuid AND left_at IS NULL
  AND (sqlc.arg(all_reasons)::boolean OR reason <> 'any' AND reason <> ALL (sqlc.arg(kept)::text[]));

-- name: CloseMRRRiskCase :exec
UPDATE billing.mrr_risk_cases
SET closed_at = greatest(sqlc.arg(at)::timestamptz, opened_at), outcome = sqlc.arg(outcome)::text,
    mrr_at_exit = sqlc.arg(mrr_at_exit)::bigint, voluntary = sqlc.narg(voluntary)::boolean
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: OpenMRRRiskCase :one
INSERT INTO billing.mrr_risk_cases (merchant_id, subscription_id, customer_id, currency, entry_reason, opened_at, mrr_at_entry)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text,
    sqlc.arg(entry_reason)::text, sqlc.arg(at)::timestamptz, sqlc.arg(mrr)::bigint)
RETURNING id;

-- name: OpenMRRRiskEpisodes :exec
-- The reasons a case enters at at, each that has no open episode.
INSERT INTO billing.mrr_risk_episodes (merchant_id, case_id, subscription_id, currency, reason, entered_at, mrr_at_entry)
SELECT sqlc.arg(merchant_id)::uuid, sqlc.arg(case_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(currency)::text, r.reason,
    sqlc.arg(at)::timestamptz, sqlc.arg(mrr)::bigint
FROM unnest(sqlc.arg(reasons)::text[]) AS r(reason)
WHERE NOT EXISTS (SELECT 1 FROM billing.mrr_risk_episodes e
                  WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid AND e.subscription_id = sqlc.arg(subscription_id)::uuid
                    AND e.reason = r.reason AND e.left_at IS NULL);

-- name: ListFirstLiveMRRLines :many
-- Each named subscription's first change a settlement wrote (not a
-- history), a scheduled end after as_of left out: where its history runs to.
SELECT DISTINCT ON (x.subscription_id) x.subscription_id, x.occurred_at, x.currency, x.product_id, x.price_id, x.mrr_before
FROM billing.mrr_movement_lines x
WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[]) AND NOT x.imported
  AND NOT EXISTS (SELECT 1 FROM billing.mrr_movements v WHERE v.merchant_id = x.merchant_id AND v.id = x.movement_id
                    AND v.scheduled AND v.occurred_at > sqlc.arg(as_of)::timestamptz)
ORDER BY x.subscription_id, x.occurred_at, (x.mrr_before > 0) DESC, x.id;

-- name: ListPaidSubscriptionBills :many
-- The named subscriptions' paid bills by period start, each with its first
-- priced line: what it paid, for how many seats, over what cycle.
SELECT inv.subscription_id::uuid AS subscription_id, inv.id, inv.period_starts_at::timestamptz AS period_starts_at,
       l.price_id::uuid AS price_id, l.quantity, l.amount, l.billing_interval_months, l.billing_interval_hours
FROM billing.invoices inv
JOIN LATERAL (SELECT x.price_id, x.quantity, x.amount, x.billing_interval_months, x.billing_interval_hours
              FROM billing.invoice_lines x
              WHERE x.merchant_id = inv.merchant_id AND x.invoice_id = inv.id AND x.price_id IS NOT NULL
              ORDER BY x.position LIMIT 1) l ON true
WHERE inv.merchant_id = sqlc.arg(merchant_id)::uuid AND inv.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND inv.origin = 'subscription' AND inv.status = 'complete' AND inv.period_starts_at IS NOT NULL
ORDER BY inv.subscription_id, inv.period_starts_at, inv.id;

-- name: ListImportedMRRLines :many
-- The lines histories wrote of the customers' subscriptions.
SELECT s.customer_id, l.subscription_id, l.occurred_at, l.currency, l.product_id, l.price_id, l.mrr_before, l.mrr_after, l.cause
FROM billing.subscriptions s
JOIN billing.mrr_movement_lines l ON l.merchant_id = s.merchant_id AND l.subscription_id = s.id AND l.imported
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY s.customer_id, l.occurred_at, l.subscription_id;

-- name: RecoverMRRCause :exec
-- The subscription's MRR row and the movements its end wrote take the
-- recovered cause where it was unknown; nothing else of them changes.
WITH row_cause AS (
    UPDATE billing.subscription_mrr m SET cause = sqlc.arg(cause)::text
     WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.subscription_id = sqlc.arg(subscription_id)::uuid AND m.cause = 'unknown'
    RETURNING m.subscription_id
), lines AS (
    UPDATE billing.mrr_movement_lines l SET cause = sqlc.arg(cause)::text
     WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.subscription_id = sqlc.arg(subscription_id)::uuid AND l.cause = 'unknown'
    RETURNING l.movement_id
)
UPDATE billing.mrr_movements v
SET cause = sqlc.arg(cause)::text, voluntary = CASE WHEN v.kind = 'churn' THEN sqlc.arg(cause)::text IN ('canceled', 'merchant_canceled') END
WHERE v.merchant_id = sqlc.arg(merchant_id)::uuid AND v.cause = 'unknown'
  AND v.id IN (SELECT l.movement_id FROM lines l WHERE l.movement_id IS NOT NULL);
