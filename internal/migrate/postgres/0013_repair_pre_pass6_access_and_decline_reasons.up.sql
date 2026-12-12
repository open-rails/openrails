-- Repair pre-Pass-6 subscription access windows extending past ended_at,
-- corrupted short CCBill periods, and misclassified NMI incorrect_cvc attempts.

-- 1. Clamp or revoke live subscription product_access rows that still extend
-- past their ended subscription's ended_at. When starts_at < ended_at, clamp
-- ends_at to ended_at (preserving starts_at < ends_at and ends_at <= granted_ends_at).
-- When starts_at >= ended_at, revoke the row at ended_at instead.
UPDATE billing.product_access pa
SET ends_at = CASE
        WHEN pa.starts_at < s.ended_at THEN s.ended_at
        ELSE pa.ends_at
    END,
    revoked_at = CASE
        WHEN pa.starts_at >= s.ended_at THEN s.ended_at
        ELSE pa.revoked_at
    END,
    revoke_reason = CASE
        WHEN pa.starts_at >= s.ended_at THEN COALESCE(pa.revoke_reason, 'subscription_ended')
        ELSE pa.revoke_reason
    END,
    updated_at = now()
FROM billing.subscriptions s
WHERE pa.merchant_id = s.merchant_id
  AND pa.source_type = 'subscription'
  AND pa.source_id = s.id::text
  AND pa.revoked_at IS NULL
  AND pa.deleted_at IS NULL
  AND s.status = 'ended'
  AND s.ended_at IS NOT NULL
  AND s.deleted_at IS NULL
  AND pa.ends_at > s.ended_at;

-- 2. Repair active CCBill subscriptions stuck on a corrupted sub-2-day period
-- when a paid renewal invoice already extends past current_period_ends_at.
WITH candidates AS (
    SELECT s.merchant_id,
           s.id,
           inv.period_starts_at,
           inv.period_ends_at
    FROM billing.subscriptions s
    JOIN LATERAL (
        SELECT i.period_starts_at, i.period_ends_at
        FROM billing.invoices i
        WHERE i.merchant_id = s.merchant_id
          AND i.subscription_id = s.id
          AND i.origin = 'subscription'
          AND i.subscription_bill_kind = 'renewal'
          AND i.status = 'paid'
          AND i.period_starts_at IS NOT NULL
          AND i.period_ends_at IS NOT NULL
          AND i.period_starts_at < i.period_ends_at
          AND i.period_ends_at > s.current_period_ends_at
        ORDER BY i.period_ends_at DESC, i.id DESC
        LIMIT 1
    ) inv ON true
    WHERE s.rail = 'ccbill'
      AND s.status = 'active'
      AND s.deleted_at IS NULL
      AND s.current_period_starts_at IS NOT NULL
      AND s.current_period_ends_at IS NOT NULL
      AND s.current_period_ends_at - s.current_period_starts_at < interval '2 days'
)
UPDATE billing.subscriptions s
SET current_period_starts_at = c.period_starts_at,
    current_period_ends_at = c.period_ends_at,
    row_version = s.row_version + 1,
    updated_at = now()
FROM candidates c
WHERE s.merchant_id = c.merchant_id
  AND s.id = c.id;

-- 3. Reclassify pre-Pass-6 NMI payment_attempts that were overridden to
-- incorrect_cvc despite carrying a specific non-generic NMI response_code.
-- Generic/unmapped codes (200, 201, 220, 260, 299, 300) and genuine CVV
-- mismatch (225) remain untouched; every mapped code matches internal/decline.
WITH nmi_map(code, reason, decline_cause, action, outcome) AS (
    VALUES
        ('202', 'insufficient_funds',      'customer',   'retry',              'declined'),
        ('203', 'over_limit',              'customer',   'retry',              'declined'),
        ('204', 'transaction_not_allowed', 'issuer',     'fix_payment_method', 'declined'),
        ('221', 'no_such_issuer',          'customer',   'fix_payment_method', 'declined'),
        ('222', 'invalid_account',         'customer',   'fix_payment_method', 'declined'),
        ('223', 'expired_card',            'customer',   'fix_payment_method', 'declined'),
        ('224', 'invalid_expiry',          'customer',   'fix_payment_method', 'declined'),
        ('226', 'invalid_pin',             'customer',   'fix_payment_method', 'declined'),
        ('240', 'call_issuer',             'issuer',     'retry',              'declined'),
        ('250', 'pickup_card',             'fraud',      'fix_payment_method', 'declined'),
        ('251', 'lost_card',               'customer',   'fix_payment_method', 'declined'),
        ('252', 'stolen_card',             'fraud',      'non_recoverable',    'declined'),
        ('253', 'fraudulent',              'fraud',      'non_recoverable',    'declined'),
        ('261', 'stop_recurring',          'customer',   'non_recoverable',    'declined'),
        ('262', 'stop_recurring',          'customer',   'non_recoverable',    'declined'),
        ('263', 'update_cardholder_data',  'customer',   'fix_payment_method', 'declined'),
        ('264', 'retry_later',             'issuer',     'retry',              'declined'),
        ('400', 'processing_error',        'processing', 'retry',              'error'),
        ('410', 'merchant_config',         'merchant',   'retry',              'refused'),
        ('411', 'merchant_config',         'merchant',   'retry',              'refused'),
        ('420', 'communication_error',     'processing', 'retry',              'error'),
        ('421', 'communication_error',     'processing', 'retry',              'error'),
        ('430', 'duplicate_transaction',   'merchant',   'retry',              'refused'),
        ('440', 'invalid_request',         'merchant',   'retry',              'refused'),
        ('441', 'invalid_request',         'merchant',   'retry',              'refused'),
        ('460', 'invalid_request',         'merchant',   'retry',              'refused'),
        ('461', 'brand_not_accepted',      'merchant',   'fix_payment_method', 'refused')
)
UPDATE billing.payment_attempts pa
SET reason = m.reason,
    decline_cause = m.decline_cause,
    action = CASE
        WHEN m.action <> 'retry' THEN m.action
        WHEN trim(COALESCE(pa.network_advice_code, '')) IN ('01', '03', '21', '40', '41')
          OR lower(trim(COALESCE(pa.advice_code, ''))) IN ('do_not_try_again', 'confirm_card_data')
          OR upper(trim(COALESCE(pa.issuer_code, ''))) IN ('04', '07', '12', '14', '15', '41', '43', '46', '54', '57', 'R0', 'R1', 'R3')
        THEN 'fix_payment_method'
        ELSE m.action
    END,
    outcome = m.outcome
FROM nmi_map m
WHERE pa.rail = 'nmi'
  AND pa.outcome <> 'approved'
  AND pa.reason = 'incorrect_cvc'
  AND pa.response_code IS NOT NULL
  AND regexp_replace(lower(trim(pa.response_code)), '^nmi_response_', '') = m.code;
