-- billing.product_access: each access grant and the window it gives. A window
-- is live while it is neither revoked nor deleted; deleted windows never
-- granted access. Ending access updates the row.

-- name: InsertProductAccess :one
-- One grant at its natural key (a purchase, a source's start, a free grant's
-- idempotency key): a replay returns no row and the caller reads the recorded
-- one. Grace has no key: each is a new grant.
INSERT INTO billing.product_access (
    merchant_id, customer_id, product_id, source_type, source_id, payment_id,
    starts_at, ends_at, granted_ends_at, quantity, actor, grant_reason, note, deleted_at, provisional
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(product_id)::uuid,
    sqlc.arg(source_type)::text, sqlc.arg(source_id)::text, sqlc.narg(payment_id)::uuid,
    sqlc.arg(starts_at)::timestamptz, sqlc.narg(ends_at)::timestamptz, sqlc.narg(ends_at)::timestamptz,
    sqlc.narg(quantity)::int, sqlc.narg(actor)::text, sqlc.narg(grant_reason)::text, sqlc.narg(note)::text,
    sqlc.narg(deleted_at)::timestamptz, sqlc.arg(provisional)::boolean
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

-- name: ListBookAccessHolders :many
-- Which of the subscriptions hold live access a book supplied that no read
-- has settled.
SELECT DISTINCT pa.source_id::uuid AS subscription_id FROM billing.product_access pa
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.source_type = 'grace'
  AND pa.source_id = ANY(sqlc.arg(sources)::text[]) AND pa.provisional
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL;

-- name: ListBookAccess :many
-- A subscription's live windows a book supplied that no read has settled,
-- locked.
SELECT * FROM billing.product_access
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND source_type = 'grace'
  AND source_id = sqlc.arg(source_id)::text AND provisional
  AND revoked_at IS NULL AND deleted_at IS NULL
ORDER BY id
FOR UPDATE;

-- name: SettleBookAccess :execrows
-- A read settled a window a book supplied: it ends at ends_at, or was
-- removed at deleted_at before it started.
UPDATE billing.product_access SET
    ends_at = sqlc.narg(ends_at)::timestamptz,
    deleted_at = sqlc.narg(deleted_at)::timestamptz,
    provisional = false,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND provisional
  AND revoked_at IS NULL AND deleted_at IS NULL;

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
-- Moves a live free grant to start at starts_at, its length kept.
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
-- One keyset page of windows, newest first, of the named customers and
-- products (null: any): live at at_time when live_only, else every window
-- that was not removed.
SELECT pa.*, p.key AS product_key, p.display_name AS product_name
FROM billing.product_access pa
JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_ids)::uuid[] IS NULL OR pa.customer_id = ANY (sqlc.narg(customer_ids)::uuid[]))
  AND (sqlc.narg(product_ids)::uuid[] IS NULL OR pa.product_id = ANY (sqlc.narg(product_ids)::uuid[]))
  AND pa.deleted_at IS NULL
  AND (NOT sqlc.arg(live_only)::boolean OR (pa.revoked_at IS NULL
       AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
       AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)))
  AND (sqlc.narg(after_id)::uuid IS NULL OR pa.id < sqlc.narg(after_id)::uuid)
ORDER BY pa.id DESC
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
-- produced no access and no credit lot (every purchase grants one). A
-- refunded purchase keeps its window, so it is not flagged. Surface-only.
-- NULL customer_id = merchant-wide.
-- name: ListUngrantedGrantablePayments :many
SELECT p.id, p.customer_id, p.amount, p.currency
FROM billing.payments p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR p.customer_id = sqlc.narg(customer_id)::uuid)
  AND p.deleted_at IS NULL
  AND p.status = 'succeeded'
  AND p.amount > 0
  AND p.subscription_id IS NULL
  -- An invoice's lines name what they produced; a usage invoice's payment grants nothing.
  AND p.invoice_id IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.product_access pa
      WHERE pa.merchant_id = p.merchant_id AND (pa.payment_id = p.id OR pa.source_id = p.id::text)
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
        AND (p.status = 'refunded' OR refund.settled)
  )
ORDER BY pa.id
LIMIT sqlc.arg(row_limit)::int;

-- derive.subscription.missing: subscriptions in an access-granting state with no
-- subscription-sourced access, removed windows included; derive writes the
-- window (computed Go-side). A chargeback cancel grants no runway. scan_since skips
-- windows that ended long ago. A provider-default window ends at the paid
-- period end; dunning access is grace's. A period whose start no source
-- recorded runs to its end; a subscription with no period derives nothing
-- (its landing or its read gave its access). NULL customer_id = merchant-wide.
-- name: ListUngrantedSubscriptions :many
SELECT s.id, s.customer_id, s.product_id, s.status,
       s.current_period_starts_at, s.current_period_ends_at,
       s.started_at, s.ended_at, s.access_duration_hours_snapshot, s.provider_access_default_snapshot
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
  AND s.deleted_at IS NULL
  -- Engine card access is authored only by its atomic accepted-payment writer.
  AND NOT (s.collection_policy='engine' AND s.rail IN ('nmi','stripe'))
  AND (s.status IN ('active', 'canceled', 'unverified', 'awaiting_method') OR (s.status = 'past_due' AND s.collection_policy <> 'engine'))
  AND NOT (s.status = 'canceled' AND s.cancel_type = 'chargeback')
  AND s.current_period_ends_at IS NOT NULL
  -- A period of unknown start that ended by held_at with no paid bill of it
  -- grants nothing: derive declines it, so it is no finding.
  AND NOT (s.current_period_starts_at IS NULL AND s.current_period_ends_at <= sqlc.arg(held_at)::timestamptz
       AND (s.provider_access_default_snapshot OR s.access_duration_hours_snapshot IS NOT NULL)
       AND NOT EXISTS (SELECT 1 FROM billing.invoices b
                        WHERE b.merchant_id = s.merchant_id AND b.subscription_id = s.id AND b.origin = 'subscription' AND b.status = 'complete'
                          AND b.period_starts_at < s.current_period_ends_at AND b.period_ends_at >= s.current_period_ends_at))
  AND (s.provider_access_default_snapshot AND s.current_period_ends_at >= sqlc.arg(scan_since)::timestamptz
       OR NOT s.provider_access_default_snapshot AND (s.access_duration_hours_snapshot IS NULL OR
       COALESCE(s.current_period_starts_at + s.access_duration_hours_snapshot * interval '1 hour', s.current_period_ends_at) >= sqlc.arg(scan_since)::timestamptz))
  AND NOT EXISTS (
      SELECT 1 FROM billing.product_access pa
      WHERE pa.merchant_id = s.merchant_id
        AND pa.source_type = 'subscription' AND pa.source_id = s.id::text
  )
ORDER BY s.current_period_ends_at, s.id
LIMIT sqlc.arg(row_limit)::int;

-- derive.wallet.missing: succeeded Solana wallet payments with a stored access
-- window (metadata.expiration_rfc3339) and no access. The stored expiry makes the
-- window [purchased_at, expiration) unambiguous, so unlike derive.grant.missing
-- this auto-repairs.
-- name: ListUngrantedWalletPayments :many
SELECT DISTINCT p.id, p.customer_id, p.purchased_at,
       (p.metadata->>'expiration_rfc3339')::timestamptz AS expires_at, l.product_id
FROM billing.payments p
JOIN billing.invoice_lines l ON l.invoice_id = p.invoice_id AND l.merchant_id = p.merchant_id AND l.product_id IS NOT NULL
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR p.customer_id = sqlc.narg(customer_id)::uuid)
  AND p.deleted_at IS NULL
  AND p.rail = 'solana'
  AND p.status = 'succeeded'
  AND p.amount > 0
  AND p.subscription_id IS NULL
  AND p.metadata->>'expiration_rfc3339' IS NOT NULL
  AND p.metadata->>'expiration_rfc3339' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}'
  AND (p.metadata->>'expiration_rfc3339')::timestamptz > p.purchased_at
  AND (p.metadata->>'expiration_rfc3339')::timestamptz >= sqlc.arg(scan_since)::timestamptz
  AND NOT EXISTS (
      SELECT 1 FROM billing.product_access pa
      WHERE pa.merchant_id = p.merchant_id
        AND ((pa.source_type = 'purchase' AND pa.source_id = p.id::text) OR pa.payment_id = p.id)
  )
  AND NOT EXISTS (SELECT 1 FROM billing.credit_grants c WHERE c.merchant_id = p.merchant_id AND c.payment_id = p.id)
ORDER BY p.purchased_at, p.id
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
-- grants following a declined attempt whose later retry bought the same window.
SELECT count(*) FROM billing.product_access g
WHERE g.merchant_id=sqlc.arg(merchant_id)::uuid AND g.source_type='subscription'
  AND EXISTS (SELECT 1 FROM billing.provider_intents i
    WHERE i.merchant_id=g.merchant_id AND i.intent_type='subscription_collection'
      AND i.subscription_id::text=g.source_id
      AND g.starts_at >= (i.payload->'renewal'->>'period_start')::timestamptz)
  AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i
    WHERE i.merchant_id=g.merchant_id AND i.intent_type='subscription_collection'
      AND i.subscription_id::text=g.source_id AND i.status='succeeded'
      AND g.starts_at=(i.payload->'renewal'->>'period_start')::timestamptz
      AND g.granted_ends_at IS NOT DISTINCT FROM
          (i.payload->'renewal'->>'period_start')::timestamptz +
          (i.payload->'renewal'->>'access_duration_hours')::int * interval '1 hour');

-- name: GetSubscriptionPeriodBill :one
-- The start of a paid bill of the subscription's period ending at
-- period_ends_at: evidence that period was held. No row without one.
SELECT b.period_starts_at::timestamptz AS period_starts_at
FROM billing.invoices b
WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.subscription_id = sqlc.arg(subscription_id)::uuid
  AND b.origin = 'subscription' AND b.status = 'complete'
  AND b.period_starts_at < sqlc.arg(period_ends_at)::timestamptz AND b.period_ends_at >= sqlc.arg(period_ends_at)::timestamptz
ORDER BY b.period_starts_at DESC
LIMIT 1;
