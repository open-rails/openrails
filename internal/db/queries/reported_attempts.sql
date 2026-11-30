-- name: UpsertReportedCycles :many
-- The rebill cycles a book's reported attempts tried to collect, one per
-- (subscription, due_at); an existing cycle is kept. A quantity of 0 is none,
-- and an amount of -1: a cycle of a subscription with no terms.
INSERT INTO billing.rebill_cycles (merchant_id, subscription_id, customer_id, psp_id, rail, owner, due_at, amount, currency, quantity)
SELECT sqlc.arg(merchant_id)::uuid, k.subscription_id, k.customer_id, k.psp_id, k.rail, k.owner, k.due_at, NULLIF(k.amount, -1), k.currency, NULLIF(k.quantity, 0)
FROM unnest(sqlc.arg(subscription_ids)::uuid[], sqlc.arg(customer_ids)::uuid[], sqlc.arg(psp_ids)::uuid[], sqlc.arg(rails)::text[],
            sqlc.arg(owners)::text[], sqlc.arg(due_ats)::timestamptz[], sqlc.arg(amounts)::bigint[], sqlc.arg(currencies)::text[],
            sqlc.arg(quantities)::int[])
     AS k(subscription_id, customer_id, psp_id, rail, owner, due_at, amount, currency, quantity)
ON CONFLICT (merchant_id, subscription_id, due_at) DO UPDATE SET due_at = EXCLUDED.due_at
RETURNING subscription_id, due_at, id;

-- name: InsertReportedAttempts :execrows
-- A book's reported attempts: a renewal on its cycle, a checkout on none (a
-- nil id, an empty transaction id, is none). One already reported is kept.
INSERT INTO billing.reported_attempts (merchant_id, psp_id, rail, source_id, kind, transaction_id, customer_id, subscription_id, cycle_id, outcome, reported_at)
SELECT sqlc.arg(merchant_id)::uuid, k.psp_id, k.rail, k.source_id, k.kind, NULLIF(k.transaction_id, ''), k.customer_id,
       NULLIF(k.subscription_id, '00000000-0000-0000-0000-000000000000'::uuid), NULLIF(k.cycle_id, '00000000-0000-0000-0000-000000000000'::uuid), k.outcome, k.reported_at
FROM unnest(sqlc.arg(psp_ids)::uuid[], sqlc.arg(rails)::text[], sqlc.arg(source_ids)::text[], sqlc.arg(kinds)::text[], sqlc.arg(transaction_ids)::text[],
            sqlc.arg(customer_ids)::uuid[], sqlc.arg(subscription_ids)::uuid[], sqlc.arg(cycle_ids)::uuid[], sqlc.arg(outcomes)::text[],
            sqlc.arg(reported_ats)::timestamptz[])
     AS k(psp_id, rail, source_id, kind, transaction_id, customer_id, subscription_id, cycle_id, outcome, reported_at)
ON CONFLICT DO NOTHING;

-- name: ListProviderAttemptsByTransaction :many
-- The attempts a PSP answered under the named transaction ids.
SELECT a.psp_id, a.transaction_id::text AS transaction_id, a.outcome, a.attempted_at, a.subscription_id
FROM billing.payment_attempts a
JOIN unnest(sqlc.arg(psp_ids)::uuid[], sqlc.arg(transaction_ids)::text[]) AS k(psp_id, transaction_id)
  ON a.psp_id = k.psp_id AND a.transaction_id = k.transaction_id
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid;

-- name: ListCustomersPSPSubscriptions :many
-- The named customers' subscriptions on one PSP's rail, with their lives.
SELECT s.id, s.customer_id, s.rail_subscription_id, s.started_at, s.ended_at
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid AND s.rail = sqlc.arg(rail)::text
  AND s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND s.deleted_at IS NULL;

-- name: TakeReportedAttempt :one
-- The provider answered for a reported attempt: it leaves.
DELETE FROM billing.reported_attempts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND transaction_id = sqlc.arg(transaction_id)::text
RETURNING subscription_id, cycle_id, outcome, reported_at;

-- name: GetReportedAttemptCycle :one
-- A reported attempt's cycle, and whether an earlier attempt on it makes it a retry.
SELECT c.subscription_id, r.outcome, r.reported_at, c.due_at, c.quantity,
       (EXISTS (SELECT 1 FROM billing.payment_attempts a
                 WHERE a.merchant_id = r.merchant_id AND a.cycle_id = r.cycle_id AND a.attempted_at < r.reported_at)
        OR EXISTS (SELECT 1 FROM billing.reported_attempts o
                    WHERE o.merchant_id = r.merchant_id AND o.cycle_id = r.cycle_id AND o.reported_at < r.reported_at))::boolean AS retry
FROM billing.reported_attempts r
JOIN billing.rebill_cycles c ON c.merchant_id = r.merchant_id AND c.id = r.cycle_id
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.psp_id = sqlc.arg(psp_id)::uuid AND r.transaction_id = sqlc.arg(transaction_id)::text;

-- name: SupersedeReportedOnCycles :execrows
-- A provider read of a subscription's cycles replaces what a host reported
-- without NMI's id on them.
DELETE FROM billing.reported_attempts r
USING billing.rebill_cycles c
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND c.merchant_id = r.merchant_id AND c.id = r.cycle_id
  AND c.subscription_id = sqlc.arg(subscription_id)::uuid AND c.due_at = ANY(sqlc.arg(due_ats)::timestamptz[])
  AND r.transaction_id IS NULL;

-- name: DeleteReportedCheckoutsBefore :execrows
-- Checkout attempts a host reported, past retention, batched.
DELETE FROM billing.reported_attempts
WHERE id IN (
    SELECT r.id FROM billing.reported_attempts r
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.kind = 'checkout'
      AND r.reported_at < sqlc.arg(cutoff)::timestamptz
    LIMIT sqlc.arg(row_limit)::int
);

-- name: DeleteUnattemptedRebillCycle :exec
-- A cycle only a reported attempt held, once its provider placed it elsewhere.
DELETE FROM billing.rebill_cycles c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(id)::uuid AND c.missed_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM billing.payment_attempts a WHERE a.merchant_id = c.merchant_id AND a.cycle_id = c.id)
  AND NOT EXISTS (SELECT 1 FROM billing.reported_attempts r WHERE r.merchant_id = c.merchant_id AND r.cycle_id = c.id);

-- name: WriteReportedRisk :exec
-- The subscriptions' at-risk cases from the renewals their host reported,
-- derived again.
SELECT billing.write_reported_risk(sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_ids)::uuid[]);

-- name: WriteReportedRiskAtCycle :exec
-- A provider's attempt at a cycle derives its subscription's reported cases
-- again.
SELECT billing.write_reported_risk(c.merchant_id, ARRAY[c.subscription_id])
  FROM billing.rebill_cycles c
 WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(cycle_id)::uuid;

-- name: CountMRRRiskNow :one
-- How many subscriptions are at risk at at, and how many of them for a
-- renewal a host reported declined, in currency when one is named.
SELECT (count(*) FILTER (WHERE 'renewal_declined' = ANY(r.reasons)))::bigint AS reported, count(*)::bigint AS total
  FROM billing.mrr_risk_now(sqlc.arg(merchant_id)::uuid, sqlc.arg(at)::timestamptz) r
 WHERE sqlc.narg(currency)::text IS NULL OR r.currency = sqlc.narg(currency)::text;
