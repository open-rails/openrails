-- Restore reconcile_apply in billing.actions generated category column and
-- operational outbox retention index.

ALTER TABLE billing.actions DROP COLUMN category;
ALTER TABLE billing.actions ADD COLUMN category text NOT NULL GENERATED ALWAYS AS (
    CASE
        WHEN intent_type IN ('subscription_collection', 'manual_rebill', 'invoice_collection', 'solana_pull', 'card_sale', 'initial_membership') THEN 'charge'
        WHEN intent_type IN ('subscription_end', 'period_end_cancel') THEN 'end'
        WHEN intent_type = 'reconcile_apply' THEN 'reconcile'
        ELSE 'provider_write'
    END
) STORED;
COMMENT ON COLUMN billing.actions.category IS 'Derived operator-facing category of the action: charge, end, reconcile, or provider_write.';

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
