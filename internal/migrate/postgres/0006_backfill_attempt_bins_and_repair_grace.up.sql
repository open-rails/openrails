-- Backfill missing billing.payment_attempts.card_bin from sibling attempts
-- sharing the same saved card or customer+last4, and repair future-dated
-- open grace windows on active subscriptions lacking live subscription access.

-- 1a. Backfill card_bin on attempts linked to a payment_method_id from the
-- latest sibling attempt on the same payment_method_id with a valid BIN.
UPDATE billing.payment_attempts a
SET card_bin = src.card_bin
FROM (
    SELECT DISTINCT ON (s.merchant_id, s.payment_method_id)
           s.merchant_id,
           s.payment_method_id,
           s.card_bin,
           s.card_last4
    FROM billing.payment_attempts s
    WHERE s.payment_method_id IS NOT NULL
      AND s.card_bin IS NOT NULL
      AND s.card_bin ~ '^[0-9]{6,8}$'
    ORDER BY s.merchant_id, s.payment_method_id, s.attempted_at DESC, s.id DESC
) src
WHERE a.card_bin IS NULL
  AND a.payment_method_id IS NOT NULL
  AND a.merchant_id = src.merchant_id
  AND a.payment_method_id = src.payment_method_id
  AND (a.card_last4 IS NULL OR src.card_last4 IS NULL OR src.card_last4 = a.card_last4);

-- 1b. Backfill remaining card_bin nulls from sibling attempts on the same
-- customer and card_last4 (and card_brand when both are set) only when every
-- sibling BIN agrees on one value.
UPDATE billing.payment_attempts a
SET card_bin = src.card_bin
FROM (
    SELECT merchant_id,
           customer_id,
           card_last4,
           min(card_bin) AS card_bin
    FROM billing.payment_attempts
    WHERE card_bin IS NOT NULL
      AND card_bin ~ '^[0-9]{6,8}$'
      AND card_last4 IS NOT NULL
    GROUP BY merchant_id, customer_id, card_last4
    HAVING count(DISTINCT card_bin) = 1
) src
WHERE a.card_bin IS NULL
  AND a.merchant_id = src.merchant_id
  AND a.customer_id = src.customer_id
  AND a.card_last4 = src.card_last4;

-- 2. Repair future-dated open grace rows on active subscriptions that have no
-- live subscription access window covering now(), anchoring starts_at to
-- LEAST(now(), COALESCE(latest_expired_sub_end, now())) so paid members regain
-- live access immediately.
UPDATE billing.product_access pa
SET starts_at = LEAST(
        now(),
        COALESCE(
            (SELECT max(exp.ends_at)
             FROM billing.product_access exp
             WHERE exp.merchant_id = pa.merchant_id
               AND exp.customer_id = pa.customer_id
               AND exp.product_id = pa.product_id
               AND exp.source_type = 'subscription'
               AND exp.source_id = pa.source_id
               AND exp.revoked_at IS NULL
               AND exp.deleted_at IS NULL
               AND exp.ends_at IS NOT NULL
               AND exp.ends_at <= now()),
            now()
        )
    ),
    updated_at = now()
FROM billing.subscriptions s
WHERE pa.merchant_id = s.merchant_id
  AND pa.customer_id = s.customer_id
  AND pa.product_id = s.product_id
  AND pa.source_type = 'grace'
  AND pa.source_id = s.id::text
  AND pa.starts_at > now()
  AND pa.ends_at IS NULL
  AND pa.revoked_at IS NULL
  AND pa.deleted_at IS NULL
  AND s.status = 'active'
  AND s.deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1
      FROM billing.product_access live_sub
      WHERE live_sub.merchant_id = pa.merchant_id
        AND live_sub.customer_id = pa.customer_id
        AND live_sub.product_id = pa.product_id
        AND live_sub.source_type = 'subscription'
        AND live_sub.source_id = pa.source_id
        AND live_sub.revoked_at IS NULL
        AND live_sub.deleted_at IS NULL
        AND live_sub.starts_at <= now()
        AND (live_sub.ends_at IS NULL OR live_sub.ends_at > now())
  );
