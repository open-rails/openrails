-- name: NotificationFactExists :one
-- Erased facts still own their deduplication identity.
SELECT EXISTS (SELECT 1 FROM billing.eventlog_events
               WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::text)::boolean AS found;

-- name: ListExistingNotificationFacts :many
-- Batch lookup of notification fact IDs already recorded on the merchant's
-- event log; erased facts still own their deduplication identity.
SELECT id
FROM billing.eventlog_events
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = ANY(sqlc.arg(ids)::text[]);

-- name: TransactionStartedAt :one
-- When the transaction began: a fact's time when its caller names none.
SELECT transaction_timestamp()::timestamptz AS started_at;

-- name: GetNoticeFact :one
-- A customer fact as its notice and message jobs deliver it: recorded_at is
-- the notice's sequence, and read_at less recorded_at its age, both on the
-- database's clock. An erased or pruned fact delivers nothing.
SELECT e.event_type, e.occurred_at, e.recorded_at, clock_timestamp()::timestamptz AS read_at, e.subject_id::text AS customer_id, e.data
FROM billing.eventlog_events e
WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid AND e.id = sqlc.arg(id)::text
  AND e.source = 'notification' AND e.subject_type = 'customer' AND e.erased_at IS NULL;

-- name: GetErasureFact :one
-- A customer's erasure as its notice job withdraws the customer's notices:
-- recorded_at is their withdrawals' sequence, past every notice its facts made;
-- read_at less recorded_at its age.
SELECT recorded_at, clock_timestamp()::timestamptz AS read_at, subject_id::text AS customer_id FROM billing.eventlog_events
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::text
  AND source = 'host' AND event_type = 'customer.erased' AND subject_type = 'customer';

-- name: ListNoticeChanges :many
-- A customer's facts that may change one notice, newest first: facts of its
-- kind and its updates and resolutions, naming its subscription, invoice,
-- or product (by public id). The caller maps each to the notice it changes.
SELECT id, event_type, occurred_at, data FROM billing.eventlog_events
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subject_id = sqlc.arg(customer_id)::uuid::text
  AND source = 'notification' AND subject_type = 'customer' AND erased_at IS NULL
  AND (event_type = sqlc.arg(kind)::text OR (event_type IN ('notice_updated', 'notice_resolved') AND data->>'notice_kind' = sqlc.arg(kind)::text))
  AND (data->>'subscription_id' = sqlc.arg(subject)::text
       OR data->>'invoice_id' = sqlc.arg(subject)::text
       OR data->>'product_id' = sqlc.arg(subject)::text)
ORDER BY position DESC
LIMIT 20;

-- name: GetNotificationFactForDelivery :one
-- An erased or pruned fact has no customer-visible payload to send.
SELECT data, occurred_at FROM billing.eventlog_events
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::text AND erased_at IS NULL;

-- Effective access (independent product_access plus derived live/grace and
-- historical paid subscription windows) determines whether stopping a
-- subscription actually ended membership. A future grant after a gap does not
-- mean that access remains active now.
-- name: SubscriptionNotificationAccess :one
WITH sub_products AS (
    SELECT s.product_id FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid
      AND s.id = sqlc.arg(subscription_id)::uuid
    UNION
    SELECT si.product_id FROM billing.subscription_items si
    WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid AND si.customer_id = sqlc.arg(customer_id)::uuid
      AND si.subscription_id = sqlc.arg(subscription_id)::uuid
), windows AS (
    SELECT access.starts_at,
           LEAST(COALESCE(access.ends_at, 'infinity'::timestamptz), COALESCE(access.revoked_at, 'infinity'::timestamptz)) AS closes_at
    FROM billing.product_access access
    WHERE access.merchant_id = sqlc.arg(merchant_id)::uuid AND access.customer_id = sqlc.arg(customer_id)::uuid
      AND access.deleted_at IS NULL
      AND access.product_id IN (SELECT product_id FROM sub_products)
    UNION ALL
    SELECT d.w_start AS starts_at, d.w_end AS closes_at
    FROM billing.subscription_items si
    JOIN billing.subscriptions s
      ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
     AND s.deleted_at IS NULL
     AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > sqlc.arg(at_time)::timestamptz))
    LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
    -- fragment:begin sub_item_windows as_of=sqlc.arg(at_time)::timestamptz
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
    -- fragment:end sub_item_windows
    WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid AND si.customer_id = sqlc.arg(customer_id)::uuid
      AND si.removed_at IS NULL
      AND si.product_id IN (SELECT product_id FROM sub_products)
      AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL AND d.w_start < d.w_end
    UNION ALL
    SELECT ls.line_start AS starts_at, ef.eff_end AS closes_at
    FROM billing.invoice_lines l
    JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id AND o.status = 'paid'
    JOIN billing.subscriptions s
      ON s.merchant_id = l.merchant_id AND s.id = COALESCE(o.subscription_id, l.subscription_id) AND s.deleted_at IS NULL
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
        OFFSET 0
    ) le
    CROSS JOIN LATERAL (
        SELECT LEAST(
            le.raw_end,
            COALESCE(l.service_ended_at, 'infinity'::timestamptz),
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
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.customer_id = sqlc.arg(customer_id)::uuid
      AND l.product_id IN (SELECT product_id FROM sub_products)
      AND l.source IS NULL AND l.amount >= 0
      AND COALESCE(o.subscription_id, l.subscription_id) IS NOT NULL
      AND NOT EXISTS (
          SELECT 1 FROM billing.payments rp
          WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
            AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
            AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at_time)::timestamptz
      )
      AND ls.line_start IS NOT NULL AND le.raw_end IS NOT NULL
      AND NOT (s.status = 'ended' AND s.ended_at IS NOT NULL AND s.end_reason IS DISTINCT FROM 'upgrade'
               AND ls.line_start >= s.ended_at)
      AND ls.line_start < ef.eff_end
    UNION ALL
    SELECT COALESCE(s.current_period_starts_at, s.started_at, s.created_at) AS starts_at,
           CASE WHEN s.end_reason = 'chargeback' THEN COALESCE(s.canceled_at, s.ended_at) ELSE s.ended_at END AS closes_at
    FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid
      AND s.id = sqlc.arg(subscription_id)::uuid AND s.deleted_at IS NULL
      AND s.status = 'ended'
      AND COALESCE(CASE WHEN s.end_reason = 'chargeback' THEN COALESCE(s.canceled_at, s.ended_at) ELSE s.ended_at END) IS NOT NULL
)
SELECT COALESCE(bool_or(starts_at <= sqlc.arg(at_time)::timestamptz AND closes_at > sqlc.arg(at_time)::timestamptz), false)::boolean AS retained,
       CASE WHEN bool_or(starts_at <= sqlc.arg(at_time)::timestamptz AND closes_at = 'infinity'::timestamptz) THEN '0001-01-01 00:00:00+00'::timestamptz
            ELSE COALESCE(max(closes_at) FILTER (WHERE starts_at <= sqlc.arg(at_time)::timestamptz AND closes_at > sqlc.arg(at_time)::timestamptz), '0001-01-01 00:00:00+00'::timestamptz) END::timestamptz AS retained_until,
       COALESCE(max(closes_at) FILTER (WHERE closes_at <= sqlc.arg(at_time)::timestamptz), '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS closed_at
FROM windows;

-- name: SubscriptionEndedNotificationExistsSince :one
SELECT EXISTS(SELECT 1 FROM billing.eventlog_events WHERE merchant_id=sqlc.arg(merchant_id)::uuid
AND subject_id=sqlc.arg(customer_id)::uuid::text AND event_type='subscription_ended' AND source='notification'
AND data->>'product_id'=sqlc.arg(product_id)::text
AND occurred_at>=sqlc.arg(since)::timestamptz)::boolean AS found;

-- name: ListRestoredProductSubscriptions :many
-- The customer's subscriptions to subscription_id's product, itself
-- included, whose access is live at at_time.
SELECT prior.id FROM billing.subscriptions prior
JOIN billing.subscriptions current ON current.merchant_id = prior.merchant_id
 AND current.customer_id = prior.customer_id AND current.product_id = prior.product_id
WHERE current.merchant_id = sqlc.arg(merchant_id)::uuid AND current.customer_id = sqlc.arg(customer_id)::uuid
  AND current.id = sqlc.arg(subscription_id)::uuid
  AND (
    EXISTS (
      SELECT 1 FROM billing.product_access access
      WHERE access.merchant_id = prior.merchant_id AND access.customer_id = prior.customer_id
        AND access.product_id = prior.product_id AND access.deleted_at IS NULL
        AND access.starts_at <= sqlc.arg(at_time)::timestamptz
        AND LEAST(COALESCE(access.ends_at, 'infinity'), COALESCE(access.revoked_at, 'infinity')) > sqlc.arg(at_time)::timestamptz
    )
    OR EXISTS (
      SELECT 1
      FROM billing.subscription_items si
      JOIN billing.subscriptions s
        ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
       AND s.deleted_at IS NULL
       AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > sqlc.arg(at_time)::timestamptz))
      LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
      -- fragment:begin sub_item_windows as_of=sqlc.arg(at_time)::timestamptz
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
      -- fragment:end sub_item_windows
      WHERE si.merchant_id = prior.merchant_id AND si.customer_id = prior.customer_id AND si.product_id = prior.product_id
        AND si.removed_at IS NULL
        AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
        AND d.w_start <= sqlc.arg(at_time)::timestamptz AND d.w_end > sqlc.arg(at_time)::timestamptz AND d.w_start < d.w_end
    )
  )
ORDER BY prior.id;

-- name: ListOpenAccessRenewalNotices :many
-- The access_renewal_required notices open for any of these customers, each
-- with its product (by public id) and the deadline it shows.
SELECT latest.subject_id::uuid AS customer_id, latest.product_id::text AS product_id, latest.ended_at::timestamptz AS ends_at
FROM (
    SELECT DISTINCT ON (e.subject_id, e.data->>'product_id')
           e.subject_id, e.event_type, e.data->>'product_id' AS product_id, e.data->>'ended_at' AS ended_at
    FROM billing.eventlog_events e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
      AND e.subject_id = ANY(sqlc.arg(customer_ids)::text[])
      AND e.source = 'notification' AND e.subject_type = 'customer' AND e.erased_at IS NULL
      AND (e.event_type = 'access_renewal_required'
           OR (e.event_type = 'notice_resolved' AND e.data->>'notice_kind' = 'access_renewal_required'))
      AND e.data->>'product_id' IS NOT NULL
    ORDER BY e.subject_id, e.data->>'product_id', e.position DESC
) latest
WHERE latest.event_type = 'access_renewal_required' AND latest.ended_at IS NOT NULL
ORDER BY latest.subject_id, latest.product_id;

-- name: ListSubscriptionRenewalNoticeProducts :many
-- Product IDs covered by subscription_id (its primary product and live
-- non-removed items) plus any sibling products sharing the same tier_group.
WITH covered AS (
    SELECT s.product_id, s.tier_group
    FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.id = sqlc.arg(subscription_id)::uuid
      AND s.deleted_at IS NULL
    UNION
    SELECT si.product_id, si.tier_group
    FROM billing.subscription_items si
    WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid
      AND si.subscription_id = sqlc.arg(subscription_id)::uuid
      AND si.removed_at IS NULL
),
groups AS (
    SELECT DISTINCT p.tier_group
    FROM billing.products p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND p.id IN (SELECT product_id FROM covered)
      AND p.tier_group IS NOT NULL
    UNION
    SELECT DISTINCT c.tier_group
    FROM covered c
    WHERE c.tier_group IS NOT NULL
)
SELECT DISTINCT p.id
FROM billing.products p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (p.id IN (SELECT product_id FROM covered)
       OR (p.tier_group IS NOT NULL AND p.tier_group IN (SELECT tier_group FROM groups)))
ORDER BY p.id;

-- name: ListPurchaseRenewalNoticeProducts :many
-- Product IDs covered by a one-off purchase (from invoice_lines, live
-- purchase product_access rows for payment_id, or explicit product_id) plus
-- sibling products sharing the same tier_group.
WITH covered AS (
    SELECT l.product_id
    FROM billing.invoice_lines l
    WHERE sqlc.narg(invoice_id)::uuid IS NOT NULL
      AND l.merchant_id = sqlc.arg(merchant_id)::uuid
      AND l.invoice_id = sqlc.narg(invoice_id)::uuid
      AND l.product_id IS NOT NULL
      AND l.source IS NULL
      AND l.amount >= 0
    UNION
    SELECT pa.product_id
    FROM billing.product_access pa
    WHERE sqlc.narg(payment_id)::uuid IS NOT NULL
      AND pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.customer_id = sqlc.arg(customer_id)::uuid
      AND pa.source_type = 'purchase'
      AND pa.revoked_at IS NULL
      AND pa.deleted_at IS NULL
      AND (pa.payment_id = sqlc.narg(payment_id)::uuid
           OR pa.source_id = sqlc.narg(payment_id)::uuid::text)
    UNION
    SELECT sqlc.narg(product_id)::uuid AS product_id
    WHERE sqlc.narg(product_id)::uuid IS NOT NULL
),
groups AS (
    SELECT DISTINCT p.tier_group
    FROM billing.products p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND p.id IN (SELECT product_id FROM covered)
      AND p.tier_group IS NOT NULL
)
SELECT DISTINCT p.id
FROM billing.products p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (p.id IN (SELECT product_id FROM covered)
       OR (p.tier_group IS NOT NULL AND p.tier_group IN (SELECT tier_group FROM groups)))
ORDER BY p.id;
