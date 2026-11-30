-- A source's claim that a subscription ended while its provider schedule may
-- still bill. A later claim of the same subscription replaces it.
-- name: RecordEndClaim :exec
INSERT INTO billing.subscription_end_claims (merchant_id, subscription_id, psp_id, kind, ended_at, claimed_at, due_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(kind)::text,
        sqlc.arg(ended_at)::timestamptz, sqlc.arg(claimed_at)::timestamptz, sqlc.arg(due_at)::timestamptz)
ON CONFLICT (merchant_id, subscription_id) DO UPDATE SET
    psp_id = EXCLUDED.psp_id, kind = EXCLUDED.kind, ended_at = EXCLUDED.ended_at,
    claimed_at = EXCLUDED.claimed_at, due_at = EXCLUDED.due_at, read_at = NULL, updated_at = now();

-- name: RecordEndClaims :exec
-- RecordEndClaim for many subscriptions, claimed and due at once.
INSERT INTO billing.subscription_end_claims (merchant_id, subscription_id, psp_id, kind, ended_at, claimed_at, due_at)
SELECT sqlc.arg(merchant_id)::uuid, c.subscription_id, c.psp_id, c.kind, c.ended_at, sqlc.arg(claimed_at)::timestamptz, sqlc.arg(due_at)::timestamptz
FROM unnest(sqlc.arg(subscription_ids)::uuid[], sqlc.arg(psp_ids)::uuid[], sqlc.arg(kinds)::text[], sqlc.arg(ended_ats)::timestamptz[])
    AS c(subscription_id, psp_id, kind, ended_at)
ON CONFLICT (merchant_id, subscription_id) DO UPDATE SET
    psp_id = EXCLUDED.psp_id, kind = EXCLUDED.kind, ended_at = EXCLUDED.ended_at,
    claimed_at = EXCLUDED.claimed_at, due_at = EXCLUDED.due_at, read_at = NULL, updated_at = now();

-- The PSP's claims due by now, a page after the (due, subscription) cursor.
-- name: ListDueEndClaims :many
SELECT c.subscription_id, c.kind, c.ended_at, c.claimed_at, c.due_at
FROM billing.subscription_end_claims c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.psp_id = sqlc.arg(psp_id)::uuid
  AND c.due_at <= sqlc.arg(now)::timestamptz
  AND (c.due_at, c.subscription_id) > (sqlc.arg(after_due_at)::timestamptz, sqlc.arg(after_id)::uuid)
ORDER BY c.due_at, c.subscription_id
LIMIT sqlc.arg(row_limit)::int;

-- name: DeferEndClaim :exec
UPDATE billing.subscription_end_claims
SET due_at = sqlc.arg(due_at)::timestamptz, read_at = sqlc.arg(read_at)::timestamptz, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid;

-- name: SettleEndClaim :execrows
DELETE FROM billing.subscription_end_claims
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid;

-- name: CountEndClaims :one
SELECT count(*)::bigint FROM billing.subscription_end_claims
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid;

-- CROSS-MERCHANT: the PSPs with a claim due by now, a page after the cursor.
-- name: ListPSPsWithDueEndClaims :many
SELECT DISTINCT c.merchant_id, c.psp_id FROM billing.subscription_end_claims c
WHERE c.due_at <= sqlc.arg(now)::timestamptz
  AND (c.merchant_id, c.psp_id) > (sqlc.arg(after_merchant_id)::uuid, sqlc.arg(after_psp_id)::uuid)
ORDER BY c.merchant_id, c.psp_id
LIMIT sqlc.arg(row_limit)::int;

-- An operator canceled the stop a canceled subscription waited for: its end
-- is a claim, due now by the database's clock, as the cancel's history entry.
-- name: ClaimEndOfCanceledStop :execrows
INSERT INTO billing.subscription_end_claims (merchant_id, subscription_id, psp_id, kind, ended_at, claimed_at, due_at)
SELECT s.merchant_id, s.id, s.psp_id,
       CASE s.cancel_type WHEN 'user' THEN 'user_canceled' WHEN 'merchant' THEN 'user_canceled' WHEN 'chargeback' THEN 'chargeback'
                          WHEN 'provider' THEN 'provider_terminated' ELSE 'dunning_exhausted' END,
       COALESCE(s.ended_at, s.canceled_at, now()), now(), now()
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(subscription_id)::uuid
  AND s.status = 'canceled' AND s.deletion_scheduled_at IS NOT NULL AND s.deleted_at IS NULL AND s.rail = 'nmi'
ON CONFLICT (merchant_id, subscription_id) DO NOTHING;
