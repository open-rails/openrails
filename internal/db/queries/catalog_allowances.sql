-- name: ListCatalogAllowances :many
SELECT l.key, COALESCE(l.meter_key, CASE WHEN l.rated_spend THEN 'rated-spend' ELSE '' END)::text AS meter_key, l.currency, l.amount, l.levels,
       l.usage_period_interval, l.usage_period_kind, l.overage, l.overrun,
       l.max_rollover_amount, l.min_rollover_amount, l.preserve_overage_at_reset, l.revision, l.created_at, l.updated_at
FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY l.key;

-- name: PageCatalogAllowances :many
SELECT l.key, COALESCE(l.meter_key, CASE WHEN l.rated_spend THEN 'rated-spend' ELSE '' END)::text AS meter_key, l.currency, l.amount, l.levels,
       l.usage_period_interval, l.usage_period_kind, l.overage, l.overrun,
       l.max_rollover_amount, l.min_rollover_amount, l.preserve_overage_at_reset, l.revision, l.created_at, l.updated_at
FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(after_key)::text IS NULL OR l.key > sqlc.narg(after_key)::text)
ORDER BY l.key
LIMIT sqlc.arg(fetch_limit)::int;

-- name: GetCatalogAllowance :one
SELECT l.key, COALESCE(l.meter_key, CASE WHEN l.rated_spend THEN 'rated-spend' ELSE '' END)::text AS meter_key, l.currency, l.amount, l.levels,
       l.usage_period_interval, l.usage_period_kind, l.overage, l.overrun,
       l.max_rollover_amount, l.min_rollover_amount, l.preserve_overage_at_reset, l.revision, l.created_at, l.updated_at
FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.key = sqlc.arg(allowance_key)::text;

-- name: UpsertCatalogAllowance :execrows
-- Writes an allowance and, when it is a versioned kind (overage = 'charge' or
-- a credit allowance) and has no version yet or its (amount, levels) changed,
-- records its revision in catalog_allowance_versions from effective_from.
WITH prev AS (
    SELECT v.amount, v.levels
    FROM billing.catalog_allowance_versions v
    WHERE v.merchant_id = sqlc.arg(merchant_id)::uuid
      AND v.allowance_key = sqlc.arg(allowance_key)::text
    ORDER BY v.revision DESC
    LIMIT 1
), up AS (
    INSERT INTO billing.catalog_allowances AS prior (merchant_id, key, meter_key, rated_spend, currency, amount, levels,
        usage_period_interval, usage_period_kind, overage, overrun, max_rollover_amount, min_rollover_amount, preserve_overage_at_reset)
    VALUES (
        sqlc.arg(merchant_id)::uuid, sqlc.arg(allowance_key)::text, sqlc.narg(meter_key)::text, sqlc.arg(rated_spend)::boolean, sqlc.narg(currency)::text,
        sqlc.arg(amount)::bigint, sqlc.arg(levels)::jsonb, sqlc.narg(usage_period_interval)::text, sqlc.narg(usage_period_kind)::text,
        sqlc.arg(overage)::text, sqlc.arg(overrun)::text, sqlc.arg(max_rollover_amount)::bigint,
        sqlc.arg(min_rollover_amount)::bigint, sqlc.arg(preserve_overage_at_reset)::boolean
    )
    ON CONFLICT (merchant_id, key) DO UPDATE SET
        meter_key = EXCLUDED.meter_key, rated_spend = EXCLUDED.rated_spend, currency = EXCLUDED.currency, amount = EXCLUDED.amount, levels = EXCLUDED.levels,
        usage_period_interval = EXCLUDED.usage_period_interval, usage_period_kind = EXCLUDED.usage_period_kind,
        overage = EXCLUDED.overage, overrun = EXCLUDED.overrun, max_rollover_amount = EXCLUDED.max_rollover_amount,
        min_rollover_amount = EXCLUDED.min_rollover_amount, preserve_overage_at_reset = EXCLUDED.preserve_overage_at_reset,
        updated_at = now(), revision = prior.revision + 1
    WHERE ROW(prior.meter_key, prior.rated_spend, prior.currency, prior.amount, prior.levels, prior.usage_period_interval,
            prior.usage_period_kind, prior.overage, prior.overrun, prior.max_rollover_amount, prior.min_rollover_amount, prior.preserve_overage_at_reset)
        IS DISTINCT FROM ROW(EXCLUDED.meter_key, EXCLUDED.rated_spend, EXCLUDED.currency, EXCLUDED.amount, EXCLUDED.levels, EXCLUDED.usage_period_interval,
            EXCLUDED.usage_period_kind, EXCLUDED.overage, EXCLUDED.overrun, EXCLUDED.max_rollover_amount,
            EXCLUDED.min_rollover_amount, EXCLUDED.preserve_overage_at_reset)
    RETURNING prior.merchant_id, prior.key, prior.revision, prior.amount, prior.levels, prior.overage, prior.meter_key, prior.rated_spend
), ver AS (
    INSERT INTO billing.catalog_allowance_versions (merchant_id, allowance_key, revision, amount, levels, effective_from)
    SELECT up.merchant_id, up.key, up.revision, up.amount, up.levels, sqlc.arg(effective_from)::timestamptz
    FROM up
    LEFT JOIN prev ON true
    WHERE (up.overage = 'charge' OR (up.meter_key IS NULL AND NOT up.rated_spend))
      AND (prev.amount IS NULL OR ROW(prev.amount, prev.levels) IS DISTINCT FROM ROW(up.amount, up.levels))
    RETURNING 1
)
SELECT up.revision FROM up LEFT JOIN ver ON true;

-- The versions of allowances among keys, by key and revision.
-- name: ListCatalogAllowanceVersions :many
SELECT allowance_key, amount, levels, effective_from
FROM billing.catalog_allowance_versions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND allowance_key = ANY(sqlc.arg(keys)::text[])
ORDER BY allowance_key, revision;

-- name: ListCatalogAllowancesUsingMeters :many
SELECT l.key FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.meter_key = ANY(sqlc.arg(meter_keys)::text[])
ORDER BY l.key;

-- The boolean entitlements the allowances' levels name that customers hold
-- at at, one row per customer and entitlement: every customer's
-- (default_entitlements), or a live window's product (excluding closed
-- historical grace windows landed from a book import). Each customer also has
-- one row with an empty entitlement: since is when its record began (the
-- epoch without one).
-- name: ListCustomersLevelEntitlements :many
WITH c AS (
    SELECT DISTINCT x.id FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS x(id)
), named AS (
    SELECT DISTINCT lv->>'entitlement' AS key
    FROM billing.catalog_allowances l CROSS JOIN LATERAL jsonb_array_elements(l.levels) AS lv
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND lv ? 'entitlement' AND jsonb_typeof(lv->'entitlement') = 'string'
), held AS (
    SELECT c.id AS customer_id, g.entitlements
    FROM c
    JOIN billing.catalog_grants g ON g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.superseded_at IS NULL
    UNION ALL
    SELECT pa.customer_id, p.entitlements
    FROM billing.product_access pa
    JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
      AND pa.source_type <> 'book_history'
      AND pa.starts_at <= sqlc.arg(at)::timestamptz
      AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at)::timestamptz)
    UNION ALL
    SELECT si.customer_id, p.entitlements
    FROM billing.subscription_items si
    JOIN billing.products p ON p.merchant_id = si.merchant_id AND p.id = si.product_id
    JOIN billing.subscriptions s
      ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
     AND s.deleted_at IS NULL
     AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > sqlc.arg(at)::timestamptz))
    LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
    -- fragment:begin sub_item_windows as_of=sqlc.arg(at)::timestamptz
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
        OFFSET 0
    ) closed_case
    CROSS JOIN LATERAL billing.project_sub_item_windows(
        CASE WHEN closed_case.was_past_due THEN 'past_due' ELSE s.status END,
        s.collection_policy, s.cancel_at_period_end,
        CASE WHEN NOT closed_case.was_past_due THEN s.canceled_at END,
        s.end_reason, s.ended_at, s.provider_read_at, NULL::timestamptz,
        si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
        s.calendar_anchor_at, si.is_primary,
        s.current_period_starts_at, s.current_period_ends_at, s.started_at, s.created_at,
        pr.billing_interval_months, pr.billing_interval_hours,
        s.book_access_as_of, s.book_access_keeps_grace,
        NULL::timestamptz, NULL::timestamptz,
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
                  AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at)::timestamptz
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
        sqlc.arg(at)::timestamptz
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
          AND (span.ends_at IS NULL OR span.ends_at > sqlc.arg(at)::timestamptz)
    ) d
    -- fragment:end sub_item_windows
    WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid AND si.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND si.removed_at IS NULL
      AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
      AND d.w_start <= sqlc.arg(at)::timestamptz AND d.w_end > sqlc.arg(at)::timestamptz AND d.w_start < d.w_end
    UNION ALL
    SELECT l.customer_id, p.entitlements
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
        OFFSET 0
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
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND l.product_id IS NOT NULL AND l.source IS NULL AND l.amount >= 0
      AND COALESCE(o.subscription_id, l.subscription_id) IS NOT NULL
      AND NOT (
          s.status IN ('active', 'past_due')
          AND sqlc.arg(at)::timestamptz >= COALESCE(s.current_period_starts_at, s.started_at, s.created_at)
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
            AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at)::timestamptz
      )
      AND ls.line_start IS NOT NULL AND le.raw_end IS NOT NULL
      AND NOT (s.status = 'ended' AND s.ended_at IS NOT NULL AND s.end_reason IS DISTINCT FROM 'upgrade'
               AND ls.line_start >= s.ended_at)
      AND ls.line_start <= sqlc.arg(at)::timestamptz AND ef.eff_end > sqlc.arg(at)::timestamptz AND ls.line_start < ef.eff_end
)
SELECT DISTINCT h.customer_id::uuid AS customer_id, n.key::text AS entitlement, 'epoch'::timestamptz AS since
FROM held h JOIN named n ON h.entitlements @> ARRAY[n.key]::text[]
UNION ALL
SELECT c.id::uuid, ''::text, COALESCE(cu.created_at, 'epoch'::timestamptz)::timestamptz
FROM c LEFT JOIN billing.customers cu ON cu.merchant_id = sqlc.arg(merchant_id)::uuid AND cu.id = c.id
ORDER BY 1, 2;

-- name: ListCustomersProductEntitlementIntervals :many
-- When customers' products gave them the boolean entitlements the
-- allowances' levels name, from held_from on: a product's access from its
-- start until it ended or was revoked (ends_at NULL: still). Closed
-- historical grace windows landed from a book import do not elevate levels.
WITH named AS (
    SELECT DISTINCT lv->>'entitlement' AS key
    FROM billing.catalog_allowances l CROSS JOIN LATERAL jsonb_array_elements(l.levels) AS lv
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND lv ? 'entitlement' AND jsonb_typeof(lv->'entitlement') = 'string'
), windows AS (
    SELECT pa.customer_id, pa.product_id, pa.starts_at, LEAST(pa.ends_at, pa.revoked_at) AS ends_at
    FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND pa.deleted_at IS NULL
      AND pa.source_type <> 'book_history'
      AND (LEAST(pa.ends_at, pa.revoked_at) IS NULL OR LEAST(pa.ends_at, pa.revoked_at) > sqlc.arg(held_from)::timestamptz)
    UNION ALL
    SELECT si.customer_id, si.product_id, d.w_start AS starts_at,
           CASE WHEN d.w_end < 'infinity'::timestamptz THEN d.w_end END AS ends_at
    FROM billing.subscription_items si
    JOIN billing.subscriptions s
      ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
     AND s.deleted_at IS NULL
     AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > sqlc.arg(held_from)::timestamptz))
    LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
    -- fragment:begin sub_item_windows as_of=sqlc.arg(now)::timestamptz mode=interval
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
        OFFSET 0
    ) closed_case
    CROSS JOIN LATERAL billing.project_sub_item_windows(
        CASE WHEN closed_case.was_past_due THEN 'past_due' ELSE s.status END,
        s.collection_policy, s.cancel_at_period_end,
        CASE WHEN NOT closed_case.was_past_due THEN s.canceled_at END,
        s.end_reason, s.ended_at, s.provider_read_at, NULL::timestamptz,
        si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
        s.calendar_anchor_at, si.is_primary,
        s.current_period_starts_at, s.current_period_ends_at, s.started_at, s.created_at,
        pr.billing_interval_months, pr.billing_interval_hours,
        s.book_access_as_of, s.book_access_keeps_grace,
        NULL::timestamptz, NULL::timestamptz,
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
        sqlc.arg(now)::timestamptz
    ) proj
    CROSS JOIN LATERAL (
        -- Fence so access_revoked_at is evaluated once per item.
        SELECT proj.w_start,
               proj.w_end,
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
        OFFSET 0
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
    ) d
    -- fragment:end sub_item_windows
    WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid AND si.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND si.removed_at IS NULL
      AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
      AND d.w_start < d.w_end
      AND d.w_end > sqlc.arg(held_from)::timestamptz
    UNION ALL
    SELECT l.customer_id, l.product_id, ls.line_start AS starts_at,
           CASE WHEN ef.eff_end < 'infinity'::timestamptz THEN ef.eff_end END AS ends_at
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
        OFFSET 0
    ) le
    CROSS JOIN LATERAL (
        SELECT LEAST(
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
            END
        ) AS eff_end
        OFFSET 0
    ) ef
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND l.product_id IS NOT NULL AND l.source IS NULL AND l.amount >= 0
      AND COALESCE(o.subscription_id, l.subscription_id) IS NOT NULL
      AND ls.line_start IS NOT NULL AND le.raw_end IS NOT NULL
      AND NOT (s.status = 'ended' AND s.ended_at IS NOT NULL AND s.end_reason IS DISTINCT FROM 'upgrade'
               AND ls.line_start >= s.ended_at)
      AND ls.line_start < ef.eff_end
      AND ef.eff_end > sqlc.arg(held_from)::timestamptz
)
SELECT w.customer_id::uuid AS customer_id, n.key::text AS entitlement, w.starts_at::timestamptz AS starts_at, w.ends_at
FROM windows w
JOIN billing.products p ON p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = w.product_id
JOIN named n ON p.entitlements @> ARRAY[n.key]::text[]
ORDER BY 1, 2, 3;

-- The catalog's grants as each revision gave them, by revision.
-- name: ListCatalogGrantVersions :many
SELECT entitlements::text[] AS entitlements, effective_from
FROM billing.catalog_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY revision;

-- Whether an allowance has a customer's grant or log row, and where the
-- fold job read ended windows through (the epoch before its first pass):
-- the event store's usage of windows that ended after it may not be folded
-- yet.
-- name: AllowanceUse :one
SELECT (EXISTS (
    SELECT 1 FROM billing.allowance_balances
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND allowance_key = sqlc.arg(allowance_key)::text
) OR EXISTS (
    SELECT 1 FROM billing.allowance_log
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND allowance_key = sqlc.arg(allowance_key)::text
))::boolean AS used,
    COALESCE((SELECT m.allowances_folded_through FROM billing.merchants m WHERE m.id = sqlc.arg(merchant_id)::uuid), 'epoch'::timestamptz)::timestamptz AS folded_through;

-- Allowance keys among keys: what an entitlement list or a product may not
-- grant.
-- name: ListAllowanceKeysAmong :many
SELECT l.key FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.key = ANY(sqlc.arg(keys)::text[])
ORDER BY l.key;

-- Whether a product or an entitlement list grants key: an allowance's key,
-- which none may.
-- name: EntitlementKeyGranted :one
SELECT (EXISTS (
    SELECT 1 FROM billing.products p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.entitlements @> ARRAY[sqlc.arg(key)::text]
) OR EXISTS (
    SELECT 1 FROM billing.catalog_grants g
    WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.superseded_at IS NULL AND g.entitlements @> ARRAY[sqlc.arg(key)::text]
))::boolean AS granted;

-- name: ListCatalogGrants :many
SELECT entitlements, revision, created_at, updated_at
FROM billing.catalog_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND superseded_at IS NULL;

-- name: UpsertCatalogGrant :execrows
-- Writes a grant revision in force from effective_from when entitlements
-- changed (or none exists yet), superseding the prior current row.
WITH cur AS (
    SELECT revision, entitlements
    FROM billing.catalog_grants
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND superseded_at IS NULL
    FOR UPDATE
), retired AS (
    UPDATE billing.catalog_grants g
    SET superseded_at = sqlc.arg(effective_from)::timestamptz,
        updated_at = now()
    FROM cur
    WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid
      AND g.revision = cur.revision
      AND cur.entitlements IS DISTINCT FROM sqlc.arg(entitlements)::text[]
    RETURNING cur.revision
)
INSERT INTO billing.catalog_grants (merchant_id, revision, entitlements, effective_from)
SELECT sqlc.arg(merchant_id)::uuid,
       COALESCE((SELECT revision + 1 FROM retired), 1),
       sqlc.arg(entitlements)::text[],
       sqlc.arg(effective_from)::timestamptz
WHERE NOT EXISTS (SELECT 1 FROM cur)
   OR EXISTS (SELECT 1 FROM retired);

-- name: MeterHasMeteredPrice :one
SELECT EXISTS (
    SELECT 1 FROM billing.prices
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND meter_key = sqlc.arg(meter_key)::text
      AND kind = 'metered' AND NOT archived AND deleted_at IS NULL
);

-- Whether a declared meter reads the event type.
-- name: EventTypeMetered :one
SELECT EXISTS (
    SELECT 1 FROM billing.catalog_meters
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND COALESCE(NULLIF(event_type, ''), key) = sqlc.arg(event_type)::text
);
