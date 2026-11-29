-- The access reconcile report: each live or unverified subscription a person
-- asked about, sorted by what its provider says against what OpenRails
-- records. A read writes nothing else: what it would change is a proposal.

CREATE TABLE billing.access_reports (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    status text NOT NULL CHECK (status IN ('running', 'completed', 'failed')),
    requested_by text NOT NULL CHECK (requested_by <> '' AND octet_length(requested_by) <= 512),
    started_at timestamptz NOT NULL,
    completed_at timestamptz,
    failure text CHECK (failure <> ''),
    after_psp_id uuid,
    after_subscription_id uuid,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT access_reports_merchant_id_key UNIQUE (merchant_id),
    CONSTRAINT access_reports_completion_check CHECK ((status = 'running') = (completed_at IS NULL) AND (status = 'failed') = (failure IS NOT NULL)),
    CONSTRAINT access_reports_cursor_check CHECK ((after_psp_id IS NULL) = (after_subscription_id IS NULL))
);
COMMENT ON TABLE billing.access_reports IS 'The merchant''s access reconcile report: one read of its live and unverified subscriptions'' providers, page by page from (after_psp_id, after_subscription_id). A new report replaces it.';
COMMENT ON COLUMN billing.access_reports.started_at IS 'The instant the report considers: subscriptions live then, or canceled with access ahead of it.';
COMMENT ON COLUMN billing.access_reports.after_subscription_id IS 'The last subscription read, in (psp_id, id) order; NULL before the first page.';

CREATE TABLE billing.access_report_lines (
    merchant_id uuid NOT NULL,
    report_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    rail text NOT NULL,
    verdict text NOT NULL CHECK (verdict IN ('current', 'ended', 'legacy_claim', 'conflict', 'unread')),
    reason text NOT NULL CHECK (reason <> ''),
    recorded jsonb NOT NULL CHECK (jsonb_typeof(recorded) = 'object'),
    provider jsonb NOT NULL CHECK (jsonb_typeof(provider) = 'object'),
    mrr bigint CHECK (mrr >= 0),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    change text CHECK (change IN ('end', 'shorten')),
    access_ends_at timestamptz,
    proposal_id uuid,
    read_at timestamptz,
    PRIMARY KEY (merchant_id, report_id, subscription_id),
    CONSTRAINT access_report_lines_report_id_fkey FOREIGN KEY (merchant_id, report_id) REFERENCES billing.access_reports (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT access_report_lines_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT access_report_lines_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT access_report_lines_proposal_id_fkey FOREIGN KEY (merchant_id, proposal_id) REFERENCES billing.reconciliation_findings (merchant_id, id) ON DELETE SET NULL (proposal_id),
    CONSTRAINT access_report_lines_mrr_currency_check CHECK ((mrr IS NULL) = (currency IS NULL)),
    CONSTRAINT access_report_lines_change_access_check CHECK ((change IS NULL) = (access_ends_at IS NULL))
);
COMMENT ON TABLE billing.access_report_lines IS 'One subscription of an access report: what OpenRails records (recorded), what its provider''s read says (provider, read at read_at; NULL when none was made), the verdict, and the change a person would approve (end the subscription, or shorten its access to access_ends_at) with its proposal. Deleted with its report.';
COMMENT ON COLUMN billing.access_report_lines.verdict IS 'current: the provider confirms its access now; ended: the provider ended it; conflict: the provider records less than OpenRails does, and wins; legacy_claim: only OpenRails'' record (an import''s) holds its access; unread: its PSP was not read.';
COMMENT ON COLUMN billing.access_report_lines.mrr IS 'What the subscription adds to MRR, in currency, when the report read it; NULL when it adds none.';

CREATE INDEX access_report_lines_verdict_idx ON billing.access_report_lines (merchant_id, report_id, verdict, subscription_id);
CREATE INDEX access_report_lines_proposal_idx ON billing.access_report_lines (merchant_id, proposal_id) WHERE proposal_id IS NOT NULL;

-- The restore guard covers the reports: a destination must hold none.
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
