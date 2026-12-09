-- Promote closed imported access history to its own source_type ('book_history')
-- and drop the provisional grace flag now that billing.product_access is
-- projected deterministically per customer.

ALTER TABLE billing.product_access
    DROP CONSTRAINT product_access_source_type_check,
    ADD CONSTRAINT product_access_source_type_check
        CHECK (source_type IN ('purchase', 'subscription', 'grace', 'grant', 'book_history'));

-- Convert existing closed non-provisional imported history rows in place.
-- Deduplicate by natural key first in case legacy data held duplicate starts_at.
WITH ranked AS (
    SELECT merchant_id, id,
           row_number() OVER (
               PARTITION BY merchant_id, customer_id, product_id, source_id, starts_at
               ORDER BY ends_at DESC, id DESC
           ) AS rn
    FROM billing.product_access
    WHERE source_type = 'grace'
      AND NOT provisional
      AND ends_at IS NOT NULL
      AND granted_ends_at IS NOT NULL
      AND granted_ends_at = ends_at
      AND granted_ends_at <= created_at
      AND revoked_at IS NULL
)
UPDATE billing.product_access pa
SET source_type = 'book_history'
FROM ranked r
WHERE pa.merchant_id = r.merchant_id
  AND pa.id = r.id
  AND r.rn = 1;

ALTER TABLE billing.product_access
    DROP CONSTRAINT product_access_provisional_check,
    DROP COLUMN provisional;
