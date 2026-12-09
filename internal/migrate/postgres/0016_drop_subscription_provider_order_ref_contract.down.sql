-- Revert 0016_drop_subscription_provider_order_ref_contract.up.sql.

ALTER TABLE billing.subscriptions
    ADD COLUMN provider_order_ref text CHECK (provider_order_ref <> '');

COMMENT ON COLUMN billing.subscriptions.provider_order_ref IS 'On an NMI schedule OpenRails enrolled: the order its first sale carried (intents.NMIEnrollmentOrder), by which an NMI event that names the order and not yet the schedule finds it. NULL for every other subscription.';

CREATE INDEX subscriptions_provider_order_ref_idx ON billing.subscriptions (merchant_id, psp_id, provider_order_ref)
    WHERE provider_order_ref IS NOT NULL;
