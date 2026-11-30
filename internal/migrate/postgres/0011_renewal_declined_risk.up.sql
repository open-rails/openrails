-- A renewal legacy reported declined puts a live subscription's MRR at risk
-- (renewal_declined) until a provider read of that renewal, a reported
-- approval, or the renewal moving on settles it. Display only: no dunning,
-- message or access reads it.

CREATE TABLE billing.renewal_declines (
    merchant_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    period_ends_at timestamptz NOT NULL,
    declined_at timestamptz NOT NULL,
    settled_at timestamptz,
    PRIMARY KEY (merchant_id, subscription_id),
    CONSTRAINT renewal_declines_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT renewal_declines_settled_check CHECK (settled_at IS NULL OR settled_at >= declined_at)
);
COMMENT ON TABLE billing.renewal_declines IS 'A subscription whose latest attempt a host reported at its renewal due at period_ends_at was declined at declined_at, nothing approving it since: its MRR is at risk for renewal_declined (evidence host_reported) until settled_at, when a provider read of that renewal, a reported approval, the renewal moving on or a status other than active or unverified settled it. One row per subscription, its latest. Display only: it decides no dunning, message or access.';

-- Its reasons now include renewal_declined.
CREATE OR REPLACE FUNCTION billing.subscription_risk(s billing.subscriptions, p_level bigint, p_prev text[]) RETURNS text[]
LANGUAGE sql STABLE SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
SELECT CASE
    WHEN p_level = 0 OR s.deleted_at IS NOT NULL THEN '{}'::text[]
    WHEN s.status = 'canceled' THEN p_prev
    ELSE array_remove(ARRAY[
        CASE WHEN s.status = 'past_due' THEN 'past_due' END,
        CASE WHEN s.status = 'awaiting_method' THEN 'needs_payment_method' END,
        CASE WHEN s.status = 'unverified' AND s.unverified_reason = 'unconfirmed' THEN 'unverified' END,
        CASE WHEN s.status IN ('active', 'unverified') AND EXISTS (SELECT 1 FROM billing.renewal_declines d
            WHERE d.merchant_id = s.merchant_id AND d.subscription_id = s.id AND d.settled_at IS NULL
              AND d.period_ends_at = s.current_period_ends_at) THEN 'renewal_declined' END]::text[], NULL)
END
$$;
COMMENT ON FUNCTION billing.subscription_risk(s billing.subscriptions, p_level bigint, p_prev text[]) IS 'The reasons a subscription adding MRR is at risk, from its status: past_due, needs_payment_method (awaiting_method; a provider''s past due is past_due) and unverified when a read left it unconfirmed (awaiting its provider is not at risk); and renewal_declined while active or unverified with an unsettled renewal_declines row for its current renewal. Canceled at its period end, it keeps p_prev.';

ALTER TABLE billing.subscription_mrr DROP CONSTRAINT subscription_mrr_risk_check;
ALTER TABLE billing.subscription_mrr ADD CONSTRAINT subscription_mrr_risk_check
    CHECK (risk <@ ARRAY['past_due', 'needs_payment_method', 'unverified', 'renewal_declined']::text[] AND (risk = '{}' OR mrr > 0));
ALTER TABLE billing.subscription_mrr DROP CONSTRAINT subscription_mrr_recorded_risk_check;
ALTER TABLE billing.subscription_mrr ADD CONSTRAINT subscription_mrr_recorded_risk_check
    CHECK (recorded_risk <@ ARRAY['past_due', 'needs_payment_method', 'unverified', 'renewal_declined']::text[] AND (recorded_risk = '{}' OR recorded_mrr > 0));
ALTER TABLE billing.mrr_risk_cases DROP CONSTRAINT mrr_risk_cases_entry_reason_check;
ALTER TABLE billing.mrr_risk_cases ADD CONSTRAINT mrr_risk_cases_entry_reason_check
    CHECK (entry_reason IN ('past_due', 'needs_payment_method', 'unverified', 'card_expiring', 'delinquent', 'renewal_declined'));
ALTER TABLE billing.mrr_risk_episodes DROP CONSTRAINT mrr_risk_episodes_reason_check;
ALTER TABLE billing.mrr_risk_episodes ADD CONSTRAINT mrr_risk_episodes_reason_check
    CHECK (reason IN ('past_due', 'needs_payment_method', 'unverified', 'card_expiring', 'delinquent', 'renewal_declined', 'any'));

-- A change of the row changes the subscription's risk, dated by the decline
-- or its settlement.
CREATE FUNCTION billing.renewal_declines_track_mrr() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    v_sub billing.subscriptions;
BEGIN
    SELECT * INTO v_sub FROM billing.subscriptions WHERE merchant_id = NEW.merchant_id AND id = NEW.subscription_id;
    IF NOT FOUND OR v_sub.price_id IS NULL OR billing.billing_restore_active(NEW.merchant_id) THEN
        RETURN NULL;
    END IF;
    PERFORM billing.refresh_subscription_mrr(v_sub, COALESCE(NEW.settled_at, NEW.declined_at), 'renewed');
    RETURN NULL;
END;
$$;
CREATE TRIGGER trg_renewal_declines_track_mrr AFTER INSERT OR UPDATE ON billing.renewal_declines
    FOR EACH ROW EXECUTE FUNCTION billing.renewal_declines_track_mrr();

-- The renewal moving on, or a status other than active or unverified,
-- settles it.
CREATE FUNCTION billing.subscriptions_settle_renewal_declines() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    UPDATE billing.renewal_declines SET settled_at = greatest(NEW.updated_at, declined_at)
     WHERE merchant_id = NEW.merchant_id AND subscription_id = NEW.id AND settled_at IS NULL
       AND (NEW.status NOT IN ('active', 'unverified') OR NEW.current_period_ends_at IS DISTINCT FROM period_ends_at);
    RETURN NULL;
END;
$$;
CREATE TRIGGER trg_subscriptions_settle_renewal_declines AFTER UPDATE OF status, current_period_ends_at ON billing.subscriptions
    FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status OR OLD.current_period_ends_at IS DISTINCT FROM NEW.current_period_ends_at)
    EXECUTE FUNCTION billing.subscriptions_settle_renewal_declines();

-- The restore guard covers the renewal declines: a destination must hold none.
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
                  'renewal_declines',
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
