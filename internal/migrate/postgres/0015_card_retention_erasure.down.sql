-- Reverse 0015_card_retention_erasure.up.sql.

DROP TABLE billing.retired_credentials;

DROP INDEX billing.payment_methods_retention_due_idx;

ALTER TABLE billing.payment_methods
    DROP CONSTRAINT payment_methods_erasure_state_check,
    DROP COLUMN vault_environment,
    DROP COLUMN retention_due_at,
    DROP COLUMN erasure_reason,
    DROP COLUMN erased_by,
    DROP COLUMN erased_at,
    DROP COLUMN erasure_operation_id;
