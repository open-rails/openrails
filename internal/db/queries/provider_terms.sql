-- name: ListPriceMismatchSubjects :many
-- The subjects of the merchant's open price-mismatch findings.
SELECT cause_key::text FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text AND resolved_at IS NULL
ORDER BY cause_key;

-- name: ListSubscriptionTermsAgainstPrice :many
-- The named subscriptions' stated provider terms beside their mapped price.
SELECT s.id, s.psp_id, p.id AS price_id, s.provider_amount, s.provider_currency,
       COALESCE(billing.cadence(s.provider_interval_months, s.provider_interval_hours), '')::text AS provider_cycle,
       p.public_id AS price, p.amount AS price_amount, p.currency AS price_currency,
       COALESCE(billing.price_cadence(p), '')::text AS price_cycle, billing.terms_differ(s, p)::boolean AS differs
FROM billing.subscriptions s
JOIN billing.prices p ON p.merchant_id = s.merchant_id AND p.id = s.price_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = ANY(sqlc.arg(ids)::uuid[]) AND s.deleted_at IS NULL
ORDER BY s.id;

-- name: PriceTermsMismatch :one
-- The live subscriptions of a price its provider bills at the given terms,
-- which differ from it: how many, the first of them and their PSPs.
SELECT count(*)::bigint AS subscriptions,
       COALESCE((array_agg(s.id ORDER BY s.id))[1:20], '{}')::uuid[] AS examples,
       COALESCE(array_agg(DISTINCT s.psp_id), '{}')::uuid[] AS psp_ids
FROM billing.subscriptions s
JOIN billing.prices p ON p.merchant_id = s.merchant_id AND p.id = s.price_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.price_id = sqlc.arg(price_id)::uuid AND s.deleted_at IS NULL AND s.status <> 'canceled'
  AND s.provider_amount = sqlc.arg(amount)::bigint AND s.provider_currency = sqlc.arg(currency)::text
  AND billing.cadence(s.provider_interval_months, s.provider_interval_hours) = sqlc.arg(cycle)::text
  AND billing.terms_differ(s, p);

-- name: RefreshSubscriptionsMRR :exec
-- The named subscriptions' MRR recomputed at at from what is now recorded of
-- them, as their own writer would.
SELECT billing.refresh_subscription_mrr(s, sqlc.arg(at)::timestamptz, 'renewed')
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = ANY(sqlc.arg(ids)::uuid[]);

-- name: SetSubscriptionProviderTerms :many
-- The terms a read of the provider states for a subscription; the same terms
-- write nothing.
UPDATE billing.subscriptions
SET provider_amount = sqlc.arg(amount)::bigint, provider_currency = sqlc.arg(currency)::text,
    provider_interval_months = sqlc.narg(interval_months)::integer, provider_interval_hours = sqlc.narg(interval_hours)::integer,
    row_version = row_version + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND deleted_at IS NULL
  AND ROW(provider_amount, provider_currency, provider_interval_months, provider_interval_hours)
      IS DISTINCT FROM ROW(sqlc.arg(amount)::bigint, sqlc.arg(currency)::text, sqlc.narg(interval_months)::integer, sqlc.narg(interval_hours)::integer)
RETURNING *;
