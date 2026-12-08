-- Revert 0006_storage_audit_retention_and_triggers_contract.up.sql.

-- 4. Restore original billing.guard_subscription_item().
CREATE OR REPLACE FUNCTION billing.guard_subscription_item() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    sub record;
    supports_multi boolean;
BEGIN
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

-- 3. Restore psp_refresh_watermarks.rows_read state encoding and drop typed columns from billing.psp_sync_state.
ALTER TABLE billing.psp_refresh_watermarks
    DROP CONSTRAINT psp_refresh_watermarks_rows_read_domain_check;

UPDATE billing.psp_refresh_watermarks w
SET rows_read = CASE s.vault_hydration_state WHEN 'queued' THEN 1 WHEN 'completed' THEN 2 END,
    updated_at = now()
FROM billing.psp_sync_state s
WHERE w.merchant_id = s.merchant_id
  AND w.psp_id = s.psp_id
  AND w.event_domain = 'history'
  AND s.vault_hydration_state IS NOT NULL;

UPDATE billing.psp_refresh_watermarks w
SET rows_read = CASE s.residual_sweep_state WHEN 'queued' THEN 1 WHEN 'completed' THEN 2 END,
    updated_at = now()
FROM billing.psp_sync_state s
WHERE w.merchant_id = s.merchant_id
  AND w.psp_id = s.psp_id
  AND w.event_domain = 'history_rows'
  AND s.residual_sweep_state IS NOT NULL;

ALTER TABLE billing.psp_sync_state
    DROP CONSTRAINT psp_sync_state_custodian_check,
    ADD CONSTRAINT psp_sync_state_custodian_check CHECK (custodian_id IS NULL
        OR (read_at IS NULL AND failed_at IS NULL AND stale_since IS NULL AND caught_up_at IS NULL AND last_pull_at IS NULL)),
    DROP COLUMN residual_sweep_state,
    DROP COLUMN vault_hydration_state;

-- 2. Drop the 5 retention partial indexes and restore original table comments.
DROP INDEX billing.customer_discounts_terminal_updated_at_idx;
DROP INDEX billing.customer_discounts_active_expires_at_idx;
COMMENT ON TABLE billing.customer_discounts IS 'Discounts attached directly to a customer (by staff or via a claim-on-click campaign link) for automatic application on their next eligible checkout.';

DROP INDEX billing.usage_backfill_jobs_terminal_completed_at_idx;
COMMENT ON TABLE billing.usage_backfill_jobs IS 'Audit and status ledger of usage event backfill batches, both synchronous and asynchronous. Retention: permanent, never pruned.';

DROP INDEX billing.usage_rating_failures_resolved_idx;
COMMENT ON TABLE billing.usage_rating_failures IS 'Dead-letter audit ledger of billable raw usage events that failed asynchronous rating. Retention: permanent, never pruned.';

DROP INDEX billing.payment_collections_closed_card_charge_idx;
COMMENT ON TABLE billing.payment_collections IS 'Interactive customer payment collections (Stripe Checkout, CCBill FlexForm, Solana Pay) and live collection locks for direct card charges paying one invoice or checkout session; each invoice or checkout session has at most one live collection. Retention: a Stripe Checkout page or Solana Pay collection that expired with nothing paid is deleted 90 days after expires_at (a CCBill FlexForm link never expires, so its collection stays); all other collections are permanent.';

-- 1. Restore original billing.actions_updated_at_idx and table comment.
DROP INDEX billing.actions_updated_at_idx;
CREATE INDEX actions_updated_at_idx ON billing.actions (merchant_id, updated_at)
    WHERE status IN ('succeeded', 'failed_terminal', 'superseded', 'discarded', 'expired')
      AND intent_type IN ('provider_cancel', 'stripe_resume_subscription', 'nmi_payment_source_update', 'nmi_schedule_pause', 'nmi_card_vault', 'account_updater');

COMMENT ON TABLE billing.actions IS 'Durable side-effect outbox of operations OpenRails runs against a PSP, card vault, or locally (charge, refund, cancel, update a card, end a subscription, apply reconciliation), each written before it is tried, run once per idempotency key and tracked to a verified result. Retention: finished operations that only instructed a provider (cancel, update, archive, vault, token, account updater) are deleted 25 months (761 days) after they last changed; an operation that moved or refused money, enrolled a membership or erased a card is permanent.';
