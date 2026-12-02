-- Credit lots (billing.credit_lots). A lot's remaining units are units plus
-- the balance transactions naming it, kept on the row by balance.Post.

-- name: InsertCreditGrant :one
-- A lot, inserted with its deposit: units_remaining starts at units.
INSERT INTO billing.credit_lots (
    merchant_id, customer_id, unit, unit_scale, units, units_remaining, funding_source, paid_amount, paid_currency,
    source, source_id, invoker, product_id, invoice_line_id, payment_id, description, starts_at, expires_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(unit)::text, sqlc.arg(unit_scale)::smallint,
    sqlc.arg(units)::bigint, sqlc.arg(units)::bigint, sqlc.arg(funding_source)::text, sqlc.narg(paid_amount)::bigint, sqlc.narg(paid_currency)::text,
    sqlc.arg(source)::text, sqlc.narg(source_id)::text, sqlc.arg(invoker)::text, sqlc.narg(product_id)::uuid,
    sqlc.narg(invoice_line_id)::uuid, sqlc.narg(payment_id)::uuid, sqlc.narg(description)::text,
    sqlc.arg(starts_at)::timestamptz, sqlc.narg(expires_at)::timestamptz
)
RETURNING *;

-- name: GetCreditLot :one
SELECT * FROM billing.credit_lots
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: GetCreditGrantBySourceID :one
-- A funding's once-only key: the lot already funded at it.
SELECT * FROM billing.credit_lots
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND source_id = sqlc.arg(source_id)::text;

-- name: GetPurchasedCreditGrant :one
SELECT * FROM billing.credit_lots
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND payment_id = sqlc.arg(payment_id)::uuid
  AND paid_amount IS NOT NULL;

-- name: ListSpendableCreditLots :many
-- Live lots (started and unexpired) with units left, in spend order: soonest
-- expiry first. A posting through an instant draws the lots that had not
-- lapsed just before it (live_at). Reads only; a draw locks them.
SELECT id, units, expires_at, units_remaining AS available
FROM billing.credit_lots
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND unit = sqlc.arg(currency)::text AND units_remaining > 0
  AND starts_at <= sqlc.arg(as_of)::timestamptz
  AND (expires_at IS NULL OR expires_at > COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
ORDER BY expires_at ASC NULLS LAST, created_at ASC, id ASC;

-- name: LockSpendableCreditLots :many
-- ListSpendableCreditLots, locked in spend order for a draw.
SELECT id, units, expires_at, units_remaining AS available
FROM billing.credit_lots
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND unit = sqlc.arg(currency)::text AND units_remaining > 0
  AND starts_at <= sqlc.arg(as_of)::timestamptz
  AND (expires_at IS NULL OR expires_at > COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
ORDER BY expires_at ASC NULLS LAST, created_at ASC, id ASC
FOR UPDATE;

-- name: ListLotLapses :many
-- When customers' lots in a unit that hold units lapse, through an instant:
-- intake segments usage at each, so a posting before a lapse takes only the
-- usage before it.
SELECT customer_id, expires_at::timestamptz AS expires_at
FROM billing.credit_lots
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND unit = sqlc.arg(currency)::text
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND units_remaining > 0
  AND expires_at IS NOT NULL AND expires_at <= sqlc.arg(through)::timestamptz
ORDER BY customer_id, expires_at;

-- name: ListLapsedCreditLots :many
-- Lots past their expiry with units left, to expire.
SELECT id, expires_at::timestamptz AS expires_at, units_remaining AS remaining
FROM billing.credit_lots
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND unit = sqlc.arg(currency)::text AND units_remaining > 0
  AND expires_at IS NOT NULL AND expires_at <= sqlc.arg(as_of)::timestamptz
ORDER BY expires_at ASC, id ASC;

-- name: CreditExpiryDueBy :one
-- CROSS-MERCHANT: an indexed due-work probe by lot expiry.
SELECT EXISTS (
    SELECT 1 FROM billing.credit_lots
    WHERE expires_at IS NOT NULL AND expires_at <= sqlc.arg(now)::timestamptz
      AND units_remaining > 0
);

-- name: ListDueCreditExpiries :many
-- CROSS-MERCHANT: a cursor over the lots that still own unexpired work.
SELECT merchant_id, id, customer_id, unit, expires_at::timestamptz AS expires_at
FROM billing.credit_lots
WHERE expires_at IS NOT NULL AND expires_at <= sqlc.arg(now)::timestamptz
  AND units_remaining > 0
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR
       (expires_at, merchant_id, id) > (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_merchant_id)::uuid, sqlc.narg(after_id)::uuid))
ORDER BY expires_at, merchant_id, id
LIMIT sqlc.arg(row_limit)::int;

-- Customer support reads: the lot and what its transactions did.

-- name: ListCustomerCreditGrants :many
WITH page AS (
  SELECT g.* FROM billing.credit_lots g
  WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid
    AND g.customer_id = sqlc.arg(customer_id)::uuid
    AND (sqlc.narg(currency)::text IS NULL OR g.unit = sqlc.narg(currency)::text)
    AND (sqlc.narg(source_id)::text IS NULL OR g.source_id = sqlc.narg(source_id)::text)
    AND (sqlc.narg(after_at)::timestamptz IS NULL
     OR (g.created_at, g.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  ORDER BY g.created_at DESC, g.id DESC
  LIMIT sqlc.arg(row_limit)::int
)
SELECT g.id, g.customer_id, g.unit, g.units, g.funding_source, g.paid_amount, g.paid_currency,
       g.source_id, g.description, g.starts_at, g.expires_at, g.created_at,
       g.units_remaining AS remaining,
       COALESCE(t.spent, 0)::bigint AS spent, COALESCE(t.expired, 0)::bigint AS expired,
       COALESCE(t.refunded, 0)::bigint AS refunded
FROM page g
LEFT JOIN LATERAL (
  SELECT -sum(x.amount) FILTER (WHERE x.type IN ('spend', 'owed_repayment') AND x.amount < 0) AS spent,
         -sum(x.amount) FILTER (WHERE x.type = 'expire') AS expired,
         -sum(x.amount) FILTER (WHERE x.type = 'refund') AS refunded
  FROM billing.balance_transactions x
  WHERE x.merchant_id = g.merchant_id AND x.lot_id = g.id
) t ON true
ORDER BY g.created_at DESC, g.id DESC;

-- name: ListCreditGrantsByIDs :many
-- The merchant's named credit grants, newest first.
SELECT g.id, g.customer_id, g.unit, g.units, g.funding_source, g.paid_amount, g.paid_currency,
       g.source_id, g.description, g.starts_at, g.expires_at, g.created_at,
       g.units_remaining AS remaining,
       COALESCE(t.spent, 0)::bigint AS spent, COALESCE(t.expired, 0)::bigint AS expired,
       COALESCE(t.refunded, 0)::bigint AS refunded
FROM billing.credit_lots g
LEFT JOIN LATERAL (
  SELECT -sum(x.amount) FILTER (WHERE x.type IN ('spend', 'owed_repayment') AND x.amount < 0) AS spent,
         -sum(x.amount) FILTER (WHERE x.type = 'expire') AS expired,
         -sum(x.amount) FILTER (WHERE x.type = 'refund') AS refunded
  FROM billing.balance_transactions x
  WHERE x.merchant_id = g.merchant_id AND x.lot_id = g.id
) t ON true
WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY g.created_at DESC, g.id DESC;

-- name: GetCreditGrant :one
SELECT g.id, g.customer_id, g.unit, g.units, g.funding_source, g.paid_amount, g.paid_currency,
       g.source_id, g.description, g.starts_at, g.expires_at, g.created_at,
       g.units_remaining AS remaining,
       COALESCE(t.spent, 0)::bigint AS spent, COALESCE(t.expired, 0)::bigint AS expired,
       COALESCE(t.refunded, 0)::bigint AS refunded
FROM billing.credit_lots g
LEFT JOIN LATERAL (
  SELECT -sum(x.amount) FILTER (WHERE x.type IN ('spend', 'owed_repayment') AND x.amount < 0) AS spent,
         -sum(x.amount) FILTER (WHERE x.type = 'expire') AS expired,
         -sum(x.amount) FILTER (WHERE x.type = 'refund') AS refunded
  FROM billing.balance_transactions x
  WHERE x.merchant_id = g.merchant_id AND x.lot_id = g.id
) t ON true
WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.id = sqlc.arg(id)::uuid;
