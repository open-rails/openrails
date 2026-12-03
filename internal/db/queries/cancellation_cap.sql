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
-- merchant's row lock; an hour begun window_seconds or more ago, on the
-- database's clock, counts none.
-- name: LockCancelWindow :one
SELECT (CASE WHEN cancel_window_started_at > now() - make_interval(secs => sqlc.arg(window_seconds)::float8) THEN cancels_in_window ELSE 0 END)::int AS admitted
FROM billing.merchants
WHERE id = sqlc.arg(merchant_id)::uuid
FOR NO KEY UPDATE;

-- Records the hour's admitted cancellations; an hour begun window_seconds or
-- more ago is replaced by one beginning now, on the database's clock.
-- name: AdmitCancelWindow :execrows
UPDATE billing.merchants
SET cancel_window_started_at = CASE WHEN cancel_window_started_at > now() - make_interval(secs => sqlc.arg(window_seconds)::float8) THEN cancel_window_started_at ELSE now() END,
    cancels_in_window = sqlc.arg(admitted)::bigint
WHERE id = sqlc.arg(merchant_id)::uuid;
