-- billing.product_access: independent access grants (grant, purchase,
-- book_history) and their windows. A window is live while it is neither
-- revoked nor deleted; deleted windows never granted access. Subscription and
-- renewal grace windows are projected on read from subscriptions,
-- subscription_items, invoices, invoice_lines, payments, and actions through
-- billing.project_sub_item_windows.

-- name: InsertProductAccess :one
-- One grant at its natural key (a purchase, a source's start, a free grant's
-- idempotency key): a replay returns no row and the caller reads the recorded
-- one.
INSERT INTO billing.product_access (
    merchant_id, customer_id, product_id, source_type, source_id, payment_id,
    starts_at, ends_at, granted_ends_at, requested_ends_at, quantity, actor, grant_reason, note, deleted_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(product_id)::uuid,
    sqlc.arg(source_type)::text, sqlc.arg(source_id)::text, sqlc.narg(payment_id)::uuid,
    sqlc.arg(starts_at)::timestamptz, sqlc.narg(ends_at)::timestamptz, sqlc.narg(ends_at)::timestamptz, sqlc.narg(requested_ends_at)::timestamptz,
    sqlc.narg(quantity)::int, sqlc.narg(actor)::text, sqlc.narg(grant_reason)::text, sqlc.narg(note)::text,
    sqlc.narg(deleted_at)::timestamptz
)
ON CONFLICT DO NOTHING
RETURNING *;

-- name: GetProductAccessByIdempotencyKey :one
-- A free grant's window under its key, removed or not.
SELECT * FROM billing.product_access
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND source_type = 'grant'
  AND source_id = sqlc.arg(idempotency_key)::text AND grant_reason <> 'migration';

-- name: LockAccessGrantKey :exec
-- Requests under one product-access Idempotency-Key run one at a time.
SELECT pg_advisory_xact_lock(hashtextextended('access-grant-key:' || sqlc.arg(merchant_id)::uuid::text || ':' || sqlc.arg(idempotency_key)::text, 0));

-- name: GetProductAccessByPurchase :one
SELECT * FROM billing.product_access
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND source_type = 'purchase'
  AND payment_id = sqlc.arg(payment_id)::uuid AND product_id = sqlc.arg(product_id)::uuid;

-- name: ListProductAccessAt :many
-- The grant of one source start, read back after a concurrent replay.
SELECT * FROM billing.product_access
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND product_id = sqlc.arg(product_id)::uuid
  AND source_type = sqlc.arg(source_type)::text AND source_id = sqlc.arg(source_id)::text
  AND starts_at = sqlc.arg(starts_at)::timestamptz
ORDER BY id;

-- name: GetProductAccessRecord :one
-- A window as recorded, removed or not.
SELECT * FROM billing.product_access
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: RetractProductAccessByID :many
-- Ends a live window at `at`: started, it is revoked; not started, removed.
UPDATE billing.product_access pa SET
    revoked_at = CASE WHEN pa.starts_at <= sqlc.arg(at)::timestamptz THEN sqlc.arg(at)::timestamptz END,
    revoke_reason = CASE WHEN pa.starts_at <= sqlc.arg(at)::timestamptz THEN sqlc.arg(revoke_reason)::text END,
    deleted_at = CASE WHEN pa.starts_at > sqlc.arg(at)::timestamptz THEN sqlc.arg(at)::timestamptz END,
    updated_at = sqlc.arg(at)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.id = sqlc.arg(id)::uuid
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
RETURNING pa.id;

-- name: BoundProductAccessByID :many
-- An import correction keeps the window before as_of: a started window ends
-- there, one not started is removed.
UPDATE billing.product_access pa SET
    ends_at = CASE WHEN pa.starts_at < sqlc.arg(as_of)::timestamptz
        THEN LEAST(COALESCE(pa.ends_at, 'infinity'), sqlc.arg(as_of)::timestamptz) ELSE pa.ends_at END,
    deleted_at = CASE WHEN pa.starts_at >= sqlc.arg(as_of)::timestamptz
        THEN sqlc.arg(as_of)::timestamptz ELSE pa.deleted_at END,
    updated_at = sqlc.arg(as_of)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.id = sqlc.arg(id)::uuid
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(as_of)::timestamptz)
RETURNING pa.id;

-- name: UpdateProjectedProductAccess :exec
-- In-place update for duration purchase restacking preserving row UUID and FK integrity.
UPDATE billing.product_access SET
    payment_id = COALESCE(payment_id, sqlc.narg(payment_id)::uuid),
    starts_at = sqlc.arg(starts_at)::timestamptz,
    ends_at = sqlc.narg(ends_at)::timestamptz,
    granted_ends_at = sqlc.narg(granted_ends_at)::timestamptz,
    revoked_at = sqlc.narg(revoked_at)::timestamptz,
    revoke_reason = sqlc.narg(revoke_reason)::text,
    quantity = sqlc.narg(quantity)::int,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND deleted_at IS NULL;

-- name: GetProductAccessByID :one
SELECT * FROM billing.product_access
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND deleted_at IS NULL;

-- name: GetLatestProductAccessBySource :one
SELECT * FROM billing.product_access
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND product_id = sqlc.arg(product_id)::uuid
  AND source_type = sqlc.arg(source_type)::text AND source_id = sqlc.arg(source_id)::text
  AND deleted_at IS NULL
ORDER BY (revoked_at IS NULL) DESC, ends_at DESC NULLS FIRST, starts_at ASC, id ASC
LIMIT 1;

-- name: ProductAccessExistsBySource :one
SELECT EXISTS (
    SELECT 1 FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.source_type = sqlc.arg(source_type)::text AND pa.source_id = sqlc.arg(source_id)::text
      AND pa.product_id = sqlc.arg(product_id)::uuid
      -- A purchase projects once: a revoked or retracted window is final.
      AND (pa.source_type = 'purchase' OR (pa.revoked_at IS NULL AND pa.deleted_at IS NULL))
);

-- name: AcquireAccessTimelineLock :exec
-- Transaction-scoped advisory lock serializing timeline updates per
-- (customer, product); the key is hashed in Go.
SELECT pg_advisory_xact_lock(sqlc.arg(key)::bigint);

-- name: GetAccessTimelineTailEnd :one
-- The latest finite end of a customer's live product windows (independent
-- product_access plus derived subscription paid periods), excluding free
-- grants when paid_only.
SELECT ends_at FROM (
    SELECT pa.ends_at
    FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
      AND pa.product_id = sqlc.arg(product_id)::uuid
      AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
      AND pa.ends_at IS NOT NULL
      AND (NOT sqlc.arg(paid_only)::boolean OR pa.source_type <> 'grant')
    UNION ALL
    SELECT billing.derive_sub_period_end(
        si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
        s.calendar_anchor_at, s.current_period_starts_at, s.current_period_ends_at
    ) AS ends_at
    FROM billing.subscription_items si
    JOIN billing.subscriptions s
      ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
     AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due')
    WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid AND si.customer_id = sqlc.arg(customer_id)::uuid
      AND si.product_id = sqlc.arg(product_id)::uuid AND si.removed_at IS NULL
      AND s.current_period_ends_at IS NOT NULL
      AND NOT COALESCE((
     SELECT EXISTS (
         SELECT 1 FROM billing.payments rp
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
 ), false)
) tails
WHERE ends_at IS NOT NULL
ORDER BY ends_at DESC
LIMIT 1;

-- name: ListLiveFinitePurchasesForTimeline :many
-- Live finite purchase windows of one customer and product, paired with their
-- payment timestamp for deterministic chronological stacking.
SELECT pa.id, pa.source_id, pa.payment_id, pa.starts_at, pa.ends_at, pa.granted_ends_at,
       p.occurred_at AS payment_occurred_at
FROM billing.product_access pa
LEFT JOIN billing.payments p
  ON p.merchant_id = pa.merchant_id AND p.id = pa.payment_id AND p.deleted_at IS NULL
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.product_id = sqlc.arg(product_id)::uuid
  AND pa.source_type = 'purchase'
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.ends_at IS NOT NULL
ORDER BY COALESCE(p.occurred_at, pa.starts_at) ASC, pa.source_id ASC, pa.id ASC;

-- name: ListLivePaidNonPurchaseWindowsForTimeline :many
-- Live finite paid non-purchase windows (book history plus derived
-- subscription paid periods) that duration purchases stack after when
-- overlapping.
SELECT starts_at::timestamptz AS starts_at, ends_at::timestamptz AS ends_at
FROM (
    SELECT pa.starts_at, pa.ends_at
    FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.customer_id = sqlc.arg(customer_id)::uuid
      AND pa.product_id = sqlc.arg(product_id)::uuid
      AND pa.source_type NOT IN ('grant', 'purchase')
      AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
      AND pa.ends_at IS NOT NULL
    UNION ALL
    SELECT billing.derive_sub_period_start(
               s.current_period_starts_at, s.current_period_ends_at, s.started_at, s.created_at,
               billing.derive_sub_period_span(
                   si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                   s.current_period_starts_at, s.current_period_ends_at,
                   pr.billing_interval_months, pr.billing_interval_hours
               ),
               sqlc.arg(now)::timestamptz
           ) AS starts_at,
           billing.derive_sub_period_end(
               si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
               s.calendar_anchor_at, s.current_period_starts_at, s.current_period_ends_at
           ) AS ends_at
    FROM billing.subscription_items si
    JOIN billing.subscriptions s
      ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
     AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due')
    LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
    WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid
      AND si.customer_id = sqlc.arg(customer_id)::uuid
      AND si.product_id = sqlc.arg(product_id)::uuid
      AND si.removed_at IS NULL
      AND s.current_period_ends_at IS NOT NULL
      AND NOT COALESCE((
     SELECT EXISTS (
         SELECT 1 FROM billing.payments rp
         WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
           AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
           AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(now)::timestamptz
     )
     FROM billing.invoices o
     JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
     WHERE o.merchant_id = s.merchant_id AND o.customer_id = s.customer_id
       AND o.status = 'paid' AND l.source IS NULL AND l.product_id = si.product_id AND l.amount >= 0
       AND COALESCE(o.subscription_id, l.subscription_id) = s.id
     ORDER BY COALESCE(l.service_ends_at, o.period_ends_at, o.completed_at, o.created_at) DESC, o.created_at DESC, o.id DESC
     LIMIT 1
 ), false)
) w
WHERE w.starts_at IS NOT NULL AND w.ends_at IS NOT NULL AND w.ends_at > w.starts_at
ORDER BY w.starts_at ASC, w.ends_at ASC;

-- name: ListGrantWindowsEndingAfter :many
-- A customer's live, finite free grants of a product still running after at,
-- in start order: the free time a paid window starting at at would overlap.
SELECT * FROM billing.product_access pa
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.product_id = sqlc.arg(product_id)::uuid AND pa.source_type = 'grant'
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.ends_at > sqlc.arg(at)::timestamptz
ORDER BY pa.starts_at, pa.id;

-- name: ListDurationCompWindowsEndingAfter :many
-- A customer's live duration-based staff comps of a product ending after at,
-- in start order.
SELECT * FROM billing.product_access pa
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.product_id = sqlc.arg(product_id)::uuid AND pa.source_type = 'grant'
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.ends_at > sqlc.arg(at)::timestamptz
  AND pa.requested_ends_at IS NULL AND pa.grant_reason IN ('comp','staff')
ORDER BY pa.starts_at, pa.id;

-- name: MoveGrantWindow :many
-- Moves a live free grant to start at starts_at, its length kept; the end its
-- request named (requested_ends_at) stays.
UPDATE billing.product_access pa SET
    starts_at = sqlc.arg(starts_at)::timestamptz,
    ends_at = pa.ends_at + (sqlc.arg(starts_at)::timestamptz - pa.starts_at),
    granted_ends_at = pa.granted_ends_at + (sqlc.arg(starts_at)::timestamptz - pa.starts_at),
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.id = sqlc.arg(id)::uuid
  AND pa.source_type = 'grant' AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL AND pa.ends_at IS NOT NULL
RETURNING pa.id;

-- name: EndGrantWindowAt :many
-- Ends a live free grant that starts before at there.
UPDATE billing.product_access pa SET
    ends_at = sqlc.arg(at)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.id = sqlc.arg(id)::uuid
  AND pa.source_type = 'grant' AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.starts_at < sqlc.arg(at)::timestamptz AND pa.ends_at > sqlc.arg(at)::timestamptz
RETURNING pa.id;

-- name: RetractFutureProductAccessByPayment :many
-- A refund removes the payment's purchase windows that have not started.
UPDATE billing.product_access pa SET
    deleted_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.payment_id = sqlc.arg(payment_id)::uuid
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.starts_at > sqlc.arg(ends_at)::timestamptz
RETURNING pa.id;

-- name: RevokeActiveProductAccessByPayment :many
-- A refund or chargeback ends the payment's started purchase windows at
-- ends_at and revokes them.
UPDATE billing.product_access pa SET
    ends_at = CASE WHEN pa.starts_at < sqlc.arg(ends_at)::timestamptz THEN sqlc.arg(ends_at)::timestamptz ELSE pa.ends_at END,
    revoked_at = sqlc.arg(now)::timestamptz,
    revoke_reason = sqlc.arg(revoke_reason)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.payment_id = sqlc.arg(payment_id)::uuid
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.starts_at <= sqlc.arg(ends_at)::timestamptz
  AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(ends_at)::timestamptz)
RETURNING pa.id;

-- name: RevokeActiveProductTimeline :many
-- Revoke a customer's started windows of a product, optionally of one source.
UPDATE billing.product_access pa SET
    revoked_at = sqlc.arg(now)::timestamptz,
    revoke_reason = sqlc.arg(revoke_reason)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.product_id = sqlc.arg(product_id)::uuid
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.starts_at <= sqlc.arg(now)::timestamptz
  AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(now)::timestamptz)
  AND (sqlc.narg(source_type)::text IS NULL OR pa.source_type = sqlc.narg(source_type)::text)
  AND (sqlc.narg(source_id)::text IS NULL OR pa.source_id = sqlc.narg(source_id)::text)
RETURNING pa.id;

-- name: SoftDeleteFutureProductTimeline :many
-- Remove a customer's future windows of a product, optionally of one source.
UPDATE billing.product_access pa SET
    deleted_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.product_id = sqlc.arg(product_id)::uuid
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.starts_at > sqlc.arg(now)::timestamptz
  AND (sqlc.narg(source_type)::text IS NULL OR pa.source_type = sqlc.narg(source_type)::text)
  AND (sqlc.narg(source_id)::text IS NULL OR pa.source_id = sqlc.narg(source_id)::text)
RETURNING pa.id;

-- name: RevokeProductAccessByID :many
UPDATE billing.product_access pa SET
    revoked_at = sqlc.arg(now)::timestamptz,
    revoke_reason = sqlc.arg(revoke_reason)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.id = sqlc.arg(id)::uuid
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
RETURNING pa.id;

-- name: SoftDeleteProductAccessByID :many
UPDATE billing.product_access pa SET
    deleted_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.id = sqlc.arg(id)::uuid
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
RETURNING pa.id;

-- name: HasPermanentProductAccess :one
-- Whether the customer holds the product indefinitely from at on.
SELECT EXISTS (
    SELECT 1 FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
      AND pa.product_id = sqlc.arg(product_id)::uuid
      AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
      AND pa.ends_at IS NULL AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
);

-- name: HasLiveProductAccess :one
-- Whether the customer holds the product at at_time via independent grants,
-- live/grace subscriptions, or paid subscription invoice lines.
SELECT (
    EXISTS (
        SELECT 1 FROM billing.product_access pa
        WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
          AND pa.product_id = sqlc.arg(product_id)::uuid
          AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
          AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
          AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)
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
        WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid AND si.customer_id = sqlc.arg(customer_id)::uuid
          AND si.product_id = sqlc.arg(product_id)::uuid AND si.removed_at IS NULL
          AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
          AND d.w_start <= sqlc.arg(at_time)::timestamptz AND d.w_end > sqlc.arg(at_time)::timestamptz AND d.w_start < d.w_end
    )
    OR EXISTS (
        SELECT 1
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
        WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.customer_id = sqlc.arg(customer_id)::uuid
          AND l.product_id = sqlc.arg(product_id)::uuid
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
          AND ls.line_start <= sqlc.arg(at_time)::timestamptz AND ef.eff_end > sqlc.arg(at_time)::timestamptz AND ls.line_start < ef.eff_end
    )
)::boolean;

-- name: ListProductAccessPage :many
-- Persisted independent product_access windows (grant, purchase, book_history),
-- active first, then scheduled, then expired or revoked, newest first within
-- each group.
SELECT pa.*, p.key AS product_key, p.display_name AS product_name
FROM billing.product_access pa
JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
CROSS JOIN LATERAL (
    SELECT CASE
        WHEN pa.revoked_at IS NULL
         AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
         AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz) THEN 0
        WHEN pa.revoked_at IS NULL AND pa.starts_at > sqlc.arg(at_time)::timestamptz THEN 1
        ELSE 2
    END AS rank
) window_order
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_ids)::uuid[] IS NULL OR pa.customer_id = ANY (sqlc.narg(customer_ids)::uuid[]))
  AND (sqlc.narg(product_ids)::uuid[] IS NULL OR pa.product_id = ANY (sqlc.narg(product_ids)::uuid[]))
  AND pa.deleted_at IS NULL
  AND (NOT sqlc.arg(live_only)::boolean OR window_order.rank = 0)
  AND (sqlc.narg(after_id)::uuid IS NULL OR
       window_order.rank > sqlc.arg(after_rank)::int OR
       (window_order.rank = sqlc.arg(after_rank)::int AND pa.id < sqlc.narg(after_id)::uuid))
ORDER BY window_order.rank, pa.id DESC
LIMIT sqlc.arg(fetch_limit)::int;

-- name: ListDerivedSubscriptionAccessSources :many
-- Projected current-period and grace access windows for live and book-bridged
-- subscription items, computed through billing.project_sub_item_windows.
SELECT si.subscription_id, si.customer_id, si.product_id, p.key AS product_key, p.display_name AS product_name,
       si.quantity, s.status, s.started_at, s.current_period_starts_at, s.created_at, s.updated_at,
       proj.period_start,
       proj.period_end,
       proj.grace_start,
       CASE WHEN proj.grace_end < 'infinity'::timestamptz THEN proj.grace_end END::timestamptz AS grace_end
FROM billing.subscription_items si
JOIN billing.subscriptions s
  ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
 AND s.deleted_at IS NULL
JOIN billing.products p
  ON p.merchant_id = si.merchant_id AND p.id = si.product_id
LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
LEFT JOIN LATERAL (
    SELECT sc.occurred_at AS upgraded_to_at
    FROM billing.subscription_changes sc
    JOIN billing.prices tp ON tp.merchant_id = sc.merchant_id AND tp.id = sc.to_price_id
    WHERE sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id
      AND sc.kind IN ('price', 'item_updated')
      AND tp.product_id = si.product_id
      AND s.current_period_starts_at IS NOT NULL
      AND sc.occurred_at > s.current_period_starts_at
      AND (s.current_period_ends_at IS NULL OR sc.occurred_at < s.current_period_ends_at)
    ORDER BY sc.occurred_at DESC
    LIMIT 1
) upg ON true
LEFT JOIN LATERAL (
    SELECT MAX(LEAST(
        billing.derive_invoice_line_end(
            COALESCE(o.subscription_bill_kind, ''),
            COALESCE(o.period_starts_at, l.service_starts_at, s.started_at),
            o.period_ends_at, l.service_ends_at, l.billing_interval_months, l.billing_interval_hours,
            l.access_duration_hours, l.provider_access_default, s.calendar_anchor_at, pt.from_due_at,
            CASE WHEN s.terms_source = 'order:' || o.id::text THEN s.terms_due_at END
        ),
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
    )) AS latest_end
    FROM billing.invoice_lines l
    JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id AND o.status = 'paid'
    LEFT JOIN billing.subscription_changes pt
      ON pt.merchant_id = o.merchant_id AND pt.subscription_id = s.id AND pt.kind = 'terms' AND pt.from_source = 'order:' || o.id::text
    WHERE s.collection_policy <> 'engine'
      AND s.book_access_as_of IS NOT NULL
      AND (s.status = 'ended' OR s.cancel_at_period_end)
      AND l.merchant_id = s.merchant_id AND l.customer_id = s.customer_id AND l.product_id = si.product_id
      AND l.source IS NULL AND l.amount >= 0
      AND COALESCE(o.subscription_id, l.subscription_id) = s.id
      AND COALESCE(o.period_starts_at, l.service_starts_at, s.started_at) IS NOT NULL
      AND NOT EXISTS (
          SELECT 1 FROM billing.payments rp
          WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
            AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
            AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at_time)::timestamptz
      )
) paid_bridge ON true
CROSS JOIN LATERAL billing.project_sub_item_windows(
    s.status, s.collection_policy, s.cancel_at_period_end, s.canceled_at,
    s.end_reason, s.ended_at, s.provider_read_at, s.grace_cutoff_at,
    si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
    s.calendar_anchor_at, si.is_primary,
    s.current_period_starts_at, s.current_period_ends_at, s.started_at, s.created_at,
    pr.billing_interval_months, pr.billing_interval_hours,
    s.book_access_as_of, s.book_access_keeps_grace,
    upg.upgraded_to_at, paid_bridge.latest_end,
    (s.collection_policy = 'engine' AND s.status = 'active' AND EXISTS (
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
    sqlc.arg(suspend_during_dunning)::boolean,
    sqlc.arg(suspend_when_held)::boolean,
    sqlc.arg(at_time)::timestamptz
) proj
WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid
  AND si.removed_at IS NULL
  AND (sqlc.narg(customer_ids)::uuid[] IS NULL OR si.customer_id = ANY (sqlc.narg(customer_ids)::uuid[]))
  AND (sqlc.narg(product_ids)::uuid[] IS NULL OR si.product_id = ANY (sqlc.narg(product_ids)::uuid[]))
  AND (sqlc.narg(subscription_ids)::uuid[] IS NULL OR si.subscription_id = ANY (sqlc.narg(subscription_ids)::uuid[]))
  AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.book_access_as_of IS NOT NULL AND (s.ended_at > sqlc.arg(at_time)::timestamptz OR s.provider_read_at IS NULL)))
ORDER BY s.id, si."position", si.id;

-- name: ListDerivedSubscriptionPaidWindows :many
-- Paid subscription invoice lines with product labels for synthesizing
-- derived subscription windows on ListEntitlementGrants.
SELECT COALESCE(o.subscription_id, l.subscription_id)::uuid AS subscription_id,
       o.customer_id, l.product_id::uuid AS product_id, p.key AS product_key, p.display_name AS product_name,
       o.payment_id, l.quantity,
       COALESCE(o.period_starts_at, l.service_starts_at, s.started_at)::timestamptz AS starts_at,
       LEAST(
           billing.derive_invoice_line_end(
               COALESCE(o.subscription_bill_kind, ''), COALESCE(o.period_starts_at, l.service_starts_at, s.started_at),
               o.period_ends_at, l.service_ends_at, l.billing_interval_months, l.billing_interval_hours,
               l.access_duration_hours, l.provider_access_default, s.calendar_anchor_at, pt.from_due_at,
               CASE WHEN s.terms_source = 'order:' || o.id::text THEN s.terms_due_at END
           ),
           COALESCE(l.service_ended_at, 'infinity'::timestamptz),
           COALESCE((SELECT min(sc.occurred_at)
                     FROM billing.subscription_changes sc
                     JOIN billing.prices tp ON tp.merchant_id = sc.merchant_id AND tp.id = sc.to_price_id
                     WHERE sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id
                       AND sc.kind IN ('price', 'item_updated')
                       AND sc.occurred_at >= COALESCE(o.period_starts_at, l.service_starts_at, s.started_at)
                       AND tp.product_id <> l.product_id
                       AND (
                           (sc.kind = 'price' AND (l.subscription_item_id IS NULL OR EXISTS (
                               SELECT 1 FROM billing.subscription_items si_p
                               WHERE si_p.merchant_id = l.merchant_id AND si_p.id = l.subscription_item_id AND si_p.is_primary
                           )))
                           OR (sc.kind = 'item_updated' AND sc.subscription_item_id = l.subscription_item_id)
                       )), 'infinity'::timestamptz),
           CASE
               WHEN s.status = 'ended' AND s.end_reason = 'chargeback'
                   THEN COALESCE(s.canceled_at, s.ended_at, 'infinity'::timestamptz)
               WHEN s.status = 'ended' AND s.ended_at IS NOT NULL
                    AND s.end_reason IS DISTINCT FROM 'upgrade'
                    AND NOT (s.current_period_ends_at IS NOT NULL AND s.ended_at >= s.current_period_ends_at AND l.access_duration_hours IS NOT NULL AND l.access_duration_hours > 0)
                   THEN s.ended_at
               ELSE 'infinity'::timestamptz
           END
       )::timestamptz AS ends_at,
       refund.access_revoked_at,
       o.created_at, o.updated_at
FROM billing.invoice_lines l
JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id AND o.status = 'paid'
JOIN billing.subscriptions s
  ON s.merchant_id = l.merchant_id AND s.id = COALESCE(o.subscription_id, l.subscription_id) AND s.deleted_at IS NULL
JOIN billing.products p ON p.merchant_id = l.merchant_id AND p.id = l.product_id
LEFT JOIN billing.subscription_changes pt
  ON pt.merchant_id = o.merchant_id AND pt.subscription_id = s.id AND pt.kind = 'terms' AND pt.from_source = 'order:' || o.id::text
LEFT JOIN LATERAL (
    SELECT rp.access_revoked_at FROM billing.payments rp
    WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
      AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
      AND rp.deleted_at IS NULL AND rp.access_revoked_at IS NOT NULL
    ORDER BY rp.access_revoked_at
    LIMIT 1
) refund ON true
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(invoice_id)::uuid IS NULL OR l.invoice_id = sqlc.narg(invoice_id)::uuid)
  AND l.product_id IS NOT NULL AND l.source IS NULL AND l.amount >= 0
  AND COALESCE(o.subscription_id, l.subscription_id) IS NOT NULL
  AND (sqlc.narg(customer_ids)::uuid[] IS NULL OR l.customer_id = ANY (sqlc.narg(customer_ids)::uuid[]))
  AND (sqlc.narg(product_ids)::uuid[] IS NULL OR l.product_id = ANY (sqlc.narg(product_ids)::uuid[]))
  AND (sqlc.narg(subscription_ids)::uuid[] IS NULL OR COALESCE(o.subscription_id, l.subscription_id) = ANY (sqlc.narg(subscription_ids)::uuid[]))
  AND COALESCE(o.period_starts_at, l.service_starts_at, s.started_at) IS NOT NULL
  AND billing.derive_invoice_line_end(
      COALESCE(o.subscription_bill_kind, ''), COALESCE(o.period_starts_at, l.service_starts_at, s.started_at),
      o.period_ends_at, l.service_ends_at, l.billing_interval_months, l.billing_interval_hours,
      l.access_duration_hours, l.provider_access_default, s.calendar_anchor_at, pt.from_due_at,
      CASE WHEN s.terms_source = 'order:' || o.id::text THEN s.terms_due_at END
  ) IS NOT NULL
  AND NOT (s.status = 'ended' AND s.ended_at IS NOT NULL AND s.end_reason IS DISTINCT FROM 'upgrade'
           AND COALESCE(o.period_starts_at, l.service_starts_at, s.started_at) >= s.ended_at)
ORDER BY COALESCE(o.period_starts_at, l.service_starts_at, s.started_at) DESC, o.id DESC, l."position" ASC
LIMIT sqlc.narg(fetch_limit)::int;

-- name: ListProductAccessViews :many
SELECT pa.*, p.key AS product_key, p.display_name AS product_name
FROM billing.product_access pa
JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.id = ANY(sqlc.arg(ids)::uuid[]) AND pa.deleted_at IS NULL;

-- name: CountLiveProductHolders :many
-- How many customers hold each product at at via independent grants,
-- live/grace subscriptions, or paid subscription invoice lines.
SELECT candidate.product_id::uuid AS product_id, (
    SELECT count(DISTINCT holder.customer_id)
    FROM (
        SELECT pa.customer_id
        FROM billing.product_access pa
        WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.product_id = candidate.product_id
          AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
          AND pa.starts_at <= sqlc.arg(at)::timestamptz
          AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at)::timestamptz)
        UNION ALL
        SELECT si.customer_id
        FROM billing.subscription_items si
        JOIN billing.subscriptions s
          ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
         AND s.deleted_at IS NULL
         AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > sqlc.arg(at)::timestamptz))
        LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
        -- fragment:begin sub_item_windows as_of=sqlc.arg(at)::timestamptz holders=true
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
        CROSS JOIN LATERAL (
            SELECT proj.w_start, proj.w_end
            FROM billing.project_sub_item_windows(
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
            sqlc.arg(at)::timestamptz
            ) proj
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
              AND (span.ends_at IS NULL OR span.ends_at > sqlc.arg(at)::timestamptz)
        ) d
        -- fragment:end sub_item_windows
        WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid AND si.product_id = candidate.product_id
          AND si.removed_at IS NULL
          AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
          AND d.w_start <= sqlc.arg(at)::timestamptz AND d.w_end > sqlc.arg(at)::timestamptz AND d.w_start < d.w_end
        UNION ALL
        SELECT l.customer_id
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
            WHERE ls.line_start <= sqlc.arg(at)::timestamptz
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
              END) > sqlc.arg(at)::timestamptz
              -- A valid invoice period end takes precedence unless the line has its own duration.
              AND (o.period_ends_at IS NULL OR o.period_ends_at <= ls.line_start
                   OR o.period_ends_at > sqlc.arg(at)::timestamptz OR l.access_duration_hours > 0)
              AND NOT (
                  s.status IN ('active', 'past_due')
                  AND sqlc.arg(at)::timestamptz >= COALESCE(s.current_period_starts_at, s.started_at, s.created_at)
                  AND EXISTS (
                      SELECT 1 FROM billing.subscription_items si_cur
                      WHERE si_cur.merchant_id = s.merchant_id AND si_cur.subscription_id = s.id
                        AND si_cur.product_id = l.product_id AND si_cur.removed_at IS NULL
                  )
              )
            OFFSET 0
        ) le
        WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.product_id = candidate.product_id
          AND l.source IS NULL AND l.amount >= 0
          AND CASE WHEN le.raw_end > sqlc.arg(at)::timestamptz THEN
              NOT EXISTS (
                  SELECT 1 FROM billing.subscription_changes sc
                  JOIN billing.prices tp ON tp.merchant_id = sc.merchant_id AND tp.id = sc.to_price_id
                  WHERE sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id
                    AND sc.kind IN ('price', 'item_updated')
                    AND sc.occurred_at BETWEEN ls.line_start AND sqlc.arg(at)::timestamptz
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
                    AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(at)::timestamptz
              )
          END
    ) holder
)::bigint AS holders
FROM unnest(sqlc.arg(product_ids)::uuid[]) AS candidate(product_id);

-- name: ListPaymentAffectedProducts :many
-- Products and optional subscription IDs funded by a payment, used to notify
-- access_ended when refund revocation closes the customer's last live window.
SELECT DISTINCT l.product_id::uuid AS product_id, COALESCE(o.subscription_id, l.subscription_id) AS subscription_id
FROM billing.invoices o
JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid
  AND l.product_id IS NOT NULL AND l.source IS NULL AND l.amount >= 0
  AND (o.payment_id = sqlc.arg(payment_id)::uuid
       OR EXISTS (SELECT 1 FROM billing.payments p
                  WHERE p.merchant_id = o.merchant_id AND p.id = sqlc.arg(payment_id)::uuid
                    AND p.invoice_id = o.id AND p.deleted_at IS NULL))
ORDER BY l.product_id::uuid;

-- derive.grant.missing: succeeded, positive, non-subscription payments that
-- produced no access and no wallet grant (every purchase grants one). A
-- refunded purchase keeps its window, so it is not flagged. Surface-only.
-- NULL customer_id = merchant-wide.
-- name: ListUngrantedGrantablePayments :many
SELECT p.id, p.customer_id, p.amount, p.currency
FROM billing.payments p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR p.customer_id = sqlc.narg(customer_id)::uuid)
  AND p.deleted_at IS NULL
  AND p.reversal_kind IS NULL
  AND p.amount > 0
  AND p.subscription_id IS NULL
  -- An invoice's lines name what they produced; a usage invoice's payment grants nothing.
  AND p.invoice_id IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.product_access pa
      WHERE pa.merchant_id = p.merchant_id AND pa.payment_id = p.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.product_access pa
      WHERE pa.merchant_id = p.merchant_id AND pa.source_id = p.id::text
  )
  AND NOT EXISTS (SELECT 1 FROM billing.credit_grants c WHERE c.merchant_id = p.merchant_id AND c.payment_id = p.id)
ORDER BY p.id
LIMIT sqlc.arg(row_limit)::int;

-- derive.grant.excess: live windows whose payment was refunded. Surface-only:
-- a goodwill refund may keep access, so an operator decides. NULL customer_id
-- = merchant-wide.
-- name: ListLiveAccessWithRefundedPayment :many
SELECT pa.id, pa.customer_id, pa.payment_id
FROM billing.product_access pa
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR pa.customer_id = sqlc.narg(customer_id)::uuid)
  AND pa.payment_id IS NOT NULL
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND EXISTS (
      SELECT 1 FROM billing.payments p
      LEFT JOIN LATERAL (
          SELECT true AS settled FROM billing.payments r
          WHERE r.merchant_id = p.merchant_id AND r.refunded_payment_id = p.id
            AND r.deleted_at IS NULL AND r.status = 'succeeded'
            AND r.amount < 0 AND r.reversal_kind = 'refund'
          LIMIT 1) refund ON true
      WHERE p.id = pa.payment_id AND p.merchant_id = pa.merchant_id AND p.deleted_at IS NULL
        AND refund.settled
  )
ORDER BY pa.id
LIMIT sqlc.arg(row_limit)::int;

-- name: HasInitialMembershipPaidInvoice :one
-- Refused or reversed initial membership cannot hold a non-revoked paid invoice.
SELECT EXISTS(
    SELECT 1 FROM billing.invoices o
    WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid
      AND o.subscription_id = sqlc.arg(subscription_id)::uuid
      AND o.status = 'paid'
      AND NOT EXISTS (
          SELECT 1 FROM billing.payments rp
          WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
            AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
            AND rp.deleted_at IS NULL AND rp.access_revoked_at IS NOT NULL
      )
)::boolean;

-- name: CountUnpaidEngineRenewalInvoices :one
-- Paid engine renewal invoices starting at or after the first accepted engine
-- subscription_collection period must correspond to a succeeded
-- subscription_collection action or a paid accepted_upgrade adjustment invoice.
SELECT count(*) FROM billing.invoices o
WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid
  AND o.origin = 'subscription'
  AND o.collection_owner = 'engine'
  AND o.subscription_bill_kind = 'renewal'
  AND o.status = 'paid'
  AND o.subscription_id IS NOT NULL
  AND o.period_starts_at IS NOT NULL
  AND EXISTS (
      SELECT 1 FROM billing.actions i
      WHERE i.merchant_id = o.merchant_id AND i.intent_type = 'subscription_collection'
        AND i.subscription_id = o.subscription_id
        AND o.period_starts_at >= (i.payload->'renewal'->>'period_start')::timestamptz
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.actions i
      WHERE i.merchant_id = o.merchant_id AND i.intent_type = 'subscription_collection'
        AND i.subscription_id = o.subscription_id AND i.status = 'succeeded'
        AND o.period_starts_at = (i.payload->'renewal'->>'period_start')::timestamptz
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.invoices adj
      WHERE adj.merchant_id = o.merchant_id AND adj.origin = 'subscription'
        AND adj.subscription_bill_kind = 'adjustment' AND adj.source_kind = 'accepted_upgrade'
        AND adj.status = 'paid' AND adj.subscription_id = o.subscription_id
        AND adj.period_starts_at = o.period_starts_at
  );

-- name: CustomerHasLivePaidProductOwnership :one
-- Whether the customer holds live or unexpired paid ownership of product_id
-- (or another product in tier_group): a live/unexpired subscription (primary
-- or live subscription_item) or a live purchase window. Free grants and
-- historical book_history rows are excluded.
SELECT (
    EXISTS (
        SELECT 1
        FROM billing.subscriptions s
        LEFT JOIN billing.products sp ON sp.merchant_id = s.merchant_id AND sp.id = s.product_id
        WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
          AND s.customer_id = sqlc.arg(customer_id)::uuid
          AND s.deleted_at IS NULL
          AND (s.product_id = sqlc.arg(product_id)::uuid
               OR (sqlc.narg(tier_group)::text IS NOT NULL
                   AND COALESCE(s.tier_group, sp.tier_group) = sqlc.narg(tier_group)::text))
          AND (s.status <> 'ended'
               OR s.current_period_ends_at > sqlc.arg(now)::timestamptz
               OR s.deletion_scheduled_at IS NOT NULL)
    )
    OR EXISTS (
        SELECT 1
        FROM billing.subscription_items si
        JOIN billing.subscriptions s ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
        LEFT JOIN billing.products ip ON ip.merchant_id = si.merchant_id AND ip.id = si.product_id
        WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid
          AND si.customer_id = sqlc.arg(customer_id)::uuid
          AND NOT si.is_primary AND si.removed_at IS NULL
          AND s.deleted_at IS NULL
          AND (si.product_id = sqlc.arg(product_id)::uuid
               OR (sqlc.narg(tier_group)::text IS NOT NULL
                   AND COALESCE(si.tier_group, ip.tier_group) = sqlc.narg(tier_group)::text))
          AND (s.status <> 'ended'
               OR s.current_period_ends_at > sqlc.arg(now)::timestamptz
               OR s.deletion_scheduled_at IS NOT NULL)
    )
    OR EXISTS (
        SELECT 1
        FROM billing.product_access a
        JOIN billing.products p ON p.merchant_id = a.merchant_id AND p.id = a.product_id
        WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid
          AND a.customer_id = sqlc.arg(customer_id)::uuid
          AND a.source_type = 'purchase'
          AND a.revoked_at IS NULL
          AND a.deleted_at IS NULL
          AND (a.product_id = sqlc.arg(product_id)::uuid
               OR (sqlc.narg(tier_group)::text IS NOT NULL
                   AND p.tier_group = sqlc.narg(tier_group)::text))
          AND (a.ends_at IS NULL OR a.ends_at > sqlc.arg(now)::timestamptz)
    )
)::boolean;

-- name: ListLiveGrantsForProduct :many
-- A customer's live free grants of one product (neither revoked nor deleted),
-- in deterministic start order.
SELECT * FROM billing.product_access pa
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.product_id = sqlc.arg(product_id)::uuid
  AND pa.source_type = 'grant'
  AND pa.revoked_at IS NULL
  AND pa.deleted_at IS NULL
ORDER BY pa.starts_at ASC, pa.id ASC;

-- name: GetProductAccessByMigrationSource :one
-- A migration grant recorded under its deterministic renewal source_id,
-- removed or not.
SELECT * FROM billing.product_access
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND product_id = sqlc.arg(product_id)::uuid
  AND source_type = 'grant'
  AND grant_reason = 'migration'
  AND source_id = sqlc.arg(source_id)::text
ORDER BY id DESC
LIMIT 1;

-- name: CustomerHasLiveStaffGrant :one
-- Whether the customer holds a live staff grant (grant_reason = 'staff')
-- covering product_id or another product in tier_group at now.
SELECT EXISTS (
    SELECT 1
    FROM billing.product_access pa
    JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.customer_id = sqlc.arg(customer_id)::uuid
      AND pa.source_type = 'grant'
      AND pa.grant_reason = 'staff'
      AND pa.revoked_at IS NULL
      AND pa.deleted_at IS NULL
      AND pa.starts_at <= sqlc.arg(now)::timestamptz
      AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(now)::timestamptz)
      AND (pa.product_id = sqlc.arg(product_id)::uuid
           OR (sqlc.narg(tier_group)::text IS NOT NULL
               AND p.tier_group = sqlc.narg(tier_group)::text))
)::boolean;

-- name: UpdateProductAccessNote :exec
-- Updates the optional audit note on a free grant window in place.
UPDATE billing.product_access
SET note = sqlc.narg(note)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND source_type = 'grant';

-- name: BoundGrantsForRenewal :many
-- Bounds every live non-staff free grant of (customer_id, product_id) that
-- extends past grace_ends_at (or is indefinite): future-starting grants with
-- starts_at >= grace_ends_at are soft-deleted; started or earlier-starting
-- grants are bounded to grace_ends_at with requested_ends_at set so
-- ListDurationCompWindowsEndingAfter never comp-rolls bounded grants past
-- paid renewals and they never block checkout.
UPDATE billing.product_access pa SET
    ends_at = CASE WHEN pa.starts_at < sqlc.arg(grace_ends_at)::timestamptz
        THEN sqlc.arg(grace_ends_at)::timestamptz ELSE pa.ends_at END,
    granted_ends_at = CASE WHEN pa.starts_at < sqlc.arg(grace_ends_at)::timestamptz
        THEN LEAST(COALESCE(pa.granted_ends_at, sqlc.arg(grace_ends_at)::timestamptz), sqlc.arg(grace_ends_at)::timestamptz)
        ELSE pa.granted_ends_at END,
    requested_ends_at = CASE WHEN pa.starts_at < sqlc.arg(grace_ends_at)::timestamptz
        THEN COALESCE(pa.requested_ends_at, sqlc.arg(grace_ends_at)::timestamptz)
        ELSE pa.requested_ends_at END,
    deleted_at = CASE WHEN pa.starts_at >= sqlc.arg(grace_ends_at)::timestamptz
        THEN sqlc.arg(now)::timestamptz ELSE pa.deleted_at END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.product_id = sqlc.arg(product_id)::uuid
  AND pa.source_type = 'grant'
  AND COALESCE(pa.grant_reason, '') <> 'staff'
  AND pa.revoked_at IS NULL
  AND pa.deleted_at IS NULL
  AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(grace_ends_at)::timestamptz)
RETURNING pa.*;
