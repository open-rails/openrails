-- Repair ended subscriptions missing ended_at and perpetual (ends_at IS NULL)
-- subscription product_access windows, then enforce invariants with CHECK
-- constraints so invalid state cannot be written again.

-- 1. Backfill ended_at on existing ended subscriptions where ended_at is NULL
-- (e.g. legacy imported CCBill rows), keeping ended_at >= canceled_at to
-- satisfy subscriptions_ended_not_before_canceled_check.
UPDATE billing.subscriptions s
SET ended_at = GREATEST(
        COALESCE(s.current_period_ends_at, s.canceled_at, s.updated_at, s.created_at),
        COALESCE(s.canceled_at, s.current_period_ends_at, s.updated_at, s.created_at)
    ),
    row_version = s.row_version + 1,
    updated_at = now()
WHERE s.status = 'ended'
  AND s.ended_at IS NULL;

-- 2. Repair perpetual (ends_at IS NULL) subscription product_access rows by
-- backfilling a finite ends_at from their linked invoice period/service end or
-- cadence, or their subscription's period/end/cadence. Rows belonging to ended
-- subscriptions are bounded to ended_at (or soft-deleted when starting at or
-- after ended_at). All rows (including already-revoked/deleted ones) are
-- repaired so the CHECK constraint below holds table-wide.
WITH candidates AS (
    SELECT pa.merchant_id,
           pa.id,
           pa.starts_at,
           pa.revoked_at,
           pa.deleted_at,
           s.status AS sub_status,
           s.ended_at AS sub_ended_at,
           s.cancel_type AS sub_cancel_type,
           COALESCE(
               inv.inv_end,
               CASE WHEN s.access_duration_hours_snapshot > 0
                    THEN pa.starts_at + make_interval(hours => s.access_duration_hours_snapshot) END,
               CASE WHEN pr.billing_interval_months > 0
                    THEN pa.starts_at + make_interval(months => pr.billing_interval_months) END,
               CASE WHEN pr.billing_interval_hours > 0
                    THEN pa.starts_at + make_interval(hours => pr.billing_interval_hours) END,
               CASE WHEN s.current_period_ends_at > pa.starts_at
                    THEN s.current_period_ends_at END,
               CASE WHEN s.ended_at > pa.starts_at
                    THEN s.ended_at END,
               CASE WHEN pa.revoked_at > pa.starts_at
                    THEN pa.revoked_at END,
               CASE WHEN pa.deleted_at > pa.starts_at
                    THEN pa.deleted_at END,
               pa.starts_at + interval '1 second'
           ) AS resolved_end
    FROM billing.product_access pa
    LEFT JOIN billing.subscriptions s
      ON s.merchant_id = pa.merchant_id
     AND s.id::text = pa.source_id
    LEFT JOIN billing.prices pr
      ON pr.merchant_id = s.merchant_id
     AND pr.id = s.price_id
    LEFT JOIN LATERAL (
        SELECT COALESCE(
                   CASE WHEN o.period_ends_at > pa.starts_at THEN o.period_ends_at END,
                   CASE WHEN l.service_ends_at > pa.starts_at THEN l.service_ends_at END,
                   CASE WHEN l.access_duration_hours > 0
                        THEN pa.starts_at + make_interval(hours => l.access_duration_hours) END,
                   CASE WHEN l.billing_interval_months > 0
                        THEN pa.starts_at + make_interval(months => l.billing_interval_months) END,
                   CASE WHEN l.billing_interval_hours > 0
                        THEN pa.starts_at + make_interval(hours => l.billing_interval_hours) END
               ) AS inv_end
        FROM billing.invoices o
        JOIN billing.invoice_lines l
          ON l.merchant_id = o.merchant_id
         AND l.invoice_id = o.id
        WHERE o.merchant_id = pa.merchant_id
          AND o.customer_id = pa.customer_id
          AND (
              l.product_access_id = pa.id
              OR (pa.payment_id IS NOT NULL AND o.payment_id = pa.payment_id AND l.product_id = pa.product_id)
              OR (coalesce(o.subscription_id, l.subscription_id)::text = pa.source_id
                  AND l.product_id = pa.product_id
                  AND o.status = 'paid'
                  AND coalesce(o.period_starts_at, l.service_starts_at) = pa.starts_at)
          )
        ORDER BY (l.product_access_id = pa.id) DESC,
                 (pa.payment_id IS NOT NULL AND o.payment_id = pa.payment_id) DESC,
                 o.id DESC,
                 l."position" ASC
        LIMIT 1
    ) inv ON true
    WHERE pa.source_type = 'subscription'
      AND pa.ends_at IS NULL
)
UPDATE billing.product_access pa
SET ends_at = CASE
        WHEN c.sub_status = 'ended'
         AND c.sub_ended_at IS NOT NULL
         AND c.sub_cancel_type IS DISTINCT FROM 'upgrade'
         AND c.sub_ended_at > pa.starts_at
        THEN LEAST(c.resolved_end, c.sub_ended_at)
        ELSE c.resolved_end
    END,
    granted_ends_at = c.resolved_end,
    deleted_at = CASE
        WHEN pa.revoked_at IS NULL
         AND pa.deleted_at IS NULL
         AND c.sub_status = 'ended'
         AND c.sub_ended_at IS NOT NULL
         AND pa.starts_at >= c.sub_ended_at
        THEN now()
        ELSE pa.deleted_at
    END,
    updated_at = now()
FROM candidates c
WHERE pa.merchant_id = c.merchant_id
  AND pa.id = c.id;

-- 3. Enforce finite subscription access windows and non-null ended_at on
-- settled and engine-owned ended subscriptions. Unread imported provider
-- subscriptions (provider_read_at IS NULL, collection_policy <> 'engine') may
-- still land undated until their first provider read settles ended_at.
ALTER TABLE billing.product_access
    ADD CONSTRAINT product_access_subscription_finite_check
    CHECK (source_type <> 'subscription' OR ends_at IS NOT NULL);

ALTER TABLE billing.subscriptions
    ADD CONSTRAINT subscriptions_ended_requires_ended_at_check
    CHECK (status <> 'ended' OR ended_at IS NOT NULL OR (provider_read_at IS NULL AND collection_policy <> 'engine'));
