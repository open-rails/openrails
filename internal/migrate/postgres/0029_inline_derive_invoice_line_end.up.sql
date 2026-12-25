-- The same line end as one expression, hours added in UTC as months already
-- are, so PostgreSQL inlines it into its callers.
CREATE OR REPLACE FUNCTION billing.derive_invoice_line_end(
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
    SELECT CASE
        WHEN NOT COALESCE(provider_access_default, false)
             AND access_duration_hours IS NOT NULL AND access_duration_hours > 0 THEN
            CASE
                WHEN starts_at IS NULL THEN
                    COALESCE(period_ends_at, service_ends_at)
                WHEN bill_kind = 'adjustment'
                     AND COALESCE(
                         CASE WHEN period_ends_at > starts_at THEN period_ends_at END,
                         CASE WHEN service_ends_at > starts_at THEN service_ends_at END
                     ) < ((starts_at AT TIME ZONE 'UTC') + make_interval(hours => access_duration_hours)) AT TIME ZONE 'UTC'
                     AND (
                         (billing_interval_hours IS NOT NULL AND billing_interval_hours > 0
                          AND COALESCE(
                              CASE WHEN period_ends_at > starts_at THEN period_ends_at END,
                              CASE WHEN service_ends_at > starts_at THEN service_ends_at END
                          ) < ((starts_at AT TIME ZONE 'UTC') + make_interval(hours => billing_interval_hours)) AT TIME ZONE 'UTC')
                         OR (billing_interval_months IS NOT NULL AND billing_interval_months > 0
                             AND COALESCE(
                                 CASE WHEN period_ends_at > starts_at THEN period_ends_at END,
                                 CASE WHEN service_ends_at > starts_at THEN service_ends_at END
                             ) < ((starts_at AT TIME ZONE 'UTC') + make_interval(months => billing_interval_months)) AT TIME ZONE 'UTC')
                         OR ((billing_interval_hours IS NULL OR billing_interval_hours <= 0)
                             AND (billing_interval_months IS NULL OR billing_interval_months <= 0))
                     )
                    THEN COALESCE(
                        CASE WHEN period_ends_at > starts_at THEN period_ends_at END,
                        CASE WHEN service_ends_at > starts_at THEN service_ends_at END
                    )
                ELSE ((starts_at AT TIME ZONE 'UTC') + make_interval(hours => access_duration_hours)) AT TIME ZONE 'UTC'
            END
        ELSE
            COALESCE(
                CASE WHEN period_ends_at IS NOT NULL AND (starts_at IS NULL OR period_ends_at > starts_at) THEN period_ends_at END,
                CASE WHEN service_ends_at IS NOT NULL AND (starts_at IS NULL OR service_ends_at > starts_at) THEN service_ends_at END,
                CASE
                    WHEN billing_interval_months IS NOT NULL AND billing_interval_months > 0 AND access_duration_hours IS NULL THEN
                        CASE WHEN starts_at IS NOT NULL
                            THEN ((starts_at AT TIME ZONE 'UTC') + make_interval(months => billing_interval_months)) AT TIME ZONE 'UTC' END
                    WHEN COALESCE(provider_access_default, false) THEN
                        COALESCE(
                            CASE WHEN terms_from_due_at IS NOT NULL AND (starts_at IS NULL OR terms_from_due_at > starts_at) THEN terms_from_due_at END,
                            CASE WHEN terms_due_at IS NOT NULL AND (starts_at IS NULL OR terms_due_at > starts_at) THEN terms_due_at END,
                            CASE WHEN starts_at IS NOT NULL AND billing_interval_hours IS NOT NULL AND billing_interval_hours > 0
                                THEN ((starts_at AT TIME ZONE 'UTC') + make_interval(hours => billing_interval_hours)) AT TIME ZONE 'UTC' END
                        )
                    ELSE
                        COALESCE(
                            CASE WHEN starts_at IS NOT NULL AND billing_interval_hours IS NOT NULL AND billing_interval_hours > 0
                                THEN ((starts_at AT TIME ZONE 'UTC') + make_interval(hours => billing_interval_hours)) AT TIME ZONE 'UTC' END,
                            CASE WHEN terms_from_due_at IS NOT NULL AND (starts_at IS NULL OR terms_from_due_at > starts_at) THEN terms_from_due_at END,
                            CASE WHEN terms_due_at IS NOT NULL AND (starts_at IS NULL OR terms_due_at > starts_at) THEN terms_due_at END
                        )
                END
            )
    END;
$$;
