-- Retention sweep: due-work discovery.

-- CROSS-MERCHANT: merchants holding at least one row past a retention cutoff.
-- Ids only; every delete runs per merchant in bounded batches. Capped: a job
-- is bounded work and the next continues after the last merchant handled.
-- Each EXISTS probes one existing (merchant_id, <ts>) index per merchant.
-- name: ListRetentionWorkMerchants :many
SELECT m.id AS merchant_id
FROM billing.merchants m
WHERE (sqlc.narg(after)::uuid IS NULL OR m.id > sqlc.narg(after)::uuid)
  AND (
    EXISTS (
        SELECT 1 FROM billing.webhook_events we
        WHERE we.merchant_id = m.id AND we.completed_at < sqlc.arg(webhook_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.payment_attempts pa
        WHERE pa.merchant_id = m.id AND pa.attempted_at < sqlc.arg(attempt_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.subscription_changes sc
        WHERE sc.merchant_id = m.id AND sc.occurred_at < sqlc.arg(subscription_change_cutoff)::timestamptz
          AND sc.kind NOT IN ('terms', 'pending_change')
    )
    OR EXISTS (
        SELECT 1 FROM billing.payment_collections ca
        WHERE ca.merchant_id = m.id
          AND ca.status = 'expired' AND ca.collection_type IN ('stripe_checkout', 'solana_pay')
          AND ca.payment_id IS NULL AND ca.transaction_id IS NULL
          AND ca.expires_at < sqlc.arg(abandoned_collection_cutoff)::timestamptz
          AND NOT COALESCE(ca.rail_state ? 'watch_ends_at', false)
    )
    OR EXISTS (
        SELECT 1 FROM billing.checkout_sessions c
        WHERE c.merchant_id = m.id
          AND c.status = 'expired' AND c.payment_id IS NULL AND c.collection_id IS NULL
          AND c.expired_at < sqlc.arg(abandoned_checkout_cutoff)::timestamptz
          AND NOT EXISTS (
              SELECT 1 FROM billing.payment_collections ca
              WHERE ca.merchant_id = c.merchant_id AND ca.checkout_session_id = c.id
          )
          AND NOT EXISTS (
              SELECT 1 FROM billing.discount_redemptions dr
              WHERE dr.merchant_id = c.merchant_id AND dr.checkout_session_id = c.id
          )
    )
    OR EXISTS (
        SELECT 1 FROM billing.signal_counts sg
        WHERE sg.merchant_id = m.id AND sg.hour_at < sqlc.arg(signal_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.incidents rf
        WHERE rf.merchant_id = m.id AND rf.state = 'resolved'
          AND GREATEST(rf.resolved_at, rf.last_seen_at) < sqlc.arg(incident_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.actions pi
        WHERE pi.merchant_id = m.id
          AND pi.status IN ('succeeded', 'failed_terminal', 'superseded', 'discarded', 'expired')
          AND pi.intent_type IN ('provider_cancel', 'stripe_resume_subscription', 'nmi_payment_source_update', 'nmi_schedule_pause', 'nmi_card_vault', 'account_updater')
          AND pi.updated_at < sqlc.arg(provider_write_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.incident_items kr
        WHERE kr.merchant_id = m.id AND (kr.body ? 'event' OR kr.body ? 'transaction')
          AND kr.last_seen_at < sqlc.arg(kept_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.allowance_log al
        WHERE al.merchant_id = m.id AND al.created_at < sqlc.arg(allowance_log_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.usage_streams us
        WHERE us.merchant_id = m.id AND us.last_sync_at < sqlc.arg(replay_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.usage_totals ut
        WHERE ut.merchant_id = m.id
          AND ut.period_starts_at < sqlc.arg(usage_totals_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.webhook_deliveries wd
        WHERE wd.merchant_id = m.id
          AND wd.created_at < sqlc.arg(webhook_delivery_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.webhook_endpoints wep
        WHERE wep.merchant_id = m.id
          AND wep.deleted_at IS NOT NULL
          AND wep.deleted_at < sqlc.arg(webhook_delivery_cutoff)::timestamptz
    )
  )
ORDER BY m.id
LIMIT sqlc.arg(merchant_limit)::int;

-- Row retention. Each statement deletes one bounded batch, oldest first, of
-- one merchant's rows past their period; the cleanup worker loops.

-- Tables that refuse ad-hoc deletes take them only from a transaction that
-- named the table here, and only for rows past the period their trigger
-- declares (billing.guard_retention_delete). Their sweeps count the period on
-- the database clock, the one the trigger reads.
-- name: DeclareRetentionSweep :exec
SELECT set_config('openrails.retention_table', sqlc.arg(table_name)::text, true);

-- name: DeleteSubscriptionChangesPastRetention :execrows
DELETE FROM billing.subscription_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id IN (
    SELECT sc.id FROM billing.subscription_changes sc
    WHERE sc.merchant_id = sqlc.arg(merchant_id)::uuid
      AND sc.occurred_at < ((now() AT TIME ZONE 'UTC') - make_interval(days => sqlc.arg(retention_days)::int)) AT TIME ZONE 'UTC' AND sc.kind NOT IN ('terms', 'pending_change')
    ORDER BY sc.occurred_at
    LIMIT sqlc.arg(row_limit)::int
);

-- An incident still being seen is kept however long ago it was resolved: a
-- dismissed one that persists must not come back as new.
-- name: DeleteResolvedIncidentsBefore :execrows
DELETE FROM billing.incidents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id IN (
    SELECT rf.id FROM billing.incidents rf
    WHERE rf.merchant_id = sqlc.arg(merchant_id)::uuid
      AND rf.state = 'resolved'
      AND GREATEST(rf.resolved_at, rf.last_seen_at) < sqlc.arg(cutoff)::timestamptz
    ORDER BY GREATEST(rf.resolved_at, rf.last_seen_at)
    LIMIT sqlc.arg(row_limit)::int
);

-- name: DeleteResolvedDeploymentIncidentsBefore :execrows
-- DeleteResolvedIncidentsBefore for the deployment's incidents.
DELETE FROM billing.incidents
WHERE merchant_id IS NULL
  AND id IN (
    SELECT rf.id FROM billing.incidents rf
    WHERE rf.merchant_id IS NULL AND rf.state = 'resolved'
      AND GREATEST(rf.resolved_at, rf.last_seen_at) < sqlc.arg(cutoff)::timestamptz
    ORDER BY GREATEST(rf.resolved_at, rf.last_seen_at)
    LIMIT sqlc.arg(row_limit)::int
);

-- A Stripe Checkout page or Solana Pay collection that expired with nothing
-- paid: no payment or provider transaction, and no longer watched. Money a
-- transfer brought it uncredited is its incident item's. Its invoice or
-- checkout session stays and forgets it. A
-- CCBill FlexForm link never expires: a sale on it can come any time, so its
-- collection is kept for it.
-- name: DeleteAbandonedCollectionsBefore :execrows
DELETE FROM billing.payment_collections
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id IN (
    SELECT ca.id FROM billing.payment_collections ca
    WHERE ca.merchant_id = sqlc.arg(merchant_id)::uuid
      AND ca.status = 'expired' AND ca.collection_type IN ('stripe_checkout', 'solana_pay')
      AND ca.payment_id IS NULL AND ca.transaction_id IS NULL
      AND ca.expires_at < sqlc.arg(cutoff)::timestamptz
      AND NOT COALESCE(ca.rail_state ? 'watch_ends_at', false)
    ORDER BY ca.expires_at
    LIMIT sqlc.arg(row_limit)::int
);

-- Finished actions that only carried an instruction to a provider. An action
-- that moved or refused money, enrolled a membership or erased a card is the
-- record of that: it is not one of these types and is never deleted here.
-- name: DeleteFinishedOutboxIntentsBefore :execrows
DELETE FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id IN (
    SELECT pi.id FROM billing.actions pi
    WHERE pi.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pi.status IN ('succeeded', 'failed_terminal', 'superseded', 'discarded', 'expired')
      AND pi.intent_type IN ('provider_cancel', 'stripe_resume_subscription', 'nmi_payment_source_update', 'nmi_schedule_pause', 'nmi_card_vault', 'account_updater')
      AND pi.updated_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY pi.updated_at
    LIMIT sqlc.arg(row_limit)::int
);

-- An allowance log row past its period.
-- name: DeleteAllowanceLogBefore :execrows
DELETE FROM billing.allowance_log l
WHERE (l.merchant_id, l.id, l.meter_key, l.type) IN (
    SELECT e.merchant_id, e.id, e.meter_key, e.type
    FROM billing.allowance_log e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid AND e.created_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY e.created_at
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
);

-- A usage stream goes with its holds.
-- name: DeleteUsageStreamsBefore :execrows
DELETE FROM billing.usage_streams s
WHERE (s.merchant_id, s.id) IN (
    SELECT e.merchant_id, e.id
    FROM billing.usage_streams e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid AND e.last_sync_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY e.last_sync_at
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
);

-- A period's posted positions two days after it is last read
-- (retention.UsageTotals after its start).
-- name: DeleteClosedUsageTotals :execrows
DELETE FROM billing.usage_totals t
WHERE (t.merchant_id, t.customer_id, t.currency, t.period_starts_at, t.meter_key, t.cell, t.price_id) IN (
    SELECT e.merchant_id, e.customer_id, e.currency, e.period_starts_at, e.meter_key, e.cell, e.price_id
    FROM billing.usage_totals e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid AND e.period_starts_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY e.period_starts_at
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
);

-- name: ListExpiredKeptFacts :many
-- The merchant's orphan items holding a kept body last seen before the
-- cutoff, oldest first, a batch.
SELECT * FROM billing.incident_items
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND (body ? 'event' OR body ? 'transaction')
  AND last_seen_at < sqlc.arg(cutoff)::timestamptz
ORDER BY last_seen_at
LIMIT sqlc.arg(row_limit)::int;

-- Outbound webhook delivery records past their 90-day retention.
-- name: DeleteWebhookDeliveriesBefore :execrows
DELETE FROM billing.webhook_deliveries wd
WHERE (wd.merchant_id, wd.id) IN (
    SELECT e.merchant_id, e.id
    FROM billing.webhook_deliveries e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
      AND e.created_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY e.created_at
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
);

-- Soft-deleted outbound webhook endpoints past their 90-day retention
-- (ON DELETE CASCADE removes any remaining deliveries of those endpoints).
-- name: DeleteSoftDeletedWebhookEndpointsBefore :execrows
DELETE FROM billing.webhook_endpoints wep
WHERE (wep.merchant_id, wep.id) IN (
    SELECT e.merchant_id, e.id
    FROM billing.webhook_endpoints e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
      AND e.deleted_at IS NOT NULL
      AND e.deleted_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY e.deleted_at
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
);
