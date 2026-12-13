-- name: StampProviderRead :many
-- A read of its provider settled the subscription at read_at. A start the
-- provider stated none of is the earliest evidence (its period, a charge, its
-- cancel decision, its end, its record); an end of a canceled one, the last
-- (its start, its cancel decision, its paid period, a charge).
WITH charges AS (
    SELECT min(p.occurred_at) AS first_at, max(p.occurred_at) AS last_at
      FROM billing.payments p
     WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.subscription_id = sqlc.arg(id)::uuid
       AND p.deleted_at IS NULL AND p.reversal_kind IS NULL AND p.amount > 0
)
UPDATE billing.subscriptions s SET provider_read_at = sqlc.arg(read_at)::timestamptz,
    started_at = COALESCE(s.started_at, LEAST(s.current_period_starts_at, s.canceled_at, s.ended_at, s.created_at, c.first_at)),
    ended_at = CASE WHEN s.status = 'ended' THEN COALESCE(s.ended_at,
        GREATEST(COALESCE(s.started_at, LEAST(s.current_period_starts_at, s.canceled_at, s.created_at, c.first_at)), s.canceled_at, s.current_period_ends_at, c.last_at))
        ELSE s.ended_at END,
    row_version = s.row_version + CASE WHEN s.started_at IS NULL OR s.status = 'ended' AND s.ended_at IS NULL THEN 1 ELSE 0 END,
    updated_at = CASE WHEN s.started_at IS NULL OR s.status = 'ended' AND s.ended_at IS NULL
        THEN GREATEST(s.updated_at, sqlc.arg(read_at)::timestamptz) ELSE s.updated_at END
  FROM charges c
 WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid
   AND (s.provider_read_at IS NULL OR s.provider_read_at <= sqlc.arg(read_at)::timestamptz)
RETURNING s.*;

-- name: ReadSubscriptionImportRecords :many
-- The imported record of a subscription a read just settled is read when it
-- awaited that read, landed without an automatic read (complete legacy
-- canceled rows read on demand), or an earlier read left it unresolved, or,
-- the subscription ended, when it conflicted.
WITH waiting AS (
    SELECT r.id, r.state FROM billing.import_records r
     WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.object_id = sqlc.arg(id)::uuid AND r.kind = 'subscription'
       AND (r.state IN ('awaiting_read', 'awaiting_schedule', 'landed', 'unresolved') OR r.state = 'conflict' AND sqlc.arg(status)::text = 'ended')
)
UPDATE billing.import_records r SET state = 'read', reason = NULL, updated_at = now()
FROM waiting
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.id = waiting.id
RETURNING waiting.state::text AS prior_state, r.import_id;

-- name: RecoverSubscriptionStart :many
-- The start its provider's record states: always replaces an unread
-- subscription's book-supplied start, and otherwise sets a missing start or
-- moves a later evidence start earlier, never after a paid bill of it.
UPDATE billing.subscriptions s
SET started_at = sqlc.arg(started_at)::timestamptz, row_version = s.row_version + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid AND s.deleted_at IS NULL
  AND (s.provider_read_at IS NULL AND s.started_at IS DISTINCT FROM sqlc.arg(started_at)::timestamptz
       OR s.started_at IS NULL
       OR s.started_at > sqlc.arg(started_at)::timestamptz)
  AND NOT EXISTS (SELECT 1 FROM billing.invoices b WHERE b.merchant_id = s.merchant_id AND b.subscription_id = s.id
                    AND b.origin = 'subscription' AND b.status = 'paid' AND b.period_starts_at < sqlc.arg(started_at)::timestamptz)
RETURNING s.*;

-- name: HydrateSubscriptionPeriodStart :many
-- Fills a missing current_period_starts_at on a live subscription from
-- observed invoice, payment, or cadence evidence when strictly before
-- current_period_ends_at.
UPDATE billing.subscriptions
SET current_period_starts_at = sqlc.arg(period_starts_at)::timestamptz,
    row_version = row_version + 1,
    updated_at = GREATEST(updated_at, sqlc.arg(now)::timestamptz)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND current_period_starts_at IS NULL
  AND current_period_ends_at IS NOT NULL
  AND sqlc.arg(period_starts_at)::timestamptz < current_period_ends_at
  AND status IN ('active', 'past_due')
RETURNING *;

-- name: SettleBookEnd :many
-- A read dated a canceled subscription's paid-through before its recorded end:
-- explicit cancels keep ended_at >= canceled_at; discovery-ended rows
-- (provider_ended, unpaid_cutoff) whose canceled_at was stamped at ended_at
-- backdate both ended_at and canceled_at to paid-through (clamped >= started_at).
-- Scheduled period-end cancels (status = 'active' AND cancel_at_period_end)
-- shorten current_period_ends_at to paid-through, staying active +
-- cancel_at_period_end while paid-through > now and transitioning to ended once
-- paid-through <= now.
WITH target AS (
    SELECT s.merchant_id, s.id,
        CASE
            WHEN s.status = 'ended'
             AND s.end_reason IN ('provider_ended', 'unpaid_cutoff')
             AND (s.canceled_at IS NULL OR s.canceled_at = s.ended_at)
            THEN GREATEST(sqlc.arg(ended_at)::timestamptz, COALESCE(s.started_at, sqlc.arg(ended_at)::timestamptz))
            ELSE GREATEST(sqlc.arg(ended_at)::timestamptz, COALESCE(s.canceled_at, sqlc.arg(ended_at)::timestamptz))
        END AS new_end
    FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.id = sqlc.arg(id)::uuid
      AND s.deleted_at IS NULL
      AND ((s.status = 'ended' AND s.ended_at IS NOT NULL)
           OR (s.status = 'active' AND s.cancel_at_period_end AND s.current_period_ends_at IS NOT NULL))
)
UPDATE billing.subscriptions s
SET status = CASE
        WHEN s.status = 'active' AND s.cancel_at_period_end AND t.new_end <= sqlc.arg(now)::timestamptz
        THEN 'ended'
        ELSE s.status
    END,
    dunning_state = CASE
        WHEN s.status = 'active' AND s.cancel_at_period_end AND t.new_end <= sqlc.arg(now)::timestamptz
        THEN NULL
        ELSE s.dunning_state
    END,
    cancel_at_period_end = CASE
        WHEN s.status = 'active' AND s.cancel_at_period_end AND t.new_end <= sqlc.arg(now)::timestamptz
        THEN false
        ELSE s.cancel_at_period_end
    END,
    ended_at = CASE
        WHEN s.status = 'ended' THEN t.new_end
        WHEN s.status = 'active' AND s.cancel_at_period_end AND t.new_end <= sqlc.arg(now)::timestamptz THEN t.new_end
        ELSE s.ended_at
    END,
    current_period_ends_at = CASE
        WHEN s.status = 'active' AND s.cancel_at_period_end THEN t.new_end
        ELSE s.current_period_ends_at
    END,
    current_period_starts_at = CASE
        WHEN s.status = 'active' AND s.cancel_at_period_end
         AND s.current_period_starts_at IS NOT NULL
         AND s.current_period_starts_at >= t.new_end
        THEN NULL
        ELSE s.current_period_starts_at
    END,
    canceled_at = CASE
        WHEN s.status = 'ended'
         AND s.end_reason IN ('provider_ended', 'unpaid_cutoff')
         AND s.canceled_at IS NOT NULL
         AND s.canceled_at = s.ended_at
        THEN LEAST(s.canceled_at, t.new_end)
        ELSE s.canceled_at
    END,
    row_version = s.row_version + 1,
    updated_at = GREATEST(s.updated_at, sqlc.arg(now)::timestamptz)
FROM target t
WHERE s.merchant_id = t.merchant_id AND s.id = t.id
  AND ((s.status = 'ended' AND s.ended_at > t.new_end)
       OR (s.status = 'active' AND s.cancel_at_period_end AND s.current_period_ends_at > t.new_end))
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
