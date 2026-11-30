-- A renewal a host reported declined puts no MRR at risk: risk rests on the
-- subscription's own status and its provider's record. The declines, their
-- triggers and the reason go, with the risk history they opened.

DROP TRIGGER trg_subscriptions_settle_renewal_declines ON billing.subscriptions;
DROP FUNCTION billing.subscriptions_settle_renewal_declines();
DROP TABLE billing.renewal_declines;
DROP FUNCTION billing.renewal_declines_track_mrr();

CREATE OR REPLACE FUNCTION billing.subscription_risk(s billing.subscriptions, p_level bigint, p_prev text[]) RETURNS text[]
LANGUAGE sql IMMUTABLE SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
SELECT CASE
    WHEN p_level = 0 OR s.deleted_at IS NOT NULL THEN '{}'::text[]
    WHEN s.status = 'canceled' THEN p_prev
    ELSE array_remove(ARRAY[
        CASE WHEN s.status = 'past_due' THEN 'past_due' END,
        CASE WHEN s.status = 'awaiting_method' THEN 'needs_payment_method' END,
        CASE WHEN s.status = 'unverified' AND s.unverified_reason = 'unconfirmed' THEN 'unverified' END]::text[], NULL)
END
$$;
COMMENT ON FUNCTION billing.subscription_risk(s billing.subscriptions, p_level bigint, p_prev text[]) IS 'The reasons a subscription adding MRR is at risk, from its status: past_due, needs_payment_method (awaiting_method; a provider''s past due is past_due) and unverified when a read left it unconfirmed (awaiting its provider is not at risk). Canceled at its period end, it keeps p_prev.';

-- The reason leaves each subscription's state; a case it opened goes with its
-- episodes, and a subscription whose open case that was settles again.
ALTER TABLE billing.subscription_mrr DISABLE TRIGGER subscription_mrr_settle;
UPDATE billing.subscription_mrr m
   SET risk = array_remove(m.risk, 'renewal_declined'),
       recorded_risk = CASE WHEN EXISTS (SELECT 1 FROM billing.mrr_risk_cases c
                                          WHERE c.merchant_id = m.merchant_id AND c.subscription_id = m.subscription_id
                                            AND c.closed_at IS NULL AND c.entry_reason = 'renewal_declined')
                            THEN '{}'::text[] ELSE array_remove(m.recorded_risk, 'renewal_declined') END
 WHERE 'renewal_declined' = ANY (m.risk || m.recorded_risk)
    OR EXISTS (SELECT 1 FROM billing.mrr_risk_cases c
                WHERE c.merchant_id = m.merchant_id AND c.subscription_id = m.subscription_id
                  AND c.closed_at IS NULL AND c.entry_reason = 'renewal_declined');
ALTER TABLE billing.subscription_mrr ENABLE TRIGGER subscription_mrr_settle;

ALTER TABLE billing.mrr_risk_episodes DISABLE TRIGGER immutable_mrr_risk_episodes_delete;
ALTER TABLE billing.mrr_risk_cases DISABLE TRIGGER immutable_mrr_risk_cases_delete;
DELETE FROM billing.mrr_risk_episodes e
 USING billing.mrr_risk_cases c
 WHERE c.entry_reason = 'renewal_declined' AND e.merchant_id = c.merchant_id AND e.case_id = c.id;
DELETE FROM billing.mrr_risk_cases WHERE entry_reason = 'renewal_declined';
DELETE FROM billing.mrr_risk_episodes WHERE reason = 'renewal_declined';
ALTER TABLE billing.mrr_risk_episodes ENABLE TRIGGER immutable_mrr_risk_episodes_delete;
ALTER TABLE billing.mrr_risk_cases ENABLE TRIGGER immutable_mrr_risk_cases_delete;

ALTER TABLE billing.subscription_mrr DROP CONSTRAINT subscription_mrr_risk_check;
ALTER TABLE billing.subscription_mrr ADD CONSTRAINT subscription_mrr_risk_check
    CHECK (risk <@ ARRAY['past_due', 'needs_payment_method', 'unverified']::text[] AND (risk = '{}' OR mrr > 0));
ALTER TABLE billing.subscription_mrr DROP CONSTRAINT subscription_mrr_recorded_risk_check;
ALTER TABLE billing.subscription_mrr ADD CONSTRAINT subscription_mrr_recorded_risk_check
    CHECK (recorded_risk <@ ARRAY['past_due', 'needs_payment_method', 'unverified']::text[] AND (recorded_risk = '{}' OR recorded_mrr > 0));
ALTER TABLE billing.mrr_risk_cases DROP CONSTRAINT mrr_risk_cases_entry_reason_check;
ALTER TABLE billing.mrr_risk_cases ADD CONSTRAINT mrr_risk_cases_entry_reason_check
    CHECK (entry_reason IN ('past_due', 'needs_payment_method', 'unverified', 'card_expiring', 'delinquent'));
ALTER TABLE billing.mrr_risk_episodes DROP CONSTRAINT mrr_risk_episodes_reason_check;
ALTER TABLE billing.mrr_risk_episodes ADD CONSTRAINT mrr_risk_episodes_reason_check
    CHECK (reason IN ('past_due', 'needs_payment_method', 'unverified', 'card_expiring', 'delinquent', 'any'));

-- The restore guard no longer names the declines.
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
