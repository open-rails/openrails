-- An import brings what its source knows and no more. An end whose reason the
-- source did not record is unknown; a cancel it did not date has no date; a
-- paid-through no recorded payment covers is a claim a read of the provider
-- settles; a transaction known only by its id is read from its provider.

-- Unknown is a cancel type: the source recorded the end, not why. Like a
-- lapse, a later charge of its provider restores it.
ALTER TABLE billing.subscriptions DROP CONSTRAINT subscriptions_cancel_type_check;
ALTER TABLE billing.subscriptions ADD CONSTRAINT subscriptions_cancel_type_check
    CHECK (cancel_type IN ('user', 'merchant', 'expired', 'chargeback', 'upgrade', 'provider', 'abandoned', 'unknown'));
ALTER TABLE billing.subscription_status_transitions DROP CONSTRAINT subscription_status_transitions_cancel_type_check;
ALTER TABLE billing.subscription_status_transitions ADD CONSTRAINT subscription_status_transitions_cancel_type_check
    CHECK (cancel_type IN ('user', 'merchant', 'expired', 'chargeback', 'upgrade', 'provider', 'abandoned', 'unknown'));
ALTER TABLE billing.subscription_cancellations DROP CONSTRAINT subscription_cancellations_cancel_type_check;
ALTER TABLE billing.subscription_cancellations ADD CONSTRAINT subscription_cancellations_cancel_type_check
    CHECK (cancel_type IN ('user', 'merchant', 'expired', 'chargeback', 'upgrade', 'provider', 'abandoned', 'unknown'));
COMMENT ON COLUMN billing.subscriptions.cancel_type IS 'Why a canceled subscription ended: user or merchant (a decided cancel), chargeback, expired (a failed payment: dunning spent, a non-recoverable decline, or a lapse), provider (its provider ended it, saying no more), abandoned (its first payment never completed), upgrade, or unknown (its source recorded the end, not why; a provider read refines it).';

-- A host book's terminated end recorded no reason: unknown, which a read of
-- its provider refines.
UPDATE billing.subscriptions
   SET cancel_type = 'unknown', lifecycle_rev = lifecycle_rev + 1, updated_at = now()
 WHERE cancel_type = 'expired' AND facts_authority = 'host' AND deleted_at IS NULL
   AND cancel_feedback = 'imported: declared provider_terminated';
UPDATE billing.subscription_cancellations c
   SET cancel_type = 'unknown'
  FROM billing.subscriptions s
 WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.reversed_at IS NULL AND c.cancel_type = 'expired'
   AND s.facts_authority = 'host' AND s.cancel_feedback = 'imported: declared provider_terminated';

-- A cancel's decision is dated only when its source dated it.
ALTER TABLE billing.subscriptions DROP CONSTRAINT subscriptions_canceled_has_timestamp_check;
COMMENT ON COLUMN billing.subscriptions.canceled_at IS 'When the cancel was decided; NULL on a canceled subscription whose source did not record when (an import). ended_at is when its access ends or ended.';

-- Involuntary churn needs failure evidence: an end the provider gave no
-- reason for, or the source did not, is unknown.
CREATE OR REPLACE FUNCTION billing.mrr_cancel_cause(p_cancel_type text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT CASE p_cancel_type
    WHEN 'user' THEN 'canceled'
    WHEN 'merchant' THEN 'merchant_canceled'
    WHEN 'chargeback' THEN 'chargeback'
    WHEN 'upgrade' THEN 'upgrade'
    WHEN 'expired' THEN 'expired'
    WHEN 'abandoned' THEN 'expired'
    ELSE 'unknown'
END
$$;
COMMENT ON FUNCTION billing.mrr_cancel_cause(p_cancel_type text) IS 'The MRR cause of a cancellation by its cancel_type: expired is a failed payment (dunning, a non-recoverable decline, a lapse, an abandoned first payment); unknown is an end no one recorded a reason for (a provider''s bare end, an import''s unknown).';
ALTER TABLE billing.subscription_mrr DROP CONSTRAINT subscription_mrr_cause_check;
ALTER TABLE billing.subscription_mrr ADD CONSTRAINT subscription_mrr_cause_check
    CHECK (cause IN ('subscribed', 'resumed', 'renewed', 'price_change', 'seat_change', 'canceled', 'merchant_canceled', 'expired', 'chargeback', 'upgrade', 'prune', 'undo', 'unknown'));
ALTER TABLE billing.mrr_movements DROP CONSTRAINT mrr_movements_cause_check;
ALTER TABLE billing.mrr_movements ADD CONSTRAINT mrr_movements_cause_check
    CHECK (cause IN ('subscribed', 'resumed', 'renewed', 'price_change', 'seat_change', 'canceled', 'merchant_canceled', 'expired', 'chargeback', 'upgrade', 'prune', 'undo', 'unknown'));
ALTER TABLE billing.mrr_movement_lines DROP CONSTRAINT mrr_movement_lines_cause_check;
ALTER TABLE billing.mrr_movement_lines ADD CONSTRAINT mrr_movement_lines_cause_check
    CHECK (cause IN ('subscribed', 'resumed', 'renewed', 'price_change', 'seat_change', 'canceled', 'merchant_canceled', 'expired', 'chargeback', 'upgrade', 'prune', 'undo', 'unknown'));

-- A movement is never rewritten, but an unknown cause is no fact: a provider
-- read may fill it in, once, and change nothing else.
CREATE OR REPLACE FUNCTION billing.guard_mrr_movement() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' AND (OLD.scheduled
        OR OLD.imported AND OLD.merchant_id::text = current_setting('openrails.mrr_history_merchant', true)) THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.cause = 'unknown' AND NEW.cause <> 'unknown'
        AND to_jsonb(NEW) - 'cause' - 'voluntary' = to_jsonb(OLD) - 'cause' - 'voluntary' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is not permitted on immutable billing facts in %', TG_OP, TG_TABLE_NAME USING ERRCODE='23514';
END;
$$;
CREATE OR REPLACE FUNCTION billing.guard_mrr_movement_line() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' AND OLD.imported AND OLD.merchant_id::text = current_setting('openrails.mrr_history_merchant', true) THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'DELETE' AND EXISTS (SELECT 1 FROM billing.mrr_movements v WHERE v.merchant_id = OLD.merchant_id AND v.id = OLD.movement_id AND v.scheduled) THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.cause = 'unknown' AND NEW.cause <> 'unknown' AND to_jsonb(NEW) - 'cause' = to_jsonb(OLD) - 'cause' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is not permitted on immutable billing facts in %', TG_OP, TG_TABLE_NAME USING ERRCODE='23514';
END;
$$;

-- An end claim says what the source said: its reason, unknown included. A
-- claim of an end whose reason is unknown is read for the reason too, its
-- product held only while the schedule may still bill.
ALTER TABLE billing.subscription_end_claims DROP CONSTRAINT subscription_end_claims_kind_check;
UPDATE billing.subscription_end_claims SET kind = 'unknown', updated_at = now() WHERE kind = 'provider_terminated';
ALTER TABLE billing.subscription_end_claims ADD CONSTRAINT subscription_end_claims_kind_check
    CHECK (kind IN ('user_canceled', 'chargeback', 'payment_failed', 'unknown', 'dunning_exhausted'));
COMMENT ON TABLE billing.subscription_end_claims IS 'A source''s claim that a subscription ended while its provider schedule may still bill, or for a reason it did not record: an import''s terminal fact, never a provider''s word. A read of the provider settles it and deletes the row: approved charges after the claimed end make the subscription live again with a finding; a schedule with no approved charge a dunning window past the claimed end becomes a proposal to delete it; a schedule the provider no longer holds needs nothing. An unknown reason takes the provider''s evidence: declines before the end are a failed payment.';
COMMENT ON COLUMN billing.subscription_end_claims.kind IS 'What the source said: user_canceled, chargeback, payment_failed, unknown (it recorded the end, not why) or dunning_exhausted (its declines spent dunning).';

-- A paid-through no recorded payment covers is the source's claim.
CREATE TABLE billing.subscription_paid_through_claims (
    merchant_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    paid_through timestamptz NOT NULL,
    claimed_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, subscription_id),
    CONSTRAINT subscription_paid_through_claims_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.subscription_paid_through_claims IS 'A source''s claim that an unverified subscription is paid through paid_through, with no recorded payment behind it. The verifier''s read of its provider settles it and deletes the row: a payment of the claimed cycle confirms it; otherwise the period is corrected to what the provider''s payments cover, access beyond it ends, and a finding says so.';
COMMENT ON COLUMN billing.subscription_paid_through_claims.paid_through IS 'The paid-through the source claimed.';
COMMENT ON COLUMN billing.subscription_paid_through_claims.claimed_at IS 'The source''s evidence instant (an import''s as_of).';

-- A claim is of an unverified subscription: one that leaves unverified,
-- by any path, has nothing left to claim.
CREATE OR REPLACE FUNCTION billing.subscriptions_track_unverified() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    current_status text;
    entered_at timestamp with time zone;
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NULL; END IF;
    SELECT s.status, s.updated_at INTO current_status, entered_at
      FROM billing.subscriptions s
     WHERE s.merchant_id = NEW.merchant_id AND s.id = NEW.id AND s.deleted_at IS NULL;
    IF current_status = 'unverified' THEN
        INSERT INTO billing.subscription_verifications (merchant_id, subscription_id, unverified_at)
        VALUES (NEW.merchant_id, NEW.id, entered_at)
        ON CONFLICT (merchant_id, subscription_id) DO NOTHING;
        IF FOUND THEN
            PERFORM pg_notify('openrails_unverified:' || TG_TABLE_SCHEMA, NEW.merchant_id::text || ':' || NEW.id::text);
        END IF;
    ELSE
        DELETE FROM billing.subscription_verifications WHERE merchant_id = NEW.merchant_id AND subscription_id = NEW.id;
        DELETE FROM billing.subscription_paid_through_claims WHERE merchant_id = NEW.merchant_id AND subscription_id = NEW.id;
    END IF;
    RETURN NULL;
END;
$$;

-- A transaction known by id is the customer's until its provider's record
-- names its subscription; one may also be the storing charge a mandate cites
-- once the provider confirms it.
ALTER TABLE billing.provider_charge_attributions ALTER COLUMN subscription_id DROP NOT NULL;
ALTER TABLE billing.provider_charge_attributions ADD COLUMN mandate_id uuid;
ALTER TABLE billing.provider_charge_attributions ADD CONSTRAINT provider_charge_attributions_mandate_id_fkey
    FOREIGN KEY (merchant_id, mandate_id) REFERENCES billing.mandates (merchant_id, id) ON DELETE SET NULL (mandate_id);
COMMENT ON COLUMN billing.provider_charge_attributions.subscription_id IS 'The subscription the charge belongs to: the one its book declared, else, once read, the one its provider''s record names; NULL until then, and when none does (it is recorded as the customer''s payment).';
COMMENT ON COLUMN billing.provider_charge_attributions.mandate_id IS 'The recurring mandate the source says this charge stored the card for: it cites the charge once the provider''s record shows an approved customer-initiated sale on its card.';

-- The restore guard covers the claims: a destination must hold none.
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
