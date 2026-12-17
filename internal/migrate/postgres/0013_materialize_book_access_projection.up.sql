-- Materialize book-import access bridge state on billing.subscriptions so live
-- entitlement, tenure, allowance, membership, notification, reconciliation,
-- and drift reads never join billing.import_records or probe book_history rows,
-- and introduce a single canonical SQL projector for subscription and grace
-- access windows shared by SQL reads and Go grant listings.

ALTER TABLE billing.subscriptions
    ADD COLUMN book_access_as_of timestamptz,
    ADD COLUMN book_access_keeps_grace boolean NOT NULL DEFAULT true;

COMMENT ON COLUMN billing.subscriptions.book_access_as_of IS 'Materialized book evidence instant (COALESCE(min(first_active_as_of), max(applied_as_of))) for provider-owned book-imported subscriptions; NULL for non-book subscriptions.';
COMMENT ON COLUMN billing.subscriptions.book_access_keeps_grace IS 'Whether an unread, undated book-imported subscription is eligible for provisional open-ended grace (false when all landed book_history rows ended strictly before book_access_as_of).';

-- Idempotent backfill for already-imported book subscriptions.
WITH agg AS (
    SELECT ir.merchant_id,
           ir.object_id::uuid AS subscription_id,
           COALESCE(min(ir.first_active_as_of), max(ir.applied_as_of))::timestamptz AS as_of
    FROM billing.import_records ir
    WHERE ir.kind = 'subscription'
      AND ir.object_id IS NOT NULL
    GROUP BY ir.merchant_id, ir.object_id
    HAVING COALESCE(min(ir.first_active_as_of), max(ir.applied_as_of)) IS NOT NULL
)
UPDATE billing.subscriptions s
SET book_access_as_of = agg.as_of,
    book_access_keeps_grace = (
        NOT EXISTS (
            SELECT 1 FROM billing.product_access bh
            WHERE bh.merchant_id = s.merchant_id
              AND bh.source_type = 'book_history'
              AND bh.source_id = s.id::text
              AND bh.deleted_at IS NULL
        )
        OR EXISTS (
            SELECT 1 FROM billing.product_access bh
            WHERE bh.merchant_id = s.merchant_id
              AND bh.source_type = 'book_history'
              AND bh.source_id = s.id::text
              AND bh.deleted_at IS NULL
              AND bh.revoked_at IS NULL
              AND (bh.ends_at IS NULL OR bh.ends_at >= agg.as_of)
        )
    )
FROM agg
WHERE s.merchant_id = agg.merchant_id
  AND s.id = agg.subscription_id
  AND s.collection_policy <> 'engine'
  AND s.deleted_at IS NULL;

CREATE FUNCTION billing.project_sub_item_windows(
    sub_status text,
    collection_policy text,
    cancel_at_period_end boolean,
    canceled_at timestamptz,
    end_reason text,
    ended_at timestamptz,
    provider_read_at timestamptz,
    grace_cutoff_at timestamptz,
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    is_primary boolean,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    started_at timestamptz,
    created_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer,
    book_access_as_of timestamptz,
    book_access_keeps_grace boolean,
    upgraded_to_at timestamptz,
    latest_paid_end timestamptz,
    has_in_flight_collection boolean,
    period_refund_revoked boolean,
    suspend_during_dunning boolean,
    suspend_when_held boolean,
    as_of timestamptz
) RETURNS TABLE (
    period_start timestamptz,
    period_end timestamptz,
    grace_start timestamptz,
    grace_end timestamptz,
    w_start timestamptz,
    w_end timestamptz
)
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    WITH calc AS (
        SELECT
            billing.derive_sub_period_span(
                provider_access_default, access_duration_hours,
                period_starts_at, period_ends_at,
                billing_interval_months, billing_interval_hours
            ) AS p_span,
            billing.derive_sub_period_end(
                provider_access_default, access_duration_hours, calendar_anchor_at,
                period_starts_at, period_ends_at
            ) AS p_end,
            billing.derive_sub_matches_period(
                provider_access_default, access_duration_hours, calendar_anchor_at,
                is_primary, collection_policy, billing_interval_hours,
                period_starts_at, period_ends_at
            ) AS matches_period
    ),
    base AS (
        SELECT
            calc.p_span,
            calc.p_end,
            calc.matches_period,
            CASE
                WHEN period_starts_at IS NOT NULL THEN
                    CASE
                        WHEN upgraded_to_at IS NOT NULL
                             AND upgraded_to_at > period_starts_at
                             AND (period_ends_at IS NULL OR upgraded_to_at < period_ends_at)
                            THEN upgraded_to_at
                        ELSE period_starts_at
                    END
                WHEN collection_policy <> 'engine' AND book_access_as_of IS NOT NULL THEN
                    GREATEST(book_access_as_of, started_at)
                ELSE
                    billing.derive_sub_period_start(
                        period_starts_at, period_ends_at, started_at, created_at, calc.p_span, as_of
                    )
            END AS p_start,
            (
                sub_status = 'active'
                AND cancel_at_period_end
                AND collection_policy <> 'engine'
                AND book_access_as_of IS NOT NULL
                AND period_ends_at IS NOT NULL
                AND (latest_paid_end IS NULL OR latest_paid_end < period_ends_at)
            ) AS is_book_cancel_grace
        FROM calc
    ),
    raw AS (
        SELECT
            CASE
                WHEN sub_status IN ('active', 'past_due')
                     AND NOT base.is_book_cancel_grace
                     AND NOT COALESCE(period_refund_revoked, false)
                     AND base.p_end IS NOT NULL
                     AND LEAST(base.p_end, grace_cutoff_at) > base.p_start
                    THEN base.p_start
            END AS period_start,
            CASE
                WHEN sub_status IN ('active', 'past_due')
                     AND NOT base.is_book_cancel_grace
                     AND NOT COALESCE(period_refund_revoked, false)
                     AND base.p_end IS NOT NULL
                     AND LEAST(base.p_end, grace_cutoff_at) > base.p_start
                    THEN LEAST(base.p_end, grace_cutoff_at)
            END AS period_end,
            CASE
                WHEN sub_status = 'ended' THEN
                    CASE
                        WHEN end_reason IS DISTINCT FROM 'chargeback'
                             AND collection_policy <> 'engine'
                             AND book_access_as_of IS NOT NULL
                             AND ended_at IS NOT NULL
                             AND ended_at > book_access_as_of
                             AND (ended_at > as_of OR provider_read_at IS NULL)
                            THEN GREATEST(book_access_as_of, started_at, latest_paid_end)
                    END
                WHEN COALESCE(period_refund_revoked, false) THEN NULL::timestamptz
                WHEN sub_status = 'active' AND NOT cancel_at_period_end AND canceled_at IS NULL
                     AND collection_policy <> 'engine' AND period_ends_at IS NULL
                     AND book_access_as_of IS NOT NULL AND COALESCE(book_access_keeps_grace, true)
                    THEN GREATEST(book_access_as_of, started_at)
                WHEN base.is_book_cancel_grace THEN
                    CASE
                        WHEN latest_paid_end IS NOT NULL THEN GREATEST(book_access_as_of, started_at, latest_paid_end)
                        WHEN period_starts_at IS NOT NULL THEN period_starts_at
                        ELSE GREATEST(book_access_as_of, started_at)
                    END
                WHEN sub_status = 'past_due' AND NOT cancel_at_period_end AND canceled_at IS NULL
                     AND NOT COALESCE(suspend_during_dunning, false)
                     AND base.p_end IS NOT NULL AND period_ends_at IS NOT NULL AND base.matches_period
                    THEN base.p_end
                WHEN sub_status = 'active' AND NOT cancel_at_period_end AND canceled_at IS NULL
                     AND base.p_end IS NOT NULL AND period_ends_at IS NOT NULL AND base.matches_period
                    THEN CASE
                        WHEN started_at IS NOT NULL AND started_at <= as_of AND base.p_start > as_of
                            THEN started_at
                        ELSE base.p_end
                    END
            END AS raw_grace_start,
            CASE
                WHEN sub_status = 'ended' THEN
                    CASE
                        WHEN end_reason IS DISTINCT FROM 'chargeback'
                             AND collection_policy <> 'engine'
                             AND book_access_as_of IS NOT NULL
                             AND ended_at IS NOT NULL
                             AND ended_at > book_access_as_of
                             AND (ended_at > as_of OR provider_read_at IS NULL)
                            THEN LEAST(ended_at, grace_cutoff_at)
                    END
                WHEN COALESCE(period_refund_revoked, false) THEN NULL::timestamptz
                WHEN sub_status = 'active' AND NOT cancel_at_period_end AND canceled_at IS NULL
                     AND collection_policy <> 'engine' AND period_ends_at IS NULL
                     AND book_access_as_of IS NOT NULL AND COALESCE(book_access_keeps_grace, true)
                    THEN LEAST('infinity'::timestamptz, grace_cutoff_at)
                WHEN base.is_book_cancel_grace
                    THEN LEAST(COALESCE(base.p_end, period_ends_at), grace_cutoff_at)
                WHEN sub_status = 'past_due' AND NOT cancel_at_period_end AND canceled_at IS NULL
                     AND NOT COALESCE(suspend_during_dunning, false)
                     AND base.p_end IS NOT NULL AND period_ends_at IS NOT NULL AND base.matches_period
                    THEN LEAST('infinity'::timestamptz, grace_cutoff_at)
                WHEN sub_status = 'active' AND NOT cancel_at_period_end AND canceled_at IS NULL
                     AND base.p_end IS NOT NULL AND period_ends_at IS NOT NULL AND base.matches_period
                    THEN LEAST(
                        CASE
                            WHEN collection_policy = 'engine' AND COALESCE(suspend_when_held, false) AND NOT COALESCE(has_in_flight_collection, false)
                                THEN base.p_end + billing.derive_renewal_grace(base.p_span)
                            ELSE 'infinity'::timestamptz
                        END,
                        grace_cutoff_at
                    )
            END AS raw_grace_end
        FROM base
    ),
    norm AS (
        SELECT
            raw.period_start,
            raw.period_end,
            CASE
                WHEN raw.raw_grace_start IS NOT NULL AND raw.raw_grace_end IS NOT NULL AND raw.raw_grace_end > raw.raw_grace_start
                    THEN raw.raw_grace_start
            END AS grace_start,
            CASE
                WHEN raw.raw_grace_start IS NOT NULL AND raw.raw_grace_end IS NOT NULL AND raw.raw_grace_end > raw.raw_grace_start
                    THEN raw.raw_grace_end
            END AS grace_end
        FROM raw
    )
    SELECT
        norm.period_start,
        norm.period_end,
        norm.grace_start,
        norm.grace_end,
        LEAST(norm.period_start, norm.grace_start) AS w_start,
        GREATEST(norm.period_end, norm.grace_end) AS w_end
    FROM norm;
$$;

COMMENT ON FUNCTION billing.project_sub_item_windows(
    sub_status text,
    collection_policy text,
    cancel_at_period_end boolean,
    canceled_at timestamptz,
    end_reason text,
    ended_at timestamptz,
    provider_read_at timestamptz,
    grace_cutoff_at timestamptz,
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    is_primary boolean,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    started_at timestamptz,
    created_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer,
    book_access_as_of timestamptz,
    book_access_keeps_grace boolean,
    upgraded_to_at timestamptz,
    latest_paid_end timestamptz,
    has_in_flight_collection boolean,
    period_refund_revoked boolean,
    suspend_during_dunning boolean,
    suspend_when_held boolean,
    as_of timestamptz
) IS 'Canonical projector for a subscription item''s current period window, grace window (book-bridge, dunning, or renewal), and combined access envelope [w_start, w_end).';
