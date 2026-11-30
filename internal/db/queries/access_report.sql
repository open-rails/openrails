-- name: DeleteAccessReport :exec
-- A new report replaces the merchant's last one, its lines with it.
DELETE FROM billing.access_reports WHERE merchant_id = sqlc.arg(merchant_id)::uuid;

-- name: CreateAccessReport :one
INSERT INTO billing.access_reports (merchant_id, status, requested_by, started_at)
VALUES (sqlc.arg(merchant_id)::uuid, 'running', sqlc.arg(requested_by)::text, sqlc.arg(started_at)::timestamptz)
RETURNING *;

-- name: GetAccessReport :one
SELECT * FROM billing.access_reports WHERE merchant_id = sqlc.arg(merchant_id)::uuid;

-- name: LockAccessReport :one
-- The running report id names, held for one page.
SELECT * FROM billing.access_reports
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'running'
FOR UPDATE;

-- name: AdvanceAccessReport :exec
UPDATE billing.access_reports
SET after_psp_id = sqlc.arg(after_psp_id)::uuid, after_subscription_id = sqlc.arg(after_subscription_id)::uuid, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'running';

-- name: FinishAccessReport :execrows
UPDATE billing.access_reports
SET status = sqlc.arg(status)::text, completed_at = sqlc.arg(completed_at)::timestamptz, failure = sqlc.narg(failure)::text, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'running';

-- name: ListAccessReportSubjects :many
-- The next page, in (psp_id, id) order, of the subscriptions holding access
-- at the report's instant: live, or canceled with their end ahead.
SELECT s.id, s.psp_id, s.facts_authority
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.deleted_at IS NULL
  AND (s.status IN ('active', 'past_due', 'awaiting_method', 'unverified') OR (s.status = 'canceled' AND s.ended_at > sqlc.arg(at)::timestamptz))
  AND (s.psp_id, s.id) > (sqlc.arg(after_psp_id)::uuid, sqlc.arg(after_subscription_id)::uuid)
ORDER BY s.psp_id, s.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListAccessEndClaims :many
SELECT subscription_id, ended_at FROM billing.subscription_end_claims
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[]);

-- name: ListAccessMRR :many
-- What each subscription adds to MRR now, for those adding any.
SELECT subscription_id, mrr, currency FROM billing.subscription_mrr
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[]) AND contributes AND mrr > 0;

-- name: ListLatestSubscriptionCharges :many
-- Each subscription's latest approved charge OpenRails records, and whether
-- a credited Solana transfer paid it.
SELECT DISTINCT ON (p.subscription_id) p.subscription_id::uuid AS subscription_id, p.transaction_id, p.purchased_at, p.amount, p.currency,
       (p.rail = 'solana' AND EXISTS (SELECT 1 FROM billing.solana_pay_receipts r
            WHERE r.merchant_id = p.merchant_id AND r.payment_id = p.id AND r.disposition = 'credited'))::boolean AS on_chain
FROM billing.payments p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND p.status = 'succeeded' AND p.deleted_at IS NULL AND p.refunded_payment_id IS NULL AND p.reversal_kind IS NULL
ORDER BY p.subscription_id, p.purchased_at DESC, p.id DESC;

-- name: ListSolanaPulls :many
-- The last pull each Solana subscription's program authorized and the chain
-- settled.
SELECT subscription_id, last_signature::text AS signature, last_pulled_period_starts_at::timestamptz AS pulled_at
FROM billing.solana_subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND last_signature IS NOT NULL AND last_pulled_period_starts_at IS NOT NULL;

-- name: InsertAccessReportLine :exec
INSERT INTO billing.access_report_lines (merchant_id, report_id, subscription_id, customer_id, psp_id, rail, verdict, reason, recorded, provider,
    mrr, currency, change, access_ends_at, proposal_id, read_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(report_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(psp_id)::uuid,
    sqlc.arg(rail)::text, sqlc.arg(verdict)::text, sqlc.arg(reason)::text, sqlc.arg(recorded)::jsonb, sqlc.arg(provider)::jsonb,
    sqlc.narg(mrr)::bigint, sqlc.narg(currency)::text, sqlc.narg(change)::text, sqlc.narg(access_ends_at)::timestamptz,
    sqlc.narg(proposal_id)::uuid, sqlc.narg(read_at)::timestamptz)
ON CONFLICT (merchant_id, report_id, subscription_id) DO NOTHING;

-- name: ListAccessReportLines :many
SELECT * FROM billing.access_report_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND report_id = sqlc.arg(report_id)::uuid
  AND (sqlc.narg(verdict)::text IS NULL OR verdict = sqlc.narg(verdict)::text)
  AND (sqlc.narg(psp_id)::uuid IS NULL OR psp_id = sqlc.narg(psp_id)::uuid)
  AND subscription_id > sqlc.arg(after_subscription_id)::uuid
ORDER BY subscription_id
LIMIT sqlc.arg(row_limit)::int;

-- name: AccessReportVerdictTotals :many
-- Each verdict's lines and their MRR per currency (an empty currency for
-- lines adding none).
SELECT verdict, COALESCE(currency, '')::text AS currency, count(*)::bigint AS lines, COALESCE(sum(mrr), 0)::bigint AS mrr
FROM billing.access_report_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND report_id = sqlc.arg(report_id)::uuid
GROUP BY verdict, currency
ORDER BY verdict, currency;

-- name: AccessReportChangeTotals :one
-- The lines whose change ends or shortens access, and those it would end
-- when they were read.
SELECT count(*) FILTER (WHERE change = 'end')::bigint AS ends,
       count(*) FILTER (WHERE change = 'shorten')::bigint AS shortened,
       count(*) FILTER (WHERE change IS NOT NULL AND access_ends_at <= COALESCE(read_at, sqlc.arg(at)::timestamptz))::bigint AS lost_now
FROM billing.access_report_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND report_id = sqlc.arg(report_id)::uuid;

-- name: AccessReportPSPs :many
-- Each PSP's lines, and why its subscriptions went unread when none was read.
SELECT psp_id, rail, count(*)::bigint AS lines, count(*) FILTER (WHERE verdict = 'unread')::bigint AS unread,
       COALESCE(min(reason) FILTER (WHERE verdict = 'unread'), '')::text AS unread_reason
FROM billing.access_report_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND report_id = sqlc.arg(report_id)::uuid
GROUP BY psp_id, rail
ORDER BY psp_id;

-- name: CorrectPaidThrough :execrows
-- A paid-through its provider's record does not cover: a live row's paid
-- period ends where the record does, an ended row's end moves to ends_at.
UPDATE billing.subscriptions
SET current_period_starts_at = CASE WHEN status = 'canceled' THEN current_period_starts_at ELSE sqlc.narg(period_starts_at)::timestamptz END,
    current_period_ends_at = CASE WHEN status = 'canceled' THEN current_period_ends_at ELSE sqlc.arg(period_ends_at)::timestamptz END,
    ended_at = CASE WHEN status = 'canceled' THEN sqlc.arg(ends_at)::timestamptz ELSE ended_at END,
    lifecycle_rev = lifecycle_rev + 1, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND deleted_at IS NULL
  AND status IN ('active', 'past_due', 'awaiting_method', 'unverified', 'canceled');
