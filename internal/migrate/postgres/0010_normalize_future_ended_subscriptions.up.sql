-- Normalize canceled subscriptions with paid time still remaining (ended_at > now())
-- to OpenRails' canonical active + cancel_at_period_end = true state so they stay
-- active with scheduled period-end cancellation until current_period_ends_at arrives.
-- Chargebacks revoke immediately and are never normalized to active.
UPDATE billing.subscriptions s
SET status = 'active',
    sub_status = NULL,
    cancel_at_period_end = true,
    current_period_ends_at = GREATEST(s.ended_at, COALESCE(s.current_period_ends_at, s.ended_at)),
    current_period_starts_at = CASE
        WHEN s.current_period_starts_at IS NOT NULL
         AND s.current_period_starts_at < GREATEST(s.ended_at, COALESCE(s.current_period_ends_at, s.ended_at))
        THEN s.current_period_starts_at
        ELSE NULL
    END,
    canceled_at = COALESCE(
        s.canceled_at,
        LEAST(s.created_at, GREATEST(s.ended_at, COALESCE(s.current_period_ends_at, s.ended_at)))
    ),
    cancel_type = COALESCE(s.cancel_type, 'unknown'),
    ended_at = NULL,
    row_version = s.row_version + 1,
    updated_at = now()
WHERE s.status = 'ended'
  AND s.ended_at > now()
  AND s.deleted_at IS NULL
  AND s.cancel_type IS DISTINCT FROM 'chargeback'
  AND (
      s.collection_policy <> 'engine'
      OR (
          NOT EXISTS (
              SELECT 1
              FROM billing.subscriptions other
              WHERE other.merchant_id = s.merchant_id
                AND other.customer_id = s.customer_id
                AND other.product_id = s.product_id
                AND other.id <> s.id
                AND other.collection_policy = 'engine'
                AND other.deleted_at IS NULL
                AND (other.status IN ('active', 'past_due') OR other.deletion_scheduled_at IS NOT NULL)
          )
          AND (
              s.tier_group IS NULL
              OR NOT EXISTS (
                  SELECT 1
                  FROM billing.subscriptions other
                  WHERE other.merchant_id = s.merchant_id
                    AND other.customer_id = s.customer_id
                    AND other.tier_group = s.tier_group
                    AND other.id <> s.id
                    AND other.collection_policy = 'engine'
                    AND other.deleted_at IS NULL
                    AND (other.status IN ('active', 'past_due') OR other.deletion_scheduled_at IS NOT NULL)
              )
          )
      )
  );
