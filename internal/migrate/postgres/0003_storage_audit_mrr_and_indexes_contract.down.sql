-- Rollback MRR table/column drops and index changes.

-- 6. Restore original payment_methods, wallet_transactions, and credit_notes indexes.
DROP INDEX IF EXISTS billing.credit_notes_customer_idx;
CREATE INDEX credit_notes_customer_idx
    ON billing.credit_notes (merchant_id, customer_id, issued_at DESC, id DESC);

DROP INDEX IF EXISTS billing.credit_notes_invoice_idx;
CREATE INDEX credit_notes_invoice_idx
    ON billing.credit_notes (merchant_id, invoice_id, issued_at DESC, id DESC);

DROP INDEX IF EXISTS billing.wallet_transactions_customer_id_created_at_idx;
CREATE INDEX wallet_transactions_customer_id_created_at_idx
    ON billing.wallet_transactions (merchant_id, customer_id, currency, created_at DESC, id);

DROP INDEX IF EXISTS billing.payment_methods_psp_rail_method_ref_idx;
CREATE INDEX payment_methods_rail_rail_method_ref_idx
    ON billing.payment_methods (rail, rail_method_ref);

-- 5. Recreate dropped duplicate/shadowed/unused indexes.
CREATE INDEX customer_discounts_discount_active_idx
    ON billing.customer_discounts (merchant_id, discount_id, customer_id)
    WHERE status = 'active';
CREATE INDEX subscriptions_canceled_at_idx
    ON billing.subscriptions (merchant_id, canceled_at)
    WHERE canceled_at IS NOT NULL;
CREATE INDEX wallet_transactions_customer_id_source_idx
    ON billing.wallet_transactions (merchant_id, customer_id, source);
CREATE INDEX import_records_cause_idx
    ON billing.import_records (merchant_id, psp_id, state, reason)
    WHERE kind = 'subscription' AND state IN ('unresolved', 'conflict');
CREATE INDEX allowance_log_meter_key_idx
    ON billing.allowance_log (merchant_id, meter_key);
CREATE INDEX usage_backfill_jobs_created_idx
    ON billing.usage_backfill_jobs (merchant_id, created_at DESC, id DESC);
CREATE INDEX catalog_grants_entitlements_idx
    ON billing.catalog_grants USING gin (entitlements) WITH (fastupdate = off);
CREATE INDEX usage_event_corrections_root_idx
    ON billing.usage_event_corrections (merchant_id, root_event_id, revision DESC);
CREATE INDEX discount_redemptions_code_live_idx
    ON billing.discount_redemptions (merchant_id, discount_code_id)
    WHERE discount_code_id IS NOT NULL AND status IN ('reserved', 'redeemed');
CREATE INDEX discount_redemptions_discount_live_idx
    ON billing.discount_redemptions (merchant_id, discount_id)
    WHERE status IN ('reserved', 'redeemed');
CREATE INDEX credit_note_lines_credit_note_idx
    ON billing.credit_note_lines (merchant_id, credit_note_id, "position");
CREATE INDEX invoice_tax_lines_invoice_idx
    ON billing.invoice_tax_lines (merchant_id, invoice_id, "position");

-- 4. Drop scan indexes and reset signal_counts fillfactor.
DROP INDEX IF EXISTS billing.usage_rating_failures_customer_key_idx;
DROP INDEX IF EXISTS billing.mrr_rollup_hourly_merchant_bucket_idx;
DROP INDEX IF EXISTS billing.mrr_checkpoint_daily_merchant_day_idx;
ALTER TABLE billing.signal_counts RESET (fillfactor);
DROP INDEX IF EXISTS billing.signal_counts_signal_hour_merchant_idx;

-- 3. Drop retention-FK child indexes.
DROP INDEX IF EXISTS billing.payment_attempts_checkout_session_id_idx;
DROP INDEX IF EXISTS billing.checkout_sessions_collection_id_idx;
DROP INDEX IF EXISTS billing.invoices_collection_id_idx;
DROP INDEX IF EXISTS billing.mandates_storing_attempt_id_idx;

-- 2. Restore dropped columns.
ALTER TABLE billing.webhook_events
    ADD COLUMN created_at timestamptz NOT NULL DEFAULT now();

ALTER TABLE billing.mrr_checkpoint_watermark
    ADD COLUMN checkpoint_through date;

ALTER TABLE billing.mrr_rollup_hourly
    ADD COLUMN voluntary_churn_logos bigint NOT NULL DEFAULT 0,
    ADD COLUMN involuntary_churn_logos bigint NOT NULL DEFAULT 0,
    ADD COLUMN chargeback_churn_logos bigint NOT NULL DEFAULT 0,
    ADD COLUMN unknown_churn_logos bigint NOT NULL DEFAULT 0,
    ADD COLUMN scheduled_churn_mrr bigint NOT NULL DEFAULT 0;

ALTER TABLE billing.mrr_movements
    ADD COLUMN run_started_at timestamptz;

ALTER TABLE billing.mrr_movement_lines
    ADD COLUMN product_group text NOT NULL DEFAULT '',
    ADD COLUMN plan_key text NOT NULL DEFAULT '',
    ADD COLUMN sub_run_started_at timestamptz;
ALTER TABLE billing.mrr_movement_lines
    ALTER COLUMN product_group DROP DEFAULT,
    ALTER COLUMN plan_key DROP DEFAULT;

-- 1. Recreate dropped MRR tables and their indexes.
CREATE TABLE billing.mrr_risk_cases (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    subscription_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    case_no integer NOT NULL CHECK (case_no >= 1),
    opened_at timestamptz NOT NULL,
    entry_reason text,
    closed_at timestamptz,
    outcome text CHECK (outcome IN ('recovered', 'churned', 'superseded')),
    mrr_at_exit bigint,
    voluntary boolean,
    product_id uuid,
    PRIMARY KEY (merchant_id, subscription_id, currency, case_no)
);
COMMENT ON TABLE billing.mrr_risk_cases IS 'Persisted at-risk MRR episodes per subscription and currency projected deterministically from billing.mrr_log.';

CREATE INDEX mrr_risk_cases_customer_idx
    ON billing.mrr_risk_cases (merchant_id, customer_id);
CREATE INDEX mrr_risk_cases_closed_idx
    ON billing.mrr_risk_cases (merchant_id, closed_at)
    WHERE closed_at IS NOT NULL;

CREATE TABLE billing.mrr_item_intervals (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    subscription_id uuid NOT NULL,
    subscription_item_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    valid_from timestamptz NOT NULL,
    valid_to timestamptz NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    product_id uuid NOT NULL,
    price_id uuid NOT NULL,
    mrr bigint NOT NULL CHECK (mrr > 0 AND mrr <= 1000000000000000),
    risk_reason text CHECK (risk_reason IN ('past_due', 'needs_payment_method', 'unverified')),
    PRIMARY KEY (merchant_id, subscription_id, subscription_item_id, valid_from),
    CONSTRAINT mrr_item_intervals_range_check CHECK (valid_to > valid_from)
);
COMMENT ON TABLE billing.mrr_item_intervals IS 'Non-overlapping half-open [valid_from, valid_to) intervals during which a subscription item contributes positive MRR (valid_to is infinity when open, or a future cancel ends_at).';

CREATE INDEX mrr_item_intervals_open_idx
    ON billing.mrr_item_intervals (merchant_id, customer_id, subscription_id)
    WHERE valid_to = 'infinity';
CREATE INDEX mrr_item_intervals_temporal_idx
    ON billing.mrr_item_intervals (merchant_id, valid_to, valid_from);
CREATE INDEX mrr_item_intervals_customer_idx
    ON billing.mrr_item_intervals (merchant_id, customer_id);
