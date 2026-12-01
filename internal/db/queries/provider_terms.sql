-- name: ListPriceMismatchSubjects :many
-- The subjects of the merchant's open price-mismatch findings.
SELECT cause_key::text FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text AND resolved_at IS NULL
ORDER BY cause_key;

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

-- name: ListPriceTermsSubscriptions :many
-- A price's live subscriptions whose provider states their terms.
SELECT * FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND price_id = sqlc.arg(price_id)::uuid AND deleted_at IS NULL
  AND status <> 'canceled' AND provider_amount IS NOT NULL
ORDER BY id;
