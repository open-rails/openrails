-- Derived entitlements: a customer holds a key at an instant when a live
-- independent product_access window, a live/grace subscription item, or a paid
-- subscription invoice line covers it and the product grants the key now
-- (products.entitlements). Nothing per customer stores keys.

-- name: CheckDerivedEntitlements :many
-- Which of the keys each customer holds, with the most seats a live window
-- gives (0: none per seat): one row per (customer, key) held, at most
-- row_limit (customers x keys). Key-first: for each pair, the products
-- granting the key, then the customer's live windows of each. Each level
-- aggregates, so neither is flattened into a join the planner could start
-- from every window the customer holds instead.
SELECT c.customer_id::uuid AS customer_id, k.key::text AS entitlement, COALESCE(held.quantity, 0)::int AS quantity
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(customer_id)
CROSS JOIN unnest(sqlc.arg(entitlements)::text[]) AS k(key)
CROSS JOIN LATERAL (
    SELECT count(*) AS products, max(w.quantity) AS quantity
    FROM billing.products p
    CROSS JOIN LATERAL (
        SELECT count(*) AS windows, max(win.quantity) AS quantity
        FROM (
            SELECT pa.quantity
            FROM billing.product_access pa
            WHERE pa.merchant_id = p.merchant_id AND pa.customer_id = c.customer_id AND pa.product_id = p.id
              AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
              AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
              AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)
            UNION ALL
            SELECT si.quantity
            FROM billing.subscription_items si
            JOIN billing.subscriptions s
              ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
             AND s.deleted_at IS NULL
             AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > sqlc.arg(at_time)::timestamptz))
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
                    CASE WHEN book.as_of IS NOT NULL
                              AND (s.status = 'ended' OR s.current_period_starts_at IS NULL OR s.current_period_ends_at IS NULL)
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
                                          AND (bh.ends_at IS NULL OR bh.ends_at >= book.as_of)))
                        ELSE true END,
                        (s.collection_policy = 'engine' AND s.status = 'active' AND sqlc.arg(suspend_when_held)::boolean AND EXISTS (
                            SELECT 1 FROM billing.actions a
                            WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
                              AND a.intent_type = 'subscription_collection'
                              AND a.status IN ('in_flight', 'unknown_needs_verify')
                              AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
                        )),
                        COALESCE((
                            SELECT EXISTS (
                                SELECT 1 FROM billing.payments rp
                                WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                                  AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                                  AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at_time)::timestamptz
                            )
                            FROM billing.invoices o
                            JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
                            WHERE o.merchant_id = s.merchant_id AND o.customer_id = s.customer_id
                              AND o.status = 'paid' AND l.source IS NULL AND l.product_id = si.product_id AND l.amount >= 0
                              AND COALESCE(o.subscription_id, l.subscription_id) = s.id
                            ORDER BY COALESCE(l.service_ends_at, o.period_ends_at, o.completed_at, o.created_at) DESC, o.created_at DESC, o.id DESC
                            LIMIT 1
                        ), false),
                        (s.collection_policy <> 'engine' AND sqlc.arg(suspend_during_dunning)::boolean),
                        sqlc.arg(suspend_when_held)::boolean,
                        sqlc.arg(at_time)::timestamptz
                    ) AS w_end
            ) raw
            CROSS JOIN LATERAL (
                -- Engine grace is split at recorded policy changes.
                SELECT raw.w_start,
                       LEAST(raw.w_end, s.grace_cutoff_at,
                             CASE WHEN s.collection_policy = 'engine' AND s.status = 'past_due'
                                        AND raw.w_end = 'infinity'::timestamptz THEN s.current_period_ends_at END) AS w_end
                WHERE raw.w_end IS NOT NULL AND NOT closed_case.was_past_due
                UNION ALL
                SELECT GREATEST(raw.w_start, s.current_period_ends_at, span.starts_at),
                       LEAST(raw.w_end, s.grace_cutoff_at, s.canceled_at, s.ended_at, span.ends_at)
                FROM (
                    SELECT starts_at, lead(starts_at) OVER (ORDER BY starts_at, id) AS ends_at, suspend
                    FROM (
                        SELECT id, occurred_at AS starts_at,
                               COALESCE(changes->'fields'->'dunning_policy'->'after'->>'access_during_dunning' = 'suspend', false) AS suspend
                        FROM billing.merchant_config_changes
                        WHERE merchant_id = s.merchant_id AND object_type = 'merchant' AND object_id = s.merchant_id::text
                          AND (action IN ('create', 'delete') OR changes->'fields' ? 'dunning_policy')
                        UNION ALL
                        -- Use the caller's policy before the first recorded document.
                        SELECT NULL::uuid, '-infinity'::timestamptz, sqlc.arg(suspend_during_dunning)::boolean
                    ) policy
                ) span
                WHERE s.collection_policy = 'engine' AND (s.status = 'past_due' OR closed_case.was_past_due)
                  AND raw.w_start IS NOT NULL AND raw.w_end = 'infinity'::timestamptz AND NOT span.suspend
                  AND (span.ends_at IS NULL OR span.ends_at > sqlc.arg(at_time)::timestamptz)
            ) d
            WHERE si.merchant_id = p.merchant_id AND si.customer_id = c.customer_id AND si.product_id = p.id
              AND si.removed_at IS NULL
              AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
              AND d.w_start <= sqlc.arg(at_time)::timestamptz
              AND d.w_end > sqlc.arg(at_time)::timestamptz
              AND d.w_start < d.w_end
            UNION ALL
            SELECT l.quantity
            FROM billing.invoice_lines l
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
            CROSS JOIN LATERAL (
                SELECT LEAST(
                    le.raw_end,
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
                    END
                ) AS eff_end
            ) ef
            WHERE l.merchant_id = p.merchant_id AND l.customer_id = c.customer_id AND l.product_id = p.id
              AND l.source IS NULL AND l.amount >= 0
              AND COALESCE(o.subscription_id, l.subscription_id) IS NOT NULL
              AND NOT (
                  s.status IN ('active', 'past_due')
                  AND sqlc.arg(at_time)::timestamptz >= COALESCE(s.current_period_starts_at, s.started_at, s.created_at)
                  AND EXISTS (
                      SELECT 1 FROM billing.subscription_items si_cur
                      WHERE si_cur.merchant_id = s.merchant_id AND si_cur.subscription_id = s.id
                        AND si_cur.product_id = l.product_id AND si_cur.removed_at IS NULL
                  )
              )
              AND NOT EXISTS (
                  SELECT 1 FROM billing.payments rp
                  WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                    AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                    AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at_time)::timestamptz
              )
              AND ls.line_start IS NOT NULL AND le.raw_end IS NOT NULL
              AND NOT (s.status = 'ended' AND s.ended_at IS NOT NULL AND s.end_reason IS DISTINCT FROM 'upgrade'
                       AND ls.line_start >= s.ended_at)
              AND ls.line_start <= sqlc.arg(at_time)::timestamptz
              AND ef.eff_end > sqlc.arg(at_time)::timestamptz
              AND ls.line_start < ef.eff_end
        ) win
    ) w
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.entitlements @> ARRAY[k.key]::text[]
      AND w.windows > 0
) held
WHERE held.products > 0
LIMIT sqlc.arg(row_limit)::int;

-- name: CheckDerivedEntitlementsWithBoundary :many
-- For each exact key, answer access, seats, and the next possible change in
-- one snapshot: the earliest start or end among the customer's windows of
-- the products granting the key. A boundary equal to at_time means that no
-- future boundary exists. Key-first, as CheckDerivedEntitlements.
SELECT k.key::text AS entitlement, held.allowed, held.quantity, held.valid_until
FROM unnest(sqlc.arg(entitlements)::text[]) AS k(key)
CROSS JOIN LATERAL (
    SELECT COALESCE(bool_or(w.allowed), false)::boolean AS allowed,
           COALESCE(max(w.quantity), 0)::int AS quantity,
           COALESCE(min(w.valid_until), sqlc.arg(at_time)::timestamptz) AS valid_until
    FROM billing.products p
    CROSS JOIN LATERAL (
        SELECT count(*) FILTER (WHERE win.starts_at <= sqlc.arg(at_time)::timestamptz) > 0 AS allowed,
               max(win.quantity) FILTER (WHERE win.starts_at <= sqlc.arg(at_time)::timestamptz) AS quantity,
               min(CASE WHEN win.starts_at > sqlc.arg(at_time)::timestamptz THEN win.starts_at
                        WHEN win.ends_at IS NOT NULL AND win.ends_at < 'infinity'::timestamptz THEN win.ends_at END) AS valid_until
        FROM (
            SELECT pa.starts_at, pa.ends_at, pa.quantity
            FROM billing.product_access pa
            WHERE pa.merchant_id = p.merchant_id AND pa.customer_id = sqlc.arg(customer_id)::uuid AND pa.product_id = p.id
              AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
              AND (pa.ends_at IS NULL OR (pa.ends_at > sqlc.arg(at_time)::timestamptz AND pa.ends_at > pa.starts_at))
            UNION ALL
            SELECT d.w_start AS starts_at,
                   CASE WHEN d.w_end < 'infinity'::timestamptz THEN d.w_end END AS ends_at,
                   si.quantity
            FROM billing.subscription_items si
            JOIN billing.subscriptions s
              ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
             AND s.deleted_at IS NULL
             AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > sqlc.arg(at_time)::timestamptz))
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
                    CASE WHEN book.as_of IS NOT NULL
                              AND (s.status = 'ended' OR s.current_period_starts_at IS NULL OR s.current_period_ends_at IS NULL)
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
                                          AND (bh.ends_at IS NULL OR bh.ends_at >= book.as_of)))
                        ELSE true END,
                        (s.collection_policy = 'engine' AND s.status = 'active' AND sqlc.arg(suspend_when_held)::boolean AND EXISTS (
                            SELECT 1 FROM billing.actions a
                            WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
                              AND a.intent_type = 'subscription_collection'
                              AND a.status IN ('in_flight', 'unknown_needs_verify')
                              AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
                        )),
                        COALESCE((
                            SELECT EXISTS (
                                SELECT 1 FROM billing.payments rp
                                WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                                  AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                                  AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at_time)::timestamptz
                            )
                            FROM billing.invoices o
                            JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
                            WHERE o.merchant_id = s.merchant_id AND o.customer_id = s.customer_id
                              AND o.status = 'paid' AND l.source IS NULL AND l.product_id = si.product_id AND l.amount >= 0
                              AND COALESCE(o.subscription_id, l.subscription_id) = s.id
                            ORDER BY COALESCE(l.service_ends_at, o.period_ends_at, o.completed_at, o.created_at) DESC, o.created_at DESC, o.id DESC
                            LIMIT 1
                        ), false),
                        (s.collection_policy <> 'engine' AND sqlc.arg(suspend_during_dunning)::boolean),
                        sqlc.arg(suspend_when_held)::boolean,
                        sqlc.arg(at_time)::timestamptz
                    ) AS w_end
            ) raw
            CROSS JOIN LATERAL (
                -- Engine grace is split at recorded policy changes.
                SELECT raw.w_start,
                       LEAST(raw.w_end, s.grace_cutoff_at,
                             CASE WHEN s.collection_policy = 'engine' AND s.status = 'past_due'
                                        AND raw.w_end = 'infinity'::timestamptz THEN s.current_period_ends_at END) AS w_end
                WHERE raw.w_end IS NOT NULL AND NOT closed_case.was_past_due
                UNION ALL
                SELECT GREATEST(raw.w_start, s.current_period_ends_at, span.starts_at),
                       LEAST(raw.w_end, s.grace_cutoff_at, s.canceled_at, s.ended_at, span.ends_at)
                FROM (
                    SELECT starts_at, lead(starts_at) OVER (ORDER BY starts_at, id) AS ends_at, suspend
                    FROM (
                        SELECT id, occurred_at AS starts_at,
                               COALESCE(changes->'fields'->'dunning_policy'->'after'->>'access_during_dunning' = 'suspend', false) AS suspend
                        FROM billing.merchant_config_changes
                        WHERE merchant_id = s.merchant_id AND object_type = 'merchant' AND object_id = s.merchant_id::text
                          AND (action IN ('create', 'delete') OR changes->'fields' ? 'dunning_policy')
                        UNION ALL
                        -- Use the caller's policy before the first recorded document.
                        SELECT NULL::uuid, '-infinity'::timestamptz, sqlc.arg(suspend_during_dunning)::boolean
                    ) policy
                ) span
                WHERE s.collection_policy = 'engine' AND (s.status = 'past_due' OR closed_case.was_past_due)
                  AND raw.w_start IS NOT NULL AND raw.w_end = 'infinity'::timestamptz AND NOT span.suspend
                  AND (span.ends_at IS NULL OR span.ends_at > sqlc.arg(at_time)::timestamptz)
            ) d
            WHERE si.merchant_id = p.merchant_id AND si.customer_id = sqlc.arg(customer_id)::uuid AND si.product_id = p.id
              AND si.removed_at IS NULL
              AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
              AND d.w_end > sqlc.arg(at_time)::timestamptz
              AND d.w_end > d.w_start
            UNION ALL
            SELECT ls.line_start AS starts_at,
                   CASE WHEN ef.eff_end < 'infinity'::timestamptz THEN ef.eff_end END AS ends_at,
                   l.quantity
            FROM billing.invoice_lines l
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
            CROSS JOIN LATERAL (
                SELECT LEAST(
                    le.raw_end,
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
                    END
                ) AS eff_end
            ) ef
            WHERE l.merchant_id = p.merchant_id AND l.customer_id = sqlc.arg(customer_id)::uuid AND l.product_id = p.id
              AND l.source IS NULL AND l.amount >= 0
              AND COALESCE(o.subscription_id, l.subscription_id) IS NOT NULL
              AND NOT (
                  s.status IN ('active', 'past_due')
                  AND sqlc.arg(at_time)::timestamptz >= COALESCE(s.current_period_starts_at, s.started_at, s.created_at)
                  AND EXISTS (
                      SELECT 1 FROM billing.subscription_items si_cur
                      WHERE si_cur.merchant_id = s.merchant_id AND si_cur.subscription_id = s.id
                        AND si_cur.product_id = l.product_id AND si_cur.removed_at IS NULL
                  )
              )
              AND NOT EXISTS (
                  SELECT 1 FROM billing.payments rp
                  WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                    AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                    AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at_time)::timestamptz
              )
              AND ls.line_start IS NOT NULL AND le.raw_end IS NOT NULL
              AND NOT (s.status = 'ended' AND s.ended_at IS NOT NULL AND s.end_reason IS DISTINCT FROM 'upgrade'
                       AND ls.line_start >= s.ended_at)
              AND ef.eff_end > sqlc.arg(at_time)::timestamptz
              AND ef.eff_end > ls.line_start
        ) win
    ) w
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.entitlements @> ARRAY[k.key]::text[]
) held;

-- name: ListDerivedEntitlementsPage :many
-- One keyset page of the keys customers hold at at_time, with the most seats
-- a live window gives (0: none per seat), in (customer, key) byte order: after (after_customer, after_key), from low_key and below
-- before_key ('' is unbounded). Customer-first, one probe per held product:
-- its row by primary key, then its keys in range. Callers plan it for their
-- parameters (a generic plan prices a 3-product and a 50,000-product
-- customer alike).
WITH owned AS MATERIALIZED (
    SELECT u.customer_id, u.product_id, max(u.quantity) AS quantity
    FROM (
        SELECT pa.customer_id, pa.product_id, pa.quantity
        FROM billing.product_access pa
        WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = ANY (sqlc.arg(customer_ids)::uuid[])
          AND pa.customer_id >= sqlc.arg(after_customer)::uuid
          AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
          AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
          AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)
        UNION ALL
        SELECT si.customer_id, si.product_id, si.quantity
        FROM billing.subscription_items si
        JOIN billing.subscriptions s
          ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
         AND s.deleted_at IS NULL
         AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > sqlc.arg(at_time)::timestamptz))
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
                CASE WHEN book.as_of IS NOT NULL
                              AND (s.status = 'ended' OR s.current_period_starts_at IS NULL OR s.current_period_ends_at IS NULL)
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
                                      AND (bh.ends_at IS NULL OR bh.ends_at >= book.as_of)))
                    ELSE true END,
                    (s.collection_policy = 'engine' AND s.status = 'active' AND sqlc.arg(suspend_when_held)::boolean AND EXISTS (
                        SELECT 1 FROM billing.actions a
                        WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
                          AND a.intent_type = 'subscription_collection'
                          AND a.status IN ('in_flight', 'unknown_needs_verify')
                          AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
                    )),
                    COALESCE((
                        SELECT EXISTS (
                            SELECT 1 FROM billing.payments rp
                            WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                              AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                              AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at_time)::timestamptz
                        )
                        FROM billing.invoices o
                        JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
                        WHERE o.merchant_id = s.merchant_id AND o.customer_id = s.customer_id
                          AND o.status = 'paid' AND l.source IS NULL AND l.product_id = si.product_id AND l.amount >= 0
                          AND COALESCE(o.subscription_id, l.subscription_id) = s.id
                        ORDER BY COALESCE(l.service_ends_at, o.period_ends_at, o.completed_at, o.created_at) DESC, o.created_at DESC, o.id DESC
                        LIMIT 1
                    ), false),
                    (s.collection_policy <> 'engine' AND sqlc.arg(suspend_during_dunning)::boolean),
                    sqlc.arg(suspend_when_held)::boolean,
                    sqlc.arg(at_time)::timestamptz
                ) AS w_end
        ) raw
        CROSS JOIN LATERAL (
            -- Engine grace is split at recorded policy changes.
            SELECT raw.w_start,
                   LEAST(raw.w_end, s.grace_cutoff_at,
                         CASE WHEN s.collection_policy = 'engine' AND s.status = 'past_due'
                                    AND raw.w_end = 'infinity'::timestamptz THEN s.current_period_ends_at END) AS w_end
            WHERE raw.w_end IS NOT NULL AND NOT closed_case.was_past_due
            UNION ALL
            SELECT GREATEST(raw.w_start, s.current_period_ends_at, span.starts_at),
                   LEAST(raw.w_end, s.grace_cutoff_at, s.canceled_at, s.ended_at, span.ends_at)
            FROM (
                SELECT starts_at, lead(starts_at) OVER (ORDER BY starts_at, id) AS ends_at, suspend
                FROM (
                    SELECT id, occurred_at AS starts_at,
                           COALESCE(changes->'fields'->'dunning_policy'->'after'->>'access_during_dunning' = 'suspend', false) AS suspend
                    FROM billing.merchant_config_changes
                    WHERE merchant_id = s.merchant_id AND object_type = 'merchant' AND object_id = s.merchant_id::text
                      AND (action IN ('create', 'delete') OR changes->'fields' ? 'dunning_policy')
                    UNION ALL
                    -- Use the caller's policy before the first recorded document.
                    SELECT NULL::uuid, '-infinity'::timestamptz, sqlc.arg(suspend_during_dunning)::boolean
                ) policy
            ) span
            WHERE s.collection_policy = 'engine' AND (s.status = 'past_due' OR closed_case.was_past_due)
              AND raw.w_start IS NOT NULL AND raw.w_end = 'infinity'::timestamptz AND NOT span.suspend
              AND (span.ends_at IS NULL OR span.ends_at > sqlc.arg(at_time)::timestamptz)
        ) d
        WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid AND si.customer_id = ANY (sqlc.arg(customer_ids)::uuid[])
          AND si.customer_id >= sqlc.arg(after_customer)::uuid
          AND si.removed_at IS NULL
          AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
          AND d.w_start <= sqlc.arg(at_time)::timestamptz
          AND d.w_end > sqlc.arg(at_time)::timestamptz
          AND d.w_start < d.w_end
        UNION ALL
        SELECT l.customer_id, l.product_id, l.quantity
        FROM billing.invoice_lines l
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
        CROSS JOIN LATERAL (
            SELECT LEAST(
                le.raw_end,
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
                END
            ) AS eff_end
        ) ef
        WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.customer_id = ANY (sqlc.arg(customer_ids)::uuid[])
          AND l.customer_id >= sqlc.arg(after_customer)::uuid
          AND l.product_id IS NOT NULL AND l.source IS NULL AND l.amount >= 0
          AND COALESCE(o.subscription_id, l.subscription_id) IS NOT NULL
          AND NOT (
              s.status IN ('active', 'past_due')
              AND sqlc.arg(at_time)::timestamptz >= COALESCE(s.current_period_starts_at, s.started_at, s.created_at)
              AND EXISTS (
                  SELECT 1 FROM billing.subscription_items si_cur
                  WHERE si_cur.merchant_id = s.merchant_id AND si_cur.subscription_id = s.id
                    AND si_cur.product_id = l.product_id AND si_cur.removed_at IS NULL
              )
          )
          AND NOT EXISTS (
              SELECT 1 FROM billing.payments rp
              WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at_time)::timestamptz
          )
          AND ls.line_start IS NOT NULL AND le.raw_end IS NOT NULL
          AND NOT (s.status = 'ended' AND s.ended_at IS NOT NULL AND s.end_reason IS DISTINCT FROM 'upgrade'
                   AND ls.line_start >= s.ended_at)
          AND ls.line_start <= sqlc.arg(at_time)::timestamptz
          AND ef.eff_end > sqlc.arg(at_time)::timestamptz
          AND ls.line_start < ef.eff_end
    ) u
    GROUP BY u.customer_id, u.product_id
)
SELECT o.customer_id::uuid AS customer_id, k.entitlement::text AS entitlement, COALESCE(max(o.quantity), 0)::int AS quantity FROM owned o
CROSS JOIN LATERAL (
    SELECT e.key COLLATE "C" AS entitlement FROM billing.products p
    CROSS JOIN LATERAL unnest(p.entitlements) AS e(key)
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = o.product_id
      AND e.key COLLATE "C" >= sqlc.arg(low_key)::text
      AND e.key COLLATE "C" > CASE WHEN o.customer_id = sqlc.arg(after_customer)::uuid THEN sqlc.arg(after_key)::text ELSE '' END
      AND (sqlc.arg(before_key)::text = '' OR e.key COLLATE "C" < sqlc.arg(before_key)::text)
    ORDER BY 1
    LIMIT sqlc.arg(row_limit)::int
) k
GROUP BY 1, 2
ORDER BY 1, 2
LIMIT sqlc.arg(row_limit)::int;

-- name: ListDerivedEntitlementHolders :many
-- Find candidates in customer order from the product indexes. The limited
-- stream advances past candidates with no live window and merges the seats
-- from every source of access for each holder.
SELECT x.customer_id, COALESCE(max(x.quantity), 0)::int AS quantity
FROM billing.products p
CROSS JOIN LATERAL (
    SELECT candidate.customer_id, held.quantity
    FROM (
        SELECT DISTINCT ON (c.customer_id) c.customer_id
        FROM (
            (SELECT pa.customer_id FROM billing.product_access pa
             WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.product_id = p.id
               AND (pa.product_id, pa.customer_id) > (p.id, sqlc.arg(after_id)::uuid)
               AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
               AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
               AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)
             ORDER BY pa.customer_id)
            UNION ALL
            (SELECT si.customer_id FROM billing.subscription_items si
             WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid AND si.product_id = p.id
               AND (si.product_id, si.customer_id) > (p.id, sqlc.arg(after_id)::uuid) AND si.removed_at IS NULL
             ORDER BY si.customer_id)
            UNION ALL
            (SELECT l.customer_id FROM billing.invoice_lines l
             WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.product_id = p.id
               AND (l.product_id, l.customer_id) > (p.id, sqlc.arg(after_id)::uuid) AND l.source IS NULL AND l.amount >= 0
               AND (l.service_ended_at IS NULL OR l.service_ended_at > sqlc.arg(at_time)::timestamptz)
             ORDER BY l.customer_id)
        ) c
        ORDER BY c.customer_id
    ) candidate
    CROSS JOIN LATERAL (
        SELECT max(w.quantity) AS quantity
        FROM (
            SELECT pa.quantity
            FROM billing.product_access pa
            WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.product_id = p.id
              AND pa.customer_id = candidate.customer_id
              AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
              AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
              AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)
            UNION ALL
            SELECT si.quantity
            FROM billing.subscription_items si
            JOIN billing.subscriptions s
              ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
             AND s.deleted_at IS NULL
             AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > sqlc.arg(at_time)::timestamptz))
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
                    CASE WHEN book.as_of IS NOT NULL
                              AND (s.status = 'ended' OR s.current_period_starts_at IS NULL OR s.current_period_ends_at IS NULL)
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
                                          AND (bh.ends_at IS NULL OR bh.ends_at >= book.as_of)))
                        ELSE true END,
                        (s.collection_policy = 'engine' AND s.status = 'active' AND sqlc.arg(suspend_when_held)::boolean AND EXISTS (
                            SELECT 1 FROM billing.actions a
                            WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
                              AND a.intent_type = 'subscription_collection'
                              AND a.status IN ('in_flight', 'unknown_needs_verify')
                              AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
                        )),
                        COALESCE((
                            SELECT EXISTS (
                                SELECT 1 FROM billing.payments rp
                                WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                                  AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                                  AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at_time)::timestamptz
                            )
                            FROM billing.invoice_lines l
                            JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.customer_id = l.customer_id AND o.id = l.invoice_id
                            WHERE l.merchant_id = s.merchant_id AND l.customer_id = s.customer_id
                              AND o.status = 'paid' AND l.source IS NULL AND l.product_id = si.product_id AND l.amount >= 0
                              AND COALESCE(o.subscription_id, l.subscription_id) = s.id
                            ORDER BY COALESCE(l.service_ends_at, o.period_ends_at, o.completed_at, o.created_at) DESC, o.created_at DESC, o.id DESC
                            LIMIT 1
                        ), false),
                        (s.collection_policy <> 'engine' AND sqlc.arg(suspend_during_dunning)::boolean),
                        sqlc.arg(suspend_when_held)::boolean,
                        sqlc.arg(at_time)::timestamptz
                    ) AS w_end
                OFFSET 0
            ) raw
            CROSS JOIN LATERAL (
                -- Engine grace is split at recorded policy changes.
                SELECT raw.w_start,
                       LEAST(raw.w_end, s.grace_cutoff_at,
                             CASE WHEN s.collection_policy = 'engine' AND s.status = 'past_due'
                                        AND raw.w_end = 'infinity'::timestamptz THEN s.current_period_ends_at END) AS w_end
                WHERE raw.w_end IS NOT NULL AND NOT closed_case.was_past_due
                UNION ALL
                SELECT GREATEST(raw.w_start, s.current_period_ends_at, span.starts_at),
                       LEAST(raw.w_end, s.grace_cutoff_at, s.canceled_at, s.ended_at, span.ends_at)
                FROM (
                    SELECT starts_at, lead(starts_at) OVER (ORDER BY starts_at, id) AS ends_at, suspend
                    FROM (
                        SELECT id, occurred_at AS starts_at,
                               COALESCE(changes->'fields'->'dunning_policy'->'after'->>'access_during_dunning' = 'suspend', false) AS suspend
                        FROM billing.merchant_config_changes
                        WHERE merchant_id = s.merchant_id AND object_type = 'merchant' AND object_id = s.merchant_id::text
                          AND (action IN ('create', 'delete') OR changes->'fields' ? 'dunning_policy')
                        UNION ALL
                        -- Use the caller's policy before the first recorded document.
                        SELECT NULL::uuid, '-infinity'::timestamptz, sqlc.arg(suspend_during_dunning)::boolean
                    ) policy
                ) span
                WHERE s.collection_policy = 'engine' AND (s.status = 'past_due' OR closed_case.was_past_due)
                  AND raw.w_start IS NOT NULL AND raw.w_end = 'infinity'::timestamptz AND NOT span.suspend
                  AND (span.ends_at IS NULL OR span.ends_at > sqlc.arg(at_time)::timestamptz)
            ) d
            WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid AND si.product_id = p.id AND si.customer_id = candidate.customer_id
              AND si.removed_at IS NULL
              AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
              AND d.w_start <= sqlc.arg(at_time)::timestamptz AND d.w_end > sqlc.arg(at_time)::timestamptz AND d.w_start < d.w_end
            UNION ALL
            SELECT l.quantity
            FROM billing.invoice_lines l
            JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id AND o.status = 'paid'
            JOIN billing.subscriptions s
              ON s.merchant_id = o.merchant_id AND s.id = COALESCE(o.subscription_id, l.subscription_id) AND s.deleted_at IS NULL
            LEFT JOIN billing.subscription_changes pt
              ON pt.merchant_id = o.merchant_id AND pt.subscription_id = s.id AND pt.kind = 'terms' AND pt.from_source = 'order:' || o.id::text
            CROSS JOIN LATERAL (SELECT COALESCE(o.period_starts_at, l.service_starts_at, s.started_at) AS line_start) ls
            CROSS JOIN LATERAL (
                SELECT billing.derive_invoice_line_end(
                    COALESCE(o.subscription_bill_kind, ''), ls.line_start, o.period_ends_at, l.service_ends_at,
                    l.billing_interval_months, l.billing_interval_hours, l.access_duration_hours,
                    l.provider_access_default, s.calendar_anchor_at, pt.from_due_at,
                    CASE WHEN s.terms_source = 'order:' || o.id::text THEN s.terms_due_at END
                ) AS raw_end
                WHERE ls.line_start <= sqlc.arg(at_time)::timestamptz
                  AND NOT (s.status = 'ended' AND s.ended_at IS NOT NULL AND s.end_reason IS DISTINCT FROM 'upgrade'
                           AND ls.line_start >= s.ended_at)
                  AND LEAST(l.service_ended_at, CASE
                      WHEN s.status = 'ended' AND s.end_reason = 'chargeback'
                          THEN COALESCE(s.canceled_at, s.ended_at, 'infinity'::timestamptz)
                      WHEN s.status = 'ended' AND s.ended_at IS NOT NULL
                           AND s.end_reason IS DISTINCT FROM 'upgrade'
                           AND NOT (s.current_period_ends_at IS NOT NULL AND s.ended_at >= s.current_period_ends_at AND l.access_duration_hours IS NOT NULL AND l.access_duration_hours > 0)
                          THEN s.ended_at
                      ELSE 'infinity'::timestamptz
                  END) > sqlc.arg(at_time)::timestamptz
                  -- A valid invoice period end takes precedence unless the line has its own duration.
                  AND (o.period_ends_at IS NULL OR o.period_ends_at <= ls.line_start
                       OR o.period_ends_at > sqlc.arg(at_time)::timestamptz OR l.access_duration_hours > 0)
                  AND NOT (
                      s.status IN ('active', 'past_due')
                      AND sqlc.arg(at_time)::timestamptz >= COALESCE(s.current_period_starts_at, s.started_at, s.created_at)
                      AND EXISTS (
                          SELECT 1 FROM billing.subscription_items si_cur
                          WHERE si_cur.merchant_id = s.merchant_id AND si_cur.subscription_id = s.id
                            AND si_cur.product_id = l.product_id AND si_cur.removed_at IS NULL
                      )
                  )
                OFFSET 0
            ) le
            WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.product_id = p.id AND l.customer_id = candidate.customer_id
              AND l.source IS NULL AND l.amount >= 0
              AND CASE WHEN le.raw_end > sqlc.arg(at_time)::timestamptz THEN
                  NOT EXISTS (
                      SELECT 1 FROM billing.subscription_changes sc
                      JOIN billing.prices tp ON tp.merchant_id = sc.merchant_id AND tp.id = sc.to_price_id
                      WHERE sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id
                        AND sc.kind IN ('price', 'item_updated')
                        AND sc.occurred_at BETWEEN ls.line_start AND sqlc.arg(at_time)::timestamptz
                        AND tp.product_id <> l.product_id
                        AND (
                            (sc.kind = 'price' AND (l.subscription_item_id IS NULL OR EXISTS (
                                SELECT 1 FROM billing.subscription_items si_p
                                WHERE si_p.merchant_id = l.merchant_id AND si_p.id = l.subscription_item_id AND si_p.is_primary
                            )))
                            OR (sc.kind = 'item_updated' AND sc.subscription_item_id = l.subscription_item_id)
                        )
                  )
                  AND NOT EXISTS (
                      SELECT 1 FROM billing.payments rp
                      WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                        AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                        AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at_time)::timestamptz
                  )
              END
        ) w
        HAVING count(*) > 0
    ) held
    ORDER BY candidate.customer_id
    LIMIT sqlc.arg(row_limit)::int
) x
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.entitlements @> ARRAY[sqlc.arg(entitlement)::text]
GROUP BY 1
ORDER BY 1
LIMIT sqlc.arg(row_limit)::int;

-- name: ListGrantKeys :many
-- The keys catalog_grants give every customer. keys narrows to exact keys
-- when not empty; low_key and before_key ('' none) to a prefix's range.
SELECT k.key::text AS entitlement
FROM billing.catalog_grants g
CROSS JOIN LATERAL unnest(g.entitlements) AS k(key)
WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid
  AND g.superseded_at IS NULL
  AND (cardinality(sqlc.arg(keys)::text[]) = 0 OR k.key = ANY(sqlc.arg(keys)::text[]))
  AND k.key COLLATE "C" >= sqlc.arg(low_key)::text
  AND (sqlc.arg(before_key)::text = '' OR k.key COLLATE "C" < sqlc.arg(before_key)::text)
ORDER BY 1;
