-- One PSP's live linked book: statuses that still bill or grant access, with a
-- rail handle. The cancellation cap and roster ratio breaker are measured
-- against it.
-- name: CountLiveLinkedSubscriptionsForPSP :one
SELECT count(*) FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND status IN ('active', 'past_due', 'awaiting_method', 'unverified')
  AND rail_subscription_id IS NOT NULL
  AND deleted_at IS NULL;

-- The merchant's live linked book across its PSPs: the hour's cancellation
-- cap is measured against it.
-- name: CountMerchantLiveLinkedSubscriptions :one
SELECT count(*) FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND status IN ('active', 'past_due', 'awaiting_method', 'unverified')
  AND rail_subscription_id IS NOT NULL
  AND deleted_at IS NULL;

-- The cancellations convergence admitted in the merchant's hour, under the
-- merchant's row lock; an hour begun at or before since counts none.
-- name: LockCancelWindow :one
SELECT (CASE WHEN cancel_window_started_at > sqlc.arg(since)::timestamptz THEN cancels_in_window ELSE 0 END)::int AS admitted
FROM billing.merchants
WHERE id = sqlc.arg(merchant_id)::uuid
FOR NO KEY UPDATE;

-- Records the hour's admitted cancellations; an hour begun at or before since
-- is replaced by one beginning now.
-- name: AdmitCancelWindow :execrows
UPDATE billing.merchants
SET cancel_window_started_at = CASE WHEN cancel_window_started_at > sqlc.arg(since)::timestamptz THEN cancel_window_started_at ELSE sqlc.arg(now)::timestamptz END,
    cancels_in_window = sqlc.arg(admitted)::int
WHERE id = sqlc.arg(merchant_id)::uuid;
