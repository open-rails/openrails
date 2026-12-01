-- A provider-run subscription's terms are its provider schedule's versions
-- (billing.provider_schedules), each in force from its first due until the
-- next one's (before the first, the first): its terms at an instant are the
-- version in force then, while it bills the subscription's price.

-- name: ListPriceMismatchSubjects :many
-- The subjects of the merchant's open price-mismatch findings.
SELECT cause_key::text FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text AND resolved_at IS NULL
ORDER BY cause_key;

-- name: ListCurrentProviderTerms :many
-- The named subscriptions' terms at at: at most two index probes each.
SELECT s.id AS subscription_id, t.amount, t.currency, t.cadence_months, t.cadence_hours
FROM billing.subscriptions s
CROSS JOIN LATERAL (
    (SELECT (ps.accepted_bill->>'Total')::bigint AS amount, (ps.accepted_bill->>'Currency')::text AS currency,
            (ps.accepted_bill->'Lines'->0->>'PriceID')::uuid AS price_id, ps.cadence_months, ps.cadence_hours, 0 AS pick
     FROM billing.provider_schedules ps
     WHERE ps.merchant_id = s.merchant_id AND ps.subscription_id = s.id AND ps.first_due_at <= sqlc.arg(at)::timestamptz
     ORDER BY ps.first_due_at DESC, ps.accepted_version DESC LIMIT 1)
    UNION ALL
    (SELECT (ps.accepted_bill->>'Total')::bigint AS amount, (ps.accepted_bill->>'Currency')::text AS currency,
            (ps.accepted_bill->'Lines'->0->>'PriceID')::uuid AS price_id, ps.cadence_months, ps.cadence_hours, 1 AS pick
     FROM billing.provider_schedules ps
     WHERE ps.merchant_id = s.merchant_id AND ps.subscription_id = s.id
     ORDER BY ps.first_due_at, ps.accepted_version LIMIT 1)
    ORDER BY pick LIMIT 1
) t
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = ANY(sqlc.arg(subscription_ids)::uuid[]) AND t.price_id = s.price_id;

-- name: ListProviderTermVersions :many
-- Every version of the named subscriptions' terms in the order they govern.
SELECT subscription_id, first_due_at, (accepted_bill->>'Total')::bigint AS amount, (accepted_bill->>'Currency')::text AS currency,
       (accepted_bill->'Lines'->0->>'PriceID')::uuid AS price_id, cadence_months, cadence_hours
FROM billing.provider_schedules
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
ORDER BY subscription_id, first_due_at, accepted_version;

-- name: ListPriceTermsSubscriptions :many
-- A price's live subscriptions with their terms at at.
SELECT s.id, s.psp_id, s.quantity, t.amount, t.currency, t.cadence_months, t.cadence_hours
FROM billing.subscriptions s
CROSS JOIN LATERAL (
    (SELECT (ps.accepted_bill->>'Total')::bigint AS amount, (ps.accepted_bill->>'Currency')::text AS currency,
            (ps.accepted_bill->'Lines'->0->>'PriceID')::uuid AS price_id, ps.cadence_months, ps.cadence_hours, 0 AS pick
     FROM billing.provider_schedules ps
     WHERE ps.merchant_id = s.merchant_id AND ps.subscription_id = s.id AND ps.first_due_at <= sqlc.arg(at)::timestamptz
     ORDER BY ps.first_due_at DESC, ps.accepted_version DESC LIMIT 1)
    UNION ALL
    (SELECT (ps.accepted_bill->>'Total')::bigint AS amount, (ps.accepted_bill->>'Currency')::text AS currency,
            (ps.accepted_bill->'Lines'->0->>'PriceID')::uuid AS price_id, ps.cadence_months, ps.cadence_hours, 1 AS pick
     FROM billing.provider_schedules ps
     WHERE ps.merchant_id = s.merchant_id AND ps.subscription_id = s.id
     ORDER BY ps.first_due_at, ps.accepted_version LIMIT 1)
    ORDER BY pick LIMIT 1
) t
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.price_id = sqlc.arg(price_id)::uuid AND s.deleted_at IS NULL
  AND s.status <> 'canceled' AND t.price_id = s.price_id
ORDER BY s.id;
