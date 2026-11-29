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

-- name: CorrectClaimedPeriod :execrows
-- A refuted claim: the unverified subscription is paid through what its
-- provider's payments cover, or has no paid period when none does.
UPDATE billing.subscriptions
SET current_period_starts_at = sqlc.narg(period_starts_at)::timestamptz, current_period_ends_at = sqlc.narg(period_ends_at)::timestamptz,
    lifecycle_rev = lifecycle_rev + 1, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'unverified' AND deleted_at IS NULL;

-- name: RecoverEndReason :execrows
-- An end whose reason was unknown takes the one its provider's records show,
-- and the cancel's decision when they date it.
UPDATE billing.subscriptions
SET cancel_type = sqlc.arg(cancel_type)::text,
    canceled_at = COALESCE(canceled_at, LEAST(sqlc.narg(canceled_at)::timestamptz, ended_at)),
    lifecycle_rev = lifecycle_rev + 1, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'canceled' AND cancel_type = 'unknown';

-- name: RecoverCancellationReason :exec
UPDATE billing.subscription_cancellations
SET cancel_type = sqlc.arg(cancel_type)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid AND cancel_type = 'unknown';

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

-- name: ListCustomerSubscriptionsOnVault :many
-- The customer's NMI subscriptions on the PSP whose card is in the vault.
SELECT s.id
FROM billing.subscriptions s
JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id AND pm.id = billing.subscription_payment_method_id(s.merchant_id, s.customer_id, s.payment_method_id, s.price_id, s.rail, s.collection_policy)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.rail = 'nmi' AND s.deleted_at IS NULL AND pm.rail_customer_ref = sqlc.arg(vault)::text
ORDER BY s.id
LIMIT 2;

-- name: ListCustomerNMISchedules :many
-- The customer's NMI subscriptions on the PSP, by their schedule ids.
SELECT s.id, s.rail_subscription_id
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.rail = 'nmi' AND s.rail_subscription_id IS NOT NULL AND s.deleted_at IS NULL
ORDER BY s.id
LIMIT 1000;

-- name: CorrectClaimedEnd :execrows
-- A refuted runway: the canceled subscription ends where its provider's
-- payments cover it, never before now; its period ends there too.
UPDATE billing.subscriptions
SET ended_at = sqlc.arg(ended_at)::timestamptz,
    current_period_ends_at = CASE WHEN current_period_ends_at > sqlc.arg(ended_at)::timestamptz THEN sqlc.arg(ended_at)::timestamptz ELSE current_period_ends_at END,
    current_period_starts_at = CASE WHEN current_period_starts_at > sqlc.arg(ended_at)::timestamptz THEN NULL ELSE current_period_starts_at END,
    lifecycle_rev = lifecycle_rev + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'canceled' AND deleted_at IS NULL
  AND ended_at > sqlc.arg(ended_at)::timestamptz;

-- name: RedateDeclaredEnd :execrows
-- A book's end of a row an earlier book held live, as the book records it:
-- its end, its decision (NULL when not recorded) and its reason.
UPDATE billing.subscriptions
SET ended_at = sqlc.arg(ended_at)::timestamptz, canceled_at = sqlc.narg(canceled_at)::timestamptz, cancel_type = sqlc.arg(cancel_type)::text,
    end_known = NOT sqlc.arg(end_unknown)::boolean,
    current_period_ends_at = CASE WHEN current_period_ends_at > sqlc.arg(ended_at)::timestamptz THEN sqlc.arg(ended_at)::timestamptz ELSE current_period_ends_at END,
    current_period_starts_at = CASE WHEN current_period_starts_at > sqlc.arg(ended_at)::timestamptz THEN NULL ELSE current_period_starts_at END,
    lifecycle_rev = lifecycle_rev + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'canceled' AND deleted_at IS NULL;

-- name: MarkSubscriptionPeriodStartDerived :exec
-- The import derived the period's start; a later write of it states it.
UPDATE billing.subscriptions SET period_start_known = false
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND current_period_starts_at = sqlc.arg(period_starts_at)::timestamptz;

-- name: RecoverSubscriptionEnd :execrows
-- An end its source did not date, as its provider's record dates it: never
-- before the latest evidence the import held of it.
UPDATE billing.subscriptions
SET ended_at = sqlc.arg(ended_at)::timestamptz, end_known = true, lifecycle_rev = lifecycle_rev + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND NOT end_known AND status = 'canceled' AND deleted_at IS NULL
  AND ended_at <= sqlc.arg(ended_at)::timestamptz;
