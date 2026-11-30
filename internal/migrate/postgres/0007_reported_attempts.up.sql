-- A charge attempt a host book reported, outcome and time only: a renewal's
-- counts in the renewal outcome measures until its provider's record replaces
-- it, a checkout's is kept; neither records money.
CREATE TABLE billing.reported_attempts (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id uuid NOT NULL,
    rail text NOT NULL,
    source_id text NOT NULL CHECK (source_id <> ''),
    kind text NOT NULL CHECK (kind IN ('renewal', 'checkout')),
    transaction_id text CHECK (transaction_id <> ''),
    customer_id uuid NOT NULL,
    subscription_id uuid,
    cycle_id uuid,
    outcome text NOT NULL CHECK (outcome IN ('approved', 'declined')),
    reported_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT reported_attempts_placed_check CHECK ((kind = 'renewal') = (subscription_id IS NOT NULL AND cycle_id IS NOT NULL)),
    CONSTRAINT reported_attempts_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT reported_attempts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT reported_attempts_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT reported_attempts_cycle_id_fkey FOREIGN KEY (merchant_id, cycle_id) REFERENCES billing.rebill_cycles (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.reported_attempts IS 'A charge attempt a host book reported: its outcome and time as the source recorded them, unconfirmed, and NMI''s id when the source kept one. A renewal attempt sits on the rebill cycle it tried to collect and the rebill measures count it (evidence host_reported) until the provider''s record replaces it: the record of its id, or a read of its cycle (an id-less one). A checkout attempt counts in no renewal measure. Neither records a payment, a ledger entry or revenue, or decides dunning, a retry or a cancel. Retention: renewal rows are deleted with their rebill cycle; checkout rows 25 months (761 days) after reported_at.';
COMMENT ON COLUMN billing.reported_attempts.source_id IS 'The source''s own record of the attempt (a declared transaction''s is transaction:<id>).';
COMMENT ON COLUMN billing.reported_attempts.reported_at IS 'When the source recorded the attempt.';

CREATE UNIQUE INDEX reported_attempts_psp_id_source_id_key ON billing.reported_attempts (merchant_id, psp_id, source_id);
CREATE UNIQUE INDEX reported_attempts_psp_id_transaction_id_key ON billing.reported_attempts (merchant_id, psp_id, transaction_id);
CREATE INDEX reported_attempts_cycle_id_idx ON billing.reported_attempts (merchant_id, cycle_id) WHERE cycle_id IS NOT NULL;
CREATE INDEX reported_attempts_subscription_id_idx ON billing.reported_attempts (merchant_id, subscription_id);
CREATE INDEX reported_attempts_checkout_reported_at_idx ON billing.reported_attempts (merchant_id, reported_at) WHERE kind = 'checkout';

COMMENT ON TABLE billing.rebill_cycles IS 'One expected rebill per (subscription, due_at): the moment its paid period came due. Its attempts are payment_attempts.cycle_id, and the attempts a host reported reported_attempts.cycle_id. Retention: rows are deleted 25 months (761 days) after due_at, once their attempts are gone.';

-- The restore guard covers the reported attempts: a destination must hold none.
CREATE OR REPLACE FUNCTION billing.guard_billing_restore_receipt() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $_$
DECLARE item record; occupied boolean;
BEGIN
    IF TG_OP='DELETE' THEN
        IF OLD.kind='billing_restore' THEN
            RAISE EXCEPTION 'billing restore receipts are immutable' USING ERRCODE='23514';
        END IF;
        RETURN OLD;
    END IF;
    IF NEW.kind<>'billing_restore' AND (TG_OP='INSERT' OR OLD.kind<>'billing_restore') THEN RETURN NEW; END IF;
    IF NEW.merchant_id IS DISTINCT FROM billing.current_merchant_id() THEN
        RAISE EXCEPTION 'billing restore merchant mismatch' USING ERRCODE='42501';
    END IF;
    -- The merchant row is the serialization point used by begin_billing_restore
    -- and by FK-backed first writes. No database-owner exemption or GUC-only
    -- permission can create a receipt for an occupied destination.
    PERFORM 1 FROM billing.merchants WHERE id=NEW.merchant_id AND status='active' AND deleted_at IS NULL FOR UPDATE;
    IF NOT FOUND THEN RAISE EXCEPTION 'billing restore merchant missing or inactive' USING ERRCODE='P0002'; END IF;
    IF TG_OP='INSERT' THEN
        IF NEW.status<>'running' OR NEW.finished_at IS NOT NULL OR NEW.summary IS NOT NULL THEN
            RAISE EXCEPTION 'billing restore receipts must begin running and unfinished' USING ERRCODE='23514';
        END IF;
        FOR item IN SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
            JOIN pg_attribute a ON a.attrelid=c.oid AND a.attname='merchant_id' AND NOT a.attisdropped
            WHERE n.nspname=TG_TABLE_SCHEMA AND c.relkind IN ('r','p')
              -- Every merchant-scoped table but the directory's own identity rows
              -- (former names, host claims); a test keeps this list complete.
              AND c.relname = ANY(ARRAY[
                  'access_report_lines',
                  'access_reports',
                  'balance_watches',
                  'bank_accounts',
                  'books_starts',
                  'carts',
                  'catalog_applications',
                  'catalog_field_owners',
                  'catalog_limits',
                  'catalog_meters',
                  'catalog_product_limits',
                  'catalog_rate_cards',
                  'credit_grant_events',
                  'credit_grants',
                  'credit_reversal_shares',
                  'custodians',
                  'customer_delinquency',
                  'customer_invoice_profiles',
                  'customer_limit_overrides',
                  'customer_low_balance_lines',
                  'customer_messages',
                  'customer_paid_totals',
                  'customers',
                  'dashboard_configs',
                  'destructive_actions',
                  'destructive_holds',
                  'destructive_run_before_images',
                  'disputes',
                  'eventlog_events',
                  'fraud_reports',
                  'grants',
                  'host_outbox',
                  'idempotency_keys',
                  'invoice_attempts',
                  'invoice_lines',
                  'invoices',
                  'lease_in_flight',
                  'leases',
                  'ledger_accounts',
                  'ledger_daily',
                  'ledger_rollup_pending',
                  'ledger_transfers',
                  'ledger_type_totals',
                  'ledger_units',
                  'limit_adjustments',
                  'limit_windows',
                  'maintenance_runs',
                  'mandates',
                  'merchant_leases',
                  'money_settings',
                  'mrr_movement_lines',
                  'mrr_movements',
                  'mrr_risk_cases',
                  'mrr_risk_episodes',
                  'nmi_bulk_checkpoints',
                  'notification_events',
                  'operation_log',
                  'owed_items',
                  'ownership_claims',
                  'payment_attempts',
                  'payment_method_versions',
                  'payment_methods',
                  'payments',
                  'price_keys',
                  'price_migrations',
                  'price_psp_bindings',
                  'prices',
                  'product_access',
                  'product_entitlements',
                  'products',
                  'provider_bills',
                  'provider_charge_attributions',
                  'provider_cycle_receipts',
                  'provider_intents',
                  'provider_listed_rebills',
                  'provider_schedules',
                  'psp_customers',
                  'psp_freshness',
                  'psp_refresh_watermarks',
                  'psps',
                  'rebill_cycles',
                  'reconciliation_findings',
                  'reported_attempts',
                  'reconciliation_state',
                  'revenue_schedules',
                  'running_charges',
                  'scheduled_changes',
                  'solana_pay_receipts',
                  'solana_pay_references',
                  'solana_subscriptions',
                  'stored_card_checks',
                  'stripe_fee_reads',
                  'stripe_payout_reads',
                  'subscription_billing_changes',
                  'subscription_cancellations',
                  'subscription_end_claims',
                  'subscription_mrr',
                  'subscription_paid_through_claims',
                  'subscription_status_transitions',
                  'subscription_verifications',
                  'subscriptions',
                  'unpriced_purchases',
                  'usage_card_prints',
                  'usage_pending',
                  'usage_receipts',
                  'usage_totals',
                  'webhook_events',
                  'webhook_health',
                  'webhook_health_daily']::text[])
        LOOP
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM %I.%I WHERE merchant_id=$1)',TG_TABLE_SCHEMA,item.relname)
                INTO occupied USING NEW.merchant_id;
            IF occupied THEN RAISE EXCEPTION 'billing restore destination is not empty: %',item.relname USING ERRCODE='55000'; END IF;
        END LOOP;
        IF EXISTS (SELECT 1 FROM billing.merchant_controls c WHERE c.merchant_id=NEW.merchant_id
            AND (c.destructive_armed OR c.first_pull_completed_at IS NOT NULL)) THEN
            RAISE EXCEPTION 'billing restore destination is not empty: merchant_controls' USING ERRCODE='55000';
        END IF;
    ELSE
        IF OLD.kind<>'billing_restore' OR NEW.kind<>'billing_restore'
           OR OLD.status<>'running' OR NEW.status<>'completed'
           OR NEW.finished_at IS NULL
           OR (to_jsonb(NEW)-ARRAY['status','finished_at','summary','run_class']) IS DISTINCT FROM (to_jsonb(OLD)-ARRAY['status','finished_at','summary','run_class'])
           OR NOT EXISTS (SELECT 1 FROM billing.maintenance_runs r WHERE r.id=OLD.id AND r.merchant_id=OLD.merchant_id
               AND r.xmin=pg_current_xact_id_if_assigned()::xid)
           OR OLD.id::text IS DISTINCT FROM current_setting('openrails.billing_restore_id',true)
           OR NEW.summary->>'digest' IS NULL OR NEW.summary->>'digest' !~ '^[0-9a-f]{64}$'
           OR jsonb_typeof(NEW.summary->'rows') IS DISTINCT FROM 'number'
           OR (NEW.summary->>'rows')::numeric < 0
           OR (NEW.summary->>'rows')::numeric <> trunc((NEW.summary->>'rows')::numeric) THEN
            RAISE EXCEPTION 'invalid billing restore receipts transition' USING ERRCODE='23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$_$;

