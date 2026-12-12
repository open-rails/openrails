-- billing.product_access: each access grant and the window it gives. A window
-- is live while it is neither revoked nor deleted; deleted windows never
-- granted access. Ending access updates the row.

-- name: InsertProductAccess :one
-- One grant at its natural key (a purchase, a source's start, a free grant's
-- idempotency key): a replay returns no row and the caller reads the recorded
-- one. Grace has no key: each is a new grant.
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

-- An access window is a distinct fact even when it overlaps another paid
-- window or has no expiry. A replay must not reinstate a revoked or bounded
-- grant, so it matches the end granted, not the live one. A window no source
-- dates (no starts_at) is its source's of the same end, whenever recorded.
-- name: ProductAccessWindowExists :one
SELECT EXISTS (
    SELECT 1 FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.customer_id = sqlc.arg(customer_id)::uuid
      AND pa.product_id = sqlc.arg(product_id)::uuid
      AND pa.source_type = sqlc.arg(source_type)::text
      AND pa.source_id = sqlc.arg(source_id)::text
      AND (sqlc.narg(starts_at)::timestamptz IS NULL OR pa.starts_at = sqlc.narg(starts_at)::timestamptz)
      AND pa.granted_ends_at IS NOT DISTINCT FROM sqlc.narg(ends_at)::timestamptz
      AND COALESCE(pa.quantity, 1) = COALESCE(sqlc.narg(quantity)::integer, 1)
      AND (pa.revoked_at IS NULL OR pa.revoke_reason IS DISTINCT FROM 'superseded')
) AS exists;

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

-- name: ListCustomerSubscriptionsForAccess :many
-- All non-deleted subscriptions of one customer with pricing cadence, book
-- import as_of timestamp, and unanswered subscription_collection action flag
-- for deterministic access recomputation.
SELECT s.id, s.product_id, s.quantity, s.status, s.dunning_state,
       s.collection_policy, s.cancel_at_period_end, s.end_reason,
       s.started_at, s.current_period_starts_at, s.current_period_ends_at,
       s.canceled_at, s.ended_at, s.provider_read_at,
       s.access_duration_hours_snapshot, s.provider_access_default_snapshot,
       s.calendar_anchor_at,
       pr.billing_interval_hours, pr.billing_interval_months,
       (SELECT ir.applied_as_of
        FROM billing.import_records ir
        WHERE ir.merchant_id = s.merchant_id
          AND ir.kind = 'subscription'
          AND ir.object_id = s.id
        ORDER BY ir.applied_as_of DESC NULLS LAST, ir.id DESC
        LIMIT 1) AS book_as_of,
       EXISTS (
           SELECT 1 FROM billing.actions a
           WHERE a.merchant_id = s.merchant_id
             AND a.subscription_id = s.id
             AND a.intent_type = 'subscription_collection'
             AND a.status IN ('in_flight', 'unknown_needs_verify')
             AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
       )::boolean AS has_in_flight_collection
FROM billing.subscriptions s
LEFT JOIN billing.prices pr
  ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.customer_id = sqlc.arg(customer_id)::uuid
  AND s.deleted_at IS NULL
ORDER BY s.id;

-- name: ListCustomerSubscriptionItemsForAccess :many
-- All live (non-removed) subscription items of one customer for access
-- recomputation.
SELECT si.subscription_id, si.product_id, si.quantity, si.is_primary,
       si.access_duration_hours_snapshot, si.provider_access_default_snapshot
FROM billing.subscription_items si
WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid
  AND si.customer_id = sqlc.arg(customer_id)::uuid
  AND si.removed_at IS NULL
ORDER BY si.subscription_id, si."position", si.id;

-- name: ListCustomerPaidSubscriptionPeriods :many
-- Settled paid subscription invoice lines for one customer, including
-- refund-revocation decisions on the backing payment.
SELECT
    coalesce(o.subscription_id, l.subscription_id)::uuid AS subscription_id,
    l.product_id::uuid AS product_id,
    o.payment_id,
    coalesce(o.subscription_bill_kind, '')::text AS bill_kind,
    o.period_starts_at,
    o.period_ends_at,
    l.service_starts_at,
    l.service_ends_at,
    s.started_at AS subscription_started_at,
    s.calendar_anchor_at,
    l.billing_interval_hours,
    l.billing_interval_months,
    l.access_duration_hours,
    l.provider_access_default,
    pt.from_due_at AS terms_from_due_at,
    CASE WHEN s.terms_source = 'order:' || o.id::text THEN s.terms_due_at END AS terms_due_at,
    l.quantity,
    EXISTS (
        SELECT 1 FROM billing.payments rp
        WHERE rp.merchant_id = o.merchant_id
          AND rp.customer_id = o.customer_id
          AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
          AND rp.deleted_at IS NULL
          AND rp.metadata->>'refund_access_revoked' = 'true'
    )::boolean AS refund_access_revoked
FROM billing.invoices o
JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
JOIN billing.subscriptions s ON s.merchant_id = o.merchant_id AND s.customer_id = o.customer_id
  AND s.deleted_at IS NULL AND s.id = coalesce(o.subscription_id, l.subscription_id)
LEFT JOIN billing.subscription_changes pt ON pt.merchant_id = o.merchant_id
  AND pt.subscription_id = s.id AND pt.kind = 'terms' AND pt.from_source = 'order:' || o.id::text
WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid
  AND o.customer_id = sqlc.arg(customer_id)::uuid
  AND o.status = 'paid'
  AND l.product_id IS NOT NULL
  AND l.source IS NULL
  AND l.amount >= 0
  AND coalesce(o.subscription_id, l.subscription_id) IS NOT NULL
ORDER BY coalesce(o.period_starts_at, s.started_at) ASC NULLS LAST, o.id, l.position;

-- name: ListCustomerProductAccessForRecompute :many
-- All non-deleted product_access rows of one customer, annotated with
-- invoice_lines FK reference, duration-purchase flag, payment timestamp, and
-- payment refund-revocation state.
SELECT pa.id, pa.merchant_id, pa.customer_id, pa.product_id, pa.source_type, pa.source_id,
       pa.payment_id, pa.starts_at, pa.ends_at, pa.granted_ends_at, pa.requested_ends_at,
       pa.revoked_at, pa.revoke_reason, pa.deleted_at, pa.created_at, pa.updated_at,
       pa.quantity, pa.actor, pa.grant_reason, pa.note,
       EXISTS (
           SELECT 1 FROM billing.invoice_lines il
           WHERE il.merchant_id = pa.merchant_id AND il.product_access_id = pa.id
       )::boolean AS referenced_by_invoice_line,
       EXISTS (
           SELECT 1 FROM billing.invoice_lines il
           WHERE il.merchant_id = pa.merchant_id AND il.product_access_id = pa.id
             AND il.access_duration_hours IS NOT NULL
       )::boolean AS is_duration_purchase,
       p.occurred_at AS payment_occurred_at,
       COALESCE(p.metadata->>'refund_access_revoked' = 'true', false)::boolean AS payment_refund_revoked
FROM billing.product_access pa
LEFT JOIN billing.payments p
  ON p.merchant_id = pa.merchant_id AND p.id = pa.payment_id AND p.deleted_at IS NULL
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.deleted_at IS NULL
ORDER BY pa.id;

-- name: UpdateProjectedProductAccess :exec
-- In-place projection update preserving row UUID and FK integrity.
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

-- name: HardDeleteUnreferencedGraceAccess :exec
-- Removes obsolete unstarted derived grace rows without leaving tombstones;
-- guards against invoice_lines FK references.
DELETE FROM billing.product_access pa
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pa.id = sqlc.arg(id)::uuid
  AND pa.source_type = 'grace'
  AND NOT EXISTS (
      SELECT 1 FROM billing.invoice_lines il
      WHERE il.merchant_id = pa.merchant_id AND il.product_access_id = pa.id
  );

-- name: SoftDeleteProjectedProductAccess :many
-- Soft-deletes an obsolete projected window (preserving FK references).
UPDATE billing.product_access pa SET
    deleted_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pa.id = sqlc.arg(id)::uuid
  AND pa.deleted_at IS NULL
RETURNING pa.id;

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

-- name: ListLiveProductsBySource :many
-- The products a source (a subscription or grace allowance) gives now or later.
SELECT DISTINCT pa.product_id FROM billing.product_access pa
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pa.source_type = sqlc.arg(source_type)::text AND pa.source_id = sqlc.arg(source_id)::text
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
ORDER BY pa.product_id;

-- name: AcquireAccessTimelineLock :exec
-- Transaction-scoped advisory lock serializing timeline updates per
-- (customer, product); the key is hashed in Go.
SELECT pg_advisory_xact_lock(sqlc.arg(key)::bigint);

-- name: GetAccessTimelineTailEnd :one
-- The latest finite end of a customer's live product windows, excluding free
-- grants when paid_only.
SELECT pa.ends_at FROM billing.product_access pa
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.product_id = sqlc.arg(product_id)::uuid
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.ends_at IS NOT NULL
  AND (NOT sqlc.arg(paid_only)::boolean OR pa.source_type <> 'grant')
ORDER BY pa.ends_at DESC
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
-- Live finite paid non-purchase windows (subscriptions, grace, book history)
-- that duration purchases stack after when overlapping.
SELECT pa.starts_at, pa.ends_at
FROM billing.product_access pa
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.product_id = sqlc.arg(product_id)::uuid
  AND pa.source_type NOT IN ('grant', 'purchase')
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.ends_at IS NOT NULL
ORDER BY pa.starts_at ASC, pa.ends_at ASC;

-- name: ListGrantWindowsEndingAfter :many
-- A customer's live, finite free grants of a product still running after at,
-- in start order: the free time a paid window starting at at would overlap.
SELECT * FROM billing.product_access pa
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.product_id = sqlc.arg(product_id)::uuid AND pa.source_type = 'grant'
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.ends_at > sqlc.arg(at)::timestamptz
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

-- name: EndActiveProductAccessBySubscription :many
-- Bounds a subscription's live windows to a proven end. Future-start windows are
-- removed by SoftDeleteFutureProductAccessBySubscription.
UPDATE billing.product_access pa SET
    ends_at = sqlc.arg(ends_at)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.source_type = 'subscription'
  AND pa.source_id = sqlc.arg(source_id)::text
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.starts_at < sqlc.arg(ends_at)::timestamptz
  AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(ends_at)::timestamptz)
RETURNING pa.id;

-- name: SoftDeleteFutureProductAccessBySubscription :many
-- The subscription boundary removes windows that start at or after it.
UPDATE billing.product_access pa SET
    deleted_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.source_type = 'subscription'
  AND pa.source_id = sqlc.arg(source_id)::text
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.starts_at >= sqlc.arg(ends_at)::timestamptz
RETURNING pa.id;

-- name: RetractFutureProductAccessByPayment :many
-- A refund removes the payment's windows that have not started.
UPDATE billing.product_access pa SET
    deleted_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.payment_id = sqlc.arg(payment_id)::uuid
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.starts_at >= sqlc.arg(ends_at)::timestamptz
RETURNING pa.id;

-- name: RevokeActiveProductAccessByPayment :many
-- A refund or chargeback ends the payment's started windows at ends_at and
-- revokes them.
UPDATE billing.product_access pa SET
    ends_at = sqlc.arg(ends_at)::timestamptz,
    revoked_at = sqlc.arg(now)::timestamptz,
    revoke_reason = sqlc.arg(revoke_reason)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.payment_id = sqlc.arg(payment_id)::uuid
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.starts_at < sqlc.arg(ends_at)::timestamptz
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
-- Whether the customer holds the product at at_time.
SELECT EXISTS (
    SELECT 1 FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
      AND pa.product_id = sqlc.arg(product_id)::uuid
      AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
      AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
      AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)
);

-- name: ListProductAccessPage :many
-- One keyset page of windows, active first, then scheduled, then expired or
-- revoked, newest first within each group, of the named customers and products
-- (null: any): live at at_time when live_only, else every window that was not
-- removed.
SELECT pa.*, p.key AS product_key, p.display_name AS product_name
FROM billing.product_access pa
JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
LEFT JOIN billing.product_access cur
  ON sqlc.narg(after_id)::uuid IS NOT NULL
 AND cur.merchant_id = sqlc.arg(merchant_id)::uuid
 AND cur.id = sqlc.narg(after_id)::uuid
CROSS JOIN LATERAL (
    SELECT CASE
               WHEN pa.revoked_at IS NULL
                AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
                AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz) THEN 0
               WHEN pa.revoked_at IS NULL
                AND pa.starts_at > sqlc.arg(at_time)::timestamptz THEN 1
               ELSE 2
           END AS rank,
           CASE
               WHEN cur.id IS NULL THEN NULL::int
               WHEN cur.revoked_at IS NULL
                AND cur.starts_at <= sqlc.arg(at_time)::timestamptz
                AND (cur.ends_at IS NULL OR cur.ends_at > sqlc.arg(at_time)::timestamptz) THEN 0
               WHEN cur.revoked_at IS NULL
                AND cur.starts_at > sqlc.arg(at_time)::timestamptz THEN 1
               ELSE 2
           END AS cur_rank
) r
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_ids)::uuid[] IS NULL OR pa.customer_id = ANY (sqlc.narg(customer_ids)::uuid[]))
  AND (sqlc.narg(product_ids)::uuid[] IS NULL OR pa.product_id = ANY (sqlc.narg(product_ids)::uuid[]))
  AND pa.deleted_at IS NULL
  AND (NOT sqlc.arg(live_only)::boolean OR (pa.revoked_at IS NULL
       AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
       AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)))
  AND (sqlc.narg(after_id)::uuid IS NULL
       OR (r.cur_rank IS NOT NULL AND (r.rank > r.cur_rank OR (r.rank = r.cur_rank AND pa.id < sqlc.narg(after_id)::uuid)))
       OR (r.cur_rank IS NULL AND pa.id < sqlc.narg(after_id)::uuid))
ORDER BY r.rank ASC, pa.id DESC
LIMIT sqlc.arg(fetch_limit)::int;

-- name: ListProductAccessViews :many
SELECT pa.*, p.key AS product_key, p.display_name AS product_name
FROM billing.product_access pa
JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.id = ANY(sqlc.arg(ids)::uuid[]) AND pa.deleted_at IS NULL;

-- name: CountLiveProductHolders :many
-- How many customers hold each product at at.
SELECT candidate.product_id::uuid AS product_id, (
    SELECT count(DISTINCT pa.customer_id) FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.product_id = candidate.product_id
      AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
      AND pa.starts_at <= sqlc.arg(at)::timestamptz
      AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at)::timestamptz)
)::bigint AS holders
FROM unnest(sqlc.arg(product_ids)::uuid[]) AS candidate(product_id);

-- name: ListLiveAccessBySubscriptions :many
-- The live windows the listed subscriptions give at at_time.
SELECT pa.* FROM billing.product_access pa
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pa.source_type IN ('subscription', 'grace') AND pa.source_id = ANY(sqlc.arg(source_ids)::text[])
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
  AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)
ORDER BY pa.source_id, pa.ends_at DESC NULLS FIRST, pa.id;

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

-- name: ListInitialMembershipAccess :many
-- The source's grants starting before the accepted initial period ends, as
-- granted: later revocations and bounds do not rewrite this initial history.
SELECT * FROM billing.product_access
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND source_type='subscription'
  AND source_id=sqlc.arg(subscription_id)::uuid::text
  AND starts_at < sqlc.arg(before)::timestamptz
ORDER BY id LIMIT sqlc.arg(row_limit)::int;

-- name: HasInitialMembershipAccess :one
-- Refused or still-pending initial membership cannot own a grant at any instant.
SELECT EXISTS(SELECT 1 FROM billing.product_access
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND source_type='subscription'
  AND source_id=sqlc.arg(subscription_id)::uuid::text)::boolean;

-- name: ListRenewalAccessForArchive :many
SELECT * FROM billing.product_access
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND source_type='subscription'
  AND source_id=sqlc.arg(subscription_id)::uuid::text
  AND starts_at=sqlc.arg(period_start)::timestamptz
ORDER BY id LIMIT sqlc.arg(row_limit)::int;

-- name: CountUnpaidEngineRenewalAccess :one
-- Initial and pre-engine history precedes the first accepted engine period.
-- Every later source grant needs its own successful accepted period, including
-- grants following a declined attempt whose later retry bought the same window,
-- or a paid accepted_upgrade adjustment invoice (paid or exact-price $0).
SELECT count(*) FROM billing.product_access g
WHERE g.merchant_id=sqlc.arg(merchant_id)::uuid AND g.source_type='subscription'
  AND EXISTS (SELECT 1 FROM billing.actions i
    WHERE i.merchant_id=g.merchant_id AND i.intent_type='subscription_collection'
      AND i.subscription_id::text=g.source_id
      AND g.starts_at >= (i.payload->'renewal'->>'period_start')::timestamptz)
  AND NOT EXISTS (SELECT 1 FROM billing.actions i
    WHERE i.merchant_id=g.merchant_id AND i.intent_type='subscription_collection'
      AND i.subscription_id::text=g.source_id AND i.status='succeeded'
      AND g.starts_at=(i.payload->'renewal'->>'period_start')::timestamptz
      AND g.granted_ends_at IS NOT DISTINCT FROM
          (i.payload->'renewal'->>'period_start')::timestamptz +
          (i.payload->'renewal'->>'access_duration_hours')::int * interval '1 hour')
  AND NOT EXISTS (SELECT 1 FROM billing.invoices o
    JOIN billing.invoice_lines l ON l.merchant_id=o.merchant_id AND l.invoice_id=o.id
    WHERE o.merchant_id=g.merchant_id AND o.origin='subscription'
      AND o.subscription_bill_kind='adjustment' AND o.source_kind='accepted_upgrade'
      AND o.status='paid' AND o.subscription_id::text=g.source_id
      AND l.product_id=g.product_id AND o.period_starts_at=g.starts_at
      AND g.granted_ends_at IS NOT DISTINCT FROM
          CASE WHEN l.provider_access_default THEN o.period_ends_at
               WHEN l.access_duration_hours IS NOT NULL THEN o.period_starts_at + l.access_duration_hours * interval '1 hour'
               ELSE NULL END);


