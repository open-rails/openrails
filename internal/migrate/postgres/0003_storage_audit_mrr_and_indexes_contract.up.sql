-- Drop unused MRR projection tables and columns, drop dead webhook_events.created_at,
-- add missing retention-FK and scan indexes, set HOT fillfactor on signal_counts,
-- drop duplicate/shadowed/unused indexes, and align three query-plan indexes.

-- 1. Drop unused Layer-2 MRR tables (their indexes drop with them).
DROP TABLE billing.mrr_item_intervals;
DROP TABLE billing.mrr_risk_cases;

-- 2. Drop dead columns.
ALTER TABLE billing.mrr_movement_lines
    DROP COLUMN product_group,
    DROP COLUMN plan_key,
    DROP COLUMN sub_run_started_at;

ALTER TABLE billing.mrr_movements
    DROP COLUMN run_started_at;

ALTER TABLE billing.mrr_rollup_hourly
    DROP COLUMN voluntary_churn_logos,
    DROP COLUMN involuntary_churn_logos,
    DROP COLUMN chargeback_churn_logos,
    DROP COLUMN unknown_churn_logos,
    DROP COLUMN scheduled_churn_mrr;

ALTER TABLE billing.mrr_checkpoint_watermark
    DROP COLUMN checkpoint_through;

ALTER TABLE billing.webhook_events
    DROP COLUMN created_at;

-- 3. Add missing retention-FK child indexes.
CREATE INDEX mandates_storing_attempt_id_idx
    ON billing.mandates (merchant_id, storing_attempt_id)
    WHERE storing_attempt_id IS NOT NULL;
CREATE INDEX invoices_collection_id_idx
    ON billing.invoices (merchant_id, collection_id)
    WHERE collection_id IS NOT NULL;
CREATE INDEX checkout_sessions_collection_id_idx
    ON billing.checkout_sessions (merchant_id, collection_id)
    WHERE collection_id IS NOT NULL;
CREATE INDEX payment_attempts_checkout_session_id_idx
    ON billing.payment_attempts (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;

-- 4. Add missing scan indexes and enable HOT updates on signal_counts.
CREATE INDEX signal_counts_signal_hour_merchant_idx
    ON billing.signal_counts (signal, hour_at, merchant_id);
ALTER TABLE billing.signal_counts SET (fillfactor = 80);

CREATE INDEX mrr_checkpoint_daily_merchant_day_idx
    ON billing.mrr_checkpoint_daily (merchant_id, day_utc);
CREATE INDEX mrr_rollup_hourly_merchant_bucket_idx
    ON billing.mrr_rollup_hourly (merchant_id, bucket_at);
CREATE INDEX usage_rating_failures_customer_key_idx
    ON billing.usage_rating_failures (merchant_id, customer_key)
    WHERE customer_key <> '';

-- 5. Drop duplicate, shadowed, or unused indexes.
DROP INDEX billing.invoice_tax_lines_invoice_idx;
DROP INDEX billing.credit_note_lines_credit_note_idx;
DROP INDEX billing.discount_redemptions_discount_live_idx;
DROP INDEX billing.discount_redemptions_code_live_idx;
DROP INDEX billing.usage_event_corrections_root_idx;
DROP INDEX billing.catalog_grants_entitlements_idx;
DROP INDEX billing.usage_backfill_jobs_created_idx;
DROP INDEX billing.allowance_log_meter_key_idx;
DROP INDEX billing.import_records_cause_idx;
DROP INDEX billing.wallet_transactions_customer_id_source_idx;
DROP INDEX billing.subscriptions_canceled_at_idx;
DROP INDEX billing.customer_discounts_discount_active_idx;

-- 6. Align payment_methods, wallet_transactions, and credit_notes indexes with query shapes.
DROP INDEX billing.payment_methods_rail_rail_method_ref_idx;
CREATE INDEX payment_methods_psp_rail_method_ref_idx
    ON billing.payment_methods (merchant_id, psp_id, rail_method_ref)
    WHERE psp_id IS NOT NULL;

DROP INDEX billing.wallet_transactions_customer_id_created_at_idx;
CREATE INDEX wallet_transactions_customer_id_created_at_idx
    ON billing.wallet_transactions (merchant_id, customer_id, currency, created_at DESC, id DESC);

DROP INDEX billing.credit_notes_invoice_idx;
CREATE INDEX credit_notes_invoice_idx
    ON billing.credit_notes (merchant_id, invoice_id, created_at DESC, id DESC);

DROP INDEX billing.credit_notes_customer_idx;
CREATE INDEX credit_notes_customer_idx
    ON billing.credit_notes (merchant_id, customer_id, created_at DESC, id DESC);
