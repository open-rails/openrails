-- name: StampProviderRead :many
-- A read of its provider settled the subscription at read_at; an imported
-- record awaiting that read, or unresolved by an earlier one, is read.
WITH stamped AS (
    UPDATE billing.subscriptions SET provider_read_at = sqlc.arg(read_at)::timestamptz
     WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
       AND (provider_read_at IS NULL OR provider_read_at < sqlc.arg(read_at)::timestamptz)
    RETURNING id, status
), waiting AS (
    SELECT r.id, r.state FROM billing.import_records r JOIN stamped ON r.object_id = stamped.id
     WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.kind = 'subscription'
       AND (r.state IN ('awaiting_read', 'unresolved') OR r.state = 'conflict' AND stamped.status = 'canceled')
)
UPDATE billing.import_records r SET state = 'read', reason = NULL, updated_at = now()
FROM waiting
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.id = waiting.id
RETURNING waiting.state::text AS prior_state, r.import_id;

-- name: RecoverSubscriptionStart :execrows
-- A start no source had recorded, as its provider's record states it: never
-- after a paid bill of it.
UPDATE billing.subscriptions s
SET started_at = sqlc.arg(started_at)::timestamptz, lifecycle_rev = s.lifecycle_rev + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid AND s.started_at IS NULL AND s.deleted_at IS NULL
  AND (s.first_seen_at IS NULL OR s.first_seen_at >= sqlc.arg(started_at)::timestamptz)
  AND NOT EXISTS (SELECT 1 FROM billing.invoices b WHERE b.merchant_id = s.merchant_id AND b.subscription_id = s.id
                    AND b.origin = 'subscription' AND b.status = 'complete' AND b.period_starts_at < sqlc.arg(started_at)::timestamptz);

-- name: RestateMRRHistory :exec
-- The MRR history of subscriptions whose start or price became known,
-- written again from their start.
SELECT billing.restate_mrr_history(sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_ids)::uuid[], sqlc.arg(as_of)::timestamptz);

-- name: CorrectPaidThrough :execrows
-- A paid-through its provider's record does not cover: a live row's paid
-- period ends where the record does, an ended row's end moves to ends_at.
UPDATE billing.subscriptions
SET current_period_starts_at = CASE WHEN status = 'canceled' THEN current_period_starts_at ELSE sqlc.narg(period_starts_at)::timestamptz END,
    current_period_ends_at = CASE WHEN status = 'canceled' THEN current_period_ends_at ELSE sqlc.arg(period_ends_at)::timestamptz END,
    ended_at = CASE WHEN status = 'canceled' THEN sqlc.arg(ends_at)::timestamptz ELSE ended_at END,
    lifecycle_rev = lifecycle_rev + 1, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND deleted_at IS NULL
  AND status IN ('active', 'past_due', 'awaiting_method', 'unverified', 'canceled');

-- name: RecoverCancellationReason :exec
-- The decision takes the recovered reason, and the decision date the
-- subscription now records where its own was unknown.
UPDATE billing.subscription_cancellations c
SET cancel_type = sqlc.arg(cancel_type)::text, decided_at = COALESCE(c.decided_at, s.canceled_at),
    first_seen_at = CASE WHEN COALESCE(c.decided_at, s.canceled_at) IS NULL THEN c.first_seen_at END
FROM billing.subscriptions s
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.subscription_id = sqlc.arg(subscription_id)::uuid AND c.cancel_type = 'unknown'
  AND s.merchant_id = c.merchant_id AND s.id = c.subscription_id;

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
