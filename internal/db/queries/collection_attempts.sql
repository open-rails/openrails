-- billing.collection_attempts.

-- name: GetCollectionAttemptByID :one
SELECT * FROM billing.collection_attempts WHERE collection_attempts.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1
  AND deleted_at IS NULL;

-- name: BindSolanaCollectionAttempt :execrows
UPDATE billing.collection_attempts SET
    reference = sqlc.arg(reference),
    rail_state = COALESCE(rail_state, '{}'::jsonb) || sqlc.arg(rail_state)::jsonb,
    updated_at = sqlc.arg(updated_at)
WHERE collection_attempts.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1
  AND rail = 'solana'
  AND status = 'requires_action'
  AND (reference IS NULL OR reference = sqlc.arg(reference))
  AND (COALESCE(rail_state ->> 'payer', '') = '' OR rail_state ->> 'payer' = sqlc.arg(payer)::text)
  AND deleted_at IS NULL;

-- name: SaveSolanaSubscriptionPDA :execrows
-- Only the wallet bound to the live reference can prepare its subscription.
UPDATE billing.collection_attempts
SET rail_state = jsonb_set(rail_state, '{subscription_pda}', to_jsonb(sqlc.arg(subscription_pda)::text)),
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND rail = 'solana' AND status = 'requires_action' AND deleted_at IS NULL
  AND reference = sqlc.arg(reference)::text
  AND rail_state ->> 'subscriber_wallet' = sqlc.arg(wallet)::text
  AND (rail_state ->> 'subscription_pda' IS NULL OR rail_state ->> 'subscription_pda' = sqlc.arg(subscription_pda)::text);

-- Binds a verified landed Solana transaction to the one purchase it settles.
-- Zero rows: the purchase is already settled by another transaction. A unique
-- violation (collection_attempts_transaction_id_key): the transaction already
-- settles another purchase.
-- name: ClaimSolanaInvoiceSignature :execrows
UPDATE billing.collection_attempts SET transaction_id = sqlc.arg(signature)::text
WHERE collection_attempts.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND rail = 'solana'
  AND deleted_at IS NULL
  AND (transaction_id IS NULL OR transaction_id = sqlc.arg(signature)::text);

-- name: ExpireCollectionAttempts :execrows
-- The invoice expiry's: attempts still waiting on their customer past their
-- expiry, a bounded batch.
UPDATE billing.collection_attempts
SET status = 'expired', updated_at = sqlc.arg(now)
WHERE deleted_at IS NULL
  AND ctid IN (
    SELECT cs.ctid FROM billing.collection_attempts cs
    WHERE cs.merchant_id = sqlc.arg(merchant_id)::uuid
      AND cs.expires_at IS NOT NULL AND cs.expires_at < sqlc.arg(now)::timestamptz
      AND cs.status IN ('created', 'requires_action') AND cs.checkout_session_id IS NULL
      AND cs.deleted_at IS NULL
    LIMIT sqlc.arg(row_limit)::int
);

-- name: GetCardCaptureAccountsForShare :one
-- Recheck the PSP and custodian identities after vendor metadata readback,
-- inside only the short local attachment transaction.
SELECT sqlc.embed(p),sqlc.embed(c) FROM billing.psps p
JOIN billing.custodians c ON c.merchant_id=p.merchant_id AND c.id=sqlc.arg(custodian_id)::uuid
WHERE p.merchant_id=sqlc.arg(merchant_id)::uuid AND p.id=sqlc.arg(psp_id)::uuid
FOR SHARE OF p,c;

-- name: CountInvoiceFailedAttemptsByPSP :many
-- An invoice's failed attempts, by the PSP each went through.
SELECT psp_id, count(*)::int AS failed FROM billing.collection_attempts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid
  AND status = 'failed' AND deleted_at IS NULL
GROUP BY psp_id;
