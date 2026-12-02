-- name: InsertProviderSchedule :execrows
INSERT INTO billing.provider_schedules (merchant_id, subscription_id, customer_id, psp_id, initial_invoice_id, accepted_version, source_reference, provider_reference, first_due_at, cadence_hours, cadence_months, accepted_bill, created_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(psp_id)::uuid,
        sqlc.narg(initial_invoice_id)::uuid,
        (SELECT COALESCE(MAX(accepted_version), 0) + 1 FROM billing.provider_schedules WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid),
        sqlc.arg(source_reference)::text, sqlc.arg(provider_reference)::text, sqlc.arg(first_due_at)::timestamptz, sqlc.arg(cadence_hours)::integer, sqlc.arg(cadence_months)::integer,
        sqlc.arg(accepted_bill)::jsonb, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, subscription_id, source_reference) DO NOTHING;

-- name: GetProviderSchedule :one
SELECT * FROM billing.provider_schedules WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid AND source_reference = sqlc.arg(source_reference)::text FOR UPDATE;

-- name: ListProviderSchedules :many
-- provider_reference is the subscription's provider id when accepted: it
-- matches by identity, so a later respelling keeps its schedules.
SELECT ps.* FROM billing.provider_schedules ps
JOIN billing.subscriptions s ON s.merchant_id = ps.merchant_id AND s.id = ps.subscription_id
WHERE ps.merchant_id = sqlc.arg(merchant_id)::uuid AND ps.subscription_id = sqlc.arg(subscription_id)::uuid
  AND billing.rail_subscription_key(s.rail, ps.provider_reference) = billing.rail_subscription_key(s.rail, sqlc.arg(provider_reference)::text)
ORDER BY ps.first_due_at ASC, ps.accepted_version ASC FOR UPDATE OF ps;

-- name: ListAcceptedProviderSchedules :many
-- ListProviderSchedules without its row locks: a read of when the provider
-- bills next.
SELECT ps.* FROM billing.provider_schedules ps
JOIN billing.subscriptions s ON s.merchant_id = ps.merchant_id AND s.id = ps.subscription_id
WHERE ps.merchant_id = sqlc.arg(merchant_id)::uuid AND ps.subscription_id = sqlc.arg(subscription_id)::uuid
  AND billing.rail_subscription_key(s.rail, ps.provider_reference) = billing.rail_subscription_key(s.rail, sqlc.arg(provider_reference)::text)
ORDER BY ps.first_due_at ASC, ps.accepted_version ASC;

-- name: SameProviderSubscription :one
-- Whether two provider subscription ids name one subscription on the rail.
SELECT COALESCE(billing.rail_subscription_key(sqlc.arg(rail)::text, sqlc.arg(a)::text) = billing.rail_subscription_key(sqlc.arg(rail)::text, sqlc.arg(b)::text), false)::boolean AS same;
