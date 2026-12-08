-- Revert 0013_payment_method_network_transaction_id.up.sql.

ALTER TABLE billing.payment_methods
    DROP COLUMN network_transaction_id;
