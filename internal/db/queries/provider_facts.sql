-- name: StampProviderRead :many
-- A read of its provider settled the subscription at read_at. A start the
-- provider stated none of is the earliest evidence (its period, a charge, its
-- cancel decision, its end, its record); an end of a canceled one, the last
-- (its start, its cancel decision, its paid period, a charge).
WITH charges AS (
    SELECT min(p.purchased_at) AS first_at, max(p.purchased_at) AS last_at
      FROM billing.payments p
     WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.subscription_id = sqlc.arg(id)::uuid
       AND p.deleted_at IS NULL AND p.status IN ('succeeded', 'refunded') AND p.amount > 0
)
UPDATE billing.subscriptions s SET provider_read_at = sqlc.arg(read_at)::timestamptz,
    started_at = COALESCE(s.started_at, LEAST(s.current_period_starts_at, s.canceled_at, s.ended_at, s.created_at, c.first_at)),
    ended_at = CASE WHEN s.status = 'canceled' THEN COALESCE(s.ended_at,
        GREATEST(COALESCE(s.started_at, LEAST(s.current_period_starts_at, s.canceled_at, s.created_at, c.first_at)), s.canceled_at, s.current_period_ends_at, c.last_at))
        ELSE s.ended_at END,
    lifecycle_rev = s.lifecycle_rev + CASE WHEN s.status = 'canceled' AND s.ended_at IS NULL THEN 1 ELSE 0 END,
    row_version = s.row_version + CASE WHEN s.started_at IS NULL OR s.status = 'canceled' AND s.ended_at IS NULL THEN 1 ELSE 0 END,
    updated_at = CASE WHEN s.started_at IS NULL OR s.status = 'canceled' AND s.ended_at IS NULL
        THEN GREATEST(s.updated_at, sqlc.arg(read_at)::timestamptz) ELSE s.updated_at END
  FROM charges c
 WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid
   AND (s.provider_read_at IS NULL OR s.provider_read_at <= sqlc.arg(read_at)::timestamptz)
RETURNING s.*;

-- name: ReadSubscriptionImportRecords :many
-- The imported record of a subscription a read just settled is read when it
-- awaited that read or an earlier one left it unresolved, or, the
-- subscription ended, when it conflicted.
WITH waiting AS (
    SELECT r.id, r.state FROM billing.import_records r
     WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.object_id = sqlc.arg(id)::uuid AND r.kind = 'subscription'
       AND (r.state IN ('awaiting_read', 'unresolved') OR r.state = 'conflict' AND sqlc.arg(status)::text = 'canceled')
)
UPDATE billing.import_records r SET state = 'read', reason = NULL, updated_at = now()
FROM waiting
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.id = waiting.id
RETURNING waiting.state::text AS prior_state, r.import_id;

-- name: RecoverSubscriptionStart :many
-- The start its provider's record states, where none is recorded or the
-- evidence put it later: never after a paid bill of it.
UPDATE billing.subscriptions s
SET started_at = sqlc.arg(started_at)::timestamptz, lifecycle_rev = s.lifecycle_rev + 1, row_version = s.row_version + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid AND s.deleted_at IS NULL
  AND (s.started_at IS NULL OR s.started_at > sqlc.arg(started_at)::timestamptz)
  AND NOT EXISTS (SELECT 1 FROM billing.invoices b WHERE b.merchant_id = s.merchant_id AND b.subscription_id = s.id
                    AND b.origin = 'subscription' AND b.status = 'complete' AND b.period_starts_at < sqlc.arg(started_at)::timestamptz)
RETURNING s.*;

-- name: CorrectPaidThrough :many
-- A paid-through its provider's record does not cover: a live row's paid
-- period ends where the record does, an ended row's end moves to ends_at.
UPDATE billing.subscriptions
SET current_period_starts_at = CASE WHEN status = 'canceled' THEN current_period_starts_at ELSE sqlc.narg(period_starts_at)::timestamptz END,
    current_period_ends_at = CASE WHEN status = 'canceled' THEN current_period_ends_at ELSE sqlc.arg(period_ends_at)::timestamptz END,
    ended_at = CASE WHEN status = 'canceled' THEN sqlc.arg(ends_at)::timestamptz ELSE ended_at END,
    lifecycle_rev = lifecycle_rev + 1, row_version = row_version + 1, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND deleted_at IS NULL
  AND status IN ('active', 'past_due', 'awaiting_method', 'unverified', 'canceled')
RETURNING *;

-- name: RecoverCancellationReason :exec
-- The decision takes the recovered reason, and the decision date the
-- subscription now records where it is earlier than the evidence.
UPDATE billing.subscription_cancellations c
SET cancel_type = sqlc.arg(cancel_type)::text,
    decided_at = CASE WHEN c.reversed_at IS NULL THEN LEAST(c.decided_at, s.canceled_at) ELSE c.decided_at END
FROM billing.subscriptions s
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.subscription_id = sqlc.arg(subscription_id)::uuid AND c.cancel_type = 'unknown'
  AND s.merchant_id = c.merchant_id AND s.id = c.subscription_id;

-- name: SettleBookEnd :many
-- A read dated a canceled subscription's paid-through before the end its book
-- gave: it ends there, never before its cancel decision.
UPDATE billing.subscriptions s
SET ended_at = GREATEST(sqlc.arg(ended_at)::timestamptz, COALESCE(s.canceled_at, sqlc.arg(ended_at)::timestamptz)),
    lifecycle_rev = s.lifecycle_rev + 1, row_version = s.row_version + 1,
    updated_at = GREATEST(s.updated_at, sqlc.arg(now)::timestamptz)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid
  AND s.status = 'canceled' AND s.deleted_at IS NULL
  AND s.ended_at > GREATEST(sqlc.arg(ended_at)::timestamptz, COALESCE(s.canceled_at, sqlc.arg(ended_at)::timestamptz))
RETURNING s.*;

-- name: GetLatestPaidBill :one
-- A subscription's latest period a payment settled: its bill's bounds.
SELECT period_starts_at::timestamptz AS period_starts_at, period_ends_at::timestamptz AS period_ends_at
FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND origin = 'subscription' AND payment_status = 'succeeded'
  AND subscription_bill_kind IS DISTINCT FROM 'adjustment'
ORDER BY period_ends_at DESC
LIMIT 1;
