-- Counted signals: hourly counts, a merchant's or the deployment's
-- (merchant_id NULL). internal/signals adds and reads them.

-- name: AddSignalCounts :exec
-- One process's sums since its last flush, a row each: merchant_id (null for
-- the deployment's), signal, subject, hour_at and count. A merchant that no
-- longer exists counts nothing.
INSERT INTO billing.signal_counts AS c (merchant_id, signal, subject, hour_at, count)
SELECT k.merchant_id, k.signal, k.subject, k.hour_at, k.count
FROM jsonb_to_recordset(sqlc.arg(counts)::jsonb) AS k (merchant_id uuid, signal text, subject text, hour_at timestamptz, count bigint)
WHERE k.merchant_id IS NULL OR EXISTS (SELECT 1 FROM billing.merchants m WHERE m.id = k.merchant_id)
ON CONFLICT (merchant_id, signal, subject, hour_at) DO UPDATE SET
    count = c.count + EXCLUDED.count, updated_at = now();

-- name: SumSignal :many
-- A merchant's counts of a signal by subject: recent over the hours from
-- window_from until until, baseline over those from baseline_from before it.
SELECT subject,
       COALESCE(sum(count) FILTER (WHERE hour_at >= sqlc.arg(window_from)::timestamptz), 0)::bigint AS recent,
       COALESCE(sum(count) FILTER (WHERE hour_at < sqlc.arg(window_from)::timestamptz), 0)::bigint AS baseline
FROM billing.signal_counts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND signal = sqlc.arg(signal)::text
  AND hour_at >= sqlc.arg(baseline_from)::timestamptz AND hour_at < sqlc.arg(until)::timestamptz
GROUP BY subject
ORDER BY subject;

-- name: ListSignalMerchants :many
-- CROSS-MERCHANT: merchants whose signals moved since active_since (a count,
-- or an attempt the payment signals read) or with an open incident of a
-- rule's type: the rules look at them. Keyset-paged.
SELECT m.id FROM billing.merchants m
WHERE m.status = 'active' AND m.deleted_at IS NULL AND m.id > sqlc.arg(after_merchant_id)::uuid
  AND (EXISTS (SELECT 1 FROM billing.signal_counts c WHERE c.merchant_id = m.id AND c.hour_at >= sqlc.arg(active_since)::timestamptz)
    OR EXISTS (SELECT 1 FROM billing.payment_attempts a WHERE a.merchant_id = m.id AND a.attempted_at >= sqlc.arg(active_since)::timestamptz)
    OR EXISTS (SELECT 1 FROM billing.incidents f WHERE f.merchant_id = m.id AND f.type = ANY(sqlc.arg(types)::text[]) AND f.state <> 'resolved'))
ORDER BY m.id
LIMIT sqlc.arg(merchant_limit)::int;

-- name: DeleteSignalCountsBefore :execrows
DELETE FROM billing.signal_counts
WHERE ctid IN (
    SELECT c.ctid FROM billing.signal_counts c
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.hour_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY c.hour_at
    LIMIT sqlc.arg(row_limit)::int
);

-- name: DeleteDeploymentSignalCountsBefore :execrows
DELETE FROM billing.signal_counts
WHERE ctid IN (
    SELECT c.ctid FROM billing.signal_counts c
    WHERE c.merchant_id IS NULL AND c.hour_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY c.hour_at
    LIMIT sqlc.arg(row_limit)::int
);
