-- MRR facts: billing.mrr_log, which internal/modules/mrrhistory alone
-- writes, each change of a subscription in the transaction that made it.

-- name: LatestMRRLog :many
-- A subscription's latest fact of each kind (and per subscription item for
-- level rows), in the order they were appended: what its next change is
-- measured against, and the instant none of its facts is dated before.
SELECT DISTINCT ON (l.kind, l.subscription_item_id) l.kind, l.subscription_item_id, l.occurred_at, l.currency, l.product_id, l.price_id, l.mrr, l.action, l.cancel_type, l.decided_at, l.ends_at, l.reason,
       l.risk_reason
FROM billing.mrr_log l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.subscription_id = sqlc.arg(subscription_id)::uuid
ORDER BY l.kind, l.subscription_item_id, l.occurred_at DESC, l.id DESC;

-- name: AppendMRRLog :exec
-- The facts one write records, in order (their ids follow it), under one
-- change id per transaction. A level entering from none records whether its
-- customer had paid for another subscription by then: a paid bill, its
-- completed checkout session, a charge or an approved attempt, or the
-- history it restates said so (returned).
WITH c AS (
    SELECT COALESCE(NULLIF(current_setting('openrails.mrr_change_id', true), ''),
                    set_config('openrails.mrr_change_id', uuidv7()::text, true))::uuid AS id
)
INSERT INTO billing.mrr_log (merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id, currency, product_id, price_id,
    mrr_before, mrr, cause, imported, returned, action, cancel_type, decided_at, ends_at, reason, actor, origin, risk_reason)
SELECT sqlc.arg(merchant_id)::uuid, r.subscription_id, r.subscription_item_id, r.customer_id, r.kind, r.occurred_at, c.id, r.currency, r.product_id, r.price_id,
    r.mrr_before, r.mrr, r.cause, r.imported,
    CASE WHEN r.kind = 'level' THEN r.mrr_before = 0 AND r.mrr > 0 AND (COALESCE(r.returned, false) OR EXISTS (
        SELECT 1 FROM billing.subscriptions s
        WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = r.customer_id AND s.deleted_at IS NULL
          AND s.started_at < r.occurred_at AND s.id <> r.subscription_id
          AND (EXISTS (SELECT 1 FROM billing.invoices b WHERE b.merchant_id = s.merchant_id AND b.subscription_id = s.id AND b.origin = 'subscription'
                          AND b.status = 'paid' AND b.total > 0)
               OR EXISTS (SELECT 1 FROM billing.checkout_sessions k WHERE k.merchant_id = s.merchant_id AND k.id = s.checkout_session_id
                          AND k.status = 'complete' AND k.total > 0)
               OR EXISTS (SELECT 1 FROM billing.payments y WHERE y.merchant_id = s.merchant_id AND y.subscription_id = s.id
                          AND y.reversal_kind IS NULL AND y.amount > 0 AND y.deleted_at IS NULL)
               OR EXISTS (SELECT 1 FROM billing.payment_attempts a WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id AND a.outcome = 'approved'))))
    END,
    r.action, r.cancel_type, r.decided_at, r.ends_at, r.reason, r.actor, r.origin, r.risk_reason
FROM c CROSS JOIN jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(ord int, subscription_id uuid, subscription_item_id uuid, customer_id uuid, kind text, occurred_at timestamptz,
    currency text, product_id uuid, price_id uuid, mrr_before bigint, mrr bigint, cause text, imported boolean, returned boolean, action text,
    cancel_type text, decided_at timestamptz, ends_at timestamptz, reason text, actor text, origin text, risk_reason text)
ORDER BY r.ord;

-- name: FirstLiveMRRLevels :many
-- Each named subscription item's first level a live write recorded (not a
-- read's history): where its history runs to.
SELECT DISTINCT ON (l.subscription_id, l.subscription_item_id) l.subscription_id, l.subscription_item_id::uuid AS subscription_item_id,
       l.occurred_at, l.currency::text AS currency, l.product_id::uuid AS product_id,
       l.price_id::uuid AS price_id, l.mrr_before::bigint AS mrr_before
FROM billing.mrr_log l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[]) AND l.kind = 'level' AND NOT l.imported
ORDER BY l.subscription_id, l.subscription_item_id, l.occurred_at, (l.mrr_before > 0) DESC, l.id;

-- name: NameRestatedSubscription :exec
-- The subscription whose imported levels the transaction may delete; an
-- empty id names none.
SELECT set_config('openrails.restated_subscription_id', sqlc.arg(subscription_id)::text, true);

-- name: DeleteImportedMRRLevels :many
-- The subscription item's history a read wrote, which its restate writes again:
-- each entry's item, instant, currency, product and whether it was a return.
DELETE FROM billing.mrr_log l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
  AND l.subscription_id = sqlc.arg(subscription_id)::uuid
  AND l.subscription_item_id = sqlc.arg(subscription_item_id)::uuid
  AND l.kind = 'level' AND l.imported
RETURNING l.subscription_item_id::uuid AS subscription_item_id, l.occurred_at, l.currency::text AS currency, l.product_id::uuid AS product_id, l.returned::boolean AS returned;

-- name: ListMRRPrices :many
-- The prices MRR values, deleted ones too: a subscription keeps its price.
SELECT * FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]);

-- name: ListPaidSubscriptionBills :many
-- The named subscriptions' paid bills by period start, each with its primary
-- item's priced line (falling back to the first priced line when unlinked):
-- what it paid, for how many seats, over what cycle.
SELECT inv.subscription_id::uuid AS subscription_id, inv.id, inv.period_starts_at::timestamptz AS period_starts_at,
       l.price_id::uuid AS price_id, l.quantity, l.amount, l.billing_interval_months, l.billing_interval_hours
FROM billing.invoices inv
JOIN LATERAL (SELECT x.price_id, x.quantity, x.amount, x.billing_interval_months, x.billing_interval_hours
              FROM billing.invoice_lines x
              LEFT JOIN billing.subscription_items si
                ON si.merchant_id = x.merchant_id AND si.id = x.subscription_item_id
              WHERE x.merchant_id = inv.merchant_id AND x.invoice_id = inv.id AND x.price_id IS NOT NULL
              ORDER BY COALESCE(si.is_primary, false) DESC, x.position LIMIT 1) l ON true
WHERE inv.merchant_id = sqlc.arg(merchant_id)::uuid AND inv.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND inv.origin = 'subscription' AND inv.status = 'paid' AND inv.period_starts_at IS NOT NULL
ORDER BY inv.subscription_id, inv.period_starts_at, inv.id;
