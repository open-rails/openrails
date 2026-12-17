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
        SELECT 1 FROM billing.eventlog_events el
        WHERE el.merchant_id = m.id AND el.recorded_at < sqlc.arg(event_log_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.webhook_events we
        WHERE we.merchant_id = m.id AND we.completed_at < sqlc.arg(webhook_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.payment_collections pc
        WHERE pc.merchant_id = m.id
          AND pc.status = 'expired' AND pc.collection_type IN ('stripe_checkout', 'solana_pay')
          AND pc.payment_id IS NULL AND pc.transaction_id IS NULL
          AND pc.expires_at < sqlc.arg(abandoned_collection_cutoff)::timestamptz
          AND NOT COALESCE(pc.rail_state ? 'watch_ends_at', false)
    )
    OR EXISTS (
        SELECT 1 FROM billing.checkout_sessions c
        WHERE c.merchant_id = m.id
          AND c.status = 'expired' AND c.payment_id IS NULL AND c.collection_id IS NULL AND c.collection_action_id IS NULL
          AND c.expired_at < sqlc.arg(abandoned_checkout_cutoff)::timestamptz
          AND NOT EXISTS (
              SELECT 1 FROM billing.payment_collections pc
              WHERE pc.merchant_id = c.merchant_id AND pc.checkout_session_id = c.id
          )
          AND NOT EXISTS (
              SELECT 1 FROM billing.actions a
              WHERE a.merchant_id = c.merchant_id AND a.checkout_session_id = c.id
          )
          AND NOT EXISTS (
              SELECT 1 FROM billing.discount_redemptions dr
              WHERE dr.merchant_id = c.merchant_id AND dr.checkout_session_id = c.id
          )
          AND NOT EXISTS (
              SELECT 1 FROM billing.payment_attempts pa
              WHERE pa.merchant_id = c.merchant_id AND pa.checkout_session_id = c.id
          )
    )
    OR EXISTS (
        SELECT 1 FROM billing.signal_counts sg
        WHERE sg.merchant_id = m.id AND sg.hour_at < sqlc.arg(signal_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.incidents i
        WHERE i.merchant_id = m.id AND i.state = 'resolved'
          AND GREATEST(i.resolved_at, i.last_seen_at) < sqlc.arg(incident_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.actions a
        WHERE a.merchant_id = m.id
          AND a.status IN ('succeeded', 'failed_terminal', 'superseded', 'discarded', 'expired')
          AND a.intent_type IN ('account_updater', 'nmi_card_vault', 'nmi_payment_source_update', 'nmi_schedule_pause', 'nmi_vault_discard', 'price_migration_release', 'provider_cancel', 'stripe_resume_subscription')
          AND a.updated_at < sqlc.arg(provider_write_cutoff)::timestamptz
          AND (a.intent_type <> 'provider_cancel' OR NOT EXISTS (
              SELECT 1 FROM billing.incident_items i
              WHERE i.merchant_id = a.merchant_id AND i.cleared_at IS NULL
                AND i.intent_ids IS NOT NULL AND i.intent_ids @> ARRAY[a.id]
          ))
    )
    OR EXISTS (
        SELECT 1 FROM billing.incident_items ii
        WHERE ii.merchant_id = m.id AND (ii.body ? 'event' OR ii.body ? 'transaction')
          AND ii.last_seen_at < sqlc.arg(kept_cutoff)::timestamptz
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
        SELECT 1 FROM billing.usage_rating_failures urf
        WHERE urf.merchant_id = m.id
          AND urf.resolved_at IS NOT NULL
          AND urf.resolved_at < sqlc.arg(usage_rating_failure_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.usage_backfill_jobs ubj
        WHERE ubj.merchant_id = m.id
          AND ubj.status IN ('completed', 'discarded', 'failed')
          AND COALESCE(ubj.completed_at, ubj.discarded_at, ubj.created_at) < sqlc.arg(usage_backfill_job_cutoff)::timestamptz
          AND NOT EXISTS (
              SELECT 1 FROM billing.usage_backfill_diffs ubd
              WHERE ubd.merchant_id = ubj.merchant_id AND ubd.backfill_id = ubj.id
          )
    )
    OR EXISTS (
        SELECT 1 FROM billing.customer_discounts cd
        WHERE cd.merchant_id = m.id
          AND cd.status = 'active'
          AND cd.checkout_session_id IS NULL
          AND cd.expires_at IS NOT NULL
          AND cd.expires_at < sqlc.arg(now)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.customer_discounts cd
        WHERE cd.merchant_id = m.id
          AND cd.status IN ('expired', 'revoked')
          AND cd.updated_at < sqlc.arg(customer_discount_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.import_records ir
        WHERE ir.merchant_id = m.id
          AND ir.kind IN ('customer', 'transaction', 'payment_method', 'grant', 'purchase')
          AND ir.state IN ('landed', 'ended')
          AND (ir.facts IS NOT NULL OR ir.data IS NOT NULL)
          AND ir.updated_at < sqlc.arg(import_record_payload_cutoff)::timestamptz
    )
    OR EXISTS (
        SELECT 1 FROM billing.provider_schedules ps
        WHERE ps.merchant_id = m.id
          AND ps.status IN ('canceled', 'absent')
          AND ps.observed_at < sqlc.arg(provider_schedule_tombstone_cutoff)::timestamptz
          AND NOT EXISTS (
              SELECT 1 FROM billing.subscriptions s
              WHERE s.merchant_id = ps.merchant_id
                AND s.psp_id = ps.psp_id
                AND s.rail_subscription_key = ps.rail_subscription_key
                AND s.deleted_at IS NULL
                AND (s.status IN ('active', 'past_due')
                     OR COALESCE(s.ended_at, s.updated_at) >= sqlc.arg(provider_schedule_tombstone_cutoff)::timestamptz)
          )
    )
  )
ORDER BY m.id
LIMIT sqlc.arg(merchant_limit)::int;

-- Row retention. Each statement deletes one bounded batch, oldest first, of
-- one merchant's rows past their period; the cleanup worker loops.

-- An incident still being seen is kept however long ago it was resolved: a
-- dismissed one that persists must not come back as new.
-- name: DeleteResolvedIncidentsBefore :execrows
DELETE FROM billing.incidents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id IN (
    SELECT i.id FROM billing.incidents i
    WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
      AND i.state = 'resolved'
      AND GREATEST(i.resolved_at, i.last_seen_at) < sqlc.arg(cutoff)::timestamptz
    ORDER BY GREATEST(i.resolved_at, i.last_seen_at)
    LIMIT sqlc.arg(row_limit)::int
);

-- name: DeleteResolvedDeploymentIncidentsBefore :execrows
-- DeleteResolvedIncidentsBefore for the deployment's incidents.
DELETE FROM billing.incidents
WHERE merchant_id IS NULL
  AND id IN (
    SELECT i.id FROM billing.incidents i
    WHERE i.merchant_id IS NULL AND i.state = 'resolved'
      AND GREATEST(i.resolved_at, i.last_seen_at) < sqlc.arg(cutoff)::timestamptz
    ORDER BY GREATEST(i.resolved_at, i.last_seen_at)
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
    SELECT pc.id FROM billing.payment_collections pc
    WHERE pc.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pc.status = 'expired' AND pc.collection_type IN ('stripe_checkout', 'solana_pay')
      AND pc.payment_id IS NULL AND pc.transaction_id IS NULL
      AND pc.expires_at < sqlc.arg(cutoff)::timestamptz
      AND NOT COALESCE(pc.rail_state ? 'watch_ends_at', false)
    ORDER BY pc.expires_at
    LIMIT sqlc.arg(row_limit)::int
);

-- Finished operational actions that did not move or refuse money, enroll a
-- membership, confirm a recurring mandate, erase a saved card, register a
-- checkout origin, or act as a durable migration/suppression guard.
-- name: DeleteFinishedOutboxIntentsBefore :execrows
DELETE FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id IN (
    SELECT a.id FROM billing.actions a
    WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid
      AND a.status IN ('succeeded', 'failed_terminal', 'superseded', 'discarded', 'expired')
      AND a.intent_type IN ('account_updater', 'nmi_card_vault', 'nmi_payment_source_update', 'nmi_schedule_pause', 'nmi_vault_discard', 'price_migration_release', 'provider_cancel', 'stripe_resume_subscription')
      AND a.updated_at < sqlc.arg(cutoff)::timestamptz
      AND (a.intent_type <> 'provider_cancel' OR NOT EXISTS (
          SELECT 1 FROM billing.incident_items i
          WHERE i.merchant_id = a.merchant_id AND i.cleared_at IS NULL
            AND i.intent_ids IS NOT NULL AND i.intent_ids @> ARRAY[a.id]
      ))
    ORDER BY a.updated_at
    LIMIT sqlc.arg(row_limit)::int
);

-- An allowance log row past its period.
-- name: DeleteAllowanceLogBefore :execrows
DELETE FROM billing.allowance_log l
WHERE (l.merchant_id, l.id, l.allowance_key, l.type) IN (
    SELECT e.merchant_id, e.id, e.allowance_key, e.type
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
WHERE (t.merchant_id, t.customer_id, t.currency, t.period_starts_at, t.meter_key, t.cell, t.price_id, t.activation_id) IN (
    SELECT e.merchant_id, e.customer_id, e.currency, e.period_starts_at, e.meter_key, e.cell, e.price_id, e.activation_id
    FROM billing.usage_totals e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid AND e.period_starts_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY e.period_starts_at
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
);

-- Resolved or expired raw-usage rating failures past retention.
-- name: DeleteResolvedUsageRatingFailuresBefore :execrows
DELETE FROM billing.usage_rating_failures f
WHERE (f.merchant_id, f.event_id) IN (
    SELECT e.merchant_id, e.event_id
    FROM billing.usage_rating_failures e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
      AND e.resolved_at IS NOT NULL
      AND e.resolved_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY e.resolved_at
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
);

-- Completed, discarded, or failed usage backfill jobs past retention that have
-- no permanent closed-period diff audit records.
-- name: DeleteTerminalUsageBackfillJobsBefore :execrows
DELETE FROM billing.usage_backfill_jobs j
WHERE (j.merchant_id, j.id) IN (
    SELECT e.merchant_id, e.id
    FROM billing.usage_backfill_jobs e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
      AND e.status IN ('completed', 'discarded', 'failed')
      AND COALESCE(e.completed_at, e.discarded_at, e.created_at) < sqlc.arg(cutoff)::timestamptz
      AND NOT EXISTS (
          SELECT 1 FROM billing.usage_backfill_diffs d
          WHERE d.merchant_id = e.merchant_id AND d.backfill_id = e.id
      )
    ORDER BY COALESCE(e.completed_at, e.discarded_at, e.created_at)
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
);

-- Past-due unreserved active customer discount attachments transition to expired.
-- name: ExpireCustomerDiscountsBefore :execrows
UPDATE billing.customer_discounts cd
SET status = 'expired',
    updated_at = sqlc.arg(now)::timestamptz
WHERE (cd.merchant_id, cd.id) IN (
    SELECT e.merchant_id, e.id
    FROM billing.customer_discounts e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
      AND e.status = 'active'
      AND e.checkout_session_id IS NULL
      AND e.expires_at IS NOT NULL
      AND e.expires_at < sqlc.arg(now)::timestamptz
    ORDER BY e.expires_at
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
);

-- Expired and revoked customer discount attachments past retention. Active and
-- redeemed attachments are kept.
-- name: DeleteTerminalCustomerDiscountsBefore :execrows
DELETE FROM billing.customer_discounts cd
WHERE (cd.merchant_id, cd.id) IN (
    SELECT e.merchant_id, e.id
    FROM billing.customer_discounts e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
      AND e.status IN ('expired', 'revoked')
      AND e.updated_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY e.updated_at
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
);

-- Raw facts and data payloads on settled non-subscription import records past
-- retention are scrubbed while retaining provenance columns (import_id,
-- source_id, object_id, customer_id, state).
-- name: ScrubSettledImportRecordPayloadsBefore :execrows
UPDATE billing.import_records ir
SET facts = NULL,
    data = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE (ir.merchant_id, ir.id) IN (
    SELECT e.merchant_id, e.id
    FROM billing.import_records e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
      AND e.kind IN ('customer', 'transaction', 'payment_method', 'grant', 'purchase')
      AND e.state IN ('landed', 'ended')
      AND (e.facts IS NOT NULL OR e.data IS NOT NULL)
      AND e.updated_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY e.updated_at
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
);

-- Canceled or absent provider_schedules tombstones past retention whose local
-- subscription is ended (past retention) or absent.
-- name: DeleteOldProviderScheduleTombstonesBefore :execrows
DELETE FROM billing.provider_schedules ps
WHERE (ps.merchant_id, ps.psp_id, ps.rail_subscription_key) IN (
    SELECT e.merchant_id, e.psp_id, e.rail_subscription_key
    FROM billing.provider_schedules e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
      AND e.status IN ('canceled', 'absent')
      AND e.observed_at < sqlc.arg(cutoff)::timestamptz
      AND NOT EXISTS (
          SELECT 1 FROM billing.subscriptions s
          WHERE s.merchant_id = e.merchant_id
            AND s.psp_id = e.psp_id
            AND s.rail_subscription_key = e.rail_subscription_key
            AND s.deleted_at IS NULL
            AND (s.status IN ('active', 'past_due')
                 OR COALESCE(s.ended_at, s.updated_at) >= sqlc.arg(cutoff)::timestamptz)
      )
    ORDER BY e.observed_at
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
