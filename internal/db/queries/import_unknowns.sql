-- name: RecordPaidThroughClaim :exec
-- The source's claim that an unverified subscription is paid through a date
-- no recorded payment covers.
INSERT INTO billing.subscription_paid_through_claims (merchant_id, subscription_id, paid_through, claimed_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(paid_through)::timestamptz, sqlc.arg(claimed_at)::timestamptz)
ON CONFLICT (merchant_id, subscription_id) DO UPDATE
SET paid_through = EXCLUDED.paid_through, claimed_at = EXCLUDED.claimed_at, updated_at = now();

-- name: ListPaidThroughClaims :many
SELECT * FROM billing.subscription_paid_through_claims
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
ORDER BY subscription_id;

-- name: SettlePaidThroughClaim :execrows
DELETE FROM billing.subscription_paid_through_claims
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid;

-- name: RecoverEndReason :execrows
-- An end whose reason was unknown takes the one its records show (note says
-- whose), and the cancel's decision when they date it.
UPDATE billing.subscriptions
SET cancel_type = sqlc.arg(cancel_type)::text,
    canceled_at = COALESCE(canceled_at, CASE WHEN sqlc.narg(canceled_at)::timestamptz IS NOT NULL THEN LEAST(sqlc.narg(canceled_at)::timestamptz, ended_at) END),
    cancel_feedback = COALESCE(cancel_feedback || '; ', '') || sqlc.arg(note)::text,
    lifecycle_rev = lifecycle_rev + 1, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'canceled' AND cancel_type = 'unknown';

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

-- name: ListCustomerNMISchedules :many
-- The customer's NMI subscriptions on the PSP, by their schedule ids.
SELECT s.id, s.rail_subscription_id
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.rail = 'nmi' AND s.rail_subscription_id IS NOT NULL AND s.deleted_at IS NULL
ORDER BY s.id
LIMIT 1000;

-- name: RedateDeclaredEnd :execrows
-- A book's end of a row an earlier book held live, as the book records it:
-- its end (NULL when undated: it ended by now, last_seen_at bounds it), its
-- decision (NULL when not recorded) and its reason.
UPDATE billing.subscriptions
SET ended_at = sqlc.narg(ended_at)::timestamptz, last_seen_at = sqlc.narg(last_seen_at)::timestamptz,
    canceled_at = sqlc.narg(canceled_at)::timestamptz, cancel_type = sqlc.arg(cancel_type)::text,
    current_period_starts_at = CASE WHEN current_period_starts_at >= COALESCE(sqlc.narg(ended_at)::timestamptz, sqlc.arg(now)::timestamptz) THEN NULL ELSE current_period_starts_at END,
    current_period_ends_at = CASE WHEN current_period_starts_at >= COALESCE(sqlc.narg(ended_at)::timestamptz, sqlc.arg(now)::timestamptz) THEN NULL
        WHEN current_period_ends_at > COALESCE(sqlc.narg(ended_at)::timestamptz, sqlc.arg(now)::timestamptz) THEN COALESCE(sqlc.narg(ended_at)::timestamptz, sqlc.arg(now)::timestamptz)
        ELSE current_period_ends_at END,
    lifecycle_rev = lifecycle_rev + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'canceled' AND deleted_at IS NULL;

-- name: RecoverSubscriptionEnd :execrows
-- An end its source did not date, as its provider's record dates it: never
-- before the latest evidence it was live or its cancel's decision.
UPDATE billing.subscriptions
SET ended_at = sqlc.arg(ended_at)::timestamptz, lifecycle_rev = lifecycle_rev + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND last_seen_at IS NOT NULL AND status = 'canceled' AND deleted_at IS NULL
  AND last_seen_at <= sqlc.arg(ended_at)::timestamptz AND (canceled_at IS NULL OR canceled_at <= sqlc.arg(ended_at)::timestamptz);

-- name: RaiseSubscriptionLastSeen :execrows
-- Later evidence that a subscription whose end is undated was live raises
-- its bound; it dates no end.
UPDATE billing.subscriptions
SET last_seen_at = sqlc.arg(seen_at)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'canceled' AND ended_at IS NULL AND deleted_at IS NULL
  AND last_seen_at < sqlc.arg(seen_at)::timestamptz;

-- name: RedateCancellation :exec
-- The open decision of a subscription a later book ended, as the book
-- records it: decided at decided_at, else undated and known by as_of.
UPDATE billing.subscription_cancellations
SET decided_at = sqlc.narg(decided_at)::timestamptz,
    first_seen_at = CASE WHEN sqlc.narg(decided_at)::timestamptz IS NULL THEN sqlc.arg(as_of)::timestamptz END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid AND reversed_at IS NULL;

-- name: RedateEndMRR :exec
-- A later book's end at or before its as_of: the MRR change not yet
-- recorded is dated at the end, of its cause, for the commit to book.
UPDATE billing.subscription_mrr
SET changed_at = sqlc.arg(ended_at)::timestamptz, cause = billing.mrr_cancel_cause(sqlc.arg(cancel_type)::text)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid AND dirty;
