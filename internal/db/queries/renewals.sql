-- A renewal is a subscription's paid period that came due: its rebill
-- attempts for that due (payment_attempts.renewal_due_at) and, for an NMI
-- schedule, its recorded miss (subscription_changes kind renewal_missed). It
-- is named by its subscription and its due.

-- name: RenewalSettled :one
-- Whether the renewal due at due_at is decided: an attempt or a recorded miss.
SELECT (EXISTS (SELECT 1 FROM billing.payment_attempts a
         WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.subscription_id = sqlc.arg(subscription_id)::uuid
           AND a.renewal_due_at = sqlc.arg(due_at)::timestamptz)
     OR EXISTS (SELECT 1 FROM billing.subscription_changes c
         WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.subscription_id = sqlc.arg(subscription_id)::uuid
           AND c.kind = 'renewal_missed' AND c.from_current_period_ends_at = sqlc.arg(due_at)::timestamptz))::boolean AS settled;

-- name: RenewalHasAttempt :one
SELECT EXISTS (SELECT 1 FROM billing.payment_attempts a
    WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.subscription_id = sqlc.arg(subscription_id)::uuid
      AND a.renewal_due_at = sqlc.arg(due_at)::timestamptz)::boolean AS attempted;

-- name: GetAttemptInvoice :one
-- The invoice a provider's transaction of the subscription was placed on.
SELECT invoice_id::uuid FROM billing.payment_attempts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND transaction_id = sqlc.arg(transaction_id)::text
  AND subscription_id = sqlc.arg(subscription_id)::uuid AND invoice_id IS NOT NULL;

-- name: ListRenewals :many
-- The merchant's renewals, latest due first, or the named subscriptions' (a
-- renewal is named by its subscription and due: dues filters them): the
-- subscriptions' attempted or missed dues, and each engine renewal nothing
-- attempted by its deadline, with none in flight (read as missed). Each with
-- its first attempt, the attempt that collected it and when it closes:
-- collected, the subscription canceled, or 15 days past due (the dunning
-- window is at most 14), whichever is first. It bills its first attempt's
-- stated amount, else the provider terms in force at its due, else the
-- subscription's price for its seats. Outcome is collected, lost (closed by
-- now uncollected) or open; a text filter matches any of its values; a page
-- continues after its cursor. The metrics rebill_cycles family derives the
-- same facts.
WITH due AS (
    SELECT a.subscription_id, a.renewal_due_at AS due_at FROM billing.payment_attempts a
     WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.renewal_due_at IS NOT NULL
       AND (sqlc.narg(subscription_ids)::uuid[] IS NULL OR a.subscription_id = ANY(sqlc.narg(subscription_ids)::uuid[]))
       AND (sqlc.narg(dues)::timestamptz[] IS NULL OR a.renewal_due_at = ANY(sqlc.narg(dues)::timestamptz[]))
    UNION
    SELECT c.subscription_id, c.from_current_period_ends_at FROM billing.subscription_changes c
     WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.kind = 'renewal_missed'
       AND (sqlc.narg(subscription_ids)::uuid[] IS NULL OR c.subscription_id = ANY(sqlc.narg(subscription_ids)::uuid[]))
       AND (sqlc.narg(dues)::timestamptz[] IS NULL OR c.from_current_period_ends_at = ANY(sqlc.narg(dues)::timestamptz[]))
), cy AS (
    SELECT s.id AS subscription_id, s.customer_id, COALESCE(f.psp_id, s.psp_id) AS psp_id, COALESCE(f.rail, s.rail) AS rail,
           COALESCE(f.owner, s.collection_policy) AS owner, d.due_at::timestamptz AS due_at,
           COALESCE(t.amount, v.amount, pr.amount * COALESCE(s.quantity, 1), 0)::bigint AS amount,
           COALESCE(t.currency, v.currency, pr.currency, '')::text AS currency,
           m.occurred_at AS missed_at, m.decision AS miss_reason
      FROM due d
      JOIN billing.subscriptions s ON s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = d.subscription_id
      LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
      LEFT JOIN LATERAL (SELECT a.psp_id, a.rail, a.owner FROM billing.payment_attempts a
                          WHERE a.merchant_id = s.merchant_id AND a.subscription_id = d.subscription_id AND a.renewal_due_at = d.due_at
                          ORDER BY a.attempted_at, a.id LIMIT 1) f ON true
      LEFT JOIN LATERAL (SELECT a.amount, a.currency FROM billing.payment_attempts a
                          WHERE a.merchant_id = s.merchant_id AND a.subscription_id = d.subscription_id AND a.renewal_due_at = d.due_at
                            AND a.currency IS NOT NULL
                          ORDER BY a.attempted_at, a.id LIMIT 1) t ON true
      LEFT JOIN LATERAL (
          (SELECT pt.amount, pt.currency, 0 AS pick FROM billing.provider_terms pt
            WHERE pt.merchant_id = s.merchant_id AND pt.subscription_id = s.id AND pt.from_due_at <= d.due_at
            ORDER BY pt.from_due_at DESC, pt.version DESC LIMIT 1)
          UNION ALL
          (SELECT pt.amount, pt.currency, 1 AS pick FROM billing.provider_terms pt
            WHERE pt.merchant_id = s.merchant_id AND pt.subscription_id = s.id
            ORDER BY pt.from_due_at, pt.version LIMIT 1)
          ORDER BY pick LIMIT 1) v ON true
      LEFT JOIN billing.subscription_changes m ON m.merchant_id = s.merchant_id AND m.subscription_id = d.subscription_id
           AND m.kind = 'renewal_missed' AND m.from_current_period_ends_at = d.due_at
    UNION ALL
    SELECT s.id, s.customer_id, s.psp_id, s.rail, 'engine'::text, s.current_period_ends_at,
           pr.amount * COALESCE(s.quantity, 1)::bigint, pr.currency,
           s.current_period_ends_at + make_interval(secs => CASE WHEN s.rail = 'solana' THEN sqlc.arg(solana_deadline_seconds)::float8 ELSE sqlc.arg(engine_deadline_seconds)::float8 END),
           CASE WHEN s.status = 'awaiting_method' THEN 'method_unusable'
                WHEN EXISTS (SELECT 1 FROM billing.operator_finding_records fs
                              WHERE fs.merchant_id = s.merchant_id AND fs.finding_type = 'life.due_pass.refused' AND fs.subject_key = s.id::text
                                AND fs.cleared_at IS NULL) THEN 'refused'
                ELSE 'not_attempted' END::text
      FROM billing.subscriptions s
      JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
     WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
       AND (sqlc.narg(subscription_ids)::uuid[] IS NULL OR s.id = ANY(sqlc.narg(subscription_ids)::uuid[]))
       AND (sqlc.narg(dues)::timestamptz[] IS NULL OR s.current_period_ends_at = ANY(sqlc.narg(dues)::timestamptz[]))
       AND s.collection_policy = 'engine' AND s.status IN ('active', 'awaiting_method') AND s.deleted_at IS NULL
       AND s.current_period_ends_at + make_interval(secs => CASE WHEN s.rail = 'solana' THEN sqlc.arg(solana_deadline_seconds)::float8 ELSE sqlc.arg(engine_deadline_seconds)::float8 END) <= sqlc.arg(now)::timestamptz
       AND NOT EXISTS (SELECT 1 FROM billing.payment_attempts a
                        WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id AND a.renewal_due_at = s.current_period_ends_at)
       AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i
                        WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
                          AND i.intent_type IN ('subscription_collection', 'solana_pull')
                          AND i.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable'))
), cf AS (
    SELECT c.subscription_id, c.customer_id, c.psp_id, c.rail, c.owner, c.due_at, c.amount, c.currency,
           c.missed_at, c.miss_reason, CASE WHEN w.id IS NOT NULL THEN w.attempted_at END AS won_at,
           CASE WHEN c.missed_at IS NOT NULL THEN 'missed'
                WHEN f.outcome IS NULL THEN 'pending'
                ELSE f.outcome END::text AS first_outcome,
           LEAST(w.attempted_at, CASE WHEN s.canceled_at IS NOT NULL THEN GREATEST(s.canceled_at, c.due_at) END,
                 c.due_at + interval '15 days')::timestamptz AS closed_at,
           CASE WHEN w.id IS NULL OR NOT (c.missed_at IS NOT NULL OR COALESCE(f.outcome <> 'approved', false)) THEN ''
                WHEN w.source = 'provider_schedule' THEN 'late_provider_charge'
                WHEN EXISTS (SELECT 1 FROM billing.payment_methods u
                              WHERE u.merchant_id = sqlc.arg(merchant_id)::uuid AND u.id = w.payment_method_id
                                AND u.card_changed_at >= COALESCE(c.missed_at, f.attempted_at) AND u.card_changed_at <= w.attempted_at) THEN 'updated_card'
                WHEN w.kind = 'customer_retry' THEN 'customer_retry'
                ELSE 'dunning_retry' END::text AS recovered_by,
           CASE WHEN w.id IS NOT NULL THEN 'collected'
                WHEN LEAST(CASE WHEN s.canceled_at IS NOT NULL THEN GREATEST(s.canceled_at, c.due_at) END, c.due_at + interval '15 days') <= sqlc.arg(now)::timestamptz THEN 'lost'
                ELSE 'open' END::text AS outcome
      FROM cy c
      LEFT JOIN LATERAL (SELECT a.outcome, a.attempted_at FROM billing.payment_attempts a
                          WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.subscription_id = c.subscription_id AND a.renewal_due_at = c.due_at
                          ORDER BY a.attempted_at, a.id LIMIT 1) f ON true
      LEFT JOIN LATERAL (SELECT a.id, a.kind, a.source, a.attempted_at, a.payment_method_id FROM billing.payment_attempts a
                          WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.subscription_id = c.subscription_id AND a.renewal_due_at = c.due_at
                            AND a.outcome = 'approved'
                          ORDER BY a.attempted_at, a.id LIMIT 1) w ON true
      LEFT JOIN billing.subscriptions s ON s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = c.subscription_id AND s.deleted_at IS NULL
)
SELECT cf.*
FROM cf
WHERE (sqlc.narg(owners)::text[] IS NULL OR cf.owner = ANY(sqlc.narg(owners)::text[]))
  AND (sqlc.narg(first_outcomes)::text[] IS NULL OR cf.first_outcome = ANY(sqlc.narg(first_outcomes)::text[]))
  AND (sqlc.narg(miss_reasons)::text[] IS NULL OR cf.miss_reason = ANY(sqlc.narg(miss_reasons)::text[]))
  AND (sqlc.narg(psp_id)::uuid IS NULL OR cf.psp_id = sqlc.narg(psp_id)::uuid)
  AND (sqlc.narg(due_since)::timestamptz IS NULL OR cf.due_at >= sqlc.narg(due_since)::timestamptz)
  AND (sqlc.narg(due_until)::timestamptz IS NULL OR cf.due_at < sqlc.narg(due_until)::timestamptz)
  AND (sqlc.narg(outcomes)::text[] IS NULL OR cf.outcome = ANY(sqlc.narg(outcomes)::text[]))
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (cf.due_at, cf.subscription_id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY cf.due_at DESC, cf.subscription_id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListRenewalDeclines :many
-- Each named subscription's declines of its renewal due then, attempted from
-- its case's start on, excluding engine NMI merchant refusals: how many, and
-- the latest one's reason. One row per subscription bounds row_limit.
SELECT k.subscription_id::uuid AS subscription_id, d.declines, d.reason
FROM unnest(sqlc.arg(subscription_ids)::uuid[], sqlc.arg(due_ats)::timestamptz[], sqlc.arg(case_starts)::timestamptz[]) AS k(subscription_id, due_at, case_start)
CROSS JOIN LATERAL (
    SELECT count(*) FILTER (WHERE NOT (pa.owner = 'engine' AND pa.kind = 'customer_retry' AND pa.action = 'retry'))::int AS declines,
           (array_agg(pa.reason ORDER BY pa.attempted_at DESC, pa.id DESC))[1]::text AS reason
    FROM billing.payment_attempts pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.subscription_id = k.subscription_id AND pa.renewal_due_at = k.due_at
      AND pa.attempted_at >= k.case_start AND pa.outcome <> 'approved'
      AND NOT (pa.owner = 'engine' AND pa.rail = 'nmi' AND pa.response_code IN ('410', '411', '440', '441', '460'))
) d
WHERE d.declines > 0
LIMIT sqlc.arg(row_limit)::int;
