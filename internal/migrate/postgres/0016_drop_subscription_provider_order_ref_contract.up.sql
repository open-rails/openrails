-- Drop unreachable NMI native-schedule enrollment order reference column and index.

DROP INDEX billing.subscriptions_provider_order_ref_idx;

ALTER TABLE billing.subscriptions
    DROP COLUMN provider_order_ref;
