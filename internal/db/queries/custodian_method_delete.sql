-- Admission joins capture/import/remap and user deletion on one vendor handle.
-- name: LockCustodianMethodHandle :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(lock_key)::text, 0));

-- name: CountCustodianMethodAliases :one
-- The cards a vault token backs, excluding any already erased.
SELECT count(*) AS total,
       count(*) FILTER (WHERE pm.customer_id <> sqlc.arg(customer_id)::uuid) AS foreign_customers
FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pm.card_vault_id = sqlc.arg(card_vault_id)::uuid
  AND pm.rail_method_ref = sqlc.arg(method_ref)::text
  AND pm.erased_at IS NULL;

-- name: CustodianMethodDeletionState :one
-- Retain the decision so a delayed save cannot restore an erased handle.
SELECT (
    COALESCE((SELECT bool_or(status NOT IN ('succeeded','failed_terminal','superseded','discarded','expired'))
              FROM billing.actions
              WHERE merchant_id=sqlc.arg(merchant_id)::uuid
                AND card_vault_id=sqlc.arg(card_vault_id)::uuid AND card_vault_id IS NOT NULL
                AND intent_type = 'method_delete'
                AND payload->'instrument'->>'rail_method_ref'=sqlc.arg(method_ref)::text), false)
    OR EXISTS(SELECT 1 FROM billing.payment_methods pm
              WHERE pm.merchant_id=sqlc.arg(merchant_id)::uuid
                AND pm.card_vault_id=sqlc.arg(card_vault_id)::uuid
                AND pm.rail_method_ref=sqlc.arg(method_ref)::text
                AND pm.erasure_operation_id IS NOT NULL)
)::boolean AS pending,
(
    COALESCE((SELECT bool_or(status='succeeded' AND payload->>'detach_only' IS DISTINCT FROM 'true')
              FROM billing.actions
              WHERE merchant_id=sqlc.arg(merchant_id)::uuid
                AND card_vault_id=sqlc.arg(card_vault_id)::uuid AND card_vault_id IS NOT NULL
                AND intent_type = 'method_delete'
                AND payload->'instrument'->>'rail_method_ref'=sqlc.arg(method_ref)::text), false)
    OR (EXISTS(SELECT 1 FROM billing.payment_methods pm
               WHERE pm.merchant_id=sqlc.arg(merchant_id)::uuid
                 AND pm.card_vault_id=sqlc.arg(card_vault_id)::uuid
                 AND pm.rail_method_ref=sqlc.arg(method_ref)::text
                 AND pm.erased_at IS NOT NULL)
        AND NOT EXISTS(SELECT 1 FROM billing.payment_methods pm
                       WHERE pm.merchant_id=sqlc.arg(merchant_id)::uuid
                         AND pm.card_vault_id=sqlc.arg(card_vault_id)::uuid
                         AND pm.rail_method_ref=sqlc.arg(method_ref)::text
                         AND pm.erased_at IS NULL))
)::boolean AS erased;

-- name: RemovePaymentMethodForDeletion :execrows
-- An admitted removal ends a live card and fences the row with its erasure
-- operation id in the same transaction; a final card keeps its status.
UPDATE billing.payment_methods
SET status = CASE WHEN status IN ('active', 'requires_action') THEN 'removed' ELSE status END,
    setup_ref = CASE WHEN status = 'requires_action' THEN NULL ELSE setup_ref END,
    capture = CASE WHEN capture IS NOT NULL THEN capture - 'secret_ciphertext' ELSE capture END,
    erasure_operation_id = sqlc.arg(operation_id)::uuid,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND erased_at IS NULL;

-- name: MarkPaymentMethodErased :execrows
-- Records confirmed vault erasure (or provider detach) and clears the fence.
UPDATE billing.payment_methods
SET erasure_operation_id = NULL,
    erased_at = COALESCE(erased_at, sqlc.arg(now)::timestamptz),
    erased_by = COALESCE(erased_by, sqlc.arg(erased_by)::text),
    erasure_reason = COALESCE(erasure_reason, sqlc.arg(erasure_reason)::text),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: ClearPaymentMethodErasureFence :execrows
-- Clears the in-flight erasure fence when a method_delete action terminates
-- without succeeding (superseded, expired, discarded, or failed_terminal).
UPDATE billing.payment_methods
SET erasure_operation_id = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND erasure_operation_id = ANY (sqlc.arg(operation_ids)::uuid[]);

-- name: LockCustodianDeletionAccount :one
SELECT * FROM billing.card_vaults
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR SHARE;

-- name: LockCustodianMethodDelete :one
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND intent_type = 'method_delete' AND card_vault_id IS NOT NULL
FOR UPDATE;

-- name: CompleteCustodianMethodDelete :execrows
UPDATE billing.actions
SET status = 'succeeded', result_evidence = sqlc.arg(evidence)::jsonb,
    lease_expires_at = NULL, executed_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz, last_failure_reason = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND intent_type = 'method_delete'
  AND status IN ('in_flight', 'unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int;

-- name: LockNativeMethodDelete :one
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND intent_type = 'method_delete' AND psp_id IS NOT NULL
FOR UPDATE;

-- name: NativeVaultDeletionState :one
SELECT (
    COALESCE((SELECT bool_or(status NOT IN ('succeeded','failed_terminal','superseded','discarded','expired'))
              FROM billing.actions
              WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND psp_id=sqlc.arg(psp_id)::uuid AND psp_id IS NOT NULL
                AND intent_type='method_delete' AND payload->>'rail_customer_ref'=sqlc.arg(customer_ref)::text), false)
    OR EXISTS(SELECT 1 FROM billing.payment_methods pm
              WHERE pm.merchant_id=sqlc.arg(merchant_id)::uuid AND pm.psp_id=sqlc.arg(psp_id)::uuid
                AND pm.rail_customer_ref=sqlc.arg(customer_ref)::text
                AND pm.erasure_operation_id IS NOT NULL)
)::boolean AS pending,
(
    COALESCE((SELECT bool_or(status='succeeded' AND
               (payload->>'billing_entry_only' IS DISTINCT FROM 'true' OR payload->>'rail_method_ref'=sqlc.arg(method_ref)::text))
              FROM billing.actions
              WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND psp_id=sqlc.arg(psp_id)::uuid AND psp_id IS NOT NULL
                AND intent_type='method_delete' AND payload->>'rail_customer_ref'=sqlc.arg(customer_ref)::text), false)
    OR (EXISTS(SELECT 1 FROM billing.payment_methods pm
               WHERE pm.merchant_id=sqlc.arg(merchant_id)::uuid AND pm.psp_id=sqlc.arg(psp_id)::uuid
                 AND pm.rail_customer_ref=sqlc.arg(customer_ref)::text
                 AND (pm.rail_method_ref = NULLIF(sqlc.arg(method_ref)::text, '') OR (pm.rail_method_ref IS NULL AND sqlc.arg(method_ref)::text = ''))
                 AND pm.erased_at IS NOT NULL))
)::boolean AS erased;

-- A PSP account owns the vault namespace; a differently cased imported rail
-- label cannot make another local billing entry disappear from the decision.
-- name: CountNativeVaultAliases :one
SELECT count(*) FROM billing.payment_methods pm
WHERE pm.merchant_id=sqlc.arg(merchant_id)::uuid AND pm.psp_id=sqlc.arg(psp_id)::uuid
  AND pm.rail_customer_ref=sqlc.arg(customer_ref)::text
  AND pm.erased_at IS NULL
  AND pm.id<>sqlc.arg(exclude_id)::uuid;

-- name: LiveNMICardEdit :one
SELECT id FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND intent_type = 'nmi_card_edit' AND payload->>'vault' = sqlc.arg(vault)::text
  AND (sqlc.arg(method_ref)::text = '' OR payload->>'billing_id' = sqlc.arg(method_ref)::text)
  AND status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify')
LIMIT 1;
