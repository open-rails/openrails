-- A merchant without a controls row is now readonly, rebills held and
-- destructive actions disarmed: a new merchant sends nothing to a provider
-- until an operator turns its writes on. Every existing merchant keeps what it
-- had: one without a row is written the former default, writes full and
-- rebills released, so no merchant changes on upgrade.
INSERT INTO billing.merchant_controls (merchant_id, writes, rebills_held, destructive_armed, changed_by, reason, changed_at)
SELECT m.id, 'full', false, false, 'migration readonly_by_default',
       'kept as it was when readonly became the default for a merchant without controls', now()
  FROM billing.merchants m
 WHERE NOT EXISTS (SELECT 1 FROM billing.merchant_controls c WHERE c.merchant_id = m.id);

COMMENT ON TABLE billing.merchant_controls IS 'One merchant''s operator controls; no row is writes readonly, rebills held, destructive actions disarmed, so a new merchant writes nothing until an operator turns its writes on. A copy of the billing book writes nothing whatever writes says. Export sets the source''s writes readonly and restore the destination''s; each change is a change_log entry (object_type controls).';

-- A readonly merchant is not acting on its customers: their messages end
-- readonly, never sent, then or later.
ALTER TABLE billing.customer_messages DROP CONSTRAINT customer_messages_status_check;
ALTER TABLE billing.customer_messages ADD CONSTRAINT customer_messages_status_check
    CHECK (status IN ('queued', 'sending', 'sent', 'disabled', 'readonly', 'test_environment', 'no_contact', 'rate_limited', 'failed'));
COMMENT ON COLUMN billing.customer_messages.status IS 'queued with its fact and send job until the job settles it, sending while the job hands it to the sender; then sent, or why not: disabled (the merchant does not send this event type), readonly (the merchant''s provider writes were readonly: never sent, then or later), test_environment (its PSP moves no real money), no_contact (no address), rate_limited (the customer''s hourly cap) or failed.';
