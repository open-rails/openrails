-- Work blocked on a cause (provider_intents.blocked_by) and the truth of the
-- causes whose truth is a row (blocks.Cause).

-- name: ReleaseBlockedOperations :many
-- Clears the merchant's operations blocked by cause, each due now, and
-- returns them for their wakes. everywhere releases every merchant's: a
-- CROSS-MERCHANT release of a deployment-wide cause (the deployment's
-- breaker).
UPDATE billing.provider_intents
SET blocked_by = NULL, next_attempt_at = LEAST(next_attempt_at, sqlc.arg(now)::timestamptz), updated_at = now()
WHERE (sqlc.arg(everywhere)::boolean OR merchant_id = sqlc.arg(merchant_id)::uuid)
  AND blocked_by = sqlc.arg(cause)::text
RETURNING merchant_id, id;

-- name: NextBlockCause :one
-- CROSS-MERCHANT: the first (merchant, cause) blocking an operation after the
-- cursor: one probe of the blocked index, so a walk of the open causes costs
-- the causes, not the operations they hold.
SELECT merchant_id, blocked_by::text AS cause FROM billing.provider_intents
WHERE blocked_by IS NOT NULL
  AND (merchant_id, blocked_by) > (sqlc.arg(after_merchant_id)::uuid, sqlc.arg(after_cause)::text)
ORDER BY merchant_id, blocked_by
LIMIT 1;

-- name: CountBlockedOperations :many
-- The merchant's operations blocked by cause, by type.
SELECT intent_type, count(*)::bigint AS operations FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND blocked_by = sqlc.arg(cause)::text
GROUP BY intent_type
ORDER BY intent_type;

-- name: PSPFailingSince :one
-- Since when the PSP's reads have failed for want of an answer; NULL while
-- they succeed or fail for another reason.
SELECT failing_since FROM billing.psp_sync_state
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND failure = 'unreachable';

-- name: ProviderPriceMapped :one
-- Whether a price maps the provider's price reference on the PSP.
SELECT EXISTS (
    SELECT 1 FROM billing.price_psp_bindings
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
      AND sqlc.arg(ref)::text IN (plan_id, price_ref, flex_id, recurring_billing_option_id)
);

-- name: ProviderCustomerLinked :one
-- Whether a customer is linked to the provider's customer reference on the PSP.
SELECT EXISTS (
    SELECT 1 FROM billing.psp_customers
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
      AND remote_customer_ref = sqlc.arg(ref)::text
);

-- name: CauseFindingOpen :one
-- Whether the merchant's finding of a cause is open.
SELECT EXISTS (
    SELECT 1 FROM billing.operator_findings
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
      AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND cause_key = sqlc.arg(cause_key)::text
      AND resolved_at IS NULL
);

-- name: ListOpenTripScopes :many
-- CROSS-MERCHANT: the scopes of the open breaker trips, each with the
-- merchant it opened at (an erasure hold waits for a person). Few.
SELECT DISTINCT merchant_id, scope_key FROM billing.destructive_holds
WHERE cleared_at IS NULL AND scope <> 'erasure'
ORDER BY merchant_id, scope_key;

-- name: ListOpenCauseFindings :many
-- CROSS-MERCHANT: the open findings of causes, one per cause, a page after
-- the cursor.
SELECT id, merchant_id, finding_type, cause_key FROM billing.operator_findings
WHERE finding_type = ANY(sqlc.arg(finding_types)::text[]) AND resolved_at IS NULL
  AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- name: CauseHasWork :one
-- Whether anything still waits on the merchant's cause: an operation blocked
-- on it, or another open record of its finding (a held renewal or ending).
SELECT (EXISTS (
    SELECT 1 FROM billing.provider_intents
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND blocked_by = sqlc.arg(cause)::text
) OR EXISTS (
    SELECT 1 FROM billing.operator_finding_records
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = sqlc.arg(finding_id)::uuid
      AND cleared_at IS NULL AND subject_key <> sqlc.arg(cause)::text
))::boolean AS waiting;
