-- Backfill missing card_brand/card_last4 on historical billing.payments rows,
-- repair NMI subscriptions whose started_at was overwritten with a future or
-- post-end recurring start_date, clear future NMI provider_schedules.started_at,
-- and backfill current_period_starts_at on resumed_backlog past_due rows.

-- 1a. Backfill payment card details from matching payment_attempts.
WITH attempt_cards AS (
    SELECT DISTINCT ON (p.id)
           p.id AS payment_id,
           NULLIF(lower(btrim(a.card_brand)), '') AS card_brand,
           CASE WHEN a.card_last4 ~ '^[0-9]{4}$' THEN a.card_last4 END AS card_last4
    FROM billing.payments p
    JOIN billing.payment_attempts a
      ON a.merchant_id = p.merchant_id
     AND (
         a.payment_id = p.id
         OR (
             a.psp_id = p.psp_id
             AND a.rail = p.rail
             AND a.transaction_id = p.transaction_id
             AND p.transaction_id <> ''
         )
     )
    WHERE p.deleted_at IS NULL
      AND (p.card_brand IS NULL OR p.card_last4 IS NULL)
      AND (NULLIF(lower(btrim(a.card_brand)), '') IS NOT NULL OR a.card_last4 ~ '^[0-9]{4}$')
    ORDER BY p.id, (a.payment_id = p.id) DESC, a.attempted_at DESC, a.id DESC
)
UPDATE billing.payments p
SET card_brand = COALESCE(p.card_brand, ac.card_brand),
    card_last4 = COALESCE(p.card_last4, ac.card_last4)
FROM attempt_cards ac
WHERE p.id = ac.payment_id
  AND (
      (p.card_brand IS NULL AND ac.card_brand IS NOT NULL)
      OR (p.card_last4 IS NULL AND ac.card_last4 IS NOT NULL)
  );

-- 1b. Backfill remaining payment card details from linked payment_methods.
UPDATE billing.payments p
SET card_brand = COALESCE(p.card_brand, NULLIF(lower(btrim(pm.card_brand)), '')),
    card_last4 = COALESCE(p.card_last4, CASE WHEN pm.card_last4 ~ '^[0-9]{4}$' THEN pm.card_last4 END)
FROM billing.payment_methods pm
WHERE p.deleted_at IS NULL
  AND p.payment_method_id = pm.id
  AND pm.merchant_id = p.merchant_id
  AND (
      (p.card_brand IS NULL AND NULLIF(lower(btrim(pm.card_brand)), '') IS NOT NULL)
      OR (p.card_last4 IS NULL AND pm.card_last4 ~ '^[0-9]{4}$')
  );

-- 1c. Backfill remaining card payments when the customer has a single card on that PSP.
WITH single_psp_card AS (
    SELECT merchant_id,
           customer_id,
           psp_id,
           min(NULLIF(lower(btrim(card_brand)), '')) AS card_brand,
           min(CASE WHEN card_last4 ~ '^[0-9]{4}$' THEN card_last4 END) AS card_last4
    FROM billing.payment_methods
    WHERE status = 'active'
      AND psp_id IS NOT NULL
      AND NULLIF(lower(btrim(card_brand)), '') IS NOT NULL
    GROUP BY merchant_id, customer_id, psp_id
    HAVING count(*) = 1
)
UPDATE billing.payments p
SET card_brand = COALESCE(p.card_brand, sc.card_brand),
    card_last4 = COALESCE(p.card_last4, sc.card_last4)
FROM single_psp_card sc
WHERE p.deleted_at IS NULL
  AND p.rail IN ('nmi', 'stripe', 'ccbill')
  AND p.merchant_id = sc.merchant_id
  AND p.customer_id = sc.customer_id
  AND p.psp_id = sc.psp_id
  AND (
      (p.card_brand IS NULL AND sc.card_brand IS NOT NULL)
      OR (p.card_last4 IS NULL AND sc.card_last4 IS NOT NULL)
  );

-- 1d. Propagate card details from original charges onto linked reversals.
UPDATE billing.payments r
SET card_brand = COALESCE(r.card_brand, orig.card_brand),
    card_last4 = COALESCE(r.card_last4, orig.card_last4)
FROM billing.payments orig
WHERE r.deleted_at IS NULL
  AND r.refunded_payment_id = orig.id
  AND r.merchant_id = orig.merchant_id
  AND (
      (r.card_brand IS NULL AND orig.card_brand IS NOT NULL)
      OR (r.card_last4 IS NULL AND orig.card_last4 IS NOT NULL)
  );

-- 2. Clear future NMI provider_schedules.started_at (delayed-start first charge date).
UPDATE billing.provider_schedules
SET started_at = NULL
WHERE rail = 'nmi'
  AND started_at IS NOT NULL
  AND started_at > observed_at;

-- 3. Repair subscriptions whose started_at was overwritten with a future or post-end date.
WITH recovered_starts AS (
    SELECT s.id,
           LEAST(
               pa.first_access,
               pay.first_pay,
               s.ended_at,
               s.created_at
           ) AS recovered_start
    FROM billing.subscriptions s
    LEFT JOIN LATERAL (
        SELECT min(pa.starts_at) AS first_access
        FROM billing.product_access pa
        WHERE pa.merchant_id = s.merchant_id
          AND pa.source_id = s.id::text
          AND pa.starts_at <= COALESCE(s.ended_at, now())
    ) pa ON true
    LEFT JOIN LATERAL (
        SELECT min(p.occurred_at) AS first_pay
        FROM billing.payments p
        WHERE p.merchant_id = s.merchant_id
          AND p.subscription_id = s.id
          AND p.deleted_at IS NULL
          AND p.amount > 0
          AND p.occurred_at <= COALESCE(s.ended_at, now())
    ) pay ON true
    WHERE s.deleted_at IS NULL
      AND s.started_at IS NOT NULL
      AND (
          s.started_at > now()
          OR (s.ended_at IS NOT NULL AND s.ended_at < s.started_at)
      )
)
UPDATE billing.subscriptions s
SET started_at = rs.recovered_start
FROM recovered_starts rs
WHERE s.id = rs.id
  AND rs.recovered_start IS NOT NULL
  AND rs.recovered_start IS DISTINCT FROM s.started_at;

-- 4. Backfill current_period_starts_at on resumed_backlog past_due subscriptions from latest payment.
WITH latest_paid AS (
    SELECT s.id,
           max(p.occurred_at) AS last_paid
    FROM billing.subscriptions s
    JOIN billing.payments p
      ON p.merchant_id = s.merchant_id
     AND p.subscription_id = s.id
     AND p.deleted_at IS NULL
     AND p.amount > 0
     AND p.reversal_kind IS NULL
     AND p.refunded_payment_id IS NULL
     AND p.occurred_at < s.current_period_ends_at
    WHERE s.deleted_at IS NULL
      AND s.status = 'past_due'
      AND s.current_period_starts_at IS NULL
      AND s.current_period_ends_at IS NOT NULL
    GROUP BY s.id
)
UPDATE billing.subscriptions s
SET current_period_starts_at = lp.last_paid
FROM latest_paid lp
WHERE s.id = lp.id
  AND lp.last_paid IS NOT NULL;
