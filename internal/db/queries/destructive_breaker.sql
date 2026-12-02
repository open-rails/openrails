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
