-- Every logical external operation consumes one unit at its first send admission.
-- Repeated dispatches still check open holds before sending.
-- name: GetExternalWriteAdmission :one
SELECT kind, target FROM billing.external_write_admissions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND class = sqlc.arg(class)::text AND operation_key = sqlc.arg(operation_key)::text;

-- name: RecordExternalWriteAdmission :exec
INSERT INTO billing.external_write_admissions (merchant_id, class, operation_key, kind, target, admitted_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(class)::text, sqlc.arg(operation_key)::text,
        sqlc.arg(kind)::text, sqlc.arg(target)::text, sqlc.arg(admitted_at)::timestamptz);

-- name: BreakerMerchantSpend :one
SELECT count(*) FILTER (WHERE admitted_at >= sqlc.arg(hour_since)::timestamptz)::bigint AS hourly,
       count(*)::bigint AS daily
FROM billing.external_write_admissions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND class = sqlc.arg(class)::text
  AND admitted_at >= sqlc.arg(day_since)::timestamptz
  AND admission_sequence > sqlc.arg(clear_after)::bigint;

-- name: BreakerDeploymentSpend :one
SELECT count(*) FILTER (WHERE admitted_at >= sqlc.arg(hour_since)::timestamptz)::bigint AS hourly,
       count(*)::bigint AS daily
FROM billing.external_write_admissions
WHERE class = sqlc.arg(class)::text AND admitted_at >= sqlc.arg(day_since)::timestamptz
  AND admission_sequence > sqlc.arg(clear_after)::bigint;

-- name: ListOpenDestructiveHolds :many
SELECT * FROM billing.destructive_holds WHERE scope_key=ANY(sqlc.arg(scope_keys)::text[]) AND cleared_at IS NULL
ORDER BY opened_at,id;

-- A trip whose windows rolled back under quota ends with no person.
-- name: EndRecoveredDestructiveHold :one
UPDATE billing.destructive_holds SET cleared_at=sqlc.arg(now)::timestamptz
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid AND cleared_at IS NULL AND scope<>'erasure'
RETURNING *;

-- Whether some merchant has at least the required number of customers with
-- settled provider sales, for the deployment quota's largest-merchant floor.
-- name: DestructiveAnyMerchantActivityAtLeast :one
SELECT EXISTS (
 SELECT 1 FROM billing.payments p
 JOIN billing.merchants m ON m.id=p.merchant_id
 WHERE m.status='active' AND m.deleted_at IS NULL
 AND p.purchased_at>=sqlc.arg(since)::timestamptz AND p.status='succeeded'
 AND p.channel='rail' AND p.money_movement='rail'
 AND p.amount>0 AND p.refunded_payment_id IS NULL AND p.deleted_at IS NULL
 GROUP BY p.merchant_id HAVING count(DISTINCT p.customer_id)>=sqlc.arg(required)::bigint
)::boolean AS reached;
