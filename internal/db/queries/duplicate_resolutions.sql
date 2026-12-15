-- name: CreateDuplicateResolution :one
INSERT INTO billing.duplicate_resolutions (
    merchant_id, id, incident_id, customer_id,
    kept_subscription_id, duplicate_subscription_id, credit_grant_id,
    currency, credit_amount, created_at
)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.narg(incident_id)::uuid, sqlc.arg(customer_id)::uuid,
    sqlc.arg(kept_subscription_id)::uuid, sqlc.arg(duplicate_subscription_id)::uuid, sqlc.arg(credit_grant_id)::uuid,
    sqlc.arg(currency)::text, sqlc.arg(credit_amount)::bigint, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: GetDuplicateResolution :one
SELECT * FROM billing.duplicate_resolutions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: GetDuplicateResolutionByDuplicateSub :one
SELECT * FROM billing.duplicate_resolutions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND duplicate_subscription_id = sqlc.arg(duplicate_subscription_id)::uuid;

-- name: ListDuplicateResolutions :many
SELECT d.* FROM billing.duplicate_resolutions d
WHERE d.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR d.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(incident_id)::uuid IS NULL OR d.incident_id = sqlc.narg(incident_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sqlc.narg(status)::text = (
      SELECT CASE WHEN COALESCE(sum(-r.amount), 0) >= d.credit_amount THEN 'refunded'
                  WHEN COALESCE(sum(-r.amount), 0) > 0 THEN 'partially_refunded'
                  ELSE 'credited' END
      FROM billing.payments r
      WHERE r.merchant_id = d.merchant_id AND r.metadata->>'duplicate_resolution_id' = d.id::text
        AND r.reversal_kind = 'refund' AND r.deleted_at IS NULL AND r.metadata ? 'duplicate_resolution_id'
        AND r.status = 'succeeded'))
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (d.created_at, d.id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY d.created_at DESC, d.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: DuplicateResolutionRefundTotals :one
SELECT COALESCE(-sum(amount) FILTER (WHERE status = 'succeeded'), 0)::bigint AS settled,
       COALESCE(-sum(amount) FILTER (WHERE status = 'pending'), 0)::bigint AS pending,
       COALESCE(max(occurred_at) FILTER (WHERE status = 'succeeded'), sqlc.arg(created_at)::timestamptz)::timestamptz AS refunded_at,
       GREATEST(max(r.occurred_at), sqlc.arg(created_at)::timestamptz,
           max((SELECT g.effective_at FROM billing.credit_grants g
                WHERE g.merchant_id = r.merchant_id AND g.customer_id = sqlc.arg(customer_id)::uuid
                  AND g.source = 'duplicate_refund_return'
                  AND g.source_id = 'dupr-return:' || sqlc.arg(resolution_id)::uuid::text || ':' || r.id::text))
           FILTER (WHERE r.status = 'failed'))::timestamptz AS updated_at
FROM billing.payments r
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.metadata->>'duplicate_resolution_id' = sqlc.arg(resolution_id)::uuid::text
  AND r.reversal_kind = 'refund' AND r.deleted_at IS NULL AND r.metadata ? 'duplicate_resolution_id';

-- name: ListDuplicateResolutionGrants :many
-- A resolution's credit: its grant, then the conversion refunds given back
-- as grants of their own, oldest first.
SELECT g.* FROM billing.credit_grants g
WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.customer_id = sqlc.arg(customer_id)::uuid
  AND g.currency = sqlc.arg(currency)::text
  AND g.remaining > 0 AND g.voided_at IS NULL AND g.effective_at <= sqlc.arg(as_of)::timestamptz
  AND (g.expires_at IS NULL OR g.expires_at > sqlc.arg(as_of)::timestamptz)
  AND (g.id = sqlc.arg(grant_id)::uuid
       OR g.source = 'duplicate_refund_return' AND EXISTS (
           SELECT 1 FROM billing.payments r
           WHERE r.merchant_id = g.merchant_id
             AND r.id = CASE WHEN pg_input_is_valid(split_part(g.source_id, ':', 3), 'uuid')
                             THEN split_part(g.source_id, ':', 3)::uuid END
             AND r.reversal_kind = 'refund' AND r.status = 'failed' AND r.deleted_at IS NULL
             AND r.currency = g.currency
             AND r.metadata->>'duplicate_resolution_id' = sqlc.arg(resolution_id)::uuid::text
             AND g.source_id = 'dupr-return:' || sqlc.arg(resolution_id)::uuid::text || ':' || r.id::text
       ))
ORDER BY g.id = sqlc.arg(grant_id)::uuid DESC, g.created_at, g.id;

-- name: GetDuplicateRefundRequest :one
SELECT * FROM billing.duplicate_refund_requests
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND resolution_id = sqlc.arg(resolution_id)::uuid
  AND idempotency_key = sqlc.arg(idempotency_key)::text;

-- name: CreateDuplicateRefundRequest :one
INSERT INTO billing.duplicate_refund_requests (
    merchant_id, resolution_id, idempotency_key, reason, reservation_ids, already_spent
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(resolution_id)::uuid, sqlc.arg(idempotency_key)::text, sqlc.arg(reason)::text,
    sqlc.arg(reservation_ids)::uuid[], sqlc.arg(already_spent)::boolean
)
RETURNING *;
