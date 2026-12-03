-- What the ledger took of usage and running charges: who has either that no
-- posting has taken (money_accounts.usage_post_due_at), the running totals
-- intake settles and postings price, and the price versions that priced them.
-- What a posting takes is billed on the period's usage invoice
-- (usage_invoices.sql).

-- name: QueueUsagePosting :exec
-- Intake queues customers' usage in a currency for posting, in the
-- transaction that settles it, in customer order, and a running charge's
-- start its customer: the earliest due date wins.
INSERT INTO billing.money_accounts AS u (merchant_id, customer_id, currency, usage_post_due_at, created_at, updated_at)
SELECT sqlc.arg(merchant_id)::uuid, m.customer_id, sqlc.arg(currency)::text, m.due_at, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(due_ats)::timestamptz[]) AS m(customer_id, due_at)
ORDER BY m.customer_id
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET
    usage_post_due_at = LEAST(u.usage_post_due_at, EXCLUDED.usage_post_due_at), updated_at = EXCLUDED.updated_at;

-- name: ShareUsagePosting :many
-- An intake's hold on the queued accounts of its customers in a currency,
-- taken before it writes its usage and kept until it commits: a posting,
-- which locks the account FOR UPDATE, waits for every intake that may have
-- settled usage, and later intakes settle theirs after it commits. Intakes
-- and spends never wait on each other here.
SELECT customer_id, usage_post_due_at::timestamptz AS due_at FROM billing.money_accounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND currency = sqlc.arg(currency)::text
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND usage_post_due_at IS NOT NULL
ORDER BY customer_id
FOR KEY SHARE;

-- name: LockUsagePosting :one
-- FOR UPDATE: it waits for the intakes holding the account by key share.
SELECT usage_post_due_at::timestamptz AS due_at FROM billing.money_accounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND usage_post_due_at IS NOT NULL
FOR UPDATE;

-- name: GetUsagePosting :one
SELECT usage_post_due_at::timestamptz AS due_at FROM billing.money_accounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND usage_post_due_at IS NOT NULL;

-- name: SetUsagePostingDue :exec
-- NULL dequeues the account: nothing is left to post.
UPDATE billing.money_accounts
SET usage_post_due_at = sqlc.narg(due_at)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: ListDueUsagePostings :many
-- CROSS-MERCHANT: the period-end posting's due work, in due order. An idle
-- pass reads no row.
SELECT u.usage_post_due_at::timestamptz AS due_at, u.merchant_id, u.customer_id, u.currency
FROM billing.money_accounts u
WHERE u.usage_post_due_at <= sqlc.arg(due_at)::timestamptz
  AND (sqlc.narg(after_due_at)::timestamptz IS NULL
       OR (u.usage_post_due_at, u.merchant_id, u.customer_id, u.currency) > (sqlc.narg(after_due_at)::timestamptz, sqlc.narg(after_merchant_id)::uuid, sqlc.narg(after_customer_id)::uuid, sqlc.narg(after_currency)::text))
ORDER BY u.usage_post_due_at, u.merchant_id, u.customer_id, u.currency
LIMIT sqlc.arg(row_limit)::int;

-- name: AddUsageTotals :exec
-- Intake adds what one stream settled, per customer, currency, pricing period,
-- meter cell, price version and lapse segment, in key order. Only that
-- stream's syncs write its rows; the caller sums each key once.
INSERT INTO billing.usage_totals AS t (merchant_id, customer_id, currency, period_starts_at, period_ends_at, meter_key, cell, price_id, lapse_at, stream_id,
    quantity, stated, amount, updated_at)
SELECT sqlc.arg(merchant_id)::uuid, m.customer_id, m.currency, m.period_starts_at, m.period_ends_at, m.meter_key, m.cell, m.price_id, m.lapse_at,
       sqlc.arg(stream_id)::uuid, m.quantity, m.stated, m.amount, sqlc.arg(now)::timestamptz
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(currencies)::text[], sqlc.arg(period_starts_ats)::timestamptz[], sqlc.arg(period_ends_ats)::timestamptz[],
    sqlc.arg(meter_keys)::text[], sqlc.arg(cells)::text[], sqlc.arg(price_ids)::uuid[], sqlc.arg(lapse_ats)::timestamptz[], sqlc.arg(quantities)::bigint[],
    sqlc.arg(stateds)::bigint[], sqlc.arg(amounts)::bigint[])
    AS m(customer_id, currency, period_starts_at, period_ends_at, meter_key, cell, price_id, lapse_at, quantity, stated, amount)
ORDER BY m.customer_id, m.currency, m.period_starts_at, m.meter_key, m.cell, m.price_id, m.lapse_at
ON CONFLICT (merchant_id, customer_id, currency, period_starts_at, meter_key, cell, price_id, lapse_at, stream_id) DO UPDATE SET
    quantity = t.quantity + EXCLUDED.quantity, stated = t.stated + EXCLUDED.stated,
    amount = t.amount + EXCLUDED.amount, updated_at = EXCLUDED.updated_at;

-- name: ListUsagePositions :many
-- Where customers stand in each meter cell of their pricing periods from one
-- start on, every stream's settled usage and what posted: the tier position
-- intake prices the next items at.
SELECT customer_id, currency, period_starts_at, meter_key, cell, sum(quantity)::bigint AS quantity
FROM billing.usage_totals
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND period_starts_at >= sqlc.arg(period_starts_at)::timestamptz
GROUP BY customer_id, currency, period_starts_at, meter_key, cell;

-- name: ListUsageTotals :many
-- A customer's running totals in a currency: what a posting prices.
SELECT * FROM billing.usage_totals
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
ORDER BY period_starts_at, meter_key, cell, price_id, lapse_at, stream_id;

-- name: FoldUsageTotals :exec
-- A posting folds the unposted rows it took into each period's posted row:
-- those of the periods that began before before, all of them or those of the
-- lapse segments and periods before a cut. The caller holds the customer's
-- queue row, so no intake writes meanwhile.
WITH taken AS (
    DELETE FROM billing.usage_totals
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
      AND stream_id <> '00000000-0000-0000-0000-000000000000'::uuid
      AND period_starts_at < sqlc.arg(before)::timestamptz
      AND (sqlc.narg(cut)::timestamptz IS NULL OR lapse_at < sqlc.narg(cut)::timestamptz AND period_starts_at < sqlc.narg(cut)::timestamptz)
    RETURNING merchant_id, customer_id, currency, period_starts_at, period_ends_at, meter_key, cell, price_id, quantity, stated
)
INSERT INTO billing.usage_totals AS t (merchant_id, customer_id, currency, period_starts_at, period_ends_at, meter_key, cell, price_id, lapse_at, stream_id,
    quantity, stated, amount, updated_at)
SELECT merchant_id, customer_id, currency, period_starts_at, max(period_ends_at), meter_key, cell, price_id, period_starts_at,
       '00000000-0000-0000-0000-000000000000'::uuid, sum(quantity)::bigint, sum(stated)::bigint, 0, sqlc.arg(now)::timestamptz
FROM taken
GROUP BY merchant_id, customer_id, currency, period_starts_at, meter_key, cell, price_id
ORDER BY period_starts_at, meter_key, cell, price_id
ON CONFLICT (merchant_id, customer_id, currency, period_starts_at, meter_key, cell, price_id, lapse_at, stream_id) DO UPDATE SET
    quantity = t.quantity + EXCLUDED.quantity, stated = t.stated + EXCLUDED.stated,
    updated_at = EXCLUDED.updated_at;

-- name: ListUsagePriceVersions :many
-- The price versions usage was priced under: each prices its own quantity
-- with its terms, in version order.
SELECT id, public_id, meter_key::text AS meter_key, currency, metered_terms, created_at FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND kind = 'metered';

-- name: LockUsageEventTypes :exec
-- A meter correction's fence on its merchant's usage of event types: held
-- exclusively against ShareUsageEventTypes, which every intake takes before
-- it reads its meters. No other merchant or event type waits.
SELECT pg_advisory_xact_lock(hashtextextended('openrails.usage_activity:' || sqlc.arg(merchant_id)::uuid::text || ':' || e.event_type, 0))
FROM (SELECT DISTINCT unnest(sqlc.arg(event_types)::text[]) AS event_type ORDER BY 1) e;

-- name: ShareUsageEventTypes :exec
-- An intake's fence on the event types it takes in, in the order
-- LockUsageEventTypes takes them.
SELECT pg_advisory_xact_lock_shared(hashtextextended('openrails.usage_activity:' || sqlc.arg(merchant_id)::uuid::text || ':' || e.event_type, 0))
FROM (SELECT DISTINCT unnest(sqlc.arg(event_types)::text[]) AS event_type ORDER BY 1) e;

-- name: ListMerchantUsagePostings :many
-- One merchant's customers whose usage no posting has taken.
SELECT customer_id, currency FROM billing.money_accounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND usage_post_due_at IS NOT NULL
ORDER BY customer_id, currency;
