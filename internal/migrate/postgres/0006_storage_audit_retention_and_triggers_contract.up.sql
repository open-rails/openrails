-- Expand operational outbox retention coverage on billing.actions, close the
-- remaining retention gaps on payment_collections (card_charge),
-- usage_rating_failures, usage_backfill_jobs, and customer_discounts, replace
-- the overloaded psp_refresh_watermarks.rows_read integer state machine with
-- explicit typed columns on billing.psp_sync_state, and short-circuit the
-- guard_subscription_item trigger ping-pong during live-engine syncs.

-- 1. Expand actions_updated_at_idx to cover all stateless non-money operational outbox types.
DROP INDEX billing.actions_updated_at_idx;
CREATE INDEX actions_updated_at_idx ON billing.actions (merchant_id, updated_at)
    WHERE status IN ('succeeded', 'failed_terminal', 'superseded', 'discarded', 'expired')
      AND intent_type IN (
          'account_updater',
          'nmi_card_vault',
          'nmi_payment_source_update',
          'nmi_schedule_pause',
          'nmi_vault_discard',
          'price_migration_release',
          'provider_cancel',
          'reconcile_apply',
          'stripe_resume_subscription'
      );

COMMENT ON TABLE billing.actions IS 'Durable side-effect outbox of operations OpenRails runs against a PSP, card vault, or locally (charge, refund, cancel, update a card, end a subscription, apply reconciliation), each written before it is tried, run once per idempotency key and tracked to a verified result. Retention: finished operational actions that did not move or refuse money, enroll a membership, confirm a recurring mandate, erase a saved card, register a checkout origin, or act as a durable migration/suppression guard (cancel, update, vault, vault discard, account updater, price migration release, reconcile apply) are deleted 25 months (761 days) after they last changed; all other actions are permanent.';

-- 2. Add supporting partial indexes and retention comments for the 4 remaining retention sweeps.
CREATE INDEX payment_collections_closed_card_charge_idx
    ON billing.payment_collections (merchant_id, updated_at)
    WHERE collection_type = 'card_charge'
      AND status IN ('expired', 'failed_terminal')
      AND payment_id IS NULL
      AND transaction_id IS NULL;

COMMENT ON TABLE billing.payment_collections IS 'Interactive customer payment collections (Stripe Checkout, CCBill FlexForm, Solana Pay) and live collection locks for direct card charges paying one invoice or checkout session; each invoice or checkout session has at most one live collection. Retention: a Stripe Checkout page or Solana Pay collection that expired with nothing paid is deleted 90 days after expires_at, and a closed unpaid direct card charge collection is deleted 90 days after updated_at (a CCBill FlexForm link never expires, so its collection stays); all other collections are permanent.';

CREATE INDEX usage_rating_failures_resolved_idx
    ON billing.usage_rating_failures (merchant_id, resolved_at)
    WHERE resolved_at IS NOT NULL;

COMMENT ON TABLE billing.usage_rating_failures IS 'Dead-letter audit ledger of billable raw usage events that failed asynchronous rating. Retention: resolved or expired failures are deleted 90 days after resolved_at.';

CREATE INDEX usage_backfill_jobs_terminal_completed_at_idx
    ON billing.usage_backfill_jobs (merchant_id, COALESCE(completed_at, created_at))
    WHERE status IN ('completed', 'failed');

COMMENT ON TABLE billing.usage_backfill_jobs IS 'Audit and status ledger of usage event backfill batches, both synchronous and asynchronous. Retention: completed and failed jobs are deleted 90 days after completed_at.';

CREATE INDEX customer_discounts_active_expires_at_idx
    ON billing.customer_discounts (merchant_id, expires_at)
    WHERE status = 'active' AND checkout_session_id IS NULL AND expires_at IS NOT NULL;

CREATE INDEX customer_discounts_terminal_updated_at_idx
    ON billing.customer_discounts (merchant_id, updated_at)
    WHERE status IN ('expired', 'revoked');

COMMENT ON TABLE billing.customer_discounts IS 'Discounts attached directly to a customer (by staff or via a claim-on-click campaign link) for automatic application on their next eligible checkout. Retention: expired and revoked attachments are deleted 90 days after updated_at; active and redeemed attachments are kept.';

-- 3. Move vault hydration and residual sweep state from psp_refresh_watermarks.rows_read
--    to explicit typed columns on billing.psp_sync_state.
ALTER TABLE billing.psp_sync_state
    ADD COLUMN vault_hydration_state text CHECK (vault_hydration_state IN ('queued', 'completed')),
    ADD COLUMN residual_sweep_state text CHECK (residual_sweep_state IN ('queued', 'completed')),
    DROP CONSTRAINT psp_sync_state_custodian_check,
    ADD CONSTRAINT psp_sync_state_custodian_check CHECK (custodian_id IS NULL
        OR (read_at IS NULL AND failed_at IS NULL AND stale_since IS NULL AND caught_up_at IS NULL AND last_pull_at IS NULL
            AND vault_hydration_state IS NULL AND residual_sweep_state IS NULL));

COMMENT ON COLUMN billing.psp_sync_state.vault_hydration_state IS 'Background vault-card hydration progress for this PSP: NULL before queued, queued while streaming, completed once exhausted.';
COMMENT ON COLUMN billing.psp_sync_state.residual_sweep_state IS 'Post-history residual sweep progress for this PSP: NULL before queued, queued while sweeping, completed once cleanly exhausted.';

INSERT INTO billing.psp_sync_state (merchant_id, psp_id, vault_hydration_state)
SELECT w.merchant_id,
       w.psp_id,
       CASE w.rows_read WHEN 1 THEN 'queued' WHEN 2 THEN 'completed' END
FROM billing.psp_refresh_watermarks w
WHERE w.event_domain = 'history'
  AND w.rows_read IN (1, 2)
ON CONFLICT (merchant_id, psp_id, custodian_id) DO UPDATE
SET vault_hydration_state = COALESCE(
        CASE WHEN psp_sync_state.vault_hydration_state = 'completed' OR EXCLUDED.vault_hydration_state = 'completed' THEN 'completed'
             ELSE EXCLUDED.vault_hydration_state END,
        psp_sync_state.vault_hydration_state
    ),
    updated_at = now();

INSERT INTO billing.psp_sync_state (merchant_id, psp_id, residual_sweep_state)
SELECT w.merchant_id,
       w.psp_id,
       CASE w.rows_read WHEN 1 THEN 'queued' WHEN 2 THEN 'completed' END
FROM billing.psp_refresh_watermarks w
WHERE w.event_domain = 'history_rows'
  AND w.rows_read IN (1, 2)
ON CONFLICT (merchant_id, psp_id, custodian_id) DO UPDATE
SET residual_sweep_state = COALESCE(
        CASE WHEN psp_sync_state.residual_sweep_state = 'completed' OR EXCLUDED.residual_sweep_state = 'completed' THEN 'completed'
             ELSE EXCLUDED.residual_sweep_state END,
        psp_sync_state.residual_sweep_state
    ),
    updated_at = now();

UPDATE billing.psp_refresh_watermarks
SET rows_read = NULL, updated_at = now()
WHERE event_domain <> 'transactions'
  AND rows_read IS NOT NULL;

ALTER TABLE billing.psp_refresh_watermarks
    ADD CONSTRAINT psp_refresh_watermarks_rows_read_domain_check
    CHECK (rows_read IS NULL OR event_domain = 'transactions');

-- 4. Short-circuit guard_subscription_item when sync_subscription_items_live_engine
--    updates only subscription_live_engine, avoiding a redundant lookup back onto billing.subscriptions.
CREATE OR REPLACE FUNCTION billing.guard_subscription_item() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    sub record;
    supports_multi boolean;
BEGIN
    IF TG_OP = 'UPDATE'
       AND pg_trigger_depth() > 1
       AND NEW.subscription_live_engine IS DISTINCT FROM OLD.subscription_live_engine
       AND NEW.merchant_id IS NOT DISTINCT FROM OLD.merchant_id
       AND NEW.id IS NOT DISTINCT FROM OLD.id
       AND NEW.subscription_id IS NOT DISTINCT FROM OLD.subscription_id
       AND NEW.customer_id IS NOT DISTINCT FROM OLD.customer_id
       AND NEW."position" IS NOT DISTINCT FROM OLD."position"
       AND NEW.is_primary IS NOT DISTINCT FROM OLD.is_primary
       AND NEW.product_id IS NOT DISTINCT FROM OLD.product_id
       AND NEW.price_id IS NOT DISTINCT FROM OLD.price_id
       AND NEW.tier_group IS NOT DISTINCT FROM OLD.tier_group
       AND NEW.quantity IS NOT DISTINCT FROM OLD.quantity
       AND NEW.access_duration_hours_snapshot IS NOT DISTINCT FROM OLD.access_duration_hours_snapshot
       AND NEW.provider_access_default_snapshot IS NOT DISTINCT FROM OLD.provider_access_default_snapshot
       AND NEW.rail_item_id IS NOT DISTINCT FROM OLD.rail_item_id
       AND NEW.pending_price_id IS NOT DISTINCT FROM OLD.pending_price_id
       AND NEW.pending_quantity IS NOT DISTINCT FROM OLD.pending_quantity
       AND NEW.pending_remove IS NOT DISTINCT FROM OLD.pending_remove
       AND NEW.pending_effective_at IS NOT DISTINCT FROM OLD.pending_effective_at
       AND NEW.pending_at IS NOT DISTINCT FROM OLD.pending_at
       AND NEW.created_at IS NOT DISTINCT FROM OLD.created_at
       AND NEW.updated_at IS NOT DISTINCT FROM OLD.updated_at
       AND NEW.removed_at IS NOT DISTINCT FROM OLD.removed_at THEN
        RETURN NEW;
    END IF;

    SELECT s.collection_policy, s.rail, s.status, s.deleted_at, s.deletion_scheduled_at
    INTO sub
    FROM billing.subscriptions s
    WHERE s.merchant_id = NEW.merchant_id
      AND s.customer_id = NEW.customer_id
      AND s.id = NEW.subscription_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'subscription item % references missing subscription %', NEW.id, NEW.subscription_id USING ERRCODE = '23503';
    END IF;
    supports_multi := (sub.collection_policy = 'engine' AND sub.rail IN ('stripe', 'nmi'))
        OR (sub.collection_policy = 'provider' AND sub.rail = 'stripe');
    IF NOT NEW.is_primary AND NOT supports_multi THEN
        RAISE EXCEPTION 'additional subscription items are only supported on engine Stripe/NMI or provider Stripe subscriptions' USING ERRCODE = '23514';
    END IF;
    IF NEW.quantity IS NOT NULL AND NOT supports_multi THEN
        RAISE EXCEPTION 'subscription item quantity is only supported on engine Stripe/NMI or provider Stripe subscriptions' USING ERRCODE = '23514';
    END IF;
    IF NEW.rail_item_id IS NOT NULL AND NOT (sub.collection_policy = 'provider' AND sub.rail = 'stripe') THEN
        RAISE EXCEPTION 'subscription item rail_item_id is only supported on provider Stripe subscriptions' USING ERRCODE = '23514';
    END IF;
    NEW.subscription_live_engine := billing.subscription_is_live_engine(
        sub.collection_policy, sub.status, sub.deleted_at, sub.deletion_scheduled_at
    );
    RETURN NEW;
END;
$$;
