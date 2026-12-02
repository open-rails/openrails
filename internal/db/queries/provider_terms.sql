-- A provider-run subscription's terms are its versions (billing.provider_terms),
-- each in force from its first due until the next one's (before the first,
-- the first): its terms at an instant are the version in force then, while it
-- bills the subscription's price.

-- name: InsertProviderTerms :execrows
-- A new version after the subscription's last; a replay of its source adds none.
INSERT INTO billing.provider_terms (merchant_id, subscription_id, version, source, from_due_at, anchor_at, cadence_hours, cadence_months, price_id, amount, currency, created_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid,
        (SELECT COALESCE(MAX(version), 0) + 1 FROM billing.provider_terms WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid),
        sqlc.arg(source)::text, sqlc.arg(from_due_at)::timestamptz, sqlc.arg(anchor_at)::timestamptz, sqlc.arg(cadence_hours)::integer, sqlc.arg(cadence_months)::integer,
        sqlc.arg(price_id)::uuid, sqlc.arg(amount)::bigint, sqlc.arg(currency)::text, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, subscription_id, source) DO NOTHING;

-- name: GetProviderTerms :one
SELECT * FROM billing.provider_terms
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid AND source = sqlc.arg(source)::text
FOR UPDATE;

-- name: ListProviderTerms :many
-- The subscription's versions in the order they govern, locked.
SELECT * FROM billing.provider_terms
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
ORDER BY from_due_at, version FOR UPDATE;

-- name: ListAcceptedProviderTerms :many
-- ListProviderTerms without its row locks: a read of when the provider bills
-- next.
SELECT * FROM billing.provider_terms
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
ORDER BY from_due_at, version;

-- name: GetSubscriptionLastLine :one
-- The subscription's latest invoice line of the product: what its renewals
-- name and grant.
SELECT l.* FROM billing.invoice_lines l
JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.subscription_id = sqlc.arg(subscription_id)::uuid
  AND l.product_id = sqlc.arg(product_id)::uuid AND l.source IS NULL
ORDER BY o.created_at DESC, l.position DESC LIMIT 1;

-- name: ListPriceMismatchSubjects :many
-- The subjects of the merchant's open price-mismatch findings.
SELECT cause_key::text FROM billing.operator_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text AND resolved_at IS NULL
ORDER BY cause_key;

-- name: ListCurrentProviderTerms :many
-- The named subscriptions' terms at at: at most two index probes each.
SELECT s.id AS subscription_id, t.amount, t.currency, t.cadence_months, t.cadence_hours
FROM billing.subscriptions s
CROSS JOIN LATERAL (
    (SELECT pt.amount, pt.currency, pt.price_id, pt.cadence_months, pt.cadence_hours, 0 AS pick
     FROM billing.provider_terms pt
     WHERE pt.merchant_id = s.merchant_id AND pt.subscription_id = s.id AND pt.from_due_at <= sqlc.arg(at)::timestamptz
     ORDER BY pt.from_due_at DESC, pt.version DESC LIMIT 1)
    UNION ALL
    (SELECT pt.amount, pt.currency, pt.price_id, pt.cadence_months, pt.cadence_hours, 1 AS pick
     FROM billing.provider_terms pt
     WHERE pt.merchant_id = s.merchant_id AND pt.subscription_id = s.id
     ORDER BY pt.from_due_at, pt.version LIMIT 1)
    ORDER BY pick LIMIT 1
) t
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = ANY(sqlc.arg(subscription_ids)::uuid[]) AND t.price_id = s.price_id;

-- name: ListProviderTermVersions :many
-- Every version of the named subscriptions' terms in the order they govern.
SELECT subscription_id, from_due_at AS first_due_at, amount, currency, price_id, cadence_months, cadence_hours
FROM billing.provider_terms
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
ORDER BY subscription_id, from_due_at, version;

-- name: ListPriceTermsSubscriptions :many
-- A price's live subscriptions with their terms at at.
SELECT s.id, s.psp_id, s.quantity, t.amount, t.currency, t.cadence_months, t.cadence_hours
FROM billing.subscriptions s
CROSS JOIN LATERAL (
    (SELECT pt.amount, pt.currency, pt.price_id, pt.cadence_months, pt.cadence_hours, 0 AS pick
     FROM billing.provider_terms pt
     WHERE pt.merchant_id = s.merchant_id AND pt.subscription_id = s.id AND pt.from_due_at <= sqlc.arg(at)::timestamptz
     ORDER BY pt.from_due_at DESC, pt.version DESC LIMIT 1)
    UNION ALL
    (SELECT pt.amount, pt.currency, pt.price_id, pt.cadence_months, pt.cadence_hours, 1 AS pick
     FROM billing.provider_terms pt
     WHERE pt.merchant_id = s.merchant_id AND pt.subscription_id = s.id
     ORDER BY pt.from_due_at, pt.version LIMIT 1)
    ORDER BY pick LIMIT 1
) t
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.price_id = sqlc.arg(price_id)::uuid AND s.deleted_at IS NULL
  AND s.status <> 'canceled' AND t.price_id = s.price_id
ORDER BY s.id;
