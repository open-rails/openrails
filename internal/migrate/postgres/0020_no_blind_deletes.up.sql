-- An import queues no provider write. What a source says of a subscription's
-- end, while the provider's schedule may still bill, is an end claim: a read
-- of the provider settles it (live again, a proposal to delete the schedule
-- a person approves, or nothing when the provider no longer has it).

CREATE TABLE billing.subscription_end_claims (
    merchant_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    kind text NOT NULL CHECK (kind IN ('user_canceled', 'chargeback', 'provider_terminated', 'dunning_exhausted')),
    ended_at timestamptz NOT NULL,
    claimed_at timestamptz NOT NULL,
    due_at timestamptz NOT NULL,
    read_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, subscription_id),
    CONSTRAINT subscription_end_claims_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT subscription_end_claims_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.subscription_end_claims IS 'A source''s claim that a subscription ended while its provider schedule may still bill: an import''s terminal fact, never a provider''s word. A read of the provider settles it and deletes the row: approved charges after the claimed end make the subscription live again with a finding; a schedule with no approved charge a dunning window past the claimed end becomes a proposal to delete it; a schedule the provider no longer holds needs nothing.';
COMMENT ON COLUMN billing.subscription_end_claims.kind IS 'What the source said: user_canceled, chargeback, provider_terminated (the source''s word, not the provider''s) or dunning_exhausted (its declines spent dunning).';
COMMENT ON COLUMN billing.subscription_end_claims.ended_at IS 'When the source says the subscription''s paid service ended.';
COMMENT ON COLUMN billing.subscription_end_claims.claimed_at IS 'The source''s evidence instant (an import''s as_of).';
COMMENT ON COLUMN billing.subscription_end_claims.due_at IS 'When the claim is next read: at once, or a dunning window past its end while the schedule could still be charged.';
COMMENT ON COLUMN billing.subscription_end_claims.read_at IS 'The last read of the provider that left it open.';

CREATE INDEX subscription_end_claims_psp_due_idx ON billing.subscription_end_claims (merchant_id, psp_id, due_at, subscription_id);
CREATE INDEX subscription_end_claims_due_idx ON billing.subscription_end_claims (due_at);

-- A host's book is no provider: its terminated end is a failed rebill, an
-- expired end, with the claim kept. Only a PSP import reads the provider.
UPDATE billing.subscriptions
   SET cancel_type = 'expired', lifecycle_rev = lifecycle_rev + 1, updated_at = now()
 WHERE cancel_type = 'provider' AND facts_authority = 'host' AND deleted_at IS NULL
   AND cancel_feedback = 'imported: declared provider_terminated';
UPDATE billing.subscription_cancellations c
   SET cancel_type = 'expired'
  FROM billing.subscriptions s
 WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.reversed_at IS NULL AND c.cancel_type = 'provider'
   AND s.facts_authority = 'host' AND s.cancel_feedback = 'imported: declared provider_terminated';

-- The deletes an import queued blind become end claims of the subscriptions
-- they would have ended at the provider.
INSERT INTO billing.subscription_end_claims (merchant_id, subscription_id, psp_id, kind, ended_at, claimed_at, due_at)
SELECT DISTINCT ON (s.merchant_id, s.id) s.merchant_id, s.id, s.psp_id,
       CASE WHEN s.cancel_feedback IN ('imported: declared user_canceled', 'imported: declared chargeback', 'imported: declared provider_terminated')
            THEN substr(s.cancel_feedback, 20) ELSE 'dunning_exhausted' END,
       COALESCE(s.ended_at, s.canceled_at, i.created_at),
       COALESCE(f.imported_through, i.created_at),
       now()
  FROM billing.provider_intents i
  JOIN billing.subscriptions s ON s.merchant_id = i.merchant_id AND s.id = i.subscription_id
  LEFT JOIN billing.psp_freshness f ON f.merchant_id = s.merchant_id AND f.psp_id = s.psp_id
 WHERE i.intent_type = 'nmi_delete_subscription' AND i.status IN ('pending', 'failed_retryable')
   AND i.origin_reason = 'billing-import terminal cancel, remote may be alive'
   AND s.status = 'canceled' AND s.deletion_scheduled_at IS NOT NULL AND s.deleted_at IS NULL
 ORDER BY s.merchant_id, s.id, i.created_at
ON CONFLICT (merchant_id, subscription_id) DO NOTHING;

UPDATE billing.provider_intents
   SET status = 'superseded', lease_expires_at = NULL, updated_at = now(),
       last_failure_reason = 'an import queues no provider write: superseded by a read of the provider (subscription_end_claims)',
       result_evidence = COALESCE(result_evidence, '{}'::jsonb) || '{"superseded_by": "end_claim"}'::jsonb
 WHERE intent_type = 'nmi_delete_subscription' AND status IN ('pending', 'failed_retryable')
   AND origin_reason = 'billing-import terminal cancel, remote may be alive';

-- Their admitted actions waited only for those deletes: the local cancel
-- each recorded stands.
UPDATE billing.destructive_actions a
   SET state = 'succeeded', finished_at = now(),
       completion_sequence = COALESCE(a.completion_sequence, nextval('billing.destructive_actions_admission_sequence_seq'::regclass))
 WHERE a.state = 'started' AND a.kind = 'cancel_subscription'
   AND EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = a.merchant_id AND i.destructive_action_id = a.id
                  AND i.origin_reason = 'billing-import terminal cancel, remote may be alive' AND i.status = 'superseded')
   AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = a.merchant_id AND i.destructive_action_id = a.id
                      AND i.status NOT IN ('succeeded', 'failed_terminal', 'superseded', 'expired'));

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

-- An NMI schedule pause only instructs the provider: retention deletes it
-- once finished, as its other instructions.
DROP INDEX billing.provider_intents_updated_at_idx;
CREATE INDEX provider_intents_updated_at_idx ON billing.provider_intents (merchant_id, updated_at)
    WHERE status IN ('succeeded', 'failed_terminal', 'superseded', 'expired') AND destructive_run_id IS NULL AND intent_type IN ('nmi_delete_subscription', 'stripe_cancel_subscription', 'stripe_resume_subscription', 'ccbill_cancel_subscription', 'nmi_payment_method_update', 'nmi_payment_source_update', 'nmi_schedule_pause', 'nmi_card_vault', 'network_token', 'stripe_archive_price', 'stripe_archive_product', 'solana_sunset_plan', 'account_updater');

-- An operator's cancel of an intent that never ran is an operations-history
-- entry of its own.
ALTER TABLE billing.operation_log DROP CONSTRAINT operation_log_action_check;
ALTER TABLE billing.operation_log ADD CONSTRAINT operation_log_action_check
    CHECK (action IN ('attempting', 'succeeded', 'failed', 'unknown', 'parked', 'canceled'));
COMMENT ON TABLE billing.operation_log IS 'Operations history: each phase of each provider operation OpenRails ran (attempting before the provider call, then its result or a hold), and an operator''s cancel of one that never ran; who wanted it and where it was sent. Attempting and result entries are written ahead, on their own, and never rolled back; a hold or a cancel commits with the intent''s transition. Append-only: update and truncate are refused, and a delete is refused unless retention or a merchant purge makes it (billing.guard_operation_log_delete). Retention: rows are deleted 25 months (761 days) after occurred_at.';
