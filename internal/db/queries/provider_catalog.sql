-- name: ListPSPBoundRefs :many
-- The NMI plans and Stripe prices live provider prices of a PSP bind, each
-- with the price binding it.
SELECT COALESCE(b.plan_id, b.price_ref)::text AS ref, price.public_id
FROM billing.price_psp_bindings b
JOIN billing.prices price ON price.merchant_id = b.merchant_id AND price.id = b.price_id
WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.psp_id = sqlc.arg(psp_id)::uuid AND price.provider_owned AND price.deleted_at IS NULL
  AND b.plan_pda IS NULL AND (b.plan_id IS NOT NULL OR b.price_ref IS NOT NULL)
ORDER BY 1;

-- name: ListPSPBoundPricesOfProduct :many
-- The Stripe prices bound on a PSP under one Stripe product.
SELECT b.price_ref::text AS ref FROM billing.price_psp_bindings b
WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.psp_id = sqlc.arg(psp_id)::uuid AND b.price_ref IS NOT NULL
  AND b.configuration->>'product_id' = sqlc.arg(product)::text
ORDER BY 1;

-- name: FlagBoundProviderRef :execrows
-- What a read that began at seen_at saw of a bound plan or price: retired
-- keeps the instant it was first seen so, sold again clears it. An older
-- read never overwrites a newer one.
UPDATE billing.price_psp_bindings
SET provider_retired_at = CASE WHEN sqlc.arg(retired)::boolean THEN COALESCE(provider_retired_at, sqlc.arg(seen_at)::timestamptz) END,
    provider_seen_at = sqlc.arg(seen_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND plan_pda IS NULL
  AND (plan_id = sqlc.arg(ref)::text OR price_ref = sqlc.arg(ref)::text)
  AND (provider_seen_at IS NULL OR provider_seen_at <= sqlc.arg(seen_at)::timestamptz);

-- name: ListPSPUnmappedPriceFindings :many
-- A PSP's open unmapped-price findings, each with the provider subscriptions
-- its records hold.
SELECT f.cause_key, f.id, (count(r.subject_key) FILTER (WHERE r.cleared_at IS NULL AND r.subject_key LIKE 'subscription:%'))::int AS waiting
FROM billing.operator_findings f
LEFT JOIN billing.operator_finding_records r ON r.merchant_id = f.merchant_id AND r.finding_id = f.id
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.finding_type = 'catalog.price.unmapped' AND f.psp_id = sqlc.arg(psp_id)::uuid
  AND f.resolved_at IS NULL
GROUP BY f.id, f.cause_key;

-- name: ListPSPImportPlans :many
-- The plans an import's staged subscriptions name, after a plan, each with
-- how many name it, the terms the newest of them states and the live
-- provider price mapping it ('' for none).
SELECT plans.plan, plans.subscriptions, plans.terms, COALESCE(mapped.public_id, '')::text AS price
FROM (
    SELECT (r.data->>'plan')::text AS plan, count(*)::int AS subscriptions,
        ((array_agg(r.data->'plan_terms' ORDER BY r.updated_at DESC, r.id DESC) FILTER (WHERE r.data ? 'plan_terms'))[1])::jsonb AS terms
    FROM billing.import_records r
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.import_id = sqlc.arg(import_id)::uuid AND r.kind = 'subscription'
      AND COALESCE(r.data->>'plan', '') <> '' AND r.data->>'plan' > sqlc.arg(after)::text
    GROUP BY 1
) plans
LEFT JOIN billing.price_psp_bindings b ON b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.psp_id = sqlc.arg(psp_id)::uuid AND b.plan_pda IS NULL
    AND (b.plan_id = plans.plan OR b.price_ref = plans.plan)
LEFT JOIN billing.prices mapped ON mapped.merchant_id = b.merchant_id AND mapped.id = b.price_id AND mapped.provider_owned AND mapped.deleted_at IS NULL
WHERE sqlc.narg(mapped)::boolean IS NULL OR (mapped.public_id IS NOT NULL) = sqlc.narg(mapped)::boolean
ORDER BY plans.plan
LIMIT sqlc.arg(row_limit)::int;

-- name: GetStatedPlanTerms :one
-- The terms the newest subscription read from a PSP states for a plan: a
-- staged import record's, else an open record of the plan's unmapped cause
-- (cause_key).
SELECT stated.terms FROM (
    SELECT (r.data->'plan_terms')::jsonb AS terms, r.updated_at AS seen_at, 0 AS pick
    FROM billing.import_records r
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.psp_id = sqlc.arg(psp_id)::uuid AND r.kind = 'subscription'
      AND r.data->>'plan' = sqlc.arg(plan)::text AND r.data ? 'plan_terms'
    UNION ALL
    SELECT (o.evidence->'terms')::jsonb, o.last_seen_at, 1
    FROM billing.operator_findings f
    JOIN billing.operator_finding_records o ON o.merchant_id = f.merchant_id AND o.finding_id = f.id
    WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.finding_type = 'catalog.price.unmapped' AND f.psp_id = sqlc.arg(psp_id)::uuid
      AND f.cause_key = sqlc.arg(cause_key)::text AND f.resolved_at IS NULL AND o.cleared_at IS NULL AND o.evidence ? 'terms'
) stated
ORDER BY stated.pick, stated.seen_at DESC
LIMIT 1;

-- name: GetPSPLastPulledAt :one
-- When the PSP's newest roster read began; the epoch when none has.
SELECT COALESCE(max(as_of), 'epoch'::timestamptz)::timestamptz AS pulled_at FROM billing.imports
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND kind = 'roster';
