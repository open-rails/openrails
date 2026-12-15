-- name: GetAccessTenure :many
-- One row per requested key: the union of the customer's windows of the
-- products granting it now (independent grants/purchases/book_history plus
-- derived live/grace and historical paid subscription periods), up to at_time;
-- range_agg unions overlaps before time is counted. A key a product gained
-- later counts from each window's start; a removed key counts nowhere. Future
-- access, removed windows and other customers or merchants cannot contribute.
WITH dunning_policy AS (
    -- The first recorded document starts the policy timeline. Before it,
    -- use the caller's current policy. A removed or omitted policy keeps access.
    SELECT id, occurred_at AS starts_at,
           COALESCE(changes->'fields'->'dunning_policy'->'after'->>'access_during_dunning' = 'suspend', false) AS suspend
    FROM billing.merchant_config_changes
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND object_type = 'merchant'
      AND object_id = sqlc.arg(merchant_id)::uuid::text
      AND (action IN ('create', 'delete') OR changes->'fields' ? 'dunning_policy')
    UNION ALL
    SELECT NULL::uuid, '-infinity'::timestamptz, sqlc.arg(suspend_during_dunning)::boolean
), dunning_spans AS MATERIALIZED (
    SELECT starts_at, lead(starts_at) OVER (ORDER BY starts_at, id) AS ends_at, suspend
    FROM dunning_policy
), windows AS (
    SELECT k.key AS entitlement,
           pa.starts_at,
           least(pa.ends_at, pa.revoked_at, sqlc.arg(at_time)::timestamptz) AS ends_at
    FROM billing.product_access pa
    JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
    CROSS JOIN LATERAL unnest(p.entitlements) AS k(key)
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.customer_id = sqlc.arg(customer_id)::uuid
      AND pa.deleted_at IS NULL
      AND p.entitlements && sqlc.arg(entitlements)::text[]
      AND k.key = ANY(sqlc.arg(entitlements)::text[])
    UNION ALL
    SELECT k.key AS entitlement,
           d.w_start AS starts_at,
           least(d.w_end, sqlc.arg(at_time)::timestamptz) AS ends_at
    FROM billing.subscription_items si
    JOIN billing.products p ON p.merchant_id = si.merchant_id AND p.id = si.product_id
    JOIN billing.subscriptions s
      ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
     AND s.deleted_at IS NULL
     AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at IS NOT NULL))
    LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
    LEFT JOIN LATERAL (
        SELECT COALESCE(min(ir.first_active_as_of), max(ir.applied_as_of))::timestamptz AS as_of
        FROM billing.import_records ir
        WHERE s.collection_policy <> 'engine'
          AND (s.current_period_ends_at IS NULL OR s.current_period_starts_at IS NULL OR s.status = 'ended')
          AND ir.merchant_id = s.merchant_id AND ir.kind = 'subscription' AND ir.object_id = s.id
    ) book ON true
    CROSS JOIN LATERAL (
        SELECT s.collection_policy = 'engine' AND s.status = 'ended'
               AND s.current_period_ends_at IS NOT NULL AND s.current_period_ends_at < s.ended_at
               AND EXISTS (
                   SELECT 1 FROM billing.subscription_changes sc
                   WHERE sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id AND sc.kind = 'status'
                     AND sc.from_status = 'past_due' AND sc.to_status = 'ended'
                     AND sc.from_current_period_ends_at = s.current_period_ends_at
                     AND sc.occurred_at >= s.current_period_ends_at
               ) AS was_past_due
    ) closed_case
    CROSS JOIN LATERAL (
        SELECT
            CASE WHEN s.status = 'ended' AND book.as_of IS NOT NULL
                 THEN GREATEST(book.as_of, s.started_at)
                 ELSE billing.derive_sub_item_window_start(
                s.status, s.collection_policy, s.cancel_at_period_end, s.canceled_at,
                si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                s.current_period_starts_at, s.current_period_ends_at, s.started_at, s.created_at,
                pr.billing_interval_months, pr.billing_interval_hours, book.as_of, sqlc.arg(at_time)::timestamptz
                 ) END AS w_start,
            billing.derive_sub_item_window_end(
                CASE WHEN closed_case.was_past_due THEN 'past_due' ELSE s.status END,
                s.collection_policy, s.cancel_at_period_end,
                CASE WHEN NOT closed_case.was_past_due THEN s.canceled_at END,
                s.end_reason, s.ended_at, s.provider_read_at,
                si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                s.calendar_anchor_at, si.is_primary,
                s.current_period_starts_at, s.current_period_ends_at,
                pr.billing_interval_months, pr.billing_interval_hours, book.as_of,
                CASE WHEN s.collection_policy <> 'engine' AND s.current_period_ends_at IS NULL AND book.as_of IS NOT NULL THEN
                    (NOT EXISTS (SELECT 1 FROM billing.product_access bh
                                 WHERE bh.merchant_id = s.merchant_id AND bh.source_type = 'book_history'
                                   AND bh.source_id = s.id::text AND bh.deleted_at IS NULL)
                     OR EXISTS (SELECT 1 FROM billing.product_access bh
                                WHERE bh.merchant_id = s.merchant_id AND bh.source_type = 'book_history'
                                  AND bh.source_id = s.id::text AND bh.deleted_at IS NULL AND bh.revoked_at IS NULL
                                  AND (bh.ends_at IS NULL OR bh.ends_at >= LEAST(book.as_of, sqlc.arg(at_time)::timestamptz))))
                ELSE true END,
                (s.collection_policy = 'engine' AND s.status = 'active' AND sqlc.arg(suspend_when_held)::boolean AND EXISTS (
                    SELECT 1 FROM billing.actions a
                    WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
                      AND a.intent_type = 'subscription_collection'
                      AND a.status IN ('in_flight', 'unknown_needs_verify')
                      AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
                )),
                false,
                (s.collection_policy <> 'engine' AND sqlc.arg(suspend_during_dunning)::boolean),
                sqlc.arg(suspend_when_held)::boolean,
                sqlc.arg(at_time)::timestamptz
            ) AS w_end,
            (
                SELECT (
                    SELECT min(rp.access_revoked_at) FROM billing.payments rp
                    WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                      AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                      AND rp.deleted_at IS NULL AND rp.access_revoked_at IS NOT NULL
                )
                FROM billing.invoices o
                JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
                WHERE o.merchant_id = s.merchant_id AND o.customer_id = s.customer_id
                  AND o.status = 'paid' AND l.source IS NULL AND l.product_id = si.product_id AND l.amount >= 0
                  AND COALESCE(o.subscription_id, l.subscription_id) = s.id
                ORDER BY COALESCE(l.service_ends_at, o.period_ends_at, o.completed_at, o.created_at) DESC, o.created_at DESC, o.id DESC
                LIMIT 1
            ) AS access_revoked_at
    ) raw
    CROSS JOIN LATERAL (
        -- Engine grace is split at recorded policy changes.
        SELECT raw.w_start,
               LEAST(raw.w_end, s.grace_cutoff_at,
                     CASE WHEN s.collection_policy = 'engine' AND s.status = 'past_due'
                                AND raw.w_end = 'infinity'::timestamptz THEN s.current_period_ends_at END, raw.access_revoked_at) AS w_end
        WHERE raw.w_end IS NOT NULL AND NOT closed_case.was_past_due
        UNION ALL
        SELECT GREATEST(raw.w_start, s.current_period_ends_at, span.starts_at),
               LEAST(raw.w_end, s.grace_cutoff_at, s.canceled_at, s.ended_at, span.ends_at, raw.access_revoked_at)
        FROM dunning_spans span
        WHERE s.collection_policy = 'engine' AND (s.status = 'past_due' OR closed_case.was_past_due)
          AND raw.w_start IS NOT NULL AND raw.w_end = 'infinity'::timestamptz AND NOT span.suspend
    ) d
    CROSS JOIN LATERAL unnest(p.entitlements) AS k(key)
    WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid
      AND si.customer_id = sqlc.arg(customer_id)::uuid
      AND si.removed_at IS NULL
      AND p.entitlements && sqlc.arg(entitlements)::text[]
      AND k.key = ANY(sqlc.arg(entitlements)::text[])
      AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
    UNION ALL
    SELECT k.key AS entitlement,
           ls.line_start AS starts_at,
           least(
               le.raw_end,
               (
                   SELECT min(rp.access_revoked_at) FROM billing.payments rp
                   WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                     AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                     AND rp.deleted_at IS NULL AND rp.access_revoked_at IS NOT NULL
               ),
               COALESCE(l.service_ended_at, 'infinity'::timestamptz),
               COALESCE(le.superseded_at, 'infinity'::timestamptz),
               CASE
                   WHEN s.status = 'ended' AND s.end_reason = 'chargeback'
                       THEN COALESCE(s.canceled_at, s.ended_at, 'infinity'::timestamptz)
                   WHEN s.status = 'ended' AND s.ended_at IS NOT NULL
                        AND s.end_reason IS DISTINCT FROM 'upgrade'
                        AND NOT (s.current_period_ends_at IS NOT NULL AND s.ended_at >= s.current_period_ends_at AND l.access_duration_hours IS NOT NULL AND l.access_duration_hours > 0)
                       THEN s.ended_at
                   ELSE 'infinity'::timestamptz
               END,
               sqlc.arg(at_time)::timestamptz
           ) AS ends_at
    FROM billing.invoice_lines l
    JOIN billing.products p ON p.merchant_id = l.merchant_id AND p.id = l.product_id
    JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id AND o.status = 'paid'
    JOIN billing.subscriptions s
      ON s.merchant_id = l.merchant_id AND s.id = COALESCE(o.subscription_id, l.subscription_id) AND s.deleted_at IS NULL
    LEFT JOIN billing.subscription_changes pt
      ON pt.merchant_id = o.merchant_id AND pt.subscription_id = s.id AND pt.kind = 'terms' AND pt.from_source = 'order:' || o.id::text
    CROSS JOIN LATERAL (
        SELECT COALESCE(o.period_starts_at, l.service_starts_at, s.started_at) AS line_start
    ) ls
    CROSS JOIN LATERAL (
        SELECT billing.derive_invoice_line_end(
            COALESCE(o.subscription_bill_kind, ''), ls.line_start, o.period_ends_at, l.service_ends_at,
            l.billing_interval_months, l.billing_interval_hours, l.access_duration_hours,
            l.provider_access_default, s.calendar_anchor_at, pt.from_due_at,
            CASE WHEN s.terms_source = 'order:' || o.id::text THEN s.terms_due_at END
        ) AS raw_end,
        (SELECT min(sc.occurred_at)
         FROM billing.subscription_changes sc
         JOIN billing.prices tp ON tp.merchant_id = sc.merchant_id AND tp.id = sc.to_price_id
         WHERE sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id
           AND sc.kind IN ('price', 'item_updated')
           AND sc.occurred_at >= ls.line_start
           AND tp.product_id <> l.product_id
           AND (
               (sc.kind = 'price' AND (l.subscription_item_id IS NULL OR EXISTS (
                   SELECT 1 FROM billing.subscription_items si_p
                   WHERE si_p.merchant_id = l.merchant_id AND si_p.id = l.subscription_item_id AND si_p.is_primary
               )))
               OR (sc.kind = 'item_updated' AND sc.subscription_item_id = l.subscription_item_id)
           )) AS superseded_at
    ) le
    CROSS JOIN LATERAL unnest(p.entitlements) AS k(key)
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
      AND l.customer_id = sqlc.arg(customer_id)::uuid
      AND l.product_id IS NOT NULL AND l.source IS NULL AND l.amount >= 0
      AND COALESCE(o.subscription_id, l.subscription_id) IS NOT NULL
      AND p.entitlements && sqlc.arg(entitlements)::text[]
      AND k.key = ANY(sqlc.arg(entitlements)::text[])
      AND ls.line_start IS NOT NULL AND le.raw_end IS NOT NULL
      AND NOT (s.status = 'ended' AND s.ended_at IS NOT NULL AND s.end_reason IS DISTINCT FROM 'upgrade'
               AND ls.line_start >= s.ended_at)
), merged AS (
    SELECT entitlement, range_agg(tstzrange(starts_at, ends_at, '[)')) AS held
    FROM windows WHERE starts_at < ends_at
    GROUP BY entitlement
), durations AS (
    SELECT merged.entitlement,
           floor(sum(extract(epoch FROM (upper(w.span) - lower(w.span)))))::bigint AS seconds
    FROM merged CROSS JOIN LATERAL unnest(merged.held) AS w(span)
    GROUP BY merged.entitlement
)
SELECT requested.entitlement::text AS entitlement, coalesce(durations.seconds, 0)::bigint AS seconds
FROM unnest(sqlc.arg(entitlements)::text[]) AS requested(entitlement)
LEFT JOIN durations ON durations.entitlement = requested.entitlement
ORDER BY requested.entitlement
LIMIT cardinality(sqlc.arg(entitlements)::text[]);
