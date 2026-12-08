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

-- The cancellations convergence admitted in the merchant's hour, under a
-- dedicated per-merchant row lock on billing.merchant_cancel_windows; a
-- missing row initializes atomically, and an hour begun window_seconds or more
-- ago, on the database's clock, counts none.
-- name: LockCancelWindow :one
INSERT INTO billing.merchant_cancel_windows AS w (merchant_id)
VALUES (sqlc.arg(merchant_id)::uuid)
ON CONFLICT (merchant_id) DO UPDATE
SET cancels_in_window = w.cancels_in_window
RETURNING (CASE WHEN w.cancel_window_started_at > now() - make_interval(secs => sqlc.arg(window_seconds)::float8) THEN w.cancels_in_window ELSE 0 END)::int AS admitted;

-- Records the hour's admitted cancellations; an hour begun window_seconds or
-- more ago is replaced by one beginning now, on the database's clock.
-- name: AdmitCancelWindow :execrows
INSERT INTO billing.merchant_cancel_windows AS w (merchant_id, cancel_window_started_at, cancels_in_window)
VALUES (sqlc.arg(merchant_id)::uuid, now(), sqlc.arg(admitted)::bigint)
ON CONFLICT (merchant_id) DO UPDATE
SET cancel_window_started_at = CASE
        WHEN w.cancel_window_started_at > now() - make_interval(secs => sqlc.arg(window_seconds)::float8)
        THEN w.cancel_window_started_at
        ELSE now()
    END,
    cancels_in_window = sqlc.arg(admitted)::bigint;
