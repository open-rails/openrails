-- Known-through per PSP: the evidence of each of the merchant's PSPs. A PSP
-- with no stale episode is complete through now; a stale one through its
-- latest evidence.
-- name: ListPSPFreshness :many
SELECT p.id AS psp_id, p.key, p.rail, p.live, p.superseded_at,
       f.read_at, f.failing_since, f.failed_at, f.failure, f.stale_since, f.notified_at, f.caught_up_at, f.catch_up,
       f.last_webhook_at, f.last_pull_at,
       f.history_watermark_at AS history_known_from,
       (live_s.hit IS NOT NULL)::boolean AS live_subscriptions,
       EXISTS (SELECT 1 FROM billing.incidents r
                WHERE r.merchant_id = p.merchant_id AND r.type = 'psp.webhooks' AND r.psp_id = p.id
                  AND left(r.subject, 7) = 'silent:' AND r.state = 'open')::boolean AS webhooks_silent,
       (any_s.hit IS NOT NULL OR any_y.hit IS NOT NULL)::boolean AS has_data
FROM billing.psps p
LEFT JOIN billing.psp_sync_state f ON f.merchant_id = p.merchant_id AND f.psp_id = p.id
LEFT JOIN LATERAL (
    SELECT 1 AS hit
    FROM billing.subscriptions s
    WHERE s.merchant_id = p.merchant_id AND s.psp_id = p.id AND s.deleted_at IS NULL
      AND s.collection_policy <> 'engine' AND s.status IN ('active', 'past_due')
    ORDER BY s.id
    LIMIT 1
) live_s ON true
LEFT JOIN LATERAL (
    SELECT 1 AS hit
    FROM billing.subscriptions s
    WHERE s.merchant_id = p.merchant_id AND s.psp_id = p.id AND s.deleted_at IS NULL
    ORDER BY s.id
    LIMIT 1
) any_s ON true
LEFT JOIN LATERAL (
    SELECT 1 AS hit
    FROM billing.payments y
    WHERE any_s.hit IS NULL
      AND y.merchant_id = p.merchant_id AND y.psp_id = p.id AND y.psp_id IS NOT NULL AND y.deleted_at IS NULL
    ORDER BY y.occurred_at
    LIMIT 1
) any_y ON true
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(psp_id)::uuid IS NULL OR p.id = sqlc.narg(psp_id)::uuid)
ORDER BY p.created_at, p.id;

-- A provider read of the PSP succeeded at read_at: its failure clears. While
-- stale, the record stays complete only through what it was: the catch-up
-- that reads the gap moves it. Returns the stale episode, NULL while current.
-- name: RecordPSPReadSucceeded :one
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, read_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(read_at)::timestamptz)
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE SET
    read_at = CASE WHEN psp_sync_state.stale_since IS NULL THEN greatest(psp_sync_state.read_at, EXCLUDED.read_at) ELSE psp_sync_state.read_at END,
    failing_since = NULL, failed_at = NULL, failure = NULL, updated_at = now()
RETURNING stale_since;

-- A provider read of the PSP failed at failed_at: the failure is recorded and
-- a stale episode opens, unless one is open.
-- name: RecordPSPReadFailed :one
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, failing_since, failed_at, failure, stale_since)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(failed_at)::timestamptz, sqlc.arg(failed_at)::timestamptz, sqlc.arg(failure)::text, sqlc.arg(failed_at)::timestamptz)
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE SET
    failing_since = COALESCE(psp_sync_state.failing_since, EXCLUDED.failing_since),
    failed_at = greatest(psp_sync_state.failed_at, EXCLUDED.failed_at),
    failure = EXCLUDED.failure,
    stale_since = COALESCE(psp_sync_state.stale_since, EXCLUDED.stale_since),
    updated_at = now()
RETURNING stale_since;

-- A PSP a book queued reads of is stale from the book's as_of until they are
-- read and its catch-up ends the episode.
-- name: OpenImportedPSPEpisodes :exec
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, stale_since)
SELECT sqlc.arg(merchant_id)::uuid, p.psp_id, sqlc.arg(as_of)::timestamptz FROM unnest(sqlc.arg(psp_ids)::uuid[]) AS p (psp_id)
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE SET
    stale_since = LEAST(COALESCE(psp_sync_state.stale_since, EXCLUDED.stale_since), EXCLUDED.stale_since), updated_at = now();

-- A restored merchant's PSPs are stale from the restore until the destination
-- reads them.
-- name: OpenRestoredPSPEpisodes :exec
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, stale_since)
SELECT p.merchant_id, p.id, sqlc.arg(restored_at)::timestamptz FROM billing.psps p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.superseded_at IS NULL
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE SET
    stale_since = COALESCE(psp_sync_state.stale_since, EXCLUDED.stale_since), updated_at = now();

-- An archived PSP stops observing at archived_at: preserve an existing
-- stale_since, else open one so unarchiving catches up from when observation stopped.
-- name: MarkPSPArchivedStale :exec
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, stale_since)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(archived_at)::timestamptz)
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE SET
    stale_since = COALESCE(psp_sync_state.stale_since, EXCLUDED.stale_since), updated_at = now();

-- name: LockPSPFreshness :one
SELECT * FROM billing.psp_sync_state
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
FOR UPDATE;

-- The stale episode's notice is queued once.
-- name: MarkPSPStaleNotified :execrows
UPDATE billing.psp_sync_state SET notified_at = sqlc.arg(notified_at)::timestamptz, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND stale_since = sqlc.arg(stale_since)::timestamptz AND notified_at IS NULL;

-- A catch-up read the gap through through: the stale episode ends.
-- name: CompletePSPCatchUp :execrows
UPDATE billing.psp_sync_state
SET stale_since = NULL, notified_at = NULL, failing_since = NULL, failed_at = NULL, failure = NULL,
    read_at = greatest(read_at, sqlc.arg(through)::timestamptz),
    caught_up_at = sqlc.arg(through)::timestamptz, catch_up = sqlc.arg(catch_up)::jsonb, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND stale_since = sqlc.arg(stale_since)::timestamptz;

-- CROSS-MERCHANT: the PSPs in a stale episode due to be tried again: none
-- failed since retry_before. A page after the cursor.
-- name: ListStalePSPs :many
SELECT merchant_id, psp_id::uuid AS psp_id FROM billing.psp_sync_state
WHERE stale_since IS NOT NULL
  AND (failed_at IS NULL OR failed_at <= sqlc.arg(retry_before)::timestamptz)
  AND (merchant_id, psp_id) > (sqlc.arg(after_merchant_id)::uuid, sqlc.arg(after_psp_id)::uuid)
ORDER BY merchant_id, psp_id
LIMIT sqlc.arg(row_limit)::int;

-- What a catch-up reads: the PSP's provider-billed subscriptions the overdue
-- detector skipped while it was stale (a paid period ended before its rail's
-- deadline), its unverified ones and those in dunning, whose ends wait for
-- it, oldest period first, a page after the (period end, id) cursor.
-- name: ListCatchUpSubscriptions :many
SELECT s.id, s.current_period_ends_at
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.deleted_at IS NULL AND s.collection_policy <> 'engine' AND s.rail_subscription_id IS NOT NULL
  AND ((s.status <> 'ended' AND s.provider_read_at IS NULL AND s.current_period_ends_at IS NULL)
       OR EXISTS (SELECT 1 FROM billing.psp_reads r
                  WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id AND 'unverified' = ANY(r.reasons))
       OR s.status = 'past_due'
       OR (s.status = 'active' AND NOT s.cancel_at_period_end
           AND ((s.rail = 'nmi' AND s.current_period_ends_at < sqlc.arg(nmi_overdue_before)::timestamptz)
                OR (s.rail <> 'nmi' AND s.current_period_ends_at < sqlc.arg(overdue_before)::timestamptz))))
  AND (COALESCE(s.current_period_ends_at, '0001-01-01 00:00:00+00'::timestamptz), s.id) > (sqlc.arg(after_due_at)::timestamptz, sqlc.arg(after_id)::uuid)
ORDER BY COALESCE(s.current_period_ends_at, '0001-01-01 00:00:00+00'::timestamptz), s.id
LIMIT sqlc.arg(row_limit)::int;

-- Whether any live provider-run subscription with a provider handle on the PSP
-- still awaits its initial provider read (excluding rows already parked after
-- an inconclusive read or marked unresolved such as E_RESOURCE_NOT_FOUND).
-- name: HasUnreadLiveSubscriptions :one
SELECT EXISTS (
    SELECT 1 FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.psp_id = sqlc.arg(psp_id)::uuid
      AND s.deleted_at IS NULL
      AND s.collection_policy <> 'engine'
      AND s.rail_subscription_id IS NOT NULL
      AND s.status IN ('active', 'past_due')
      AND s.provider_read_at IS NULL
      AND NOT EXISTS (
          SELECT 1 FROM billing.psp_reads r
          WHERE r.merchant_id = s.merchant_id
            AND r.subscription_id = s.id
            AND 'unverified' = ANY(r.reasons)
            AND r.last_read_at IS NOT NULL
            AND r.last_error IS NULL
      )
      AND NOT EXISTS (
          SELECT 1 FROM billing.import_records r
          WHERE r.merchant_id = s.merchant_id
            AND r.kind = 'subscription'
            AND r.object_id = s.id
            AND r.state = 'unresolved'
      )
)::boolean;

-- Enqueue missing preparatory provider reads for live provider-run
-- subscriptions that have never been read (provider_read_at IS NULL), have no
-- existing psp_reads row, and are not marked unresolved in import_records.
-- name: EnqueueMissingLivePSPReads :execrows
INSERT INTO billing.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
SELECT s.merchant_id, s.id, s.psp_id, ARRAY[sqlc.arg(reason)::text], sqlc.arg(due_at)::timestamptz
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.deleted_at IS NULL
  AND s.collection_policy <> 'engine'
  AND s.rail_subscription_id IS NOT NULL
  AND s.status IN ('active', 'past_due')
  AND s.provider_read_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.psp_reads r
      WHERE r.merchant_id = s.merchant_id
        AND r.subscription_id = s.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.import_records r
      WHERE r.merchant_id = s.merchant_id
        AND r.kind = 'subscription'
        AND r.object_id = s.id
        AND r.state = 'unresolved'
  )
ON CONFLICT (merchant_id, subscription_id) DO NOTHING;

-- Whether any live imported subscription verified during Phase 1 streaming
-- bootstrap still awaits hot-window history settlement.
-- name: HasHotWindowUnsettledSubscriptions :one
SELECT EXISTS (
    SELECT 1 FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.psp_id = sqlc.arg(psp_id)::uuid
      AND s.deleted_at IS NULL
      AND s.collection_policy <> 'engine'
      AND s.rail_subscription_id IS NOT NULL
      AND s.status <> 'ended'
      AND s.provider_read_at IS NOT NULL
      AND s.current_period_ends_at IS NULL
      AND NOT EXISTS (
          SELECT 1 FROM billing.psp_reads r
          WHERE r.merchant_id = s.merchant_id
            AND r.subscription_id = s.id
            AND 'unverified' = ANY(r.reasons)
            AND r.attempts > 0
      )
)::boolean;

-- Live imported subscriptions whose schedule was verified live during Phase 1
-- streaming bootstrap (provider_read_at IS NOT NULL) with transaction reads
-- deferred to the hot-window history scan, plus inconclusive hot-window rows
-- (including externally-paused schedules) parked without an error or block so
-- history settles them as soon as their cycle window is covered.
-- name: ListHotWindowUnsettledSubscriptions :many
SELECT s.id,
       EXISTS (
           SELECT 1 FROM billing.psp_reads r
           WHERE r.merchant_id = s.merchant_id
             AND r.subscription_id = s.id
             AND 'unverified' = ANY(r.reasons)
             AND r.attempts > 0
       )::boolean AS already_parked
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.deleted_at IS NULL
  AND s.collection_policy <> 'engine'
  AND s.rail_subscription_id IS NOT NULL
  AND s.status <> 'ended'
  AND s.provider_read_at IS NOT NULL
  AND s.current_period_ends_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.psp_reads r
      WHERE r.merchant_id = s.merchant_id
        AND r.subscription_id = s.id
        AND (r.last_error IS NOT NULL OR r.blocked_by IS NOT NULL)
  )
  AND s.id > sqlc.arg(after_id)::uuid
ORDER BY s.id
LIMIT sqlc.arg(row_limit)::int;

-- Subset of ids still awaiting Phase 2a hot-window history settlement
-- (provider_read_at IS NOT NULL, current_period_ends_at IS NULL, not parked).
-- name: ListHotWindowUnsettledByIDs :many
SELECT s.id
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.id = ANY(sqlc.arg(ids)::uuid[])
  AND s.deleted_at IS NULL
  AND s.status <> 'ended'
  AND s.provider_read_at IS NOT NULL
  AND s.current_period_ends_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.psp_reads r
      WHERE r.merchant_id = s.merchant_id
        AND r.subscription_id = s.id
        AND 'unverified' = ANY(r.reasons)
        AND r.attempts > 0
  );

-- Active, non-canceling NMI schedule subscriptions with a stamped period end
-- whose latest non-verify attempt failed (declined, error, or refused) after
-- any approved payment while holding an unscheduled open renewal invoice, a
-- hot-window failed attempt, or an unknown current_period_starts_at without an
-- active dunning case or passed-over voided cycle.
-- name: ListHotWindowDeclinedActiveNMISubscriptions :many
WITH candidates AS (
    SELECT DISTINCT i.subscription_id AS id
    FROM billing.invoices i
    WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
      AND i.status = 'open'
      AND i.payment_status <> 'processing'
      AND i.due_at IS NOT NULL
      AND i.origin = 'subscription'
      AND i.subscription_bill_kind = 'renewal'
      AND i.collection_owner = 'nmi_schedule'
      AND i.subscription_id IS NOT NULL
      AND COALESCE(i.dunning_declines, 0) = 0
      AND COALESCE(i.dunning_transient_declines, 0) = 0
      AND i.next_collection_attempt_at IS NULL
      AND i.dunning_wait IS NULL
    UNION
    SELECT DISTINCT pa.subscription_id AS id
    FROM billing.payment_attempts pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.attempted_at >= sqlc.arg(hot_cutoff)::timestamptz
      AND pa.psp_id = sqlc.arg(psp_id)::uuid
      AND pa.outcome IN ('declined', 'error', 'refused')
      AND pa.kind <> 'verify'
      AND pa.subscription_id IS NOT NULL
    UNION
    SELECT s.id
    FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.psp_id = sqlc.arg(psp_id)::uuid
      AND s.deleted_at IS NULL
      AND s.collection_policy = 'nmi_schedule'
      AND s.status = 'active'
      AND NOT s.cancel_at_period_end
      AND s.current_period_starts_at IS NULL
      AND s.current_period_ends_at IS NOT NULL
      AND s.provider_read_at IS NOT NULL
      AND s.rail_subscription_id IS NOT NULL
      AND s.price_id IS NOT NULL
)
SELECT s.id,
       la.attempted_at,
       la.renewal_due_at,
       la.transaction_id,
       la.response_code,
       la.response_text,
       la.issuer_code,
       la.issuer_text,
       la.avs_result,
       la.cvv_result,
       la.advice_code,
       la.network_advice_code,
       la.amount,
       la.currency,
       (lp.occurred_at IS NOT NULL)::boolean AS has_approved_payment,
       COALESCE(lp.occurred_at, 'epoch'::timestamptz)::timestamptz AS latest_approved_at,
       COALESCE(oi.id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS open_invoice_id,
       oi.period_starts_at AS open_invoice_period_starts_at,
       oi.period_ends_at AS open_invoice_period_ends_at
FROM candidates c
JOIN billing.subscriptions s
  ON s.merchant_id = sqlc.arg(merchant_id)::uuid
 AND s.id = c.id
LEFT JOIN billing.provider_schedules ps
  ON ps.merchant_id = s.merchant_id
 AND ps.psp_id = s.psp_id
 AND ps.rail_subscription_key = s.rail_subscription_key
JOIN LATERAL (
    SELECT pa.outcome, pa.attempted_at, pa.invoice_id, pa.renewal_due_at,
           pa.transaction_id, pa.response_code, pa.response_text,
           pa.issuer_code, pa.issuer_text, pa.avs_result, pa.cvv_result,
           pa.advice_code, pa.network_advice_code,
           pa.amount, pa.currency
    FROM billing.payment_attempts pa
    WHERE pa.merchant_id = s.merchant_id
      AND pa.subscription_id = s.id
      AND pa.kind <> 'verify'
    ORDER BY pa.attempted_at DESC, pa.id DESC
    LIMIT 1
) la ON true
LEFT JOIN LATERAL (
    SELECT p.occurred_at
    FROM billing.payments p
    WHERE p.merchant_id = s.merchant_id
      AND p.subscription_id = s.id
      AND p.reversal_kind IS NULL
      AND p.amount > 0
      AND p.deleted_at IS NULL
    ORDER BY p.occurred_at DESC, p.id DESC
    LIMIT 1
) lp ON true
LEFT JOIN LATERAL (
    SELECT inv.id, inv.period_starts_at, inv.period_ends_at
    FROM billing.invoices inv
    WHERE inv.merchant_id = s.merchant_id
      AND inv.subscription_id = s.id
      AND inv.origin = 'subscription'
      AND inv.subscription_bill_kind = 'renewal'
      AND inv.collection_owner = 'nmi_schedule'
      AND inv.status = 'open'
      AND inv.payment_status <> 'processing'
      AND COALESCE(inv.dunning_declines, 0) = 0
      AND COALESCE(inv.dunning_transient_declines, 0) = 0
      AND inv.next_collection_attempt_at IS NULL
      AND inv.dunning_wait IS NULL
    ORDER BY inv.period_starts_at DESC NULLS LAST, inv.created_at DESC, inv.id DESC
    LIMIT 1
) oi ON true
WHERE s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.deleted_at IS NULL
  AND s.collection_policy = 'nmi_schedule'
  AND s.rail_subscription_id IS NOT NULL
  AND s.status = 'active'
  AND NOT s.cancel_at_period_end
  AND s.provider_read_at IS NOT NULL
  AND s.current_period_ends_at IS NOT NULL
  AND s.price_id IS NOT NULL
  AND COALESCE(ps.status, '') <> 'paused'
  AND la.outcome IN ('declined', 'error', 'refused')
  AND (lp.occurred_at IS NULL OR la.attempted_at > lp.occurred_at)
  AND (s.current_period_starts_at IS NULL OR la.attempted_at >= s.current_period_starts_at)
  AND NOT EXISTS (
      SELECT 1
      FROM billing.invoices inv
      WHERE inv.merchant_id = s.merchant_id
        AND inv.subscription_id = s.id
        AND inv.origin = 'subscription'
        AND inv.subscription_bill_kind = 'renewal'
        AND inv.status = 'open'
        AND (
            COALESCE(inv.dunning_declines, 0) > 0
            OR COALESCE(inv.dunning_transient_declines, 0) > 0
            OR inv.next_collection_attempt_at IS NOT NULL
            OR inv.dunning_wait IS NOT NULL
            OR inv.payment_status = 'processing'
        )
  )
  AND NOT EXISTS (
      SELECT 1
      FROM billing.invoices inv
      WHERE inv.merchant_id = s.merchant_id
        AND inv.subscription_id = s.id
        AND inv.origin = 'subscription'
        AND inv.subscription_bill_kind = 'renewal'
        AND inv.status = 'void'
        AND inv.period_starts_at < s.current_period_ends_at
        AND (
            inv.id = la.invoice_id
            OR (la.renewal_due_at IS NOT NULL AND inv.period_starts_at = la.renewal_due_at)
        )
  )
  AND s.id > sqlc.arg(after_id)::uuid
ORDER BY s.id
LIMIT sqlc.arg(row_limit)::int;

-- What the gap from..through hid, as the catch-up's reads recorded it: the
-- PSP's renewals paid and failed in it, its subscriptions canceled in it, and
-- those still awaiting provider verification.
-- name: PSPCatchUpSummary :one
SELECT
    (SELECT count(*) FROM billing.payments p
      WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.psp_id = sqlc.arg(psp_id)::uuid AND p.subscription_id IS NOT NULL
        AND p.deleted_at IS NULL AND p.reversal_kind IS NULL
        AND p.occurred_at > sqlc.arg(from_at)::timestamptz AND p.occurred_at <= sqlc.arg(through)::timestamptz)::bigint AS renewed,
    (SELECT count(*) FROM billing.payment_attempts a
      WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.psp_id = sqlc.arg(psp_id)::uuid AND a.subscription_id IS NOT NULL
        AND a.outcome = 'declined'
        AND a.attempted_at > sqlc.arg(from_at)::timestamptz AND a.attempted_at <= sqlc.arg(through)::timestamptz)::bigint AS failed,
    (SELECT count(*) FROM billing.subscriptions s
      WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid AND s.deleted_at IS NULL
        AND (s.status = 'ended' OR s.cancel_at_period_end) AND s.canceled_at > sqlc.arg(from_at)::timestamptz AND s.canceled_at <= sqlc.arg(through)::timestamptz)::bigint AS canceled,
    (SELECT count(*) FROM billing.subscriptions s
      WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid AND s.deleted_at IS NULL
        AND s.collection_policy <> 'engine' AND s.status <> 'ended'
        AND (s.provider_read_at IS NULL
             OR EXISTS (SELECT 1 FROM billing.psp_reads r
                        WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id AND 'unverified' = ANY(r.reasons))))::bigint AS unconfirmed;

-- What awaits each PSP at now, per currency: its subscriptions awaiting an
-- initial or verification read (never answered or failed), and, while it is
-- stale, its active ones whose renewal came due, at their level (neither has a
-- cancel open).
-- name: ListPSPAwaiting :many
WITH awaiting AS MATERIALIZED (
    SELECT s.id, s.psp_id
    FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.deleted_at IS NULL AND s.collection_policy <> 'engine'
      AND (
          (s.status <> 'ended' AND (
              s.provider_read_at IS NULL
              OR EXISTS (
                  SELECT 1 FROM billing.psp_reads r
                  WHERE r.merchant_id = s.merchant_id
                    AND r.subscription_id = s.id
                    AND 'unverified' = ANY(r.reasons)
                    AND (r.last_read_at IS NULL OR r.last_error IS NOT NULL)
              )
          ))
          OR (s.status = 'active' AND s.provider_read_at IS NOT NULL AND NOT s.cancel_at_period_end AND s.current_period_ends_at <= sqlc.arg(now)::timestamptz
              AND NOT EXISTS (
                  SELECT 1 FROM billing.psp_reads r
                  WHERE r.merchant_id = s.merchant_id
                    AND r.subscription_id = s.id
                    AND 'unverified' = ANY(r.reasons)
                    AND r.last_read_at IS NOT NULL AND r.last_error IS NULL
              )
              AND EXISTS (SELECT 1 FROM billing.psp_sync_state f WHERE f.merchant_id = s.merchant_id AND f.psp_id = s.psp_id AND f.stale_since IS NOT NULL))
      )
), levels AS (
    SELECT DISTINCT ON (l.subscription_id, l.subscription_item_id)
           a.psp_id, l.subscription_id, l.subscription_item_id, l.currency, l.mrr_after AS mrr
    FROM awaiting a
    JOIN billing.mrr_movement_lines l
      ON l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.subscription_id = a.id
     AND l.occurred_at <= sqlc.arg(now)::timestamptz AND l.stated_at <= sqlc.arg(now)::timestamptz
    ORDER BY l.subscription_id, l.subscription_item_id, l.occurred_at DESC, l.seq DESC, l.id DESC
), sub_mrr AS (
    SELECT lv.psp_id,
           (array_agg(lv.currency ORDER BY (lv.mrr > 0) DESC, lv.subscription_item_id))[1] AS currency,
           sum(lv.mrr)::bigint AS mrr
    FROM levels lv
    GROUP BY lv.psp_id, lv.subscription_id
    HAVING sum(lv.mrr) > 0
)
SELECT sm.psp_id, sm.currency::text AS currency, count(*)::bigint AS subscriptions, COALESCE(sum(sm.mrr), 0)::bigint AS mrr
FROM sub_mrr sm
GROUP BY sm.psp_id, sm.currency
ORDER BY sm.psp_id, sm.currency;

-- What OpenRails knows of a PSP's record: complete through now with no stale
-- episode, else through its latest evidence, when it has any.
-- name: GetPSPKnownThrough :one
SELECT (f.stale_since IS NULL)::boolean AS current,
       (GREATEST(f.read_at, f.last_webhook_at, f.last_pull_at) IS NOT NULL)::boolean AS has_evidence,
       COALESCE(GREATEST(f.read_at, f.last_webhook_at, f.last_pull_at), 'epoch'::timestamptz)::timestamptz AS evidence_at
FROM billing.psps p
LEFT JOIN billing.psp_sync_state f ON f.merchant_id = p.merchant_id AND f.psp_id = p.id
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(psp_id)::uuid;

-- Each PSP's webhooks, active subscriptions, and subscriptions waiting for a
-- read of it: the Connections page. Errors are the refused and out-of-step
-- webhooks of the hours from errors_since (counted signals, added every few
-- seconds).
-- name: ListPSPConnections :many
WITH active_subs AS MATERIALIZED (
    SELECT s.psp_id, COUNT(*)::bigint AS active_subscriptions
    FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.deleted_at IS NULL
      AND s.status = 'active'
    GROUP BY s.psp_id
)
SELECT p.id AS psp_id, w.last_webhook_at,
       COALESCE((SELECT sum(c.count) FROM billing.signal_counts c
                 WHERE c.merchant_id = p.merchant_id AND c.signal IN ('webhook.rejected', 'webhook.drift') AND c.subject = 'psp_' || p.id::text
                   AND c.hour_at >= sqlc.arg(errors_since)::timestamptz), 0)::bigint AS webhook_errors,
       (SELECT count(*) FROM billing.psp_reads r
        JOIN billing.subscriptions s
          ON s.merchant_id = r.merchant_id
         AND s.id = r.subscription_id
        WHERE r.merchant_id = p.merchant_id
          AND r.psp_id = p.id
          AND s.deleted_at IS NULL
          AND (s.status IN ('active', 'past_due') OR 'requested' = ANY(r.reasons)))::bigint AS queued_reads,
       COALESCE(a.active_subscriptions, 0)::bigint AS active_subscriptions
FROM billing.psps p
LEFT JOIN billing.psp_sync_state w ON w.merchant_id = p.merchant_id AND w.psp_id = p.id
LEFT JOIN active_subs a ON a.psp_id = p.id
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY p.created_at, p.id;
