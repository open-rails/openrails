-- MRR projection: billing.mrr_movements and billing.mrr_movement_lines, derived
-- deterministically from primary truth by internal/modules/mrrhistory.

-- name: TryLockMRRHistoryCoverage :one
-- Both modes precede customer locks. One rebuild can use several PSPs' marks.
SELECT pg_try_advisory_xact_lock(hashtextextended('mrr_coverage:' || sqlc.arg(merchant_id)::uuid::text, 0)) AS acquired;

-- name: LockMRRHistoryCoverage :exec
SELECT pg_advisory_xact_lock(hashtextextended('mrr_coverage:' || sqlc.arg(merchant_id)::uuid::text, 0));

-- name: LockMRRHistoryCoverageShared :exec
SELECT pg_advisory_xact_lock_shared(hashtextextended('mrr_coverage:' || sqlc.arg(merchant_id)::uuid::text, 0));

-- name: AcquireMRRCustomerLock :exec
-- Serializes MRR projection rebuilds per (merchant_id, customer_id) within the
-- caller's transaction. Callers acquire in sorted customer_id order.
SELECT pg_advisory_xact_lock(
    hashtextextended('mrr_cust:' || sqlc.arg(merchant_id)::text || ':' || sqlc.arg(customer_id)::text, 0)
);

-- name: MerchantHasLivePSP :one
SELECT EXISTS (
    SELECT 1 FROM billing.psps
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND live
)::boolean;

-- name: ListMerchantPSPLiveFlags :many
SELECT id, live FROM billing.psps
WHERE merchant_id = sqlc.arg(merchant_id)::uuid;

-- name: ListCustomerSubscriptionsForMRR :many
SELECT * FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, id;

-- name: ListCustomerSubscriptionItemsForMRR :many
SELECT * FROM billing.subscription_items
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY subscription_id, "position", id;

-- name: ListSubscriptionChangesForMRR :many
SELECT id, subscription_id, occurred_at, kind, decision, from_status, to_status,
       from_price_id, to_price_id, from_quantity, to_quantity,
       end_reason, cancel_action, to_canceled_at, to_ended_at,
       subscription_item_id, tx_xid::text AS tx_xid
FROM billing.subscription_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND kind IN ('status', 'price', 'item_added', 'item_updated', 'item_removed')
ORDER BY subscription_id, occurred_at, id;

-- name: ListMRRPrices :many
-- The prices MRR values, deleted ones too: a subscription keeps its price.
SELECT * FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]);

-- name: ListPaidSubscriptionBills :many
-- The named subscriptions' paid recurring bills by period start (excluding
-- prorated adjustment invoices), each with its primary item's priced line
-- (falling back to the first priced line when unlinked): what it paid, for how
-- many seats, over what cycle.
SELECT inv.subscription_id::uuid AS subscription_id, inv.id,
       inv.period_starts_at::timestamptz AS period_starts_at,
       inv.period_ends_at::timestamptz AS period_ends_at,
       l.price_id::uuid AS price_id, l.quantity, l.amount, l.billing_interval_months, l.billing_interval_hours
FROM billing.invoices inv
JOIN LATERAL (SELECT x.price_id, x.quantity, x.amount, x.billing_interval_months, x.billing_interval_hours
              FROM billing.invoice_lines x
              LEFT JOIN billing.subscription_items si
                ON si.merchant_id = x.merchant_id AND si.id = x.subscription_item_id
              WHERE x.merchant_id = inv.merchant_id AND x.invoice_id = inv.id AND x.price_id IS NOT NULL
              ORDER BY COALESCE(si.is_primary, false) DESC, x.position LIMIT 1) l ON true
WHERE inv.merchant_id = sqlc.arg(merchant_id)::uuid
  AND inv.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND inv.origin = 'subscription'
  AND inv.status = 'paid'
  AND inv.period_starts_at IS NOT NULL
  AND inv.subscription_bill_kind IS DISTINCT FROM 'adjustment'
ORDER BY inv.subscription_id, inv.period_starts_at, inv.id;

-- name: ListNMIRebillDeclinesForMRR :many
SELECT subscription_id::uuid AS subscription_id, attempted_at
FROM billing.payment_attempts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND owner = 'nmi_schedule' AND source = 'provider_schedule'
  AND kind = 'rebill' AND outcome = 'declined'
ORDER BY subscription_id, attempted_at;

-- name: ListPriorPaidSubscriptionsForCustomers :many
-- Non-deleted subscriptions of the named customers that have payment evidence,
-- used to distinguish a reactivation from a first-ever new subscription.
SELECT s.customer_id, s.id AS subscription_id, s.started_at::timestamptz AS started_at
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND s.deleted_at IS NULL
  AND s.started_at IS NOT NULL
  AND (
      EXISTS (SELECT 1 FROM billing.invoices b
              WHERE b.merchant_id = s.merchant_id AND b.subscription_id = s.id
                AND b.origin = 'subscription' AND b.status = 'paid' AND b.total > 0)
      OR EXISTS (SELECT 1 FROM billing.checkout_sessions k
                 WHERE k.merchant_id = s.merchant_id AND k.id = s.checkout_session_id
                   AND k.status = 'complete' AND k.total > 0)
      OR EXISTS (SELECT 1 FROM billing.payments y
                 WHERE y.merchant_id = s.merchant_id AND y.subscription_id = s.id
                   AND y.reversal_kind IS NULL AND y.amount > 0 AND y.deleted_at IS NULL)
      OR EXISTS (SELECT 1 FROM billing.payment_attempts a
                 WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
                   AND a.outcome = 'approved')
  )
ORDER BY s.customer_id, s.started_at, s.id;

-- name: ListPSPHistoryMarks :many
-- The account scan cursor covers empty windows too. The last window with
-- rows is tracked separately and does not measure coverage.
SELECT psp_id::uuid AS psp_id, history_watermark_at::timestamptz AS watermark_at
FROM billing.psp_sync_state
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = ANY(sqlc.arg(psp_ids)::uuid[])
  AND history_watermark_at IS NOT NULL;

-- name: ListSubscriptionsWithNewlyCoveredMRRHistory :many
SELECT s.customer_id, s.started_at::timestamptz AS started_at, s.id
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.status = 'ended' AND s.deleted_at IS NULL AND s.provider_read_at IS NOT NULL
  AND s.started_at >= sqlc.arg(covered_from)::timestamptz
  AND (s.started_at, s.id) < (COALESCE(sqlc.narg(before_started_at)::timestamptz, 'infinity'), sqlc.arg(before_id)::uuid)
  AND EXISTS (
      SELECT 1 FROM billing.mrr_movement_lines l
      WHERE l.merchant_id = s.merchant_id AND l.subscription_id = s.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.invoices inv
      JOIN billing.invoice_lines l
        ON l.merchant_id = inv.merchant_id AND l.invoice_id = inv.id AND l.price_id IS NOT NULL
      WHERE inv.merchant_id = s.merchant_id AND inv.subscription_id = s.id
        AND inv.origin = 'subscription' AND inv.status = 'paid'
        AND inv.period_starts_at IS NOT NULL
        AND inv.subscription_bill_kind IS DISTINCT FROM 'adjustment'
  )
ORDER BY s.started_at DESC, s.id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: DeleteMRRMovementsByCustomers :exec
DELETE FROM billing.mrr_movements
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]);

-- name: DeleteMRRMovementLinesByCustomers :exec
DELETE FROM billing.mrr_movement_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]);

-- name: InsertMRRMovements :exec
INSERT INTO billing.mrr_movements (
    merchant_id, id, customer_id, currency, occurred_at, delta,
    mrr_before, mrr_after, logo_delta, customer_logo_delta,
    cohort_at, cause, kind, voluntary, scheduled, stated_at
)
SELECT sqlc.arg(merchant_id)::uuid, r.id, r.customer_id, r.currency, r.occurred_at, r.delta,
       r.mrr_before, r.mrr_after, r.logo_delta, r.customer_logo_delta,
       r.cohort_at, r.cause, r.kind, r.voluntary, r.scheduled, r.stated_at
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(
    id uuid, customer_id uuid, currency text, occurred_at timestamptz, delta bigint,
    mrr_before bigint, mrr_after bigint, logo_delta int, customer_logo_delta int,
    cohort_at timestamptz, cause text, kind text, voluntary boolean, scheduled boolean, stated_at timestamptz
);

-- name: InsertMRRMovementLines :exec
INSERT INTO billing.mrr_movement_lines (
    merchant_id, id, movement_id, subscription_id, subscription_item_id, customer_id, psp_id,
    currency, product_id, price_id, occurred_at, mrr_before, mrr_after, delta,
    subscriber_delta, cause, scheduled, stated_at, seq
)
SELECT sqlc.arg(merchant_id)::uuid, r.id, r.movement_id, r.subscription_id, r.subscription_item_id,
       r.customer_id, r.psp_id, r.currency, r.product_id, r.price_id, r.occurred_at,
       r.mrr_before, r.mrr_after, r.delta, r.subscriber_delta, r.cause, r.scheduled, r.stated_at, r.seq
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(
    id uuid, movement_id uuid, subscription_id uuid, subscription_item_id uuid, customer_id uuid, psp_id uuid,
    currency text, product_id uuid, price_id uuid, occurred_at timestamptz, mrr_before bigint, mrr_after bigint,
    delta bigint, subscriber_delta int, cause text, scheduled boolean, stated_at timestamptz, seq smallint
);

-- name: GetLatestCancelReason :one
-- The latest cancel episode action and reason on a subscription.
SELECT cancel_action, reason
FROM billing.subscription_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND kind = 'status'
  AND cancel_action IS NOT NULL
ORDER BY occurred_at DESC, id DESC
LIMIT 1;

-- name: ListTestPSPCustomerIDs :many
-- Customers holding any subscription or projected MRR line on a non-live PSP
-- (used when a merchant registers its first live PSP).
SELECT DISTINCT x.customer_id::uuid AS customer_id
FROM (
    SELECT s.customer_id
    FROM billing.subscriptions s
    JOIN billing.psps p ON p.merchant_id = s.merchant_id AND p.id = s.psp_id
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND NOT p.live
    UNION
    SELECT l.customer_id
    FROM billing.mrr_movement_lines l
    JOIN billing.psps p ON p.merchant_id = l.merchant_id AND p.id = l.psp_id
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND NOT p.live
) x
ORDER BY x.customer_id;

-- name: ListMRRRebuildCustomerPage :many
-- Keyset-paginated union of all customers with subscriptions or MRR projection
-- rows for a merchant.
SELECT x.customer_id::uuid AS customer_id
FROM (
    SELECT s.customer_id FROM billing.subscriptions s WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
    UNION
    SELECT m.customer_id FROM billing.mrr_movements m WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid
    UNION
    SELECT l.customer_id FROM billing.mrr_movement_lines l WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
) x
WHERE (sqlc.narg(after_customer_id)::uuid IS NULL OR x.customer_id > sqlc.narg(after_customer_id)::uuid)
ORDER BY x.customer_id
LIMIT sqlc.arg(page_limit)::int;
