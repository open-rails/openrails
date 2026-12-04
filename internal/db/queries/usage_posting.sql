-- What the ledger took of usage and running charges: who has either that no
-- posting has taken (usage_accounts.post_due_at), the positions
-- postings took of the event store's running totals, and the price versions
-- that price them.
-- What a posting takes is billed on the period's usage invoice
-- (usage_invoices.sql).

-- name: QueueUsagePosting :exec
-- Accounts' usage is queued for posting by the transaction that saw the
-- event store take it, and a running charge's start its account, in
-- (customer, currency) order, the one every transaction locks them
-- in: the earliest due date wins.
INSERT INTO billing.usage_accounts AS u (merchant_id, customer_id, currency, post_due_at, created_at, updated_at)
SELECT sqlc.arg(merchant_id)::uuid, m.customer_id, m.currency, m.due_at, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(currencies)::text[], sqlc.arg(due_ats)::timestamptz[]) AS m(customer_id, currency, due_at)
ORDER BY m.customer_id, m.currency
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET
    post_due_at = LEAST(u.post_due_at, EXCLUDED.post_due_at), post_checked_at = NULL, updated_at = EXCLUDED.updated_at;

-- name: ShareUsagePosting :many
-- A sync's hold on its queued accounts, taken in (customer, currency) order
-- before the event store takes its usage and kept until it commits: a
-- posting, which locks the account FOR UPDATE, waits for every sync that may
-- have stored usage, and later syncs store theirs after it commits, then
-- queue the account again. Syncs and spends never wait on each other here.
SELECT a.customer_id, a.currency, a.post_due_at::timestamptz AS due_at, (a.post_checked_at IS NOT NULL)::boolean AS checked
FROM billing.usage_accounts a
JOIN unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(currencies)::text[]) AS m(customer_id, currency) ON a.customer_id = m.customer_id AND a.currency = m.currency
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.post_due_at IS NOT NULL
ORDER BY a.customer_id, a.currency
FOR KEY SHARE OF a;

-- name: LockUsagePosting :one
-- FOR UPDATE: it waits for the syncs holding the account by key share.
SELECT post_due_at::timestamptz AS due_at, post_checked_at FROM billing.usage_accounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND post_due_at IS NOT NULL
FOR UPDATE;

-- name: GetUsagePosting :one
SELECT post_due_at::timestamptz AS due_at FROM billing.usage_accounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND post_due_at IS NOT NULL;

-- name: GetPendingUsagePosting :one
-- When an account's queued usage is due to post, unless a posting found
-- nothing pending (checked).
SELECT post_due_at::timestamptz AS due_at FROM billing.usage_accounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND post_due_at IS NOT NULL AND post_checked_at IS NULL;

-- name: SetUsagePostingDue :exec
-- NULL dequeues the account: nothing is left to post. checked_at is when a
-- posting found nothing to post while it stays queued.
UPDATE billing.usage_accounts
SET post_due_at = sqlc.narg(due_at)::timestamptz, post_checked_at = sqlc.narg(checked_at)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: ListDueUsagePostings :many
-- CROSS-MERCHANT: the period-end posting's due work, in due order. An idle
-- pass reads no row.
SELECT u.post_due_at::timestamptz AS due_at, u.merchant_id, u.customer_id, u.currency
FROM billing.usage_accounts u
WHERE u.post_due_at <= sqlc.arg(due_at)::timestamptz
  AND (sqlc.narg(after_due_at)::timestamptz IS NULL
       OR (u.post_due_at, u.merchant_id, u.customer_id, u.currency) > (sqlc.narg(after_due_at)::timestamptz, sqlc.narg(after_merchant_id)::uuid, sqlc.narg(after_customer_id)::uuid, sqlc.narg(after_currency)::text))
ORDER BY u.post_due_at, u.merchant_id, u.customer_id, u.currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListUsagePositions :many
-- Customers' posted positions in a currency, of the pricing periods that
-- start at or after started_from: what postings took of the event store's
-- totals, past what allowances included, and when.
SELECT customer_id, period_starts_at, meter_key, cell, price_id, quantity, stated, updated_at
FROM billing.usage_totals
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND currency = sqlc.arg(currency)::text
  AND period_starts_at >= sqlc.arg(started_from)::timestamptz
ORDER BY customer_id, period_starts_at, meter_key, cell, price_id;

-- name: SetUsagePositions :exec
-- A posting records the running totals it took, in key order, under the
-- customer's lock: the next posting takes the event store's total less them.
-- A period is its start; its end is the one the posting billed.
INSERT INTO billing.usage_totals AS t (merchant_id, customer_id, currency, period_starts_at, period_ends_at, meter_key, cell, price_id,
    quantity, stated, included, included_stated, updated_at)
SELECT sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, m.period_starts_at, m.period_ends_at, m.meter_key, m.cell,
       m.price_id, m.quantity, m.stated, 0, 0, sqlc.arg(now)::timestamptz
FROM unnest(sqlc.arg(period_starts_ats)::timestamptz[], sqlc.arg(period_ends_ats)::timestamptz[], sqlc.arg(meter_keys)::text[], sqlc.arg(cells)::text[],
    sqlc.arg(price_ids)::uuid[], sqlc.arg(quantities)::bigint[], sqlc.arg(stateds)::bigint[])
    AS m(period_starts_at, period_ends_at, meter_key, cell, price_id, quantity, stated)
ORDER BY m.period_starts_at, m.meter_key, m.cell, m.price_id
ON CONFLICT (merchant_id, customer_id, currency, period_starts_at, meter_key, cell, price_id) DO UPDATE SET
    period_ends_at = EXCLUDED.period_ends_at, quantity = EXCLUDED.quantity, stated = EXCLUDED.stated, updated_at = EXCLUDED.updated_at;

-- name: AddIncludedUsage :exec
-- What a decision found allowances with overage charge include, added to
-- each line's, in key order under the customers' locks. A line no posting
-- took yet is written with nothing posted.
INSERT INTO billing.usage_totals AS t (merchant_id, customer_id, currency, period_starts_at, period_ends_at, meter_key, cell, price_id,
    quantity, stated, included, included_stated, updated_at)
SELECT sqlc.arg(merchant_id)::uuid, m.customer_id, m.currency, m.period_starts_at, m.period_ends_at, m.meter_key, m.cell,
       m.price_id, 0, 0, m.included, m.included_stated, sqlc.arg(now)::timestamptz
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(currencies)::text[], sqlc.arg(period_starts_ats)::timestamptz[], sqlc.arg(period_ends_ats)::timestamptz[],
    sqlc.arg(meter_keys)::text[], sqlc.arg(cells)::text[], sqlc.arg(price_ids)::uuid[], sqlc.arg(includeds)::bigint[], sqlc.arg(included_stateds)::bigint[])
    AS m(customer_id, currency, period_starts_at, period_ends_at, meter_key, cell, price_id, included, included_stated)
ORDER BY m.customer_id, m.currency, m.period_starts_at, m.meter_key, m.cell, m.price_id
ON CONFLICT (merchant_id, customer_id, currency, period_starts_at, meter_key, cell, price_id) DO UPDATE SET
    included = t.included + EXCLUDED.included, included_stated = t.included_stated + EXCLUDED.included_stated;

-- name: ListIncludedUsage :many
-- What allowances with overage charge included of customers' usage of the
-- pricing periods that start at or after started_from, in every currency.
SELECT customer_id, currency, period_starts_at, meter_key, cell, price_id, included, included_stated
FROM billing.usage_totals
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND period_starts_at >= sqlc.arg(started_from)::timestamptz AND (included > 0 OR included_stated > 0)
ORDER BY customer_id, currency, period_starts_at, meter_key, cell, price_id;

-- name: ListUsagePriceVersions :many
-- The price versions usage was priced under, with the price (product and
-- key) each is a version of: a price rates its own usage, its versions each
-- their own quantity on top of the earlier ones', in version order.
SELECT id, public_id, product_id, key, meter_key::text AS meter_key, currency, metered_terms, created_at FROM billing.prices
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

-- name: ListQueuedUsageAccounts :many
-- Which of the customers' accounts in a currency are queued for posting: only
-- those can have pending usage.
SELECT customer_id FROM billing.usage_accounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND currency = sqlc.arg(currency)::text
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND post_due_at IS NOT NULL
ORDER BY customer_id;

-- name: ListMerchantUsagePostings :many
-- One merchant's customers whose usage no posting has taken.
SELECT customer_id, currency FROM billing.usage_accounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND post_due_at IS NOT NULL
ORDER BY customer_id, currency;

-- name: ListCustomersUsageAccounts :many
-- The customers' usage accounts in every currency: the units whose
-- shortfalls a real currency's line is shared with, and those a customer has
-- a balance line in without a wallet.
SELECT customer_id, currency FROM billing.usage_accounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, currency;
