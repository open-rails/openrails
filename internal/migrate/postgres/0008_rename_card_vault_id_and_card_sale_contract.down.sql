-- Revert 0008_rename_card_vault_id_and_card_sale_contract.up.sql.

-- 4. billing.webhook_events: card_vault_id -> custodian_id.
ALTER TABLE billing.webhook_events RENAME CONSTRAINT webhook_events_psp_id_card_vault_id_op_event_id_key TO webhook_events_psp_id_custodian_id_op_event_id_key;
ALTER TABLE billing.webhook_events RENAME CONSTRAINT webhook_events_card_vault_id_fkey TO webhook_events_custodian_id_fkey;
ALTER TABLE billing.webhook_events RENAME COLUMN card_vault_id TO custodian_id;

-- 3. billing.actions: intent_type 'card_sale' -> 'nmi_sale' and card_vault_id -> custodian_id.
UPDATE billing.actions
SET intent_type = 'nmi_sale',
    idempotency_key = CASE
        WHEN idempotency_key LIKE 'card_sale:%' THEN 'nmi_sale:' || substr(idempotency_key, 11)
        ELSE idempotency_key
    END
WHERE intent_type = 'card_sale';

ALTER TABLE billing.actions DROP COLUMN category;
ALTER TABLE billing.actions ADD COLUMN category text NOT NULL GENERATED ALWAYS AS (
    CASE
        WHEN intent_type IN ('subscription_collection', 'manual_rebill', 'invoice_collection', 'solana_pull', 'nmi_sale', 'initial_membership') THEN 'charge'
        WHEN intent_type IN ('subscription_end', 'period_end_cancel') THEN 'end'
        WHEN intent_type = 'reconcile_apply' THEN 'reconcile'
        ELSE 'provider_write'
    END
) STORED;
COMMENT ON COLUMN billing.actions.category IS 'Derived operator-facing category of the action: charge, end, reconcile, or provider_write.';

ALTER INDEX billing.actions_card_vault_method_delete_idx RENAME TO actions_custodian_method_delete_idx;
ALTER TABLE billing.actions RENAME CONSTRAINT actions_card_vault_id_fkey TO actions_custodian_id_fkey;
ALTER TABLE billing.actions RENAME COLUMN card_vault_id TO custodian_id;
COMMENT ON COLUMN billing.actions.custodian_id IS 'Set for a custodian-addressed action (the batch account updater, hosted-vault deletes).';

-- 2. billing.payment_methods: card_vault_id -> custodian_id.
ALTER INDEX billing.payment_methods_card_vault_id_rail_method_ref_idx RENAME TO payment_methods_custodian_id_rail_method_ref_idx;
ALTER INDEX billing.payment_methods_card_vault_id_network_token_id_idx RENAME TO payment_methods_custodian_id_network_token_id_idx;
ALTER INDEX billing.payment_methods_card_vault_instrument_key RENAME TO payment_methods_custodian_instrument_key;
ALTER TABLE billing.payment_methods RENAME CONSTRAINT payment_methods_card_vault_id_psp_id_fkey TO payment_methods_custodian_id_psp_id_fkey;
ALTER TABLE billing.payment_methods RENAME CONSTRAINT payment_methods_card_vault_id_custodian_fkey TO payment_methods_custodian_id_custodian_fkey;
ALTER TABLE billing.payment_methods RENAME COLUMN card_vault_id TO custodian_id;

-- 1. billing.psp_sync_state: card_vault_id -> custodian_id.
ALTER TABLE billing.psp_sync_state RENAME CONSTRAINT psp_sync_state_card_vault_check TO psp_sync_state_custodian_check;
ALTER TABLE billing.psp_sync_state RENAME CONSTRAINT psp_sync_state_card_vault_id_fkey TO psp_sync_state_custodian_id_fkey;
ALTER TABLE billing.psp_sync_state RENAME COLUMN card_vault_id TO custodian_id;
