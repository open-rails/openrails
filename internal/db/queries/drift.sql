-- Reconciliation drift diffs between billing.provider_schedules (read-only PSP
-- truth mirror) and billing.subscriptions (local merchant intent). All queries
-- are merchant-scoped and compare against engine-clock timestamps passed in.

-- name: ListDriftProviderEnded :many
-- Locally live non-engine subscriptions whose mirrored provider schedule is
-- canceled, absent, or paused.
-- A recorded Stripe period-end cancel is not an end: a resume undoes it.
SELECT s.id,
       s.customer_id,
       s.product_id,
       prod.key AS product_key,
       s.price_id,
       s.psp_id,
       s.rail,
       s.collection_policy,
       s.rail_subscription_id,
       s.status AS local_status,
       COALESCE(billing.derive_dunning_state(
           s.status, s.collection_policy, dc.id IS NOT NULL,
           dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
       ), '')::text AS dunning_state,
       s.cancel_at_period_end,
       s.current_period_starts_at,
       s.current_period_ends_at,
       s.provider_read_at,
       ps.status AS provider_status,
       ps.raw_status AS provider_raw_status,
       ps.canceled_at AS provider_canceled_at,
       ps.end_reason AS provider_end_reason,
       ps.next_billing_at AS provider_next_billing_at,
       ps.observed_at AS provider_observed_at,
       ps.observation_source,
       (EXISTS (
           SELECT 1
           FROM billing.product_access pa
           WHERE pa.merchant_id = s.merchant_id
             AND pa.customer_id = s.customer_id
             AND pa.product_id = s.product_id
             AND pa.deleted_at IS NULL
             AND pa.revoked_at IS NULL
             AND pa.starts_at <= sqlc.arg(now)::timestamptz
             AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(now)::timestamptz)
       ) OR EXISTS (
           SELECT 1
           FROM billing.subscription_items si
           JOIN billing.subscriptions ls
             ON ls.merchant_id = si.merchant_id AND ls.id = si.subscription_id
            AND ls.deleted_at IS NULL
            AND ls.status IN ('active', 'past_due')
           LEFT JOIN billing.prices lpr ON lpr.merchant_id = ls.merchant_id AND lpr.id = ls.price_id
           LEFT JOIN LATERAL (
               SELECT COALESCE(min(ir.first_active_as_of), max(ir.applied_as_of))::timestamptz AS as_of
               FROM billing.import_records ir
               WHERE ls.collection_policy <> 'engine'
                 AND (ls.current_period_ends_at IS NULL OR ls.current_period_starts_at IS NULL)
                 AND ir.merchant_id = ls.merchant_id AND ir.kind = 'subscription' AND ir.object_id = ls.id
           ) book ON true
           CROSS JOIN LATERAL (
               SELECT
                   billing.derive_sub_item_window_start(
                       ls.status, ls.collection_policy, ls.cancel_at_period_end, ls.canceled_at,
                       si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                       ls.current_period_starts_at, ls.current_period_ends_at, ls.started_at, ls.created_at,
                       lpr.billing_interval_months, lpr.billing_interval_hours, book.as_of, sqlc.arg(now)::timestamptz
                   ) AS w_start,
                   billing.derive_sub_item_window_end(
                       ls.status, ls.collection_policy, ls.cancel_at_period_end, ls.canceled_at,
                       ls.end_reason, ls.ended_at, ls.provider_read_at,
                       si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                       ls.calendar_anchor_at, si.is_primary,
                       ls.current_period_starts_at, ls.current_period_ends_at,
                       lpr.billing_interval_months, lpr.billing_interval_hours, book.as_of,
                       true, false, false,
                       sqlc.arg(suspend_during_dunning)::boolean,
                       sqlc.arg(suspend_when_held)::boolean,
                       sqlc.arg(now)::timestamptz
                   ) AS w_end
           ) raw
           CROSS JOIN LATERAL (
               SELECT raw.w_start,
                      CASE WHEN raw.w_end IS NOT NULL THEN LEAST(raw.w_end, ls.grace_cutoff_at) END AS w_end
           ) d
           WHERE si.merchant_id = s.merchant_id
             AND si.customer_id = s.customer_id
             AND si.product_id = s.product_id
             AND si.removed_at IS NULL
             AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
             AND d.w_start <= sqlc.arg(now)::timestamptz AND d.w_end > sqlc.arg(now)::timestamptz AND d.w_start < d.w_end
       ))::boolean AS has_active_access
FROM billing.subscriptions s
JOIN billing.provider_schedules ps
  ON ps.merchant_id = s.merchant_id
 AND ps.psp_id = s.psp_id
 AND ps.rail_subscription_key = s.rail_subscription_key
JOIN billing.products prod
  ON prod.merchant_id = s.merchant_id
 AND prod.id = s.product_id
LEFT JOIN LATERAL (
    SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
      FROM billing.invoices i
     WHERE s.status = 'past_due'
       AND i.merchant_id = s.merchant_id
       AND i.subscription_id = s.id
       AND i.origin = 'subscription'
       AND i.subscription_bill_kind = 'renewal'
       AND i.collection_owner = s.collection_policy
       AND i.period_starts_at = s.current_period_ends_at
       AND i.status = 'open'
     ORDER BY i.created_at, i.id
     LIMIT 1
) dc ON true
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.deleted_at IS NULL
  AND s.collection_policy <> 'engine'
  AND s.status IN ('active', 'past_due')
  AND ps.status IN ('canceled', 'absent', 'paused')
  AND NOT (s.cancel_at_period_end AND ps.status IN ('canceled', 'absent'))
  AND NOT (ps.status = 'canceled' AND ps.raw_status IS NOT DISTINCT FROM 'cancel_at_period_end')
  AND (sqlc.narg(psp_id)::uuid IS NULL OR s.psp_id = sqlc.narg(psp_id)::uuid)
  AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
ORDER BY s.customer_id, s.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListDriftEndedLocalProviderLive :many
-- Locally ended non-engine subscriptions whose provider schedule is still live
-- in billing.provider_schedules (active/past_due) OR that received confirmed
-- positive unrefunded rail payments after COALESCE(ended_at, canceled_at)
-- within active_since (60d) without a subsequent confirmed provider_cancel.
-- Includes book-only NMI cancels before paid-through.
-- When non_terminal_only is true, restricts to non-terminal cancellations
-- ('unknown', 'dunning_exhausted', 'unpaid_cutoff', or NULL) for still-billing
-- duplicate/solo triage.
WITH recent_charges AS (
    SELECT p.subscription_id,
           p.id AS payment_id,
           p.amount,
           p.currency,
           p.occurred_at,
           p.amount + COALESCE((
               SELECT SUM(r.amount)
               FROM billing.payments r
               WHERE r.merchant_id = p.merchant_id
                 AND r.refunded_payment_id = p.id
                 AND r.status IN ('succeeded', 'pending')
                 AND r.deleted_at IS NULL
           ), 0) AS net_amount
    FROM billing.payments p
    JOIN billing.subscriptions s
      ON s.merchant_id = p.merchant_id
     AND s.id = p.subscription_id
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND p.deleted_at IS NULL
      AND p.subscription_id IS NOT NULL
      AND p.channel = 'rail'
      AND p.amount > 0
      AND p.reversal_kind IS NULL
      AND p.refunded_payment_id IS NULL
      AND p.occurred_at >= sqlc.arg(refund_since)::timestamptz
      AND (sqlc.narg(customer_id)::uuid IS NULL OR p.customer_id = sqlc.narg(customer_id)::uuid)
      AND s.deleted_at IS NULL
      AND s.status = 'ended'
      AND s.collection_policy <> 'engine'
      AND (
          NOT sqlc.arg(non_terminal_only)::boolean
          OR s.end_reason IS NULL
          OR s.end_reason IN ('unknown', 'dunning_exhausted', 'unpaid_cutoff')
      )
      AND COALESCE(s.ended_at, s.canceled_at) IS NOT NULL
      AND p.occurred_at > COALESCE(s.ended_at, s.canceled_at)
), unrefunded AS (
    SELECT subscription_id, payment_id, amount, currency, occurred_at
    FROM recent_charges
    WHERE net_amount > 0
), charge_summary AS (
    SELECT DISTINCT ON (subscription_id)
           subscription_id,
           payment_id AS latest_payment_id,
           amount AS latest_amount,
           currency AS latest_currency,
           occurred_at AS latest_charged_at,
           COUNT(*) OVER (PARTITION BY subscription_id)::int AS recent_charge_count
    FROM unrefunded
    ORDER BY subscription_id, occurred_at DESC, payment_id DESC
), mirror_live AS (
    SELECT s.id AS subscription_id, provenance.book_end
    FROM billing.subscriptions s
    JOIN billing.provider_schedules ps
      ON ps.merchant_id = s.merchant_id
     AND ps.psp_id = s.psp_id
     AND ps.rail_subscription_key = s.rail_subscription_key
    LEFT JOIN LATERAL (
        SELECT (sf.payload->>'status' = 'ended' OR (sf.payload->>'cancel_at_period_end')::boolean) AS ended,
               sf.effective_at
        FROM billing.subscription_facts sf
        WHERE sf.merchant_id = s.merchant_id AND sf.subscription_id = s.id AND sf.fact_type = 'import_declared'
        ORDER BY sf.effective_at DESC, sf.id DESC
        LIMIT 1
    ) b ON s.collection_policy = 'nmi_schedule'
    CROSS JOIN LATERAL (
        SELECT (COALESCE(b.ended, false) AND NOT EXISTS (
            SELECT 1 FROM billing.subscription_facts sf
            WHERE sf.merchant_id = s.merchant_id AND sf.subscription_id = s.id
              AND (
                  (sf.fact_type IN ('resume_requested', 'reinstate_requested') AND sf.effective_at >= b.effective_at)
                  OR (s.status = 'ended' AND sf.fact_type = 'cancel_requested' AND sf.source NOT IN ('import', 'provider')
                      AND NOT COALESCE((sf.payload->>'reason_only')::boolean, false))
              )
        )) AS book_end
    ) provenance
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.deleted_at IS NULL
      AND (s.status = 'ended' OR s.cancel_at_period_end AND provenance.book_end)
      AND s.collection_policy <> 'engine'
      AND ps.status IN ('active', 'past_due')
      AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
      AND (
          NOT sqlc.arg(non_terminal_only)::boolean
          OR provenance.book_end
          OR s.end_reason IS NULL
          OR s.end_reason IN ('unknown', 'dunning_exhausted', 'unpaid_cutoff')
          OR (
              s.end_reason = 'user'
              AND NOT EXISTS (
                  SELECT 1
                  FROM billing.actions a
                  WHERE a.merchant_id = s.merchant_id
                    AND a.subscription_id = s.id
                    AND a.intent_type = 'provider_cancel'
                    AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable', 'succeeded')
              )
          )
      )
      AND (CASE WHEN provenance.book_end THEN s.canceled_at ELSE COALESCE(s.ended_at, s.canceled_at) END IS NULL
           OR ps.observed_at > CASE WHEN provenance.book_end THEN s.canceled_at ELSE COALESCE(s.ended_at, s.canceled_at) END)
), candidates AS (
    SELECT subscription_id FROM mirror_live
    UNION
    SELECT subscription_id
    FROM charge_summary
    WHERE latest_charged_at >= sqlc.arg(active_since)::timestamptz
)
SELECT s.id,
       s.customer_id,
       s.product_id,
       prod.key AS product_key,
       s.tier_group,
       COALESCE(prod.entitlements, '{}')::text[] AS entitlements,
       s.psp_id,
       s.rail,
       s.rail_subscription_id,
       s.status,
       COALESCE(ml.book_end, false)::boolean AS book_end,
       s.end_reason,
       COALESCE(s.started_at, s.created_at)::timestamptz AS started_at,
       s.ended_at,
       s.canceled_at,
       s.current_period_ends_at,
       s.provider_read_at,
       s.deletion_scheduled_at,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_amount END AS terms_amount,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_currency END AS terms_currency,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_hours END AS terms_cadence_hours,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_months END AS terms_cadence_months,
       pr.amount AS price_amount,
       pr.currency AS price_currency,
       pr.billing_interval_hours AS price_cadence_hours,
       pr.billing_interval_months AS price_cadence_months,
       ps.status AS provider_status,
       ps.raw_status AS provider_raw_status,
       ps.amount AS provider_amount,
       ps.raw_amount AS provider_raw_amount,
       ps.currency AS provider_currency,
       ps.interval_days AS provider_interval_days,
       ps.interval_months AS provider_interval_months,
       ps.next_billing_at AS provider_next_billing_at,
       ps.observed_at AS provider_observed_at,
       ps.observation_source AS provider_observation_source,
       sm.latest_payment_id,
       COALESCE(sm.latest_amount, 0)::bigint AS latest_amount,
       COALESCE(sm.latest_currency, '')::text AS latest_currency,
       sm.latest_charged_at,
       COALESCE(sm.recent_charge_count, 0)::int AS recent_charge_count,
       (EXISTS (
           SELECT 1
           FROM billing.product_access pa
           WHERE pa.merchant_id = s.merchant_id
             AND pa.customer_id = s.customer_id
             AND pa.product_id = s.product_id
             AND pa.deleted_at IS NULL
             AND pa.revoked_at IS NULL
             AND pa.starts_at <= sqlc.arg(now)::timestamptz
             AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(now)::timestamptz)
       ) OR EXISTS (
           SELECT 1
           FROM billing.subscription_items si
           JOIN billing.subscriptions ls
             ON ls.merchant_id = si.merchant_id AND ls.id = si.subscription_id
            AND ls.deleted_at IS NULL
            AND ls.status IN ('active', 'past_due')
           LEFT JOIN billing.prices lpr ON lpr.merchant_id = ls.merchant_id AND lpr.id = ls.price_id
           LEFT JOIN LATERAL (
               SELECT COALESCE(min(ir.first_active_as_of), max(ir.applied_as_of))::timestamptz AS as_of
               FROM billing.import_records ir
               WHERE ls.collection_policy <> 'engine'
                 AND (ls.current_period_ends_at IS NULL OR ls.current_period_starts_at IS NULL)
                 AND ir.merchant_id = ls.merchant_id AND ir.kind = 'subscription' AND ir.object_id = ls.id
           ) book ON true
           CROSS JOIN LATERAL (
               SELECT
                   billing.derive_sub_item_window_start(
                       ls.status, ls.collection_policy, ls.cancel_at_period_end, ls.canceled_at,
                       si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                       ls.current_period_starts_at, ls.current_period_ends_at, ls.started_at, ls.created_at,
                       lpr.billing_interval_months, lpr.billing_interval_hours, book.as_of, sqlc.arg(now)::timestamptz
                   ) AS w_start,
                   billing.derive_sub_item_window_end(
                       ls.status, ls.collection_policy, ls.cancel_at_period_end, ls.canceled_at,
                       ls.end_reason, ls.ended_at, ls.provider_read_at,
                       si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
                       ls.calendar_anchor_at, si.is_primary,
                       ls.current_period_starts_at, ls.current_period_ends_at,
                       lpr.billing_interval_months, lpr.billing_interval_hours, book.as_of,
                       true, false, false,
                       sqlc.arg(suspend_during_dunning)::boolean,
                       sqlc.arg(suspend_when_held)::boolean,
                       sqlc.arg(now)::timestamptz
                   ) AS w_end
           ) raw
           CROSS JOIN LATERAL (
               SELECT raw.w_start,
                      CASE WHEN raw.w_end IS NOT NULL THEN LEAST(raw.w_end, ls.grace_cutoff_at) END AS w_end
           ) d
           WHERE si.merchant_id = s.merchant_id
             AND si.customer_id = s.customer_id
             AND si.product_id = s.product_id
             AND si.removed_at IS NULL
             AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
             AND d.w_start <= sqlc.arg(now)::timestamptz AND d.w_end > sqlc.arg(now)::timestamptz AND d.w_start < d.w_end
       ))::boolean AS has_active_access,
       EXISTS (
           SELECT 1
           FROM billing.psp_reads r
           WHERE r.merchant_id = s.merchant_id
             AND r.subscription_id = s.id
       )::boolean AS read_queued,
       EXISTS (
           SELECT 1
           FROM billing.actions a
           WHERE a.merchant_id = s.merchant_id
             AND a.subscription_id = s.id
             AND a.intent_type = 'provider_cancel'
             AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
       )::boolean AS has_open_provider_cancel
FROM candidates c
JOIN billing.subscriptions s
  ON s.merchant_id = sqlc.arg(merchant_id)::uuid
 AND s.id = c.subscription_id
JOIN billing.products prod
  ON prod.merchant_id = s.merchant_id
 AND prod.id = s.product_id
LEFT JOIN billing.prices pr
  ON pr.merchant_id = s.merchant_id
 AND pr.id = s.price_id
LEFT JOIN billing.provider_schedules ps
  ON ps.merchant_id = s.merchant_id
 AND ps.psp_id = s.psp_id
 AND ps.rail_subscription_key = s.rail_subscription_key
LEFT JOIN charge_summary sm
  ON sm.subscription_id = s.id
LEFT JOIN mirror_live ml ON ml.subscription_id = s.id
WHERE (
    ps.status IN ('active', 'past_due')
    OR (
        sm.latest_charged_at IS NOT NULL
        AND sm.latest_charged_at >= sqlc.arg(active_since)::timestamptz
        AND NOT COALESCE(
            ps.status = 'canceled'
            AND ps.observation_source = 'action'
            AND ps.observed_at >= sm.latest_charged_at,
            false
        )
    )
)
  AND NOT EXISTS (
      SELECT 1
      FROM billing.actions a
      WHERE a.merchant_id = s.merchant_id
        AND a.subscription_id = s.id
        AND a.intent_type = 'provider_cancel'
        AND a.status = 'succeeded'
        AND COALESCE(a.executed_at, a.updated_at) >= GREATEST(
            COALESCE(sm.latest_charged_at, '0001-01-01 00:00:00+00'::timestamptz),
            COALESCE(CASE WHEN ps.status IN ('active', 'past_due') THEN ps.observed_at END, '0001-01-01 00:00:00+00'::timestamptz)
        )
  )
ORDER BY s.customer_id, s.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListDriftUnlinkedProviderSchedules :many
-- Live mirrored provider schedules (active/past_due) with no matching local
-- subscription on (merchant_id, psp_id, rail_subscription_key).
SELECT ps.merchant_id,
       ps.psp_id,
       ps.rail,
       ps.rail_subscription_id,
       ps.rail_subscription_key,
       ps.status,
       ps.raw_status,
       ps.remote_customer_ref,
       ps.remote_plan_id,
       ps.remote_item_count,
       ps.amount,
       ps.raw_amount,
       ps.currency,
       ps.interval_days,
       ps.interval_months,
       ps.period_starts_at,
       ps.next_billing_at,
       ps.last_billed_at,
       ps.started_at,
       ps.observed_at,
       ps.observation_source
FROM billing.provider_schedules ps
LEFT JOIN billing.subscriptions s
  ON s.merchant_id = ps.merchant_id
 AND s.psp_id = ps.psp_id
 AND s.rail_subscription_key = ps.rail_subscription_key
 AND s.deleted_at IS NULL
WHERE ps.merchant_id = sqlc.arg(merchant_id)::uuid
  AND ps.status IN ('active', 'past_due')
  AND s.id IS NULL
  AND (sqlc.narg(psp_id)::uuid IS NULL OR ps.psp_id = sqlc.narg(psp_id)::uuid)
ORDER BY ps.psp_id, ps.rail_subscription_key
LIMIT sqlc.arg(row_limit)::int;

-- name: ListDriftTermsMismatch :many
-- Live local non-engine subscriptions whose mirrored provider schedule is
-- paused or disagrees with local recurring amount, currency, or cadence.
-- Currency-less raw_amount rows (NMI) are returned for exact currency-scaled
-- comparison in Go.
SELECT s.id,
       s.customer_id,
       s.product_id,
       prod.key AS product_key,
       s.price_id,
       s.psp_id,
       s.rail,
       s.rail_subscription_id,
       s.status AS local_status,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_amount END AS terms_amount,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_currency END AS terms_currency,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_hours END AS terms_cadence_hours,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_months END AS terms_cadence_months,
       pr.amount AS price_amount,
       pr.currency AS price_currency,
       pr.billing_interval_hours AS price_cadence_hours,
       pr.billing_interval_months AS price_cadence_months,
       ps.status AS provider_status,
       ps.raw_status AS provider_raw_status,
       ps.remote_plan_id AS provider_plan_id,
       ps.amount AS provider_amount,
       ps.raw_amount AS provider_raw_amount,
       ps.currency AS provider_currency,
       ps.interval_days AS provider_interval_days,
       ps.interval_months AS provider_interval_months,
       ps.next_billing_at AS provider_next_billing_at,
       ps.observed_at AS provider_observed_at
FROM billing.subscriptions s
JOIN billing.provider_schedules ps
  ON ps.merchant_id = s.merchant_id
 AND ps.psp_id = s.psp_id
 AND ps.rail_subscription_key = s.rail_subscription_key
JOIN billing.products prod
  ON prod.merchant_id = s.merchant_id
 AND prod.id = s.product_id
LEFT JOIN billing.prices pr
  ON pr.merchant_id = s.merchant_id
 AND pr.id = COALESCE(s.pending_price_id, s.price_id)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.deleted_at IS NULL
  AND s.collection_policy <> 'engine'
  AND s.status IN ('active', 'past_due')
  AND ps.status IN ('active', 'past_due', 'paused')
  AND (sqlc.narg(psp_id)::uuid IS NULL OR s.psp_id = sqlc.narg(psp_id)::uuid)
  AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
  AND (
      ps.status = 'paused'
      OR (
          ps.amount IS NOT NULL
          AND COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_amount END, pr.amount) IS NOT NULL
          AND ps.amount <> COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_amount END, pr.amount)
      )
      OR (
          ps.currency IS NOT NULL
          AND COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_currency END, pr.currency) IS NOT NULL
          AND upper(ps.currency) <> upper(COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_currency END, pr.currency))
      )
      OR (
          ps.interval_months IS NOT NULL
          AND COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_months END, pr.billing_interval_months) IS NOT NULL
          AND ps.interval_months <> COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_months END, pr.billing_interval_months)
      )
      OR (
          ps.interval_days IS NOT NULL
          AND COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_hours END, pr.billing_interval_hours) IS NOT NULL
          AND ps.interval_days * 24 <> COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_hours END, pr.billing_interval_hours)
      )
      OR (ps.amount IS NULL AND ps.raw_amount IS NOT NULL)
  )
ORDER BY s.customer_id, s.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListDriftPeerLiveSubscriptions :many
-- All live (active, past_due) subscriptions for the named customers, enriched
-- with mirrored provider_schedules fields and latest confirmed rail payment
-- within refund_since (180d).
SELECT s.id,
       s.customer_id,
       s.product_id,
       prod.key AS product_key,
       s.tier_group,
       COALESCE(prod.entitlements, '{}')::text[] AS entitlements,
       s.psp_id,
       s.rail,
       s.rail_subscription_id,
       s.status,
       COALESCE(s.started_at, s.created_at)::timestamptz AS started_at,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_amount END AS terms_amount,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_currency END AS terms_currency,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_hours END AS terms_cadence_hours,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_months END AS terms_cadence_months,
       pr.amount AS price_amount,
       pr.currency AS price_currency,
       pr.billing_interval_hours AS price_cadence_hours,
       pr.billing_interval_months AS price_cadence_months,
       ps.status AS provider_status,
       ps.raw_status AS provider_raw_status,
       ps.amount AS provider_amount,
       ps.raw_amount AS provider_raw_amount,
       ps.currency AS provider_currency,
       ps.interval_days AS provider_interval_days,
       ps.interval_months AS provider_interval_months,
       ps.next_billing_at AS provider_next_billing_at,
       ps.observed_at AS provider_observed_at,
       COALESCE(lc.latest_payment_id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS latest_payment_id,
       COALESCE(lc.latest_amount, 0)::bigint AS latest_amount,
       COALESCE(lc.latest_currency, '')::text AS latest_currency,
       COALESCE(lc.latest_charged_at, '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS latest_charged_at,
       COALESCE(lc.recent_charge_count, 0)::int AS recent_charge_count
FROM billing.subscriptions s
JOIN billing.products prod
  ON prod.merchant_id = s.merchant_id
 AND prod.id = s.product_id
LEFT JOIN billing.prices pr
  ON pr.merchant_id = s.merchant_id
 AND pr.id = s.price_id
LEFT JOIN billing.provider_schedules ps
  ON ps.merchant_id = s.merchant_id
 AND ps.psp_id = s.psp_id
 AND ps.rail_subscription_key = s.rail_subscription_key
LEFT JOIN LATERAL (
    SELECT pay.id AS latest_payment_id,
           pay.amount AS latest_amount,
           pay.currency AS latest_currency,
           pay.occurred_at AS latest_charged_at,
           COUNT(*) OVER ()::int AS recent_charge_count
    FROM billing.payments pay
    WHERE pay.merchant_id = s.merchant_id
      AND pay.subscription_id = s.id
      AND pay.channel = 'rail'
      AND pay.amount > 0
      AND pay.reversal_kind IS NULL
      AND pay.refunded_payment_id IS NULL
      AND pay.deleted_at IS NULL
      AND pay.occurred_at >= sqlc.arg(refund_since)::timestamptz
      AND pay.amount + COALESCE((
          SELECT SUM(r.amount)
          FROM billing.payments r
          WHERE r.merchant_id = pay.merchant_id
            AND r.refunded_payment_id = pay.id
            AND r.status IN ('succeeded', 'pending')
            AND r.deleted_at IS NULL
      ), 0) > 0
    ORDER BY pay.occurred_at DESC, pay.id DESC
    LIMIT 1
) lc ON true
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND s.deleted_at IS NULL
  AND s.status IN ('active', 'past_due')
  AND (
    s.collection_policy = 'engine'
    OR ps.status IN ('active', 'past_due')
    OR (
      s.rail_subscription_id IS NOT NULL
      AND lc.latest_charged_at IS NOT NULL
      AND COALESCE(ps.status, '') NOT IN ('paused', 'canceled', 'absent')
    )
  )
ORDER BY s.customer_id, COALESCE(s.started_at, s.created_at), s.id;

-- name: ListDriftRefundableCharges :many
-- Confirmed positive rail charges of subscription_id within since (180d) and
-- strictly after optional after_at, ordered newest first, with returned totals.
SELECT pay.id,
       pay.amount,
       pay.currency,
       pay.occurred_at,
       pay.rail,
       pay.transaction_id,
       LEAST(pay.amount, GREATEST(COALESCE((
           SELECT -SUM(r.amount)
           FROM billing.payments r
           WHERE r.merchant_id = pay.merchant_id
             AND r.refunded_payment_id = pay.id
             AND r.status IN ('succeeded', 'pending')
             AND r.deleted_at IS NULL
       ), 0), 0))::bigint AS returned
FROM billing.payments pay
WHERE pay.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pay.subscription_id = sqlc.arg(subscription_id)::uuid
  AND pay.channel = 'rail'
  AND pay.amount > 0
  AND pay.reversal_kind IS NULL
  AND pay.refunded_payment_id IS NULL
  AND pay.deleted_at IS NULL
  AND pay.occurred_at >= sqlc.arg(since)::timestamptz
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR pay.occurred_at > sqlc.narg(after_at)::timestamptz)
ORDER BY pay.occurred_at DESC, pay.id DESC;

-- name: GetLatestDriftStillBillingCharge :one
-- The single most recent confirmed unrefunded positive rail charge of
-- subscription_id occurring after after_at and within since (60d).
SELECT pay.id,
       pay.amount,
       pay.currency,
       pay.occurred_at,
       pay.invoice_id
FROM billing.payments pay
WHERE pay.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pay.subscription_id = sqlc.arg(subscription_id)::uuid
  AND pay.channel = 'rail'
  AND pay.amount > 0
  AND pay.reversal_kind IS NULL
  AND pay.refunded_payment_id IS NULL
  AND pay.deleted_at IS NULL
  AND pay.occurred_at > sqlc.arg(after_at)::timestamptz
  AND pay.occurred_at >= sqlc.arg(since)::timestamptz
  AND pay.amount + COALESCE((
      SELECT SUM(r.amount)
      FROM billing.payments r
      WHERE r.merchant_id = pay.merchant_id
        AND r.refunded_payment_id = pay.id
        AND r.status IN ('succeeded', 'pending')
        AND r.deleted_at IS NULL
  ), 0) > 0
ORDER BY pay.occurred_at DESC, pay.id DESC
LIMIT 1;

-- name: ListDriftObserveMerchants :many
-- CROSS-MERCHANT: active merchants that hold an open drift incident, or have
-- provider-vs-local drift candidates (still-billing canceled,
-- provider-ended/paused/absent, unlinked schedule, or terms mismatch).
-- Keyset-paged by merchant id.
SELECT m.id
FROM billing.merchants m
WHERE m.status = 'active'
  AND m.deleted_at IS NULL
  AND m.id > sqlc.arg(after_merchant_id)::uuid
  AND (
      EXISTS (
          SELECT 1
          FROM billing.incidents f
          WHERE f.merchant_id = m.id
            AND f.state = 'open'
            AND (
                (f.type IN ('drift.duplicate_billing', 'drift.still_billing_canceled', 'access.missing')
                 AND left(f.subject, 23) = 'still_billing_canceled:')
                OR f.type IN ('drift.provider_ended', 'drift.unlinked_schedule', 'drift.terms_mismatch')
            )
      )
      OR EXISTS (
          SELECT 1
          FROM billing.subscriptions s
          JOIN billing.provider_schedules ps
            ON ps.merchant_id = s.merchant_id
           AND ps.psp_id = s.psp_id
           AND ps.rail_subscription_key = s.rail_subscription_key
          WHERE s.merchant_id = m.id
            AND s.deleted_at IS NULL
            AND s.status = 'ended'
            AND s.collection_policy <> 'engine'
            AND (
                s.end_reason IS NULL
                OR s.end_reason IN ('unknown', 'dunning_exhausted', 'unpaid_cutoff')
                OR (
                    s.end_reason = 'user'
                    AND NOT EXISTS (
                        SELECT 1
                        FROM billing.actions a
                        WHERE a.merchant_id = s.merchant_id
                          AND a.subscription_id = s.id
                          AND a.intent_type = 'provider_cancel'
                          AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable', 'succeeded')
                    )
                )
            )
            AND ps.status IN ('active', 'past_due')
            AND (COALESCE(s.ended_at, s.canceled_at) IS NULL OR ps.observed_at > COALESCE(s.ended_at, s.canceled_at))
      )
      OR EXISTS (
          SELECT 1
          FROM billing.payments p
          JOIN billing.subscriptions s
            ON s.merchant_id = p.merchant_id
           AND s.id = p.subscription_id
          WHERE p.merchant_id = m.id
            AND p.deleted_at IS NULL
            AND p.subscription_id IS NOT NULL
            AND p.channel = 'rail'
            AND p.amount > 0
            AND p.reversal_kind IS NULL
            AND p.refunded_payment_id IS NULL
            AND p.occurred_at >= sqlc.arg(active_since)::timestamptz
            AND s.deleted_at IS NULL
            AND s.status = 'ended'
            AND (s.end_reason IS NULL OR s.end_reason IN ('unknown', 'dunning_exhausted', 'unpaid_cutoff'))
            AND COALESCE(s.ended_at, s.canceled_at) IS NOT NULL
            AND p.occurred_at > COALESCE(s.ended_at, s.canceled_at)
      )
      OR EXISTS (
          SELECT 1
          FROM billing.subscriptions s
          JOIN billing.provider_schedules ps
            ON ps.merchant_id = s.merchant_id
           AND ps.psp_id = s.psp_id
           AND ps.rail_subscription_key = s.rail_subscription_key
          WHERE s.merchant_id = m.id
            AND s.deleted_at IS NULL
            AND s.collection_policy <> 'engine'
            AND s.status IN ('active', 'past_due')
            AND ps.status IN ('canceled', 'absent', 'paused')
            AND NOT (s.cancel_at_period_end AND ps.status IN ('canceled', 'absent'))
            AND NOT (ps.status = 'canceled' AND ps.raw_status IS NOT DISTINCT FROM 'cancel_at_period_end')
      )
      OR EXISTS (
          SELECT 1
          FROM billing.provider_schedules ps
          LEFT JOIN billing.subscriptions s
            ON s.merchant_id = ps.merchant_id
           AND s.psp_id = ps.psp_id
           AND s.rail_subscription_key = ps.rail_subscription_key
           AND s.deleted_at IS NULL
          WHERE ps.merchant_id = m.id
            AND ps.status IN ('active', 'past_due')
            AND s.id IS NULL
      )
      OR EXISTS (
          SELECT 1
          FROM billing.subscriptions s
          JOIN billing.provider_schedules ps
            ON ps.merchant_id = s.merchant_id
           AND ps.psp_id = s.psp_id
           AND ps.rail_subscription_key = s.rail_subscription_key
          LEFT JOIN billing.prices pr
            ON pr.merchant_id = s.merchant_id
           AND pr.id = COALESCE(s.pending_price_id, s.price_id)
          WHERE s.merchant_id = m.id
            AND s.deleted_at IS NULL
            AND s.collection_policy <> 'engine'
            AND s.status IN ('active', 'past_due')
            AND ps.status IN ('active', 'past_due')
            AND (
                (ps.amount IS NOT NULL
                 AND COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_amount END, pr.amount) IS NOT NULL
                 AND ps.amount <> COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_amount END, pr.amount))
                OR (ps.currency IS NOT NULL
                    AND COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_currency END, pr.currency) IS NOT NULL
                    AND upper(ps.currency) <> upper(COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_currency END, pr.currency)))
                OR (ps.interval_months IS NOT NULL
                    AND COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_months END, pr.billing_interval_months) IS NOT NULL
                    AND ps.interval_months <> COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_months END, pr.billing_interval_months))
                OR (ps.interval_days IS NOT NULL
                    AND COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_hours END, pr.billing_interval_hours) IS NOT NULL
                    AND ps.interval_days * 24 <> COALESCE(CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_hours END, pr.billing_interval_hours))
                OR (ps.amount IS NULL AND ps.raw_amount IS NOT NULL
                    AND ps.observed_at >= sqlc.arg(active_since)::timestamptz)
            )
      )
  )
ORDER BY m.id
LIMIT sqlc.arg(merchant_limit)::int;

-- name: ListPausedEndedNMISubscriptions :many
-- Already-ended NMI schedule subscriptions whose mirrored provider schedule is
-- still paused and that have no live, succeeded, or discarded provider_cancel
-- action for that schedule yet.
SELECT s.*
FROM billing.subscriptions s
JOIN billing.provider_schedules ps
  ON ps.merchant_id = s.merchant_id
 AND ps.psp_id = s.psp_id
 AND ps.rail_subscription_key = s.rail_subscription_key
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.deleted_at IS NULL
  AND s.status = 'ended'
  AND s.collection_policy = 'nmi_schedule'
  AND s.rail = 'nmi'
  AND s.rail_subscription_id IS NOT NULL
  AND ps.status = 'paused'
  AND NOT EXISTS (
      SELECT 1
      FROM billing.actions a
      WHERE a.merchant_id = s.merchant_id
        AND a.intent_type = 'provider_cancel'
        AND a.rail = 'nmi'
        AND a.psp_id = s.psp_id
        AND (
            a.subscription_id = s.id
            OR a.payload->>'rail_subscription_id' = s.rail_subscription_id
        )
        AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable', 'succeeded', 'discarded')
  )
ORDER BY s.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListPausedEndedNMIMerchants :many
-- CROSS-MERCHANT: active merchants that have at least one already-ended NMI
-- schedule subscription whose mirrored provider schedule is still paused with
-- no live, succeeded, or discarded provider_cancel action yet.
SELECT m.id
FROM billing.merchants m
WHERE m.status = 'active'
  AND m.deleted_at IS NULL
  AND m.id > sqlc.arg(after_merchant_id)::uuid
  AND EXISTS (
      SELECT 1
      FROM billing.subscriptions s
      JOIN billing.provider_schedules ps
        ON ps.merchant_id = s.merchant_id
       AND ps.psp_id = s.psp_id
       AND ps.rail_subscription_key = s.rail_subscription_key
      WHERE s.merchant_id = m.id
        AND s.deleted_at IS NULL
        AND s.status = 'ended'
        AND s.collection_policy = 'nmi_schedule'
        AND s.rail = 'nmi'
        AND s.rail_subscription_id IS NOT NULL
        AND ps.status = 'paused'
        AND NOT EXISTS (
            SELECT 1
            FROM billing.actions a
            WHERE a.merchant_id = s.merchant_id
              AND a.intent_type = 'provider_cancel'
              AND a.rail = 'nmi'
              AND a.psp_id = s.psp_id
              AND (
                  a.subscription_id = s.id
                  OR a.payload->>'rail_subscription_id' = s.rail_subscription_id
              )
              AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable', 'succeeded', 'discarded')
        )
  )
ORDER BY m.id
LIMIT sqlc.arg(merchant_limit)::int;
