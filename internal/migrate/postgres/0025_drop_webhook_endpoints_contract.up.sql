-- Remove the outbound webhook_endpoints and webhook_deliveries subsystem.
-- OpenRails exposes the commit-ordered Event Log (GET /v1/events) with optional
-- thin event_notices wake-up pings; inbound PSP webhooks live in billing.webhook_events.
--
-- Historical billing.merchant_config_changes rows with object_type = 'webhook_endpoint'
-- are preserved intact (the table is append-only under immutable_merchant_config_changes);
-- the narrowed CHECK constraint is added NOT VALID to reject new 'webhook_endpoint'
-- writes without breaking existing audit history.

SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS billing.webhook_deliveries;
DROP TABLE IF EXISTS billing.webhook_endpoints;

LOCK TABLE billing.merchant_config_changes IN ACCESS EXCLUSIVE MODE;

ALTER TABLE billing.merchant_config_changes DROP CONSTRAINT merchant_config_changes_object_type_check;
ALTER TABLE billing.merchant_config_changes ADD CONSTRAINT merchant_config_changes_object_type_check
    CHECK (object_type IN ('product', 'price', 'meter', 'allowance', 'grant', 'merchant', 'messages', 'psp', 'custodian', 'controls', 'customer', 'discount', 'discount_code', 'tax_rate')) NOT VALID;
