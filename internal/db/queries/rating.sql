-- Rating at intake: the metered prices an event type uses, and the
-- period anchor.

-- Every live metered price of the meters of event types, with its terms and
-- its product's tier group and rank: a price on a product in a tier group
-- rates its holders' usage, the one on a product outside any the rest.
-- name: ListUsageRatingCards :many
SELECT COALESCE(NULLIF(cm.event_type, ''), cm.key)::text AS event_type,
       cm.key AS meter_key,
       COALESCE(cm.value_property, '')::text AS value_property,
       COALESCE(NULLIF(cm.aggregation, ''), 'sum')::text AS aggregation,
       cm.dimensions,
       price.public_id AS price_id,
       COALESCE(activation.id, price.id)::uuid AS price_version,
       price.currency,
       price.metered_terms,
       price.effective_from,
       price.effective_until,
       price.created_at,
       product.id AS product_id,
       product.tier_group,
       product.tier_rank
FROM billing.catalog_meters cm
JOIN billing.prices price
  ON price.merchant_id = cm.merchant_id AND price.meter_key = cm.key
 AND price.kind = 'metered' AND NOT price.archived
 AND (price.effective_from IS NULL OR price.effective_from <= sqlc.arg(until)::timestamptz)
 AND (price.effective_until IS NULL OR price.effective_until > sqlc.arg(since)::timestamptz)
 AND (sqlc.narg(as_of)::timestamptz IS NULL OR price.created_at <= sqlc.narg(as_of)::timestamptz)
JOIN billing.products product ON product.merchant_id = price.merchant_id AND product.id = price.product_id
LEFT JOIN LATERAL (
    SELECT a.id FROM billing.usage_price_reactivations a
    WHERE a.merchant_id = price.merchant_id AND a.price_id = price.id
    ORDER BY a.after_revision DESC, a.key_edits DESC
    LIMIT 1
) activation ON true
WHERE cm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND COALESCE(NULLIF(cm.event_type, ''), cm.key) = ANY(sqlc.arg(event_types)::text[])
ORDER BY cm.key, product.id, price.effective_from ASC NULLS FIRST, price.created_at ASC, price.id ASC;

-- When customers held products, over the windows that overlap [since, until]:
-- each held from starts_at until the earlier of ends_at and revoked_at.
-- Closed historical grace windows landed from a book import do not rate usage.
-- name: ListHeldProductWindows :many
SELECT w.customer_id::uuid AS customer_id, w.product_id::uuid AS product_id,
       w.starts_at::timestamptz AS starts_at, w.ends_at, w.revoked_at
FROM (
    SELECT pa.customer_id, pa.product_id, pa.starts_at, pa.ends_at, pa.revoked_at
    FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND pa.product_id = ANY(sqlc.arg(product_ids)::uuid[])
      AND pa.deleted_at IS NULL
      AND pa.source_type <> 'book_history'
      AND pa.starts_at <= sqlc.arg(until)::timestamptz
      AND LEAST(COALESCE(pa.ends_at, 'infinity'::timestamptz), COALESCE(pa.revoked_at, 'infinity'::timestamptz)) > sqlc.arg(since)::timestamptz
    UNION ALL
    SELECT si.customer_id, si.product_id, d.w_start AS starts_at,
           CASE WHEN d.w_end < 'infinity'::timestamptz THEN d.w_end END AS ends_at,
           NULL::timestamptz AS revoked_at
    FROM billing.subscription_items si
    JOIN billing.subscriptions s
      ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
     AND s.deleted_at IS NULL
     AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > sqlc.arg(since)::timestamptz))
    LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
    LEFT JOIN LATERAL (
        SELECT COALESCE(min(ir.first_active_as_of), max(ir.applied_as_of))::timestamptz AS as_of
        FROM billing.import_records ir
        WHERE s.collection_policy <> 'engine'
          AND (s.current_period_ends_at IS NULL OR s.current_period_starts_at IS NULL OR s.status = 'ended')
          AND ir.merchant_id = s.merchant_id AND ir.kind = 'subscription' AND ir.object_id = s.id
    ) book ON true
    CROSS JOIN LATERAL (
        SELECT
            CASE WHEN s.status = 'ended' AND book.as_of IS NOT NULL
                 THEN GREATEST(book.as_of, s.started_at)
                 ELSE billing.derive_sub_item_window_start(
                s.status, s.collection_policy, s.cancel_at_period_end, s.canceled_at,
                si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                s.current_period_starts_at, s.current_period_ends_at, s.started_at, s.created_at,
                pr.billing_interval_months, pr.billing_interval_hours, book.as_of, sqlc.arg(until)::timestamptz
                 ) END AS w_start,
            billing.derive_sub_item_window_end(
                s.status, s.collection_policy, s.cancel_at_period_end, s.canceled_at,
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
                                  AND (bh.ends_at IS NULL OR bh.ends_at >= LEAST(book.as_of, sqlc.arg(until)::timestamptz))))
                ELSE true END,
                (s.collection_policy = 'engine' AND s.status = 'active' AND sqlc.arg(suspend_when_held)::boolean AND EXISTS (
                    SELECT 1 FROM billing.actions a
                    WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
                      AND a.intent_type = 'subscription_collection'
                      AND a.status IN ('in_flight', 'unknown_needs_verify')
                      AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
                )),
                false,
                sqlc.arg(suspend_during_dunning)::boolean,
                sqlc.arg(suspend_when_held)::boolean,
                sqlc.arg(until)::timestamptz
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
        SELECT raw.w_start,
               CASE WHEN raw.w_end IS NOT NULL THEN LEAST(raw.w_end, s.grace_cutoff_at, raw.access_revoked_at) END AS w_end
    ) d
    WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid
      AND si.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND si.product_id = ANY(sqlc.arg(product_ids)::uuid[])
      AND si.removed_at IS NULL
      AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
      AND d.w_start < d.w_end
      AND d.w_start <= sqlc.arg(until)::timestamptz
      AND d.w_end > sqlc.arg(since)::timestamptz
    UNION ALL
    SELECT l.customer_id, l.product_id, ls.line_start AS starts_at,
           CASE WHEN ef.eff_end < 'infinity'::timestamptz THEN ef.eff_end END AS ends_at,
           NULL::timestamptz AS revoked_at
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
    ) ef
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
      AND l.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND l.product_id = ANY(sqlc.arg(product_ids)::uuid[])
      AND l.source IS NULL AND l.amount >= 0
      AND COALESCE(o.subscription_id, l.subscription_id) IS NOT NULL
      AND ls.line_start IS NOT NULL AND le.raw_end IS NOT NULL
      AND NOT (s.status = 'ended' AND s.ended_at IS NOT NULL AND s.end_reason IS DISTINCT FROM 'upgrade'
               AND ls.line_start >= s.ended_at)
      AND ls.line_start < ef.eff_end
      AND ls.line_start <= sqlc.arg(until)::timestamptz
      AND ef.eff_end > sqlc.arg(since)::timestamptz
) w
ORDER BY w.customer_id, w.product_id, w.starts_at;

-- name: ListEventTypeCurrencies :many
-- Candidate currencies and their effective and assertion windows. A null
-- currency is a price in any money currency.
SELECT DISTINCT COALESCE(NULLIF(cm.event_type, ''), cm.key)::text AS event_type, price.currency,
       price.effective_from, price.effective_until, NULL::uuid AS customer_id,
       NULL::timestamptz AS recorded_at, NULL::timestamptz AS superseded_at
FROM billing.catalog_meters cm
JOIN billing.prices price
  ON price.merchant_id = cm.merchant_id AND price.meter_key = cm.key
 AND price.kind = 'metered' AND NOT price.archived
WHERE cm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND COALESCE(NULLIF(cm.event_type, ''), cm.key) = ANY(sqlc.arg(event_types)::text[])
UNION
SELECT DISTINCT COALESCE(NULLIF(cm.event_type, ''), cm.key)::text AS event_type, ov.currency,
       ov.effective_from, ov.effective_until, ov.customer_id, ov.created_at, ov.superseded_at
FROM billing.catalog_meters cm
JOIN billing.customer_price_overrides ov
  ON ov.merchant_id = cm.merchant_id AND ov.meter_key = cm.key
WHERE cm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND COALESCE(NULLIF(cm.event_type, ''), cm.key) = ANY(sqlc.arg(event_types)::text[]);

-- name: GetCustomerPeriodAnchor :one
-- The anchor of a customer's anniversary usage periods: when its usage
-- account or wallet in the currency opened, whichever first, else when it
-- was created.
SELECT COALESCE((SELECT LEAST(
      (SELECT u.opened_at FROM billing.usage_accounts u WHERE u.merchant_id = sqlc.arg(merchant_id)::uuid AND u.customer_id = sqlc.arg(customer_id)::uuid
        AND u.currency = sqlc.arg(currency)::text),
      (SELECT b.opened_at FROM billing.credit_balances b WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.customer_id = sqlc.arg(customer_id)::uuid
        AND b.currency = sqlc.arg(currency)::text))),
    (SELECT c.created_at FROM billing.customers c
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(customer_id)::uuid))::timestamptz AS period_anchor;

-- name: ListCustomerPeriodAnchors :many
-- GetCustomerPeriodAnchor for many customers in one currency.
SELECT c.customer_id::uuid AS customer_id, COALESCE(LEAST(u.opened_at, b.opened_at), k.created_at)::timestamptz AS period_anchor
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(customer_id)
LEFT JOIN billing.usage_accounts u
  ON u.merchant_id = sqlc.arg(merchant_id)::uuid AND u.customer_id = c.customer_id AND u.currency = sqlc.arg(currency)::text
LEFT JOIN billing.credit_balances b
  ON b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.customer_id = c.customer_id AND b.currency = sqlc.arg(currency)::text
LEFT JOIN billing.customers k ON k.merchant_id = sqlc.arg(merchant_id)::uuid AND k.id = c.customer_id;
