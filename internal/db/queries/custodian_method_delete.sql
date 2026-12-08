-- Admission joins capture/import/remap and user deletion on one vendor handle.
-- name: LockCustodianMethodHandle :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(lock_key)::text, 0));

-- name: CountCustodianMethodAliases :one
-- The cards a vault token backs, but none whose removal erased it.
SELECT count(*) AS total,
       count(*) FILTER (WHERE pm.customer_id <> sqlc.arg(customer_id)::uuid) AS foreign_customers
FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pm.card_vault_id = sqlc.arg(card_vault_id)::uuid
  AND pm.rail_method_ref = sqlc.arg(method_ref)::text
  AND NOT EXISTS (
    SELECT 1 FROM billing.actions d
    WHERE d.merchant_id = pm.merchant_id
      AND d.idempotency_key = 'payment_method_delete:' || pm.id::text AND d.status = 'succeeded'
  );

-- name: CustodianMethodDeletionState :one
-- Retain the decision so a delayed save cannot restore an erased handle.
SELECT COALESCE(bool_or(status NOT IN ('succeeded','failed_terminal','superseded','discarded','expired')),false)::boolean AS pending,
       COALESCE(bool_or(status='succeeded' AND payload->>'detach_only' IS DISTINCT FROM 'true'),false)::boolean AS erased
FROM billing.actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid
  AND card_vault_id=sqlc.arg(card_vault_id)::uuid AND card_vault_id IS NOT NULL
  AND intent_type = 'method_delete'
  AND payload->'instrument'->>'rail_method_ref'=sqlc.arg(method_ref)::text;

-- name: RemovePaymentMethodForDeletion :execrows
-- An admitted removal ends the card in its operation's transaction: a live one
-- is removed, one already final keeps its status. Erasing it from its vault is
-- the operation's (payment_method_delete:<id>).
UPDATE billing.payment_methods
SET status = 'removed', setup_ref = NULL, capture = capture - 'secret_ciphertext', updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status IN ('active', 'requires_action');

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
SELECT COALESCE(bool_or(status NOT IN ('succeeded','failed_terminal','superseded','discarded','expired')),false)::boolean AS pending,
       COALESCE(bool_or(status='succeeded' AND
         (payload->>'billing_entry_only' IS DISTINCT FROM 'true' OR payload->>'rail_method_ref'=sqlc.arg(method_ref)::text)),false)::boolean AS erased
FROM billing.actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND psp_id=sqlc.arg(psp_id)::uuid AND psp_id IS NOT NULL
  AND intent_type='method_delete' AND payload->>'rail_customer_ref'=sqlc.arg(customer_ref)::text;

-- A PSP account owns the vault namespace; a differently cased imported rail
-- label cannot make another local billing entry disappear from the decision.
-- name: CountNativeVaultAliases :one
SELECT count(*) FROM billing.payment_methods pm
WHERE pm.merchant_id=sqlc.arg(merchant_id)::uuid AND pm.psp_id=sqlc.arg(psp_id)::uuid
  AND pm.rail_customer_ref=sqlc.arg(customer_ref)::text
  AND NOT EXISTS (
    SELECT 1 FROM billing.actions d
    WHERE d.merchant_id = pm.merchant_id
      AND d.idempotency_key = 'payment_method_delete:' || pm.id::text AND d.status = 'succeeded'
  )
  AND pm.id<>sqlc.arg(exclude_id)::uuid;
