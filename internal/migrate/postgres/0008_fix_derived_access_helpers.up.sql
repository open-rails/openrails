-- Refine derived subscription window start/end helpers for ended imported
-- subscriptions:
-- 1. Never back-date an ended subscription's book-bridge window before
--    book_as_of on historical point-in-time queries (closed historical imports
--    where ended_at <= book_as_of grant no provisional grace).
-- 2. Keep a provider-confirmed future paid period (e.g., CCBill canceled
--    subscription still serving through its paid expiry) live until ended_at
--    even after provider_read_at is stamped.

CREATE OR REPLACE FUNCTION billing.derive_sub_item_window_start(
    sub_status text,
    collection_policy text,
    cancel_at_period_end boolean,
    canceled_at timestamptz,
    provider_access_default boolean,
    access_duration_hours integer,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    started_at timestamptz,
    created_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer,
    book_as_of timestamptz,
    as_of timestamptz
) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    WITH calc AS (
        SELECT billing.derive_sub_period_start(
            period_starts_at,
            period_ends_at,
            started_at,
            created_at,
            billing.derive_sub_period_span(
                provider_access_default, access_duration_hours,
                period_starts_at, period_ends_at,
                billing_interval_months, billing_interval_hours
            ),
            as_of
        ) AS base_start
    )
    SELECT CASE
        WHEN sub_status = 'ended' AND book_as_of IS NOT NULL THEN LEAST(book_as_of, as_of)
        WHEN sub_status = 'active' AND NOT cancel_at_period_end AND canceled_at IS NULL
             AND collection_policy <> 'engine' AND period_ends_at IS NULL AND book_as_of IS NOT NULL
            THEN LEAST(book_as_of, as_of)
        WHEN sub_status = 'active' AND cancel_at_period_end AND book_as_of IS NOT NULL
             AND period_starts_at IS NULL AND period_ends_at IS NOT NULL
            THEN LEAST(book_as_of, as_of)
        WHEN sub_status = 'active' AND NOT cancel_at_period_end AND canceled_at IS NULL
             AND started_at IS NOT NULL AND started_at <= as_of AND calc.base_start > as_of
            THEN started_at
        ELSE calc.base_start
    END
    FROM calc;
$$;

CREATE OR REPLACE FUNCTION billing.derive_sub_item_window_end(
    sub_status text,
    collection_policy text,
    cancel_at_period_end boolean,
    canceled_at timestamptz,
    end_reason text,
    ended_at timestamptz,
    provider_read_at timestamptz,
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    is_primary boolean,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer,
    book_as_of timestamptz,
    keeps_book_access boolean,
    has_in_flight_collection boolean,
    period_refund_revoked boolean,
    suspend_during_dunning boolean,
    suspend_when_held boolean,
    as_of timestamptz
) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    WITH calc AS (
        SELECT
            billing.derive_sub_period_end(
                provider_access_default, access_duration_hours, calendar_anchor_at,
                period_starts_at, period_ends_at
            ) AS p_end,
            billing.derive_sub_matches_period(
                provider_access_default, access_duration_hours, calendar_anchor_at,
                is_primary, collection_policy, billing_interval_hours,
                period_starts_at, period_ends_at
            ) AS matches_period,
            billing.derive_sub_period_span(
                provider_access_default, access_duration_hours,
                period_starts_at, period_ends_at,
                billing_interval_months, billing_interval_hours
            ) AS p_span
    )
    SELECT CASE
        WHEN sub_status = 'ended' THEN
            CASE
                WHEN end_reason = 'chargeback' THEN NULL::timestamptz
                WHEN book_as_of IS NOT NULL AND ended_at IS NOT NULL
                     AND ended_at > book_as_of
                     AND (ended_at > as_of OR provider_read_at IS NULL)
                    THEN ended_at
                ELSE NULL::timestamptz
            END
        WHEN COALESCE(period_refund_revoked, false) THEN NULL::timestamptz
        WHEN sub_status = 'active' THEN
            CASE
                WHEN NOT cancel_at_period_end AND canceled_at IS NULL THEN
                    CASE
                        WHEN collection_policy <> 'engine' AND period_ends_at IS NULL
                             AND book_as_of IS NOT NULL AND COALESCE(keeps_book_access, true)
                            THEN 'infinity'::timestamptz
                        WHEN calc.p_end IS NULL THEN NULL::timestamptz
                        WHEN calc.matches_period THEN
                            CASE
                                WHEN collection_policy = 'engine' AND suspend_when_held AND NOT COALESCE(has_in_flight_collection, false)
                                    THEN calc.p_end + billing.derive_renewal_grace(calc.p_span)
                                ELSE 'infinity'::timestamptz
                            END
                        ELSE calc.p_end
                    END
                ELSE
                    COALESCE(
                        calc.p_end,
                        CASE WHEN cancel_at_period_end AND book_as_of IS NOT NULL THEN period_ends_at END
                    )
            END
        WHEN sub_status = 'past_due' THEN
            CASE
                WHEN calc.p_end IS NULL THEN NULL::timestamptz
                WHEN NOT cancel_at_period_end AND canceled_at IS NULL
                     AND calc.matches_period AND NOT suspend_during_dunning
                    THEN 'infinity'::timestamptz
                ELSE calc.p_end
            END
        ELSE NULL::timestamptz
    END
    FROM calc;
$$;
