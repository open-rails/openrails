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
-- collected, the subscription canceled, or 15 days (360 hours, whatever the
-- session's zone) past due (the dunning window is at most 14), whichever is
-- first. It bills its first attempt's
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
       AND (sqlc.narg(due_since)::timestamptz IS NULL OR a.renewal_due_at >= sqlc.narg(due_since)::timestamptz)
       AND (sqlc.narg(due_until)::timestamptz IS NULL OR a.renewal_due_at < sqlc.narg(due_until)::timestamptz)
       AND (sqlc.narg(after_at)::timestamptz IS NULL
            OR (a.renewal_due_at, a.subscription_id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
    UNION
    SELECT c.subscription_id, c.from_current_period_ends_at FROM billing.subscription_changes c
     WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.kind = 'renewal_missed'
       AND (sqlc.narg(subscription_ids)::uuid[] IS NULL OR c.subscription_id = ANY(sqlc.narg(subscription_ids)::uuid[]))
       AND (sqlc.narg(dues)::timestamptz[] IS NULL OR c.from_current_period_ends_at = ANY(sqlc.narg(dues)::timestamptz[]))
       AND (sqlc.narg(due_since)::timestamptz IS NULL OR c.from_current_period_ends_at >= sqlc.narg(due_since)::timestamptz)
       AND (sqlc.narg(due_until)::timestamptz IS NULL OR c.from_current_period_ends_at < sqlc.narg(due_until)::timestamptz)
       AND (sqlc.narg(after_at)::timestamptz IS NULL
            OR (c.from_current_period_ends_at, c.subscription_id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
), cf AS (
    SELECT s.id AS subscription_id, s.customer_id, COALESCE(pa.first_psp_id, s.psp_id) AS psp_id, COALESCE(pa.first_rail, s.rail) AS rail,
           COALESCE(pa.first_owner, s.collection_policy) AS owner, d.due_at::timestamptz AS due_at,
           COALESCE(pa.cur_amount, v.from_amount, s.terms_amount, pr.amount * COALESCE(s.quantity, 1), 0)::bigint AS amount,
           COALESCE(pa.cur_currency, v.from_currency, s.terms_currency, pr.currency, '')::text AS currency,
           m.occurred_at AS missed_at, m.decision AS miss_reason,
           w.attempted_at AS won_at,
           CASE WHEN m.occurred_at IS NOT NULL THEN 'missed'
                WHEN pa.first_outcome IS NULL THEN 'pending'
                ELSE pa.first_outcome END::text AS first_outcome,
           LEAST(w.attempted_at,
                 CASE WHEN s.deleted_at IS NULL AND s.canceled_at IS NOT NULL THEN GREATEST(s.canceled_at, d.due_at) END,
                 d.due_at + interval '360 hours')::timestamptz AS closed_at,
           CASE WHEN w.id IS NULL OR NOT (m.occurred_at IS NOT NULL OR COALESCE(pa.first_outcome <> 'approved', false)) THEN ''
                WHEN w.source = 'provider_schedule' THEN 'late_provider_charge'
                WHEN EXISTS (SELECT 1 FROM billing.payment_methods u
                              WHERE u.merchant_id = sqlc.arg(merchant_id)::uuid AND u.id = w.payment_method_id
                                AND u.card_changed_at >= COALESCE(m.occurred_at, pa.first_attempted_at) AND u.card_changed_at <= w.attempted_at) THEN 'updated_card'
                WHEN w.kind = 'customer_retry' THEN 'customer_retry'
                ELSE 'dunning_retry' END::text AS recovered_by,
           CASE WHEN w.id IS NOT NULL THEN 'collected'
                WHEN s.deleted_at IS NULL AND s.status = 'past_due' AND s.canceled_at IS NULL AND NOT s.cancel_at_period_end
                     AND (
                         s.current_period_ends_at = d.due_at
                         OR EXISTS (
                             SELECT 1 FROM billing.invoices i
                             WHERE i.merchant_id = s.merchant_id
                               AND i.subscription_id = s.id
                               AND i.origin = 'subscription'
                               AND i.subscription_bill_kind = 'renewal'
                               AND i.period_starts_at = d.due_at
                               AND i.status = 'open'
                         )
                     ) THEN 'open'
                WHEN LEAST(CASE WHEN s.deleted_at IS NULL AND s.canceled_at IS NOT NULL THEN GREATEST(s.canceled_at, d.due_at) END,
                           d.due_at + interval '360 hours') <= sqlc.arg(now)::timestamptz THEN 'lost'
                ELSE 'open' END::text AS outcome
      FROM due d
      JOIN billing.subscriptions s ON s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = d.subscription_id
      LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
      LEFT JOIN LATERAL (
          SELECT (array_agg(x.psp_id) FILTER (WHERE x.rn = 1))[1]::uuid AS first_psp_id,
                 (array_agg(x.rail) FILTER (WHERE x.rn = 1))[1]::text AS first_rail,
                 (array_agg(x.owner) FILTER (WHERE x.rn = 1))[1]::text AS first_owner,
                 (array_agg(x.outcome) FILTER (WHERE x.rn = 1))[1]::text AS first_outcome,
                 (array_agg(x.attempted_at) FILTER (WHERE x.rn = 1))[1]::timestamptz AS first_attempted_at,
                 (array_agg(x.amount) FILTER (WHERE x.rn = x.cur_rn))[1]::bigint AS cur_amount,
                 (array_agg(x.currency) FILTER (WHERE x.rn = x.cur_rn))[1]::text AS cur_currency,
                 (array_agg(x.id) FILTER (WHERE x.rn = x.won_rn))[1]::uuid AS won_id
            FROM (
                SELECT r.id, r.psp_id, r.rail, r.owner, r.outcome, r.attempted_at, r.amount, r.currency, r.rn,
                       min(r.rn) FILTER (WHERE r.currency IS NOT NULL) OVER () AS cur_rn,
                       min(r.rn) FILTER (WHERE r.outcome = 'approved') OVER () AS won_rn
                  FROM (
                      SELECT a.id, a.psp_id, a.rail, a.owner, a.outcome, a.attempted_at, a.amount, a.currency,
                             row_number() OVER (ORDER BY a.attempted_at, a.id) AS rn
                        FROM billing.payment_attempts a
                       WHERE a.merchant_id = s.merchant_id AND a.subscription_id = d.subscription_id AND a.renewal_due_at = d.due_at
                  ) r
            ) x
      ) pa ON true
      LEFT JOIN billing.payment_attempts w ON w.merchant_id = s.merchant_id AND w.id = pa.won_id
      LEFT JOIN LATERAL (SELECT c.from_amount, c.from_currency FROM billing.subscription_changes c
                          WHERE (pa.cur_amount IS NULL OR pa.cur_currency IS NULL)
                            AND c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.kind = 'terms' AND c.to_due_at > d.due_at
                          ORDER BY c.to_due_at, c.id LIMIT 1) v ON true
      LEFT JOIN billing.subscription_changes m ON m.merchant_id = s.merchant_id AND m.subscription_id = d.subscription_id
           AND m.kind = 'renewal_missed' AND m.from_current_period_ends_at = d.due_at
    UNION ALL
    SELECT s.id, s.customer_id, s.psp_id, s.rail, 'engine'::text, s.current_period_ends_at,
           (pr.amount * COALESCE(s.quantity, 1))::bigint, pr.currency,
           s.current_period_ends_at + make_interval(secs => CASE WHEN s.rail = 'solana' THEN sqlc.arg(solana_deadline_seconds)::float8 ELSE sqlc.arg(engine_deadline_seconds)::float8 END),
           CASE WHEN s.status = 'past_due'
                     AND (EXISTS (SELECT 1 FROM billing.invoices i
                                   WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
                                     AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
                                     AND i.collection_owner = 'engine' AND i.period_starts_at = s.current_period_ends_at
                                     AND i.status = 'open' AND i.dunning_wait = 'payment_method')
                          OR NOT EXISTS (SELECT 1 FROM billing.invoices i
                                          WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
                                            AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
                                            AND i.collection_owner = 'engine' AND i.period_starts_at = s.current_period_ends_at
                                            AND i.status = 'open'))
                THEN 'method_unusable'
                WHEN EXISTS (SELECT 1 FROM billing.incident_items fs JOIN billing.incidents n ON n.id = fs.incident_id
                              WHERE fs.merchant_id = s.merchant_id AND fs.type = 'renewal.stalled' AND fs.key = s.id::text
                                AND fs.cleared_at IS NULL AND n.subject = 'refused') THEN 'refused'
                ELSE 'not_attempted' END::text,
           NULL::timestamptz,
           'missed'::text,
           LEAST(CASE WHEN s.canceled_at IS NOT NULL THEN GREATEST(s.canceled_at, s.current_period_ends_at) END,
                 s.current_period_ends_at + interval '360 hours')::timestamptz,
           ''::text,
           CASE WHEN s.status = 'past_due' AND s.canceled_at IS NULL THEN 'open'
                WHEN LEAST(CASE WHEN s.canceled_at IS NOT NULL THEN GREATEST(s.canceled_at, s.current_period_ends_at) END,
                           s.current_period_ends_at + interval '360 hours') <= sqlc.arg(now)::timestamptz THEN 'lost'
                ELSE 'open' END::text
      FROM billing.subscriptions s
      JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
     WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
       AND (sqlc.narg(owners)::text[] IS NULL OR 'engine' = ANY(sqlc.narg(owners)::text[]))
       AND (sqlc.narg(first_outcomes)::text[] IS NULL OR 'missed' = ANY(sqlc.narg(first_outcomes)::text[]))
       AND (sqlc.narg(psp_id)::uuid IS NULL OR s.psp_id = sqlc.narg(psp_id)::uuid)
       AND (sqlc.narg(subscription_ids)::uuid[] IS NULL OR s.id = ANY(sqlc.narg(subscription_ids)::uuid[]))
       AND (sqlc.narg(dues)::timestamptz[] IS NULL OR s.current_period_ends_at = ANY(sqlc.narg(dues)::timestamptz[]))
       AND (sqlc.narg(due_since)::timestamptz IS NULL OR s.current_period_ends_at >= sqlc.narg(due_since)::timestamptz)
       AND (sqlc.narg(due_until)::timestamptz IS NULL OR s.current_period_ends_at < sqlc.narg(due_until)::timestamptz)
       AND (sqlc.narg(after_at)::timestamptz IS NULL
            OR (s.current_period_ends_at, s.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
       AND s.collection_policy = 'engine' AND NOT s.cancel_at_period_end
       AND (s.status = 'active'
            OR (s.status = 'past_due'
                AND (EXISTS (SELECT 1 FROM billing.invoices i
                              WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
                                AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
                                AND i.collection_owner = 'engine' AND i.period_starts_at = s.current_period_ends_at
                                AND i.status = 'open' AND i.dunning_wait = 'payment_method')
                     OR NOT EXISTS (SELECT 1 FROM billing.invoices i
                                     WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
                                       AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
                                       AND i.collection_owner = 'engine' AND i.period_starts_at = s.current_period_ends_at
                                       AND i.status = 'open'))))
       AND s.deleted_at IS NULL
       AND s.current_period_ends_at <= sqlc.arg(now)::timestamptz - make_interval(secs => LEAST(sqlc.arg(solana_deadline_seconds)::float8, sqlc.arg(engine_deadline_seconds)::float8))
       AND s.current_period_ends_at + make_interval(secs => CASE WHEN s.rail = 'solana' THEN sqlc.arg(solana_deadline_seconds)::float8 ELSE sqlc.arg(engine_deadline_seconds)::float8 END) <= sqlc.arg(now)::timestamptz
       AND NOT EXISTS (SELECT 1 FROM billing.payment_attempts a
                        WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id AND a.renewal_due_at = s.current_period_ends_at)
       AND NOT EXISTS (SELECT 1 FROM billing.actions i
                        WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
                          AND i.intent_type IN ('subscription_collection', 'solana_pull')
                          AND i.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable'))
)
SELECT cf.*
FROM cf
WHERE (sqlc.narg(owners)::text[] IS NULL OR cf.owner = ANY(sqlc.narg(owners)::text[]))
  AND (sqlc.narg(first_outcomes)::text[] IS NULL OR cf.first_outcome = ANY(sqlc.narg(first_outcomes)::text[]))
  AND (sqlc.narg(miss_reasons)::text[] IS NULL OR cf.miss_reason = ANY(sqlc.narg(miss_reasons)::text[]))
  AND (sqlc.narg(psp_id)::uuid IS NULL OR cf.psp_id = sqlc.narg(psp_id)::uuid)
  AND (sqlc.narg(outcomes)::text[] IS NULL OR cf.outcome = ANY(sqlc.narg(outcomes)::text[]))
ORDER BY cf.due_at DESC, cf.subscription_id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListRenewalDeclines :many
-- Read the renewal invoice's case with its attempt history in one snapshot. Declines counts
-- attempts from its case's start on (excluding engine NMI merchant refusals),
-- while reason and last_action reflect the latest declined attempt for that
-- renewal cycle (even before dunning_resumed_at), falling back to the latest
-- declined attempt on the subscription when the cycle has none.
SELECT k.subscription_id::uuid AS subscription_id,
       COALESCE(i.id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS invoice_id,
       i.due_at, i.period_starts_at, i.period_ends_at,
       COALESCE(i.collection_method, '')::text AS collection_method,
       i.next_collection_attempt_at, i.dunning_declines, i.dunning_transient_declines,
       i.dunning_declined_at, i.dunning_advised_at,
       i.dunning_wait, i.dunning_ends_at, i.dunning_resumed_at,
       i.dunning_retry_reason, i.dunning_scheduled_window,
       d.declines::int AS declines,
       COALESCE(cycle_last.reason, sub_last.reason, '')::text AS reason,
       COALESCE(cycle_last.action, '')::text AS last_action
FROM unnest(sqlc.arg(subscription_ids)::uuid[], sqlc.arg(due_ats)::timestamptz[]) AS k(subscription_id, due_at)
LEFT JOIN LATERAL (
    SELECT i.id, i.due_at, i.period_starts_at, i.period_ends_at, i.collection_method,
           i.next_collection_attempt_at, i.dunning_declines, i.dunning_transient_declines,
           i.dunning_declined_at, i.dunning_advised_at, i.dunning_wait, i.dunning_ends_at,
           i.dunning_resumed_at, i.dunning_retry_reason, i.dunning_scheduled_window
    FROM billing.invoices i
    JOIN billing.subscriptions s ON s.merchant_id = i.merchant_id AND s.id = i.subscription_id
    WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.subscription_id = k.subscription_id
      AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
      AND i.collection_owner IN ('engine', 'nmi_schedule') AND i.status = 'open'
      AND i.period_starts_at = k.due_at AND s.current_period_ends_at = k.due_at
    ORDER BY i.created_at, i.id
    LIMIT 1
) i ON true
CROSS JOIN LATERAL (
    SELECT count(*) FILTER (WHERE NOT (pa.owner = 'engine' AND pa.kind = 'customer_retry' AND pa.action = 'retry'))::int AS declines
    FROM billing.payment_attempts pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.subscription_id = k.subscription_id AND pa.renewal_due_at = k.due_at
      AND pa.attempted_at >= CASE WHEN i.dunning_declines IS NOT NULL AND i.dunning_resumed_at IS NOT NULL
                                 THEN GREATEST(i.due_at, i.dunning_resumed_at) ELSE '-infinity'::timestamptz END
      AND pa.outcome <> 'approved'
      AND NOT (pa.owner = 'engine' AND pa.rail = 'nmi' AND pa.response_code IN ('410', '411', '440', '441', '460'))
) d
LEFT JOIN LATERAL (
    SELECT pa.reason, pa.action
    FROM billing.payment_attempts pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.subscription_id = k.subscription_id
      AND pa.renewal_due_at = k.due_at
      AND pa.outcome <> 'approved'
      AND NOT (pa.owner = 'engine' AND pa.rail = 'nmi' AND pa.response_code IN ('410', '411', '440', '441', '460'))
    ORDER BY pa.attempted_at DESC, pa.id DESC
    LIMIT 1
) cycle_last ON true
LEFT JOIN LATERAL (
    SELECT pa.reason
    FROM billing.payment_attempts pa
    WHERE cycle_last.reason IS NULL
      AND pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.subscription_id = k.subscription_id
      AND pa.outcome <> 'approved'
      AND pa.reason IS NOT NULL
    ORDER BY pa.attempted_at DESC, pa.id DESC
    LIMIT 1
) sub_last ON true;
