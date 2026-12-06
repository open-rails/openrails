-- Track period-end cancellations explicitly with cancel_at_period_end so a
-- subscription scheduled to cancel at the end of its paid period stays active
-- until current_period_ends_at instead of transitioning immediately to
-- canceled.

ALTER TABLE billing.subscriptions
    ADD COLUMN cancel_at_period_end boolean NOT NULL DEFAULT false;

ALTER TABLE billing.subscriptions DROP CONSTRAINT subscriptions_canceled_has_type_check;
ALTER TABLE billing.subscriptions DROP CONSTRAINT subscriptions_stop_pending_canceled_check;
ALTER TABLE billing.subscriptions DROP CONSTRAINT subscriptions_provider_ended_canceled_check;

-- Backfill live period-end-canceled subscriptions into status = 'active' with
-- cancel_at_period_end = true and ended_at = NULL. Already-ended canceled rows
-- and immediate revocations / chargebacks / upgrades remain status = 'canceled'
-- with cancel_at_period_end = false.
WITH candidates AS (
    SELECT s.merchant_id, s.id,
           row_number() OVER (
               PARTITION BY s.merchant_id, s.customer_id, COALESCE(s.tier_group, s.product_id::text)
               ORDER BY s.current_period_ends_at DESC, s.id DESC
           ) AS slot_rank,
           s.collection_policy
    FROM billing.subscriptions s
    WHERE s.status = 'canceled'
      AND s.deleted_at IS NULL
      AND s.provider_ended_at IS NULL
      AND s.ended_at IS NOT NULL
      AND s.ended_at > now()
      AND s.current_period_ends_at IS NOT NULL
      AND s.current_period_ends_at > now()
      AND s.ended_at >= s.current_period_ends_at
      AND s.cancel_type NOT IN ('chargeback', 'upgrade', 'abandoned')
      AND (s.collection_policy <> 'engine' OR NOT EXISTS (
          SELECT 1 FROM billing.subscriptions o
          WHERE o.merchant_id = s.merchant_id
            AND o.customer_id = s.customer_id
            AND o.id <> s.id
            AND o.collection_policy = 'engine'
            AND o.deleted_at IS NULL
            AND (o.status IN ('active', 'pending', 'past_due', 'awaiting_method', 'unverified')
                 OR o.deletion_scheduled_at IS NOT NULL)
            AND (o.product_id = s.product_id
                 OR (s.tier_group IS NOT NULL AND o.tier_group = s.tier_group))
      ))
)
UPDATE billing.subscriptions s
SET status = 'active',
    cancel_at_period_end = true,
    canceled_at = COALESCE(s.canceled_at, s.updated_at, s.created_at),
    ended_at = NULL
FROM candidates c
WHERE s.merchant_id = c.merchant_id
  AND s.id = c.id
  AND (c.collection_policy <> 'engine' OR c.slot_rank = 1);

-- Defensively backfill ended_at on any legacy canceled row that has already
-- been read from its provider so subscriptions_canceled_ended_check cannot fail
-- on historical data (respecting ended_at >= canceled_at).
UPDATE billing.subscriptions
SET ended_at = GREATEST(
    COALESCE(current_period_ends_at, canceled_at, updated_at, created_at),
    COALESCE(canceled_at, current_period_ends_at, updated_at, created_at)
)
WHERE status = 'canceled'
  AND ended_at IS NULL
  AND provider_read_at IS NOT NULL;

ALTER TABLE billing.subscriptions
    ADD CONSTRAINT subscriptions_canceled_has_type_check
        CHECK ((status <> 'canceled' AND NOT cancel_at_period_end) OR cancel_type IS NOT NULL),
    ADD CONSTRAINT subscriptions_cancel_at_period_end_check
        CHECK (NOT cancel_at_period_end
            OR (status = 'active' AND canceled_at IS NOT NULL AND cancel_type IS NOT NULL AND ended_at IS NULL AND current_period_ends_at IS NOT NULL)),
    ADD CONSTRAINT subscriptions_canceled_ended_check
        CHECK (status <> 'canceled' OR ended_at IS NOT NULL OR provider_read_at IS NULL),
    ADD CONSTRAINT subscriptions_stop_pending_canceled_check
        CHECK (status = 'canceled' OR cancel_at_period_end OR deletion_scheduled_at IS NULL),
    ADD CONSTRAINT subscriptions_provider_ended_canceled_check
        CHECK (status = 'canceled' OR cancel_at_period_end OR provider_ended_at IS NULL);

-- Period-end cancellations waiting to finalize once current_period_ends_at arrives.
CREATE INDEX subscriptions_cancel_at_period_end_due_idx
    ON billing.subscriptions (current_period_ends_at, merchant_id, id)
    WHERE cancel_at_period_end AND status = 'active' AND deleted_at IS NULL;

-- Period-end cancel and resume keep status = 'active' and the same period end,
-- recording a status change row with decision IN ('cancel', 'resume', 'reinstate').
ALTER TABLE billing.subscription_changes DROP CONSTRAINT subscription_changes_real_transition_check;
ALTER TABLE billing.subscription_changes
    ADD CONSTRAINT subscription_changes_real_transition_check CHECK (
        kind <> 'status'
        OR from_status IS DISTINCT FROM to_status
        OR from_current_period_ends_at IS DISTINCT FROM to_current_period_ends_at
        OR decision IN ('cancel', 'resume', 'reinstate')
        OR cancel_type IS NOT NULL
    );

COMMENT ON COLUMN billing.subscriptions.cancel_at_period_end IS 'When true, a period-end cancellation is scheduled: the subscription stays active through current_period_ends_at, will not renew, and transitions to canceled with ended_at = current_period_ends_at once the period ends.';
COMMENT ON COLUMN billing.subscriptions.status IS 'Local lifecycle: pending = not started; active = paid period running (will not renew when cancel_at_period_end is true); past_due/awaiting_method = renewal collection in progress; unverified = the provider must tell us; canceled = ended, never rebills again, with cancel_type saying why. Provider vocabulary is mapped onto this set at the boundary.';
COMMENT ON COLUMN billing.subscriptions.ended_at IS 'When a canceled subscription ended: as its provider or book states it, else the last evidence that it was live (a charge of it, its cancel decision, its start). NULL while live (including when cancel_at_period_end is true) and on a canceled row awaiting its first provider read.';
COMMENT ON COLUMN billing.subscriptions.deletion_scheduled_at IS 'Set while the provider schedule of a canceling or canceled subscription may still bill: from the local cancel until its stop intent verifies the schedule gone. Holds the customer''s product and tier-group slot. On NMI it is also when the deferred delete runs.';
COMMENT ON COLUMN billing.subscriptions.provider_ended_at IS 'When OpenRails ended the subscription at its provider ahead of its paid period''s end: a Stripe subscription canceled while not paid up, or found delinquent when its cancel is sent, is ended at once, which stops the retries of its open invoice. Set, the cancel is final; access still runs to current_period_ends_at or ended_at. NULL otherwise.';
