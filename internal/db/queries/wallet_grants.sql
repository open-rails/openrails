-- Wallet grants (billing.wallet_grants). A grant's remaining amount is its
-- amount plus the wallet transactions naming it, kept on the row by
-- balance.Post. Spending order is priority, then the soonest expiry (none
-- last), then the oldest: one order for every read that spends or projects.

-- name: InsertWalletGrant :one
-- A grant, inserted with its deposit: remaining starts at amount.
INSERT INTO billing.wallet_grants (
    merchant_id, customer_id, currency, unit_scale, amount, remaining, priority, funding_source, paid_amount, paid_currency,
    source, source_id, invoker, product_id, invoice_line_id, payment_id, description, effective_at, expires_at, carried_amount
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(unit_scale)::smallint,
    sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, sqlc.arg(priority)::smallint, sqlc.arg(funding_source)::text,
    sqlc.arg(paid_amount)::bigint, sqlc.narg(paid_currency)::text,
    sqlc.arg(source)::text, sqlc.narg(source_id)::text, sqlc.arg(invoker)::text, sqlc.narg(product_id)::uuid,
    sqlc.narg(invoice_line_id)::uuid, sqlc.narg(payment_id)::uuid, sqlc.narg(description)::text,
    sqlc.arg(effective_at)::timestamptz, sqlc.narg(expires_at)::timestamptz, sqlc.narg(carried_amount)::bigint
)
RETURNING *;

-- name: GetWalletGrantByID :one
SELECT * FROM billing.wallet_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: GetWalletGrantBySourceID :one
-- A funding's once-only key: the grant already funded at it.
SELECT * FROM billing.wallet_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND source_id = sqlc.arg(source_id)::text;

-- name: GetPurchasedWalletGrant :one
-- The grant a payment bought.
SELECT * FROM billing.wallet_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND payment_id = sqlc.arg(payment_id)::uuid
  AND funding_source = 'purchase';

-- name: ListSpendableWalletGrants :many
-- Live grants (effective, unexpired, not voided) with an amount left, in
-- spending order. A posting through an instant draws the grants that had not
-- lapsed just before it (live_at), and of a credit allowance's only those
-- whose window had begun by then: a window's grant pays for none of the usage
-- before it. Reads only; a draw locks them.
SELECT id, amount, expires_at, remaining AS available
FROM billing.wallet_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND remaining > 0 AND voided_at IS NULL
  AND effective_at <= sqlc.arg(as_of)::timestamptz
  AND (expires_at IS NULL OR expires_at > COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
  AND (carried_amount IS NULL OR effective_at <= COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
ORDER BY priority ASC, expires_at ASC NULLS LAST, created_at ASC, id ASC;

-- name: SumCustomersSpendableGrants :many
-- What ListSpendableWalletGrants can take, summed per customer, for many.
SELECT customer_id, COALESCE(sum(remaining), 0)::bigint AS available
FROM billing.wallet_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND currency = sqlc.arg(currency)::text AND remaining > 0 AND voided_at IS NULL
  AND effective_at <= sqlc.arg(as_of)::timestamptz
  AND (expires_at IS NULL OR expires_at > COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
  AND (carried_amount IS NULL OR effective_at <= COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
GROUP BY customer_id;

-- name: LockSpendableWalletGrants :many
-- ListSpendableWalletGrants, locked in spending order for a draw.
SELECT id, amount, expires_at, remaining AS available
FROM billing.wallet_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND remaining > 0 AND voided_at IS NULL
  AND effective_at <= sqlc.arg(as_of)::timestamptz
  AND (expires_at IS NULL OR expires_at > COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
  AND (carried_amount IS NULL OR effective_at <= COALESCE(sqlc.narg(live_at)::timestamptz, sqlc.arg(as_of)::timestamptz))
ORDER BY priority ASC, expires_at ASC NULLS LAST, created_at ASC, id ASC
FOR UPDATE;

-- name: ListLapsedWalletGrants :many
-- Grants past their expiry with an amount left, to expire: those that
-- expired by as_of, and of a credit allowance's only those that expired by
-- allowance_as_of, which waits for its window's late usage.
SELECT id, expires_at::timestamptz AS expires_at, remaining
FROM billing.wallet_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND remaining > 0
  AND expires_at IS NOT NULL AND expires_at <= sqlc.arg(as_of)::timestamptz
  AND (carried_amount IS NULL OR expires_at <= sqlc.arg(allowance_as_of)::timestamptz)
ORDER BY expires_at ASC, id ASC;

-- name: ListAllowanceWalletGrants :many
-- The grants one credit allowance issued the customers in a unit for the
-- windows that start at or after starts_from, and for each customer those
-- of the last window before them that issued, whatever its age (a first-use
-- window still open, or where a carry reads back to), in window order: what
-- each issued, what of it was carried over, and what lapsed at its end. The
-- allowance key is its source_id's second part.
SELECT g.customer_id, g.id, g.source_id, g.amount, g.carried_amount::bigint AS carried_amount, g.remaining,
       g.effective_at, g.expires_at, COALESCE(-x.amount, 0)::bigint AS expired
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(customer_id)
CROSS JOIN LATERAL (
    SELECT COALESCE(max(p.effective_at), sqlc.arg(starts_from)::timestamptz) AS starts_from
    FROM billing.wallet_grants p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.customer_id = c.customer_id
      AND p.currency = sqlc.arg(currency)::text AND p.carried_amount IS NOT NULL
      AND p.effective_at < sqlc.arg(starts_from)::timestamptz
      AND split_part(p.source_id, ':', 2) = sqlc.arg(allowance)::text
) f
JOIN billing.wallet_grants g ON g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.customer_id = c.customer_id
  AND g.currency = sqlc.arg(currency)::text AND g.carried_amount IS NOT NULL
  AND g.effective_at >= f.starts_from AND split_part(g.source_id, ':', 2) = sqlc.arg(allowance)::text
LEFT JOIN billing.wallet_transactions x ON x.merchant_id = g.merchant_id AND x.grant_id = g.id AND x.type = 'expire'
ORDER BY g.customer_id, g.effective_at, g.created_at, g.id;

-- name: ListUsageFallGrants :many
-- The grants the customer's usage postings in a currency drew since an
-- instant, in the order a fall gives them back: the newest draw first, and
-- of one posting's draws the reverse of spending order. Each with its
-- expiry, whether it is a credit allowance's credit (issued by one, or given
-- back from it with its expiry), what usage drew of it in all and what
-- earlier falls gave back of it (grants of usage given back whose source_id
-- names it second).
SELECT g.id, g.expires_at, (g.carried_amount IS NOT NULL OR (g.source = 'usage_reversal' AND g.expires_at IS NOT NULL))::boolean AS allowance,
       COALESCE(t.drawn, 0)::bigint AS drawn, COALESCE(r.given_back, 0)::bigint AS given_back
FROM (
    SELECT x.grant_id, max(x.occurred_at) AS last_drawn_at
    FROM billing.wallet_transactions x
    WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.customer_id = sqlc.arg(customer_id)::uuid
      AND x.currency = sqlc.arg(currency)::text AND x.type = 'spend' AND x.amount < 0
      AND x.operation = sqlc.arg(operation)::text AND x.occurred_at >= sqlc.arg(since)::timestamptz
    GROUP BY x.grant_id
) d
JOIN billing.wallet_grants g ON g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.customer_id = sqlc.arg(customer_id)::uuid AND g.id = d.grant_id
CROSS JOIN LATERAL (
    SELECT -sum(x.amount) AS drawn
    FROM billing.wallet_transactions x
    WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id
      AND x.type = 'spend' AND x.amount < 0 AND x.operation = sqlc.arg(operation)::text
) t
LEFT JOIN LATERAL (
    SELECT sum(b.amount) AS given_back
    FROM billing.wallet_grants b
    WHERE b.merchant_id = g.merchant_id AND b.customer_id = g.customer_id AND b.currency = g.currency
      AND b.source = 'usage_reversal' AND split_part(b.source_id, ':', 2) = g.id::text
) r ON true
ORDER BY d.last_drawn_at DESC, g.priority DESC, g.expires_at DESC NULLS FIRST, g.created_at DESC, g.id DESC;

-- name: CreditExpiryDueBy :one
-- CROSS-MERCHANT: an indexed due-work probe by grant expiry; a credit
-- allowance's grant is due once it expired by allowance_now.
SELECT EXISTS (
    SELECT 1 FROM billing.wallet_grants
    WHERE expires_at IS NOT NULL AND expires_at <= sqlc.arg(now)::timestamptz
      AND remaining > 0
      AND (carried_amount IS NULL OR expires_at <= sqlc.arg(allowance_now)::timestamptz)
);

-- name: ListDueCreditExpiries :many
-- CROSS-MERCHANT: a cursor over the grants that still own unexpired work; a
-- credit allowance's once it expired by allowance_now.
SELECT merchant_id, id, customer_id, currency, expires_at::timestamptz AS expires_at
FROM billing.wallet_grants
WHERE expires_at IS NOT NULL AND expires_at <= sqlc.arg(now)::timestamptz
  AND remaining > 0
  AND (carried_amount IS NULL OR expires_at <= sqlc.arg(allowance_now)::timestamptz)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR
       (expires_at, merchant_id, id) > (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_merchant_id)::uuid, sqlc.narg(after_id)::uuid))
ORDER BY expires_at, merchant_id, id
LIMIT sqlc.arg(row_limit)::int;

-- Customer support reads: the grant and what its transactions did.

-- name: ListCustomerWalletGrants :many
WITH page AS (
  SELECT g.* FROM billing.wallet_grants g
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
       COALESCE(t.spent, 0)::bigint AS spent, COALESCE(t.expired, 0)::bigint AS expired,
       COALESCE(t.refunded, 0)::bigint AS refunded
FROM page g
LEFT JOIN LATERAL (
  SELECT -sum(x.amount) FILTER (WHERE x.type = 'spend' AND x.amount < 0) AS spent,
         -sum(x.amount) FILTER (WHERE x.type = 'expire') AS expired,
         -sum(x.amount) FILTER (WHERE x.type = 'refund') AS refunded
  FROM billing.wallet_transactions x
  WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id
) t ON true
ORDER BY g.created_at DESC, g.id DESC;

-- name: ListWalletGrantsByIDs :many
-- The merchant's named wallet grants, newest first.
SELECT g.id, g.customer_id, g.currency, g.amount, g.priority, g.funding_source, g.paid_amount, g.paid_currency,
       g.source_id, g.description, g.effective_at, g.expires_at, g.voided_at, g.created_at, g.remaining,
       COALESCE(t.spent, 0)::bigint AS spent, COALESCE(t.expired, 0)::bigint AS expired,
       COALESCE(t.refunded, 0)::bigint AS refunded
FROM billing.wallet_grants g
LEFT JOIN LATERAL (
  SELECT -sum(x.amount) FILTER (WHERE x.type = 'spend' AND x.amount < 0) AS spent,
         -sum(x.amount) FILTER (WHERE x.type = 'expire') AS expired,
         -sum(x.amount) FILTER (WHERE x.type = 'refund') AS refunded
  FROM billing.wallet_transactions x
  WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id
) t ON true
WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY g.created_at DESC, g.id DESC;

-- name: GetWalletGrant :one
SELECT g.id, g.customer_id, g.currency, g.amount, g.priority, g.funding_source, g.paid_amount, g.paid_currency,
       g.source_id, g.description, g.effective_at, g.expires_at, g.voided_at, g.created_at, g.remaining,
       COALESCE(t.spent, 0)::bigint AS spent, COALESCE(t.expired, 0)::bigint AS expired,
       COALESCE(t.refunded, 0)::bigint AS refunded
FROM billing.wallet_grants g
LEFT JOIN LATERAL (
  SELECT -sum(x.amount) FILTER (WHERE x.type = 'spend' AND x.amount < 0) AS spent,
         -sum(x.amount) FILTER (WHERE x.type = 'expire') AS expired,
         -sum(x.amount) FILTER (WHERE x.type = 'refund') AS refunded
  FROM billing.wallet_transactions x
  WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id
) t ON true
WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.id = sqlc.arg(id)::uuid;
