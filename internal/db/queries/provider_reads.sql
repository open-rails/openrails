-- name: ProviderReadProgress :many
-- Each named PSP's catch-up: its imported subscriptions still waiting for a
-- read of its provider and those read (done_recently in the last hour, on the
-- database clock that stamps a record's updated_at), and the subscriptions
-- whose reads are queued. A verification keeps its own pace and is no
-- catch-up.
SELECT p.id AS psp_id,
    (SELECT count(DISTINCT r.object_id) FROM billing.import_records r WHERE r.merchant_id = p.merchant_id AND r.psp_id = p.id
        AND r.kind = 'subscription' AND r.state IN ('awaiting_schedule', 'awaiting_read'))::bigint AS waiting,
    (SELECT count(DISTINCT r.object_id) FROM billing.import_records r WHERE r.merchant_id = p.merchant_id AND r.psp_id = p.id
        AND r.kind = 'subscription' AND r.state IN ('read', 'unresolved'))::bigint AS done,
    (SELECT count(DISTINCT r.object_id) FROM billing.import_records r WHERE r.merchant_id = p.merchant_id AND r.psp_id = p.id
        AND r.kind = 'subscription' AND r.state IN ('read', 'unresolved') AND r.updated_at >= now() - interval '1 hour')::bigint AS done_recently,
    (SELECT count(*) FROM billing.psp_reads q WHERE q.merchant_id = p.merchant_id AND q.psp_id = p.id
        AND q.reasons <> '{unverified}')::bigint AS queued
FROM billing.psps p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = ANY(sqlc.arg(psp_ids)::uuid[])
ORDER BY p.id;

-- name: ListReadableSubscriptions :many
-- The PSP's subscriptions a person named, by id or by customer, that its
-- provider can be asked for.
SELECT s.id FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.deleted_at IS NULL AND s.rail_subscription_id IS NOT NULL
  AND (s.id = ANY(sqlc.arg(ids)::uuid[]) OR s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[]))
ORDER BY s.id
LIMIT sqlc.arg(row_limit)::int;

-- name: GetPSPTransactionsMark :one
-- The instant through which the daily read has read the PSP's new
-- transactions, and how many its latest window answered.
SELECT watermark_at, rows_read FROM billing.psp_refresh_watermarks
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND event_domain = 'transactions';

-- name: UpsertPSPTransactionsMark :exec
-- The daily read has read the PSP's new transactions through watermark_at,
-- rows_read of them in its latest window (null: it read none, only began).
INSERT INTO billing.psp_refresh_watermarks (merchant_id, psp_id, event_domain, watermark_at, rows_read)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, 'transactions', sqlc.arg(watermark_at)::timestamptz, sqlc.narg(rows_read)::int)
ON CONFLICT (merchant_id, psp_id, event_domain)
DO UPDATE SET watermark_at = EXCLUDED.watermark_at, rows_read = EXCLUDED.rows_read, updated_at = now();
