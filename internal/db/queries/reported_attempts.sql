-- name: TakeReportedAttempt :one
-- The provider answered for a reported attempt: it leaves.
DELETE FROM billing.reported_attempts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND transaction_id = sqlc.arg(transaction_id)::text
RETURNING subscription_id, cycle_id, outcome, reported_at;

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

-- name: SettleRenewalDecline :exec
-- A provider's attempt at a subscription's current renewal settles what a
-- host reported of it.
UPDATE billing.renewal_declines d SET settled_at = greatest(sqlc.arg(at)::timestamptz, d.declined_at)
  FROM billing.rebill_cycles c
 WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(cycle_id)::uuid
   AND d.merchant_id = c.merchant_id AND d.subscription_id = c.subscription_id AND d.settled_at IS NULL
   AND c.due_at >= d.period_ends_at - interval '1 day';

-- name: CountMRRRiskNow :one
-- How many subscriptions are at risk at at, and how many of them for a
-- renewal a host reported declined, in currency when one is named.
SELECT (count(*) FILTER (WHERE 'renewal_declined' = ANY(r.reasons)))::bigint AS reported, count(*)::bigint AS total
  FROM billing.mrr_risk_now(sqlc.arg(merchant_id)::uuid, sqlc.arg(at)::timestamptz) r
 WHERE sqlc.narg(currency)::text IS NULL OR r.currency = sqlc.narg(currency)::text;
