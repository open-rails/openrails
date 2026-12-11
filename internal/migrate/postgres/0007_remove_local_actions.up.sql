-- Remove rail='local' and local-only subscription-ending actions
-- ('subscription_end', 'period_end_cancel') from billing.actions, tighten
-- actions_addressed_check so Provider Outbox only stores external PSP or
-- card-vault actions, and drop the obsolete 'end' branch from category.

DELETE FROM billing.actions
WHERE rail = 'local'
   OR intent_type IN ('subscription_end', 'period_end_cancel');

ALTER TABLE billing.actions
    DROP CONSTRAINT actions_addressed_check,
    ADD CONSTRAINT actions_addressed_check CHECK (
        rail <> 'local'
        AND intent_type NOT IN ('subscription_end', 'period_end_cancel')
        AND (psp_id IS NOT NULL OR card_vault_id IS NOT NULL)
    );

ALTER TABLE billing.actions
    DROP COLUMN category,
    ADD COLUMN category text NOT NULL GENERATED ALWAYS AS (
        CASE
            WHEN intent_type IN ('subscription_collection', 'manual_rebill', 'invoice_collection', 'solana_pull', 'card_sale', 'initial_membership') THEN 'charge'
            ELSE 'provider_write'
        END
    ) STORED;

COMMENT ON TABLE billing.actions IS 'Durable side-effect outbox of external operations OpenRails runs against a PSP or card vault (charge, refund, cancel, update a card), each written before it is tried, run once per idempotency key and tracked to a verified result. Retention: finished operational actions that did not move or refuse money, enroll a membership, confirm a recurring mandate, erase a saved card, register a checkout origin, or act as a durable migration/suppression guard (cancel, update, vault, vault discard, account updater, price migration release) are deleted 25 months (761 days) after they last changed; all other actions are permanent.';
COMMENT ON COLUMN billing.actions.category IS 'Derived operator-facing category of the action: charge or provider_write.';
