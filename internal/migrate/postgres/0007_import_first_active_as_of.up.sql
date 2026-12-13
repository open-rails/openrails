-- Track the earliest book evidence time that declared a subscription active so
-- re-declarations with newer as_of preserve unread provisional access without
-- materializing grace rows and stay order-independent across book arrival order.

ALTER TABLE billing.import_records
    ADD COLUMN first_active_as_of timestamptz,
    ADD CONSTRAINT import_records_first_active_as_of_check
        CHECK (first_active_as_of IS NULL OR kind = 'subscription');

COMMENT ON COLUMN billing.import_records.first_active_as_of IS 'Earliest book evidence time (as_of) that declared a subscription active (without an end), kept via LEAST across re-declarations so unread provisional access stays anchored and order-independent.';

UPDATE billing.import_records r
SET first_active_as_of = r.applied_as_of
FROM billing.subscriptions s
WHERE r.kind = 'subscription'
  AND r.applied_as_of IS NOT NULL
  AND r.object_id IS NOT NULL
  AND r.first_active_as_of IS NULL
  AND s.merchant_id = r.merchant_id
  AND s.id = r.object_id
  AND s.deleted_at IS NULL
  AND s.status IN ('active', 'past_due')
  AND NOT s.cancel_at_period_end
  AND s.canceled_at IS NULL;
