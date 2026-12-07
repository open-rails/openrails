-- An engine subscription on a calendar price counts its periods from a stored
-- anchor instead of rebuilding it from its paid periods at each renewal.

ALTER TABLE billing.subscriptions
    ADD COLUMN calendar_anchor_at timestamptz,
    ADD CONSTRAINT subscriptions_calendar_anchor_check CHECK (calendar_anchor_at IS NULL OR collection_policy = 'engine');
COMMENT ON COLUMN billing.subscriptions.calendar_anchor_at IS 'What an engine subscription''s calendar cadence counts its periods from (calendarutil.NextBoundary): its start, or the renewal where its current calendar cadence began, written with that period. NULL on a fixed-hour cadence and on a provider-run subscription.';

-- Each engine subscription on a calendar price takes the start of its current
-- run at that cadence, whatever its bills' status: the end of its latest
-- period billed at another cadence (its first renewal's start when only its
-- purchase was), else its start. When that does not date its current period,
-- the current period's start does, if the period is one cadence long; else
-- nothing dates it and it stays NULL, which its renewal refuses.
WITH calendar AS (
    SELECT s.merchant_id, s.id, s.started_at, s.current_period_starts_at AS starts_at, s.current_period_ends_at AS ends_at, p.billing_interval_months AS months
    FROM billing.subscriptions s
    JOIN billing.prices p ON p.merchant_id = s.merchant_id AND p.id = s.price_id
    WHERE s.collection_policy = 'engine' AND p.billing_interval_months IS NOT NULL
      AND s.current_period_starts_at IS NOT NULL AND s.current_period_ends_at IS NOT NULL
      AND s.calendar_anchor_at IS NULL
), runs AS (
    SELECT c.*, COALESCE(
        (SELECT max(i.period_ends_at)
         FROM billing.invoices i
         JOIN billing.invoice_lines l ON l.merchant_id = i.merchant_id AND l.invoice_id = i.id
         WHERE i.merchant_id = c.merchant_id AND i.subscription_id = c.id AND i.origin = 'subscription'
           AND i.subscription_bill_kind IN ('initial', 'renewal') AND i.period_ends_at <= c.starts_at
           AND (l.billing_interval_hours IS NOT NULL OR l.billing_interval_months IS NOT NULL)
           AND l.billing_interval_months IS DISTINCT FROM c.months),
        (SELECT min(i.period_starts_at)
         FROM billing.invoices i
         WHERE i.merchant_id = c.merchant_id AND i.subscription_id = c.id AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
           AND EXISTS (SELECT 1
                       FROM billing.invoice_lines l
                       JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id AND o.origin IN ('checkout', 'merchant')
                       WHERE l.merchant_id = c.merchant_id AND l.subscription_id = c.id
                         AND (l.billing_interval_hours IS NOT NULL OR l.billing_interval_months IS NOT NULL)
                         AND l.billing_interval_months IS DISTINCT FROM c.months)),
        c.started_at) AS run_at
    FROM calendar c
), elapsed AS (
    -- Whole UTC months from the run's start to the current period's.
    SELECT r.*, ((extract(year FROM r.starts_at AT TIME ZONE 'UTC') - extract(year FROM r.run_at AT TIME ZONE 'UTC')) * 12
        + extract(month FROM r.starts_at AT TIME ZONE 'UTC') - extract(month FROM r.run_at AT TIME ZONE 'UTC'))::int AS months_in
    FROM runs r
), anchors AS (
    -- calendarutil.AddMonths is PostgreSQL's month arithmetic on UTC wall time:
    -- the anchor's day, clamped to the month's last.
    SELECT e.merchant_id, e.id, CASE
        WHEN e.run_at <= e.starts_at AND e.months_in % e.months = 0
            AND ((e.run_at AT TIME ZONE 'UTC') + make_interval(months => e.months_in)) AT TIME ZONE 'UTC' = e.starts_at
            AND ((e.run_at AT TIME ZONE 'UTC') + make_interval(months => e.months_in + e.months)) AT TIME ZONE 'UTC' = e.ends_at
            THEN e.run_at
        WHEN ((e.starts_at AT TIME ZONE 'UTC') + make_interval(months => e.months)) AT TIME ZONE 'UTC' = e.ends_at
            THEN e.starts_at
        END AS anchor_at
    FROM elapsed e
)
UPDATE billing.subscriptions s SET calendar_anchor_at = a.anchor_at
FROM anchors a
WHERE s.merchant_id = a.merchant_id AND s.id = a.id AND a.anchor_at IS NOT NULL;
