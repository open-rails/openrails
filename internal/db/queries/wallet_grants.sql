-- Wallet grants (billing.credit_grants). A grant's remaining amount is its
-- amount plus the wallet transactions naming it, kept on the row by
-- balance.Post. Spending order is priority, then the soonest expiry (none
-- last), then the oldest: one order for every read that spends or projects.

-- name: InsertWalletGrant :one
-- A grant, inserted with its deposit: remaining starts at amount.
INSERT INTO billing.credit_grants (
    merchant_id, customer_id, currency, unit_scale, amount, remaining, priority, funding_source, paid_amount, paid_currency,
    source, source_id, invoker, product_id, invoice_line_id, payment_id, description, effective_at, expires_at, origin_grant_id,
    applicable_product_ids, applicable_meter_keys, applicable_origins
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(unit_scale)::smallint,
    sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, sqlc.arg(priority)::smallint, sqlc.arg(funding_source)::text,
    sqlc.arg(paid_amount)::bigint, sqlc.narg(paid_currency)::text,
    sqlc.arg(source)::text, sqlc.narg(source_id)::text, sqlc.arg(invoker)::text, sqlc.narg(product_id)::uuid,
    sqlc.narg(invoice_line_id)::uuid, sqlc.narg(payment_id)::uuid, sqlc.narg(description)::text,
    sqlc.arg(effective_at)::timestamptz, sqlc.narg(expires_at)::timestamptz, sqlc.narg(origin_grant_id)::uuid,
    sqlc.narg(applicable_product_ids)::uuid[], sqlc.narg(applicable_meter_keys)::text[], sqlc.narg(applicable_origins)::text[]
)
RETURNING *;

-- name: GetWalletGrantByID :one
SELECT * FROM billing.credit_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: VoidWalletGrant :execrows
UPDATE billing.credit_grants
SET voided_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND voided_at IS NULL;

-- name: GetWalletGrantBySourceID :one
-- A funding's once-only key: the grant already funded at it.
SELECT * FROM billing.credit_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND source_id = sqlc.arg(source_id)::text;

-- name: GetPurchasedWalletGrant :one
-- The grant a payment bought.
SELECT * FROM billing.credit_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND payment_id = sqlc.arg(payment_id)::uuid
  AND funding_source IN ('purchase', 'recurring');

-- name: ListSpendableWalletGrants :many
-- Live grants (effective, unexpired, not voided) matching the target draw
-- scope (fail-closed) with an amount left, in spending order (priority ASC,
-- scoped before unrestricted, soonest expiry, oldest). A posting through an
-- instant draws the grants that had not lapsed just before it (live_at), and
-- of a credit allowance's, and of credit given back to usage, only those that
-- had begun by then: neither pays for usage before it. Reads only; a draw
-- locks them.
SELECT id, amount, priority, expires_at, created_at, remaining AS available, funding_source, source,
       applicable_product_ids, applicable_meter_keys, applicable_origins
FROM billing.credit_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND remaining > 0 AND voided_at IS NULL
  AND effective_at <= sqlc.arg(as_of)::timestamptz
  AND (expires_at IS NULL OR expires_at > COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
  AND (source NOT IN ('allowance', 'usage_reversal') OR effective_at <= COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
  AND (applicable_origins IS NULL OR (sqlc.narg(origin)::text IS NOT NULL AND sqlc.narg(origin)::text = ANY(applicable_origins)))
  AND (applicable_product_ids IS NULL OR (sqlc.narg(product_id)::uuid IS NOT NULL AND sqlc.narg(product_id)::uuid = ANY(applicable_product_ids)))
  AND (applicable_meter_keys IS NULL OR (sqlc.narg(meter_key)::text IS NOT NULL AND sqlc.narg(meter_key)::text = ANY(applicable_meter_keys)))
ORDER BY priority ASC,
         (applicable_product_ids IS NOT NULL OR applicable_meter_keys IS NOT NULL OR applicable_origins IS NOT NULL) DESC,
         expires_at ASC NULLS LAST, created_at ASC, id ASC;

-- name: LockSpendableWalletGrants :many
-- ListSpendableWalletGrants, locked in spending order for a draw.
SELECT id, amount, priority, expires_at, created_at, remaining AS available, funding_source, source,
       applicable_product_ids, applicable_meter_keys, applicable_origins
FROM billing.credit_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND remaining > 0 AND voided_at IS NULL
  AND effective_at <= sqlc.arg(as_of)::timestamptz
  AND (expires_at IS NULL OR expires_at > COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
  AND (source NOT IN ('allowance', 'usage_reversal') OR effective_at <= COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
  AND (applicable_origins IS NULL OR (sqlc.narg(origin)::text IS NOT NULL AND sqlc.narg(origin)::text = ANY(applicable_origins)))
  AND (applicable_product_ids IS NULL OR (sqlc.narg(product_id)::uuid IS NOT NULL AND sqlc.narg(product_id)::uuid = ANY(applicable_product_ids)))
  AND (applicable_meter_keys IS NULL OR (sqlc.narg(meter_key)::text IS NOT NULL AND sqlc.narg(meter_key)::text = ANY(applicable_meter_keys)))
ORDER BY priority ASC,
         (applicable_product_ids IS NOT NULL OR applicable_meter_keys IS NOT NULL OR applicable_origins IS NOT NULL) DESC,
         expires_at ASC NULLS LAST, created_at ASC, id ASC
FOR UPDATE;

-- name: ListLiveWalletGrants :many
-- All live grants (effective, unexpired, not voided) with an amount left, in
-- spending order, without scope predicates: used by multi-line/multi-meter
-- drawdown planning and balance projection.
SELECT id, amount, priority, expires_at, created_at, remaining AS available, funding_source, source,
       applicable_product_ids, applicable_meter_keys, applicable_origins
FROM billing.credit_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND remaining > 0 AND voided_at IS NULL
  AND effective_at <= sqlc.arg(as_of)::timestamptz
  AND (expires_at IS NULL OR expires_at > COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
  AND (source NOT IN ('allowance', 'usage_reversal') OR effective_at <= COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
ORDER BY priority ASC,
         (applicable_product_ids IS NOT NULL OR applicable_meter_keys IS NOT NULL OR applicable_origins IS NOT NULL) DESC,
         expires_at ASC NULLS LAST, created_at ASC, id ASC;

-- name: LockLiveWalletGrants :many
-- ListLiveWalletGrants, locked in spending order for a multi-allocation draw.
SELECT id, amount, priority, expires_at, created_at, remaining AS available, funding_source, source,
       applicable_product_ids, applicable_meter_keys, applicable_origins
FROM billing.credit_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND remaining > 0 AND voided_at IS NULL
  AND effective_at <= sqlc.arg(as_of)::timestamptz
  AND (expires_at IS NULL OR expires_at > COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
  AND (source NOT IN ('allowance', 'usage_reversal') OR effective_at <= COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
ORDER BY priority ASC,
         (applicable_product_ids IS NOT NULL OR applicable_meter_keys IS NOT NULL OR applicable_origins IS NOT NULL) DESC,
         expires_at ASC NULLS LAST, created_at ASC, id ASC
FOR UPDATE;

-- name: ListLapsedWalletGrants :many
-- Grants past their expiry with an amount left, to expire: those that
-- expired by as_of, and of a credit allowance's and credit given back to
-- usage only those that expired by allowance_as_of, which waits for the late
-- usage of their window.
SELECT id, expires_at::timestamptz AS expires_at, remaining
FROM billing.credit_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND remaining > 0
  AND expires_at IS NOT NULL AND expires_at <= sqlc.arg(as_of)::timestamptz
  AND (source NOT IN ('allowance', 'usage_reversal') OR expires_at <= sqlc.arg(allowance_as_of)::timestamptz)
ORDER BY expires_at ASC, id ASC;

-- name: ListAllowanceWalletGrants :many
-- The grants credit allowances issued the customers in a unit for the
-- windows that start at or after starts_from, in window order, with what
-- lapsed at each one's end. The allowance and window are in source_id.
SELECT g.customer_id, g.id, g.source_id, g.amount, g.remaining, g.effective_at, g.expires_at,
       COALESCE(-x.amount, 0)::bigint AS expired
FROM billing.credit_grants g
LEFT JOIN billing.credit_transactions x ON x.merchant_id = g.merchant_id AND x.grant_id = g.id AND x.type = 'expire'
WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND g.currency = sqlc.arg(currency)::text AND g.source = 'allowance'
  AND g.effective_at >= sqlc.arg(starts_from)::timestamptz
ORDER BY g.customer_id, g.effective_at, g.created_at, g.id;

-- name: ListEndedAllowanceWalletGrants :many
-- Allowance and usage-reversal grants whose expiry has passed by as_of and
-- still hold a remaining amount: what reads exclude beyond the unposted usage
-- each window still pays, however many windows ago it ended.
SELECT customer_id, effective_at, expires_at::timestamptz AS expires_at, remaining
FROM billing.credit_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND currency = sqlc.arg(currency)::text AND remaining > 0 AND voided_at IS NULL
  AND source IN ('allowance', 'usage_reversal')
  AND expires_at IS NOT NULL AND expires_at <= sqlc.arg(as_of)::timestamptz
ORDER BY customer_id, expires_at, effective_at, created_at, id;

-- name: ListUsageFallGrants :many
-- The grants that may give back credit a fall's credit share came from, in
-- the order they give it back: those whose usage posting draws named the
-- invoices carrying the fallen periods' lines, then those drawn by usage
-- postings since the earliest fallen period began; within each the newest
-- draw first, and of one posting's draws the reverse of spending order. Each
-- with its window, source, what usage drew of it in all and what earlier
-- falls gave back of it or took of it lapsed (the customer's grants of usage
-- given back whose source_id names it second, read once).
WITH given AS (
    SELECT split_part(b.source_id, ':', 2) AS origin, sum(b.amount)::bigint AS amount
    FROM billing.credit_grants b
    WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.customer_id = sqlc.arg(customer_id)::uuid
      AND b.currency = sqlc.arg(currency)::text AND b.source = 'usage_reversal'
    GROUP BY 1
), recent AS (
    SELECT x.grant_id, max(x.occurred_at) AS last_drawn_at, COALESCE(bool_or(x.invoice_id = ANY(sqlc.arg(invoice_ids)::uuid[])), false) AS paid_them
    FROM billing.credit_transactions x
    WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.customer_id = sqlc.arg(customer_id)::uuid
      AND x.currency = sqlc.arg(currency)::text AND x.type = 'spend' AND x.amount < 0
      AND x.operation = sqlc.arg(operation)::text
      AND (x.invoice_id = ANY(sqlc.arg(invoice_ids)::uuid[]) OR x.occurred_at >= sqlc.arg(since)::timestamptz)
    GROUP BY x.grant_id
)
SELECT g.id, g.origin_grant_id, g.effective_at, g.expires_at,
       g.applicable_product_ids, g.applicable_meter_keys, g.applicable_origins,
       COALESCE(t.drawn, 0)::bigint AS drawn, COALESCE(given.amount, 0)::bigint AS given_back
FROM recent d
JOIN billing.credit_grants g ON g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.id = d.grant_id
CROSS JOIN LATERAL (
    SELECT -sum(x.amount) AS drawn
    FROM billing.credit_transactions x
    WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id
      AND x.type = 'spend' AND x.amount < 0 AND x.operation = sqlc.arg(operation)::text
) t
LEFT JOIN given ON given.origin = g.id::text
ORDER BY d.paid_them DESC, d.last_drawn_at DESC, g.priority DESC,
         (g.applicable_product_ids IS NOT NULL OR g.applicable_meter_keys IS NOT NULL OR g.applicable_origins IS NOT NULL) ASC,
         g.expires_at DESC NULLS FIRST, g.created_at DESC, g.id DESC;

-- name: CreditExpiryDueBy :one
-- CROSS-MERCHANT: an indexed due-work probe by grant expiry; a credit
-- allowance's grant, or credit given back to usage, once it expired by
-- allowance_now.
SELECT EXISTS (
    SELECT 1 FROM billing.credit_grants
    WHERE expires_at IS NOT NULL AND expires_at <= sqlc.arg(now)::timestamptz
      AND remaining > 0
      AND (source NOT IN ('allowance', 'usage_reversal') OR expires_at <= sqlc.arg(allowance_now)::timestamptz)
);

-- name: ListDueCreditExpiries :many
-- CROSS-MERCHANT: a cursor over the grants that still own unexpired work; a
-- credit allowance's, or credit given back, once it expired by allowance_now.
SELECT merchant_id, id, customer_id, currency, expires_at::timestamptz AS expires_at
FROM billing.credit_grants
WHERE expires_at IS NOT NULL AND expires_at <= sqlc.arg(now)::timestamptz
  AND remaining > 0
  AND (source NOT IN ('allowance', 'usage_reversal') OR expires_at <= sqlc.arg(allowance_now)::timestamptz)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR
       (expires_at, merchant_id, id) > (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_merchant_id)::uuid, sqlc.narg(after_id)::uuid))
ORDER BY expires_at, merchant_id, id
LIMIT sqlc.arg(row_limit)::int;

-- Customer support reads: the grant and what its transactions did.

-- name: ListCustomerWalletGrants :many
WITH page AS (
  SELECT g.* FROM billing.credit_grants g
  WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid
    AND g.customer_id = sqlc.arg(customer_id)::uuid
    AND (sqlc.narg(currency)::text IS NULL OR g.currency = sqlc.narg(currency)::text)
    AND (sqlc.narg(source_id)::text IS NULL OR g.source_id = sqlc.narg(source_id)::text)
    AND (sqlc.narg(after_at)::timestamptz IS NULL
     OR (g.created_at, g.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  ORDER BY g.created_at DESC, g.id DESC
  LIMIT sqlc.arg(row_limit)::int
)
SELECT g.id, g.customer_id, g.currency, g.amount, g.priority, g.funding_source, g.paid_amount, g.paid_currency,
       g.source_id, g.description, g.effective_at, g.expires_at, g.voided_at, g.created_at, g.remaining,
       g.applicable_product_ids, g.applicable_meter_keys, g.applicable_origins,
       COALESCE(t.spent, 0)::bigint AS spent, COALESCE(t.expired, 0)::bigint AS expired,
       COALESCE(t.refunded, 0)::bigint AS refunded
FROM page g
LEFT JOIN LATERAL (
  SELECT -sum(x.amount) FILTER (WHERE x.type = 'spend' AND x.amount < 0) AS spent,
         -sum(x.amount) FILTER (WHERE x.type = 'expire') AS expired,
         -sum(x.amount) FILTER (WHERE x.type = 'refund') AS refunded
  FROM billing.credit_transactions x
  WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id
) t ON true
ORDER BY g.created_at DESC, g.id DESC;

-- name: ListWalletGrantsByIDs :many
-- The merchant's named wallet grants, newest first.
SELECT g.id, g.customer_id, g.currency, g.amount, g.priority, g.funding_source, g.paid_amount, g.paid_currency,
       g.source_id, g.description, g.effective_at, g.expires_at, g.voided_at, g.created_at, g.remaining,
       g.applicable_product_ids, g.applicable_meter_keys, g.applicable_origins,
       COALESCE(t.spent, 0)::bigint AS spent, COALESCE(t.expired, 0)::bigint AS expired,
       COALESCE(t.refunded, 0)::bigint AS refunded
FROM billing.credit_grants g
LEFT JOIN LATERAL (
  SELECT -sum(x.amount) FILTER (WHERE x.type = 'spend' AND x.amount < 0) AS spent,
         -sum(x.amount) FILTER (WHERE x.type = 'expire') AS expired,
         -sum(x.amount) FILTER (WHERE x.type = 'refund') AS refunded
  FROM billing.credit_transactions x
  WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id
) t ON true
WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY g.created_at DESC, g.id DESC;

-- name: GetWalletGrant :one
SELECT g.id, g.customer_id, g.currency, g.amount, g.priority, g.funding_source, g.paid_amount, g.paid_currency,
       g.source_id, g.description, g.effective_at, g.expires_at, g.voided_at, g.created_at, g.remaining,
       g.applicable_product_ids, g.applicable_meter_keys, g.applicable_origins,
       COALESCE(t.spent, 0)::bigint AS spent, COALESCE(t.expired, 0)::bigint AS expired,
       COALESCE(t.refunded, 0)::bigint AS refunded
FROM billing.credit_grants g
LEFT JOIN LATERAL (
  SELECT -sum(x.amount) FILTER (WHERE x.type = 'spend' AND x.amount < 0) AS spent,
         -sum(x.amount) FILTER (WHERE x.type = 'expire') AS expired,
         -sum(x.amount) FILTER (WHERE x.type = 'refund') AS refunded
  FROM billing.credit_transactions x
  WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id
) t ON true
WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.id = sqlc.arg(id)::uuid;
