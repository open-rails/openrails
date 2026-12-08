-- Record each card's scheme network transaction ID (Visa TID, Mastercard Trace
-- ID) from its first approved customer-initiated charge across any gateway,
-- so later merchant-initiated charges (including through a different gateway
-- on a neutral card vault) can send it as MIT exemption evidence.

ALTER TABLE billing.payment_methods
    ADD COLUMN network_transaction_id text CHECK (network_transaction_id <> '');

COMMENT ON COLUMN billing.payment_methods.network_transaction_id IS 'The scheme transaction id (Visa TID, Mastercard Trace ID) from this card''s first approved customer-initiated charge across any gateway; written once and sent on later merchant-initiated charges.';
