-- Every fixed window resets on the customer's own phase, derived from its id:
-- a usage period has no anchor, and no window waits for a first use.

-- A first-use window that closed with none open since: its customer starts
-- the allowance over at its next use.
DELETE FROM billing.allowance_balances WHERE window_ends_at = window_starts_at;

-- A refuse allowance of a day or less that followed a subscription or a
-- first use is now a counter in Redis: nothing reads its grants.
DELETE FROM billing.allowance_balances b
USING billing.catalog_allowances a
WHERE a.merchant_id = b.merchant_id AND a.key = b.allowance_key
  AND a.usage_period_anchor IN ('subscription', 'first_use') AND a.usage_period_kind = 'fixed' AND a.overage = 'refuse'
  AND CASE WHEN a.usage_period_interval ~ '^[0-9]+ (minute|hour|day)s?$'
      THEN split_part(a.usage_period_interval, ' ', 1)::bigint
          * CASE rtrim(split_part(a.usage_period_interval, ' ', 2), 's') WHEN 'minute' THEN 60 WHEN 'hour' THEN 3600 ELSE 86400 END <= 86400
      ELSE false END;

ALTER TABLE billing.allowance_balances DROP CONSTRAINT allowance_balances_check;
ALTER TABLE billing.allowance_balances ADD CONSTRAINT allowance_balances_check CHECK (window_ends_at > window_starts_at);
COMMENT ON COLUMN billing.allowance_balances.window_ends_at IS 'The window''s end, when it refreshes; NULL for a lifetime allowance.';

ALTER TABLE billing.catalog_allowances DROP CONSTRAINT catalog_allowances_usage_period_check;
ALTER TABLE billing.catalog_allowances DROP CONSTRAINT catalog_allowances_rated_spend_check;
ALTER TABLE billing.catalog_allowances DROP COLUMN usage_period_anchor;
ALTER TABLE billing.catalog_allowances ADD CONSTRAINT catalog_allowances_usage_period_check CHECK (
    (usage_period_interval IS NULL) = (usage_period_kind IS NULL)
    AND (usage_period_kind = 'fixed' OR usage_period_interval !~ 'month')
    AND (usage_period_interval <> 'billing_period' OR usage_period_kind = 'fixed'));
COMMENT ON COLUMN billing.catalog_allowances.usage_period_interval IS 'How often it resets, in words (1 minute, 5 hours, 1 month) or billing_period; NULL never resets. A fixed window is the customer''s own: the interval''s grid shifted by a phase derived from the customer''s id.';
