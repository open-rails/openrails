-- Stop materializing derived subscription and grace rows in
-- billing.product_access. billing.product_access now holds only independent
-- grants (grant, purchase, book_history); subscription and grace access
-- windows are derived on read from subscriptions, subscription_items,
-- invoices, invoice_lines, payments, import_records, and actions.

-- 1. Clear any stray invoice_lines.product_access_id references to derived
-- subscription/grace rows before deleting them.
UPDATE billing.invoice_lines il
SET product_access_id = NULL
FROM billing.product_access pa
WHERE il.merchant_id = pa.merchant_id
  AND il.product_access_id = pa.id
  AND pa.source_type IN ('subscription', 'grace');

-- 2. Remove materialized derived subscription and grace rows.
DELETE FROM billing.product_access
WHERE source_type IN ('subscription', 'grace');

-- 3. Backfill missing live primary subscription_items for any existing
-- subscription rows so subscription_items indexes cover every subscription.
INSERT INTO billing.subscription_items (
    merchant_id, subscription_id, customer_id, "position", is_primary,
    product_id, price_id, tier_group, quantity,
    access_duration_hours_snapshot, provider_access_default_snapshot,
    pending_price_id, pending_quantity, pending_remove, pending_effective_at, pending_at,
    created_at, updated_at
)
SELECT
    s.merchant_id, s.id, s.customer_id, 0, true,
    s.product_id, s.price_id, s.tier_group, s.quantity,
    s.access_duration_hours_snapshot, s.provider_access_default_snapshot,
    s.pending_price_id, s.pending_quantity, false, s.pending_effective_at, s.pending_at,
    s.created_at, s.updated_at
FROM billing.subscriptions s
WHERE NOT EXISTS (
    SELECT 1
    FROM billing.subscription_items si
    WHERE si.merchant_id = s.merchant_id
      AND si.subscription_id = s.id
      AND si.is_primary
      AND si.removed_at IS NULL
)
ON CONFLICT DO NOTHING;

-- 4. Tighten billing.product_access constraints and remove obsolete grace predicate.
ALTER TABLE billing.product_access
    DROP CONSTRAINT product_access_source_type_check,
    DROP CONSTRAINT product_access_subscription_finite_check,
    ADD CONSTRAINT product_access_source_type_check
        CHECK (source_type IN ('purchase', 'grant', 'book_history'));

DROP INDEX billing.product_access_once_key;
CREATE UNIQUE INDEX product_access_once_key
    ON billing.product_access (merchant_id, customer_id, product_id, source_type, source_id, starts_at);
COMMENT ON INDEX billing.product_access_once_key IS 'A source grants a product once per start, removed windows included: a replay never grants it again.';

COMMENT ON TABLE billing.product_access IS 'Independent access grants and their windows (grant, purchase, book_history): a customer holds the product for [starts_at, ends_at) unless revoked or removed. Subscription and renewal grace access windows are derived on read from canonical subscription and invoice records.';
COMMENT ON COLUMN billing.product_access.source_id IS 'The payment of a purchase, the subscription of imported book_history, or a free grant''s idempotency key.';

-- 5. Targeted partial indexes for indexed derived subscription & historical access reads.
CREATE INDEX subscription_items_customer_product_live_idx
    ON billing.subscription_items (merchant_id, customer_id, product_id, subscription_id)
    INCLUDE (quantity, access_duration_hours_snapshot, provider_access_default_snapshot, is_primary)
    WHERE removed_at IS NULL;

CREATE INDEX subscription_items_product_customer_live_idx
    ON billing.subscription_items (merchant_id, product_id, customer_id, subscription_id)
    INCLUDE (quantity, access_duration_hours_snapshot, provider_access_default_snapshot, is_primary)
    WHERE removed_at IS NULL;

CREATE INDEX invoice_lines_customer_product_sub_idx
    ON billing.invoice_lines (merchant_id, customer_id, product_id, service_ends_at)
    INCLUDE (invoice_id, subscription_id, subscription_item_id, service_starts_at, service_ended_at, quantity, access_duration_hours, provider_access_default, billing_interval_months, billing_interval_hours, amount)
    WHERE product_id IS NOT NULL AND source IS NULL;

CREATE INDEX invoice_lines_product_customer_sub_idx
    ON billing.invoice_lines (merchant_id, product_id, customer_id, service_ends_at)
    INCLUDE (invoice_id, subscription_id, subscription_item_id, service_starts_at, service_ended_at, quantity, access_duration_hours, provider_access_default, billing_interval_months, billing_interval_hours, amount)
    WHERE product_id IS NOT NULL AND source IS NULL;

CREATE INDEX invoices_paid_sub_period_ends_idx
    ON billing.invoices (merchant_id, period_ends_at, id)
    INCLUDE (customer_id, subscription_id, period_starts_at, payment_id, subscription_bill_kind)
    WHERE status = 'paid' AND subscription_id IS NOT NULL AND period_ends_at IS NOT NULL;

-- 6. Pure scalar IMMUTABLE derivation helpers for subscription access windows.
CREATE FUNCTION billing.derive_renewal_grace(period_span interval) RETURNS interval
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN period_span IS NULL OR period_span <= interval '0' THEN interval '24 hours'
        ELSE LEAST(interval '24 hours', GREATEST(interval '2 hours', period_span / 10))
    END;
$$;
COMMENT ON FUNCTION billing.derive_renewal_grace(period_span interval) IS 'Returns the bounded renewal grace allowance min(24h, max(2h, period/10)); defaults to 24h when period is unknown or non-positive.';

CREATE FUNCTION billing.derive_sub_period_span(
    provider_access_default boolean,
    access_duration_hours integer,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer
) RETURNS interval
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN NOT COALESCE(provider_access_default, false) AND access_duration_hours IS NOT NULL AND access_duration_hours > 0
            THEN make_interval(hours => access_duration_hours)
        WHEN period_starts_at IS NOT NULL AND period_ends_at IS NOT NULL AND period_ends_at > period_starts_at
            THEN period_ends_at - period_starts_at
        WHEN period_ends_at IS NOT NULL AND billing_interval_months IS NOT NULL AND billing_interval_months > 0
            THEN period_ends_at - (((period_ends_at AT TIME ZONE 'UTC') - make_interval(months => billing_interval_months)) AT TIME ZONE 'UTC')
        WHEN billing_interval_hours IS NOT NULL AND billing_interval_hours > 0
            THEN make_interval(hours => billing_interval_hours)
        ELSE interval '0'
    END;
$$;
COMMENT ON FUNCTION billing.derive_sub_period_span(
    provider_access_default boolean,
    access_duration_hours integer,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer
) IS 'Returns a subscription item''s billing or access period length; zero interval when unknown.';

CREATE FUNCTION billing.derive_sub_period_start(
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    started_at timestamptz,
    created_at timestamptz,
    period_span interval,
    as_of timestamptz
) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN period_starts_at IS NOT NULL THEN period_starts_at
        WHEN period_ends_at IS NOT NULL AND period_span IS NOT NULL AND period_span > interval '0' THEN
            LEAST(
                CASE
                    WHEN started_at IS NOT NULL AND started_at > (period_ends_at - period_span) AND started_at < period_ends_at
                        THEN started_at
                    ELSE period_ends_at - period_span
                END,
                as_of
            )
        WHEN period_ends_at IS NOT NULL AND started_at IS NOT NULL AND started_at < period_ends_at THEN
            LEAST(started_at, as_of)
        WHEN period_ends_at IS NULL THEN
            COALESCE(started_at, created_at, as_of)
        ELSE
            LEAST(COALESCE(started_at, created_at, as_of), as_of)
    END;
$$;
COMMENT ON FUNCTION billing.derive_sub_period_start(
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    started_at timestamptz,
    created_at timestamptz,
    period_span interval,
    as_of timestamptz
) IS 'Derives a subscription period''s start instant when current_period_starts_at is omitted, backing off one period span bounded by started_at and as_of.';

CREATE FUNCTION billing.derive_sub_period_end(
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    period_starts_at timestamptz,
    period_ends_at timestamptz
) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN COALESCE(provider_access_default, false) THEN period_ends_at
        WHEN access_duration_hours IS NOT NULL AND access_duration_hours > 0 THEN
            CASE
                WHEN period_starts_at IS NOT NULL THEN period_starts_at + make_interval(hours => access_duration_hours)
                ELSE period_ends_at
            END
        WHEN calendar_anchor_at IS NOT NULL THEN period_ends_at
        ELSE period_ends_at
    END;
$$;
COMMENT ON FUNCTION billing.derive_sub_period_end(
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    period_starts_at timestamptz,
    period_ends_at timestamptz
) IS 'Derives a subscription item''s paid access window end (fail-closed to current_period_ends_at when no explicit duration applies).';

CREATE FUNCTION billing.derive_sub_matches_period(
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    is_primary boolean,
    collection_policy text,
    billing_interval_hours integer,
    period_starts_at timestamptz,
    period_ends_at timestamptz
) RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN period_ends_at IS NULL THEN false
        WHEN COALESCE(provider_access_default, false) THEN true
        WHEN access_duration_hours IS NULL THEN (NOT COALESCE(is_primary, true) AND calendar_anchor_at IS NOT NULL)
        WHEN COALESCE(is_primary, true) AND collection_policy <> 'engine' AND billing_interval_hours IS NOT NULL
            THEN access_duration_hours = billing_interval_hours
        ELSE period_starts_at IS NOT NULL
             AND (period_ends_at - period_starts_at) = make_interval(hours => access_duration_hours)
    END;
$$;
COMMENT ON FUNCTION billing.derive_sub_matches_period(
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    is_primary boolean,
    collection_policy text,
    billing_interval_hours integer,
    period_starts_at timestamptz,
    period_ends_at timestamptz
) IS 'Reports whether a subscription item''s access duration matches its billing cycle and therefore qualifies for renewal grace.';

CREATE FUNCTION billing.derive_invoice_line_end(
    bill_kind text,
    starts_at timestamptz,
    period_ends_at timestamptz,
    service_ends_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer,
    access_duration_hours integer,
    provider_access_default boolean,
    calendar_anchor_at timestamptz,
    terms_from_due_at timestamptz,
    terms_due_at timestamptz
) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    WITH base AS (
        SELECT
            CASE WHEN period_ends_at IS NOT NULL AND (starts_at IS NULL OR period_ends_at > starts_at) THEN period_ends_at END AS pe,
            CASE WHEN service_ends_at IS NOT NULL AND (starts_at IS NULL OR service_ends_at > starts_at) THEN service_ends_at END AS se,
            CASE WHEN terms_from_due_at IS NOT NULL AND (starts_at IS NULL OR terms_from_due_at > starts_at) THEN terms_from_due_at END AS tfd,
            CASE WHEN terms_due_at IS NOT NULL AND (starts_at IS NULL OR terms_due_at > starts_at) THEN terms_due_at END AS td
    ), raw AS (
        SELECT
            base.pe,
            base.se,
            CASE
                WHEN billing_interval_months IS NOT NULL AND billing_interval_months > 0 AND access_duration_hours IS NULL THEN
                    COALESCE(
                        base.pe,
                        base.se,
                        CASE WHEN starts_at IS NOT NULL THEN ((starts_at AT TIME ZONE 'UTC') + make_interval(months => billing_interval_months)) AT TIME ZONE 'UTC' END
                    )
                WHEN COALESCE(provider_access_default, false) THEN
                    COALESCE(
                        base.pe,
                        base.se,
                        base.tfd,
                        base.td,
                        CASE WHEN starts_at IS NOT NULL AND billing_interval_hours IS NOT NULL AND billing_interval_hours > 0
                            THEN starts_at + make_interval(hours => billing_interval_hours) END
                    )
                WHEN access_duration_hours IS NOT NULL AND access_duration_hours > 0 THEN
                    COALESCE(
                        CASE WHEN starts_at IS NOT NULL THEN starts_at + make_interval(hours => access_duration_hours) END,
                        base.pe,
                        base.se
                    )
                WHEN calendar_anchor_at IS NOT NULL AND base.pe IS NOT NULL THEN
                    base.pe
                ELSE
                    COALESCE(
                        base.pe,
                        base.se,
                        CASE WHEN starts_at IS NOT NULL AND billing_interval_hours IS NOT NULL AND billing_interval_hours > 0
                            THEN starts_at + make_interval(hours => billing_interval_hours) END,
                        base.tfd,
                        base.td
                    )
            END AS cand
        FROM base
    )
    SELECT CASE
        WHEN bill_kind = 'adjustment'
             AND starts_at IS NOT NULL
             AND raw.cand IS NOT NULL
             AND COALESCE(raw.pe, raw.se) IS NOT NULL
             AND raw.cand > COALESCE(raw.pe, raw.se)
             AND (
                 (billing_interval_hours IS NOT NULL AND billing_interval_hours > 0
                  AND COALESCE(raw.pe, raw.se) < starts_at + make_interval(hours => billing_interval_hours))
                 OR (billing_interval_months IS NOT NULL AND billing_interval_months > 0
                     AND COALESCE(raw.pe, raw.se) < ((starts_at AT TIME ZONE 'UTC') + make_interval(months => billing_interval_months)) AT TIME ZONE 'UTC')
                 OR ((billing_interval_hours IS NULL OR billing_interval_hours <= 0)
                     AND (billing_interval_months IS NULL OR billing_interval_months <= 0))
             )
            THEN COALESCE(raw.pe, raw.se)
        ELSE raw.cand
    END
    FROM raw;
$$;
COMMENT ON FUNCTION billing.derive_invoice_line_end(
    bill_kind text,
    starts_at timestamptz,
    period_ends_at timestamptz,
    service_ends_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer,
    access_duration_hours integer,
    provider_access_default boolean,
    calendar_anchor_at timestamptz,
    terms_from_due_at timestamptz,
    terms_due_at timestamptz
) IS 'Derives a paid subscription invoice line''s access window end, honoring explicit duration, provider default, calendar anchor, and prorated adjustments.';

CREATE FUNCTION billing.derive_sub_item_window_start(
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
COMMENT ON FUNCTION billing.derive_sub_item_window_start(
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
) IS 'Derives the effective start instant of a live or book-bridged subscription item access window.';

CREATE FUNCTION billing.derive_sub_item_window_end(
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
                WHEN book_as_of IS NOT NULL AND provider_read_at IS NULL AND ended_at IS NOT NULL
                     AND ended_at > LEAST(book_as_of, as_of)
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
COMMENT ON FUNCTION billing.derive_sub_item_window_end(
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
) IS 'Derives the effective end instant (infinity for open-ended grace, NULL for no access) of a live or book-bridged subscription item access window under the merchant dunning policy.';
