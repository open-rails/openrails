-- An import lands a price, start or sale amount its source did not record as
-- unknown, never as a value: the subscription or sale lands, keeps its
-- access, adds no money, and its provider's record or a later book fills the
-- gap in.

-- A start the source did not record. started_at then holds the earliest
-- instant the subscription is known to have existed, so every reader of it
-- keeps one meaning: it had begun by then.
ALTER TABLE billing.subscriptions ADD COLUMN start_known boolean NOT NULL DEFAULT true;
COMMENT ON COLUMN billing.subscriptions.start_known IS 'false: its source recorded no start. started_at is then the earliest evidence OpenRails holds that it had begun (its first recorded charge, its paid cycle, its cancel or end, else its import''s as_of), its MRR history begins there, and the API shows no start; its provider''s record or a later book replaces it.';
COMMENT ON COLUMN billing.subscriptions.price_id IS 'What the subscription bills. NULL on a provider-run subscription its source did not know the price of: it adds no MRR until its provider''s record or a later book states the price.';

-- A one-off sale whose amount its source did not record.
CREATE TABLE billing.unpriced_purchases (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    source_id text NOT NULL CHECK (octet_length(source_id) BETWEEN 1 AND 255),
    customer_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    rail text NOT NULL,
    transaction_id text NOT NULL CHECK (octet_length(transaction_id) BETWEEN 1 AND 512),
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    paid_at timestamptz NOT NULL,
    lines jsonb NOT NULL CHECK (jsonb_typeof(lines) = 'array' AND jsonb_array_length(lines) BETWEEN 1 AND 100),
    settlement jsonb CHECK (jsonb_typeof(settlement) = 'object'),
    evidence jsonb,
    payment_id uuid,
    priced_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT unpriced_purchases_source_id_key UNIQUE (merchant_id, source_id),
    CONSTRAINT unpriced_purchases_transaction_id_key UNIQUE (merchant_id, psp_id, transaction_id),
    CONSTRAINT unpriced_purchases_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT unpriced_purchases_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT unpriced_purchases_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT unpriced_purchases_priced_check CHECK ((payment_id IS NULL) = (priced_at IS NULL))
);
COMMENT ON TABLE billing.unpriced_purchases IS 'A one-off sale an import declared without its amount: what was bought, when, from whom and by which rail transaction, and the access it granted (an import grant per product). No invoice, payment or ledger entry records it, so revenue and cash leave it out; the unpriced_purchases measure counts it. A later book stating the amount records the sale and its payment once (payment_id, priced_at). Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.unpriced_purchases.lines IS 'The lines as sold, without amounts: [{price_id, product_id, quantity, description, access_ends_at}].';
COMMENT ON COLUMN billing.unpriced_purchases.settlement IS 'How the rail settled the sale as its record shows (a Solana transfer''s asset, base-unit quantity and wallets), when the source stated it. A token quantity is no fiat amount.';
COMMENT ON COLUMN billing.unpriced_purchases.payment_id IS 'The payment that records the sale once a later book stated its amount.';

-- A subscription whose start or price became known writes its MRR history
-- again from its start.
CREATE FUNCTION billing.restate_mrr_history(p_merchant uuid, p_subscriptions uuid[], p_as_of timestamptz) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' SET enable_seqscan TO off SET plan_cache_mode TO force_custom_plan AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('openrails.mrr:' || p_merchant::text, 0));
    PERFORM billing.mrr_history_tables();
    DELETE FROM mrr_history_input;
    -- Its history runs to its first live change, at what it added then;
    -- without one, to p_as_of, at what it adds now.
    INSERT INTO mrr_history_input (merchant_id, customer_id, subscription_id, cutoff, currency, product_id, price_id, mrr, ends)
    SELECT m.merchant_id, m.customer_id, m.subscription_id, COALESCE(l.occurred_at, p_as_of),
           COALESCE(l.currency, m.currency), COALESCE(l.product_id, m.product_id), COALESCE(l.price_id, m.price_id),
           CASE WHEN l.subscription_id IS NOT NULL THEN l.mrr_before WHEN m.ends_at IS NULL OR m.ends_at > p_as_of THEN m.mrr ELSE 0 END,
           CASE WHEN s.status = 'canceled' THEN s.ended_at END
      FROM billing.subscription_mrr m
      JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
      LEFT JOIN LATERAL (
          SELECT x.subscription_id, x.occurred_at, x.currency, x.product_id, x.price_id, x.mrr_before
            FROM billing.mrr_movement_lines x
           WHERE x.merchant_id = p_merchant AND x.subscription_id = m.subscription_id AND NOT x.imported
             AND NOT EXISTS (SELECT 1 FROM billing.mrr_movements v WHERE v.merchant_id = p_merchant AND v.id = x.movement_id AND v.scheduled)
           ORDER BY x.occurred_at, (x.mrr_before > 0) DESC, x.id
           LIMIT 1) l ON true
     WHERE m.merchant_id = p_merchant AND m.subscription_id = ANY(p_subscriptions);
    PERFORM billing.write_mrr_history(p_merchant, p_as_of);
    UPDATE billing.subscription_mrr m
       SET recorded_currency = m.currency, recorded_product_id = m.product_id, recorded_price_id = m.price_id,
           recorded_mrr = m.mrr, recorded_ends_at = m.ends_at
      FROM mrr_history_input i
     WHERE m.merchant_id = p_merchant AND m.customer_id = i.customer_id AND m.subscription_id = i.subscription_id
       AND ROW(m.recorded_currency, m.recorded_product_id, m.recorded_price_id, m.recorded_mrr, m.recorded_ends_at)
           IS DISTINCT FROM ROW(m.currency, m.product_id, m.price_id, m.mrr, m.ends_at);
    DELETE FROM mrr_history_input;
END;
$$;
COMMENT ON FUNCTION billing.restate_mrr_history(p_merchant uuid, p_subscriptions uuid[], p_as_of timestamptz) IS 'Writes the MRR history of subscriptions whose start or price became known again from their start, under the merchant''s MRR lock: each to its first live change at what it added then, else to p_as_of at what it adds now (billing.write_mrr_history); their rows are then recorded, so the commit settles nothing of them. Live movements stand.';

-- The restore guard covers unpriced sales: a destination must hold none.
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
