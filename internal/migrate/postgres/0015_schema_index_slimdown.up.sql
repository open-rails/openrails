-- Tier 1 + Tier 2 zero-feature-loss SQL schema, index, and operational bloat
-- slim-down (#1762). Layers directly on top of 0014_subscription_dunning_state_end_reason.
--
-- Keeps all Tier 3 product subsystems untouched (Usage Meters/Allowances/Grants,
-- Credits/Balances/Receivables, Discounts, Checkout, Tax, Shipping, etc.).

-- ===========================================================================
-- 1. Tier 1A: Drop verified dead & write-only columns (plus redundant PK)
-- ===========================================================================

-- 1.1 billing.provider_schedules.raw_payload (-18 MB heap; 100% write-only).
ALTER TABLE billing.provider_schedules
    DROP COLUMN raw_payload;

-- 1.2 billing.mrr_log.recorded_at & billing.mrr_recompute_queue.queued_at (0 SQL/Go refs).
ALTER TABLE billing.mrr_log
    DROP COLUMN recorded_at;

ALTER TABLE billing.mrr_recompute_queue
    DROP COLUMN queued_at;

-- 1.3 billing.idempotency_keys.created_at (never read).
ALTER TABLE billing.idempotency_keys
    DROP COLUMN created_at;

-- 1.4 billing.payment_methods.{sync_checked_at, card_change_source} & billing.disputes.sync_checked_at.
ALTER TABLE billing.payment_methods
    DROP CONSTRAINT payment_methods_card_change_check,
    DROP COLUMN card_change_source,
    DROP COLUMN sync_checked_at;

ALTER TABLE billing.disputes
    DROP COLUMN sync_checked_at;

-- (payment_collections.bound_at kept: actively read by ListOwnershipHolders for
-- fake-clock-honoring 15m in-progress requires_action hold windows.)

-- 1.6 billing.discount_redemptions: drop 6 unread audit columns, simplify lifecycle check & trigger.
ALTER TABLE billing.discount_redemptions
    DROP CONSTRAINT discount_redemptions_lifecycle_check,
    DROP COLUMN currency,
    DROP COLUMN discount_amount,
    DROP COLUMN reserved_at,
    DROP COLUMN redeemed_at,
    DROP COLUMN released_at,
    DROP COLUMN release_reason,
    ADD CONSTRAINT discount_redemptions_lifecycle_check CHECK (
        status <> 'redeemed' OR invoice_id IS NOT NULL
    );

CREATE OR REPLACE FUNCTION billing.guard_discount_redemption() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'discount redemptions cannot be deleted' USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN ('redeemed', 'released') THEN
        RAISE EXCEPTION 'discount redemption in terminal status % cannot be modified', OLD.status USING ERRCODE = '23514';
    END IF;
    IF NEW.merchant_id IS DISTINCT FROM OLD.merchant_id
       OR NEW.id IS DISTINCT FROM OLD.id
       OR NEW.discount_id IS DISTINCT FROM OLD.discount_id
       OR NEW.discount_code_id IS DISTINCT FROM OLD.discount_code_id
       OR NEW.customer_id IS DISTINCT FROM OLD.customer_id
       OR NEW.checkout_session_id IS DISTINCT FROM OLD.checkout_session_id THEN
        RAISE EXCEPTION 'immutable fields of discount redemption cannot be rewritten' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- 1.7 billing.destructive_actions.completion_sequence (0 reads anywhere).
DROP INDEX billing.destructive_actions_completion_sequence_idx;
DROP TRIGGER destructive_actions_immutable ON billing.destructive_actions;

ALTER TABLE billing.destructive_actions
    DROP CONSTRAINT destructive_actions_lifecycle_check,
    DROP COLUMN completion_sequence,
    ADD CONSTRAINT destructive_actions_lifecycle_check CHECK (
        (state = 'reserved' AND started_at IS NULL AND finished_at IS NULL)
        OR (state IN ('started', 'uncertain') AND started_at IS NOT NULL AND finished_at IS NULL)
        OR (state = 'succeeded' AND started_at IS NOT NULL AND finished_at IS NOT NULL)
        OR (state = 'no_effect' AND finished_at IS NOT NULL)
    );

CREATE OR REPLACE FUNCTION billing.guard_destructive_action_state() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.state IN ('succeeded','no_effect') AND NEW IS DISTINCT FROM OLD THEN
   RAISE EXCEPTION 'destructive action is final' USING ERRCODE='23514';
 END IF;
 IF OLD.started_at IS NOT NULL AND NEW.started_at IS DISTINCT FROM OLD.started_at THEN
   RAISE EXCEPTION 'destructive action start is immutable' USING ERRCODE='23514';
 END IF;
 IF OLD.state <> 'reserved' AND NEW.state='reserved' THEN
   RAISE EXCEPTION 'destructive action cannot be unstarted' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END; $$;

CREATE TRIGGER destructive_actions_immutable BEFORE UPDATE ON billing.destructive_actions
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('state', 'started_at', 'finished_at', 'result');

-- 1.8 billing.imports.apply_requested_by (0 reads anywhere).
ALTER TABLE billing.imports
    DROP CONSTRAINT imports_kind_fields_check,
    DROP COLUMN apply_requested_by,
    ADD CONSTRAINT imports_kind_fields_check CHECK (CASE kind
        WHEN 'book' THEN status = 'landed' AND as_of IS NOT NULL AND psp_id IS NULL AND rail IS NULL AND rules IS NULL
            AND history_since IS NULL AND history_through IS NULL AND applied_at IS NULL
        ELSE status IN ('pulling', 'pulled', 'applying', 'applied', 'failed') AND psp_id IS NOT NULL AND rail IS NOT NULL AND rules IS NOT NULL END);

-- 1.9 billing.incidents.snoozed_by (0 reads anywhere).
ALTER TABLE billing.incidents
    DROP CONSTRAINT incidents_snoozed_check,
    DROP COLUMN snoozed_by;

-- 1.10 billing.book_identity.event_store_attached_at (0 reads; keep armed_by & armed_at for public ArmBook attestation).
DO $$
DECLARE
    con text;
BEGIN
    SELECT c.conname INTO con
    FROM pg_constraint c
    JOIN pg_class r ON r.oid = c.conrelid
    JOIN pg_namespace n ON n.oid = r.relnamespace
    WHERE n.nspname = 'billing'
      AND r.relname = 'book_identity'
      AND c.contype = 'c'
      AND pg_get_constraintdef(c.oid) LIKE '%event_store_attached_at%';
    IF con IS NOT NULL THEN
        EXECUTE format('ALTER TABLE billing.book_identity DROP CONSTRAINT %I', con);
    END IF;
END $$;

ALTER TABLE billing.book_identity
    DROP COLUMN event_store_attached_at;

-- 1.11 billing.eventlog_events.version (constant 1 across all rows; wire keeps Version: 1 in Go).
ALTER TABLE billing.eventlog_events
    DROP COLUMN version;

-- 1.12 billing.psp_customers: promote natural key (merchant_id, customer_id, psp_id) to PK,
--      drop redundant surrogate id, psp_customers_pkey, psp_customers_customer_id_psp_id_key, and created_at.
ALTER TABLE billing.psp_customers
    DROP CONSTRAINT psp_customers_pkey,
    DROP COLUMN id,
    DROP COLUMN created_at;

DROP INDEX billing.psp_customers_customer_id_psp_id_key;

ALTER TABLE billing.psp_customers
    ADD CONSTRAINT psp_customers_pkey PRIMARY KEY (merchant_id, customer_id, psp_id);

-- ===========================================================================
-- 2. Tier 1B: Drop, merge, and partialize redundant / bloated indexes
-- ===========================================================================

-- 2.1 billing.eventlog_events (-233 MB on live DB):
--     - Partialize eventlog_merchant_subject (-119 MB) to notification + customer.erased rows only.
--     - Drop eventlog_expired_merchants (-37 MB; ListExpiredEventLogMerchants rewritten via LATERAL on eventlog_merchant_retention).
--     - Drop eventlog_merchant_type_position (-77 MB; 0 scans live, covered by PK forward scan).
DROP INDEX billing.eventlog_merchant_subject;
CREATE INDEX eventlog_merchant_subject
    ON billing.eventlog_events (merchant_id, subject_id, event_type)
    WHERE subject_id IS NOT NULL AND (source = 'notification' OR event_type = 'customer.erased');

DROP INDEX billing.eventlog_expired_merchants;
DROP INDEX billing.eventlog_merchant_type_position;

-- 2.2 billing.product_access (-18 MB):
--     Merge product_access_customer_idx into product_access_customer_windows_idx by adding quantity to INCLUDE.
DROP INDEX billing.product_access_customer_idx;
DROP INDEX billing.product_access_customer_windows_idx;
CREATE INDEX product_access_customer_windows_idx
    ON billing.product_access (merchant_id, customer_id, product_id, starts_at)
    INCLUDE (ends_at, revoked_at, quantity)
    WHERE deleted_at IS NULL;

-- 2.3 billing.mrr_rollup_hourly (-13 MB) & billing.mrr_checkpoint_daily (-1.8 MB):
--     Reorder PKs so leading columns match scopeClause (merchant_id, product_id, psp_id, bucket_at/day_utc, currency)
--     and drop the redundant scope secondary indexes.
DROP INDEX billing.mrr_rollup_hourly_scope_bucket_idx;
ALTER TABLE billing.mrr_rollup_hourly
    DROP CONSTRAINT mrr_rollup_hourly_pkey,
    ADD CONSTRAINT mrr_rollup_hourly_pkey PRIMARY KEY (merchant_id, product_id, psp_id, bucket_at, currency);

DROP INDEX billing.mrr_checkpoint_daily_scope_day_idx;
ALTER TABLE billing.mrr_checkpoint_daily
    DROP CONSTRAINT mrr_checkpoint_daily_pkey,
    ADD CONSTRAINT mrr_checkpoint_daily_pkey PRIMARY KEY (merchant_id, product_id, psp_id, day_utc, currency);

-- 2.4 billing.payments (-13 MB):
--     Replace self-FK currency index payments_customer_id_currency_id_key with a refund-only
--     BEFORE INSERT/UPDATE trigger and repoint the FK to payments_customer_id_id_key.
ALTER TABLE billing.payments
    DROP CONSTRAINT payments_customer_id_currency_refunded_payment_id_fkey,
    DROP CONSTRAINT payments_customer_id_currency_id_key,
    ADD CONSTRAINT payments_customer_id_refunded_payment_id_fkey
        FOREIGN KEY (merchant_id, customer_id, refunded_payment_id)
        REFERENCES billing.payments (merchant_id, customer_id, id);

CREATE FUNCTION billing.guard_payment_reversal_currency() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    orig_currency text;
BEGIN
    SELECT p.currency INTO orig_currency
    FROM billing.payments p
    WHERE p.merchant_id = NEW.merchant_id
      AND p.customer_id = NEW.customer_id
      AND p.id = NEW.refunded_payment_id;
    IF orig_currency IS NOT NULL AND orig_currency <> NEW.currency THEN
        RAISE EXCEPTION 'payment reversal currency % does not match original payment currency %', NEW.currency, orig_currency
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_payment_reversal_currency
    BEFORE INSERT OR UPDATE OF currency, refunded_payment_id ON billing.payments
    FOR EACH ROW
    WHEN (NEW.refunded_payment_id IS NOT NULL)
    EXECUTE FUNCTION billing.guard_payment_reversal_currency();

-- 2.5 billing.mrr_log (-9.9 MB):
--     - Merge mrr_log_customer_id_idx (-6.8 MB) into mrr_log_customer_projector_idx via INCLUDE (subscription_id, mrr).
--     - Drop mrr_log_imported_level_subscription_idx (-3.1 MB; covered by mrr_log_subscription_id_idx).
DROP INDEX billing.mrr_log_customer_id_idx;
DROP INDEX billing.mrr_log_customer_projector_idx;
CREATE INDEX mrr_log_customer_projector_idx
    ON billing.mrr_log (merchant_id, customer_id, occurred_at, id)
    INCLUDE (subscription_id, mrr);

DROP INDEX billing.mrr_log_imported_level_subscription_idx;

-- 2.6 billing.import_records (-13.9 MB):
--     - Partialize import_records_import_customer_idx (-13 MB) to staged roster rows only (excludes book rows).
--     - Partialize import_records_plan_idx (-888 kB) to rows with non-null data->>'plan'.
DROP INDEX billing.import_records_import_customer_idx;
CREATE INDEX import_records_import_customer_idx
    ON billing.import_records (merchant_id, import_id, customer_id, kind, id)
    WHERE customer_id IS NOT NULL
      AND (facts IS NOT NULL OR data IS NOT NULL)
      AND state NOT IN ('unmatched', 'conflict', 'blocked');
COMMENT ON INDEX billing.import_records_import_customer_idx IS 'Linked and landed roster import records by customer, for batched roster apply.';

DROP INDEX billing.import_records_plan_idx;
CREATE INDEX import_records_plan_idx
    ON billing.import_records (merchant_id, psp_id, (data->>'plan'))
    WHERE kind = 'subscription' AND (data->>'plan') IS NOT NULL;

-- 2.7 billing.invoices (-5.4 MB) & billing.customers (-3.0 MB) & billing.invoice_lines (-2.9 MB) & billing.credit_grants:
--     - Partialize invoices_id_idx (-4.4 MB) to open/embedded/pay-URL/collection-backed invoices.
--     - Drop zero-scan invoices_customer_purchases_idx (-952 kB).
--     - Partialize customers_id_idx (-3.0 MB) to native portal accounts (issuer IS NULL AND signed_in_at IS NOT NULL).
--     - Drop zero-scan invoice_lines_subscription_item_id_idx (-2.9 MB).
--     - Drop prefix-shadowed credit_grants_usage_reversal_idx.
DROP INDEX billing.invoices_id_idx;
CREATE INDEX invoices_id_idx
    ON billing.invoices (id)
    WHERE embedded IS TRUE
       OR pay_url_secret_hash IS NOT NULL
       OR collection_id IS NOT NULL
       OR status = 'open';

DROP INDEX billing.invoices_customer_purchases_idx;

DROP INDEX billing.customers_id_idx;
CREATE INDEX customers_id_idx
    ON billing.customers (id, merchant_id)
    WHERE issuer IS NULL AND signed_in_at IS NOT NULL;

DROP INDEX billing.invoice_lines_subscription_item_id_idx;
DROP INDEX billing.credit_grants_usage_reversal_idx;

-- ===========================================================================
-- 3. Tier 2: Consolidate psp_refresh_watermarks -> psp_sync_state,
--            provider_schedules tombstone retention index, and MVCC autovacuum
-- ===========================================================================

-- 3.1 Fold billing.psp_refresh_watermarks (7 domains + transactions rows_read) into billing.psp_sync_state.
ALTER TABLE billing.psp_sync_state
    ADD COLUMN events_watermark_at timestamptz,
    ADD COLUMN applied_events_watermark_at timestamptz,
    ADD COLUMN completed_events_watermark_at timestamptz,
    ADD COLUMN history_watermark_at timestamptz,
    ADD COLUMN history_rows_watermark_at timestamptz,
    ADD COLUMN transactions_watermark_at timestamptz,
    ADD COLUMN transactions_rows_read integer,
    ADD COLUMN roster_watermark_at timestamptz;

-- Ensure a psp_sync_state row exists for every (merchant_id, psp_id) that has watermarks.
INSERT INTO billing.psp_sync_state (merchant_id, psp_id)
SELECT DISTINCT w.merchant_id, w.psp_id
FROM billing.psp_refresh_watermarks w
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO NOTHING;

-- Backfill all 7 watermark domains + transactions rows_read in place.
UPDATE billing.psp_sync_state s
SET events_watermark_at = w.events_watermark_at,
    applied_events_watermark_at = w.applied_events_watermark_at,
    completed_events_watermark_at = w.completed_events_watermark_at,
    history_watermark_at = w.history_watermark_at,
    history_rows_watermark_at = w.history_rows_watermark_at,
    transactions_watermark_at = w.transactions_watermark_at,
    transactions_rows_read = w.transactions_rows_read,
    roster_watermark_at = w.roster_watermark_at
FROM (
    SELECT merchant_id,
           psp_id,
           max(watermark_at) FILTER (WHERE event_domain = 'events') AS events_watermark_at,
           max(watermark_at) FILTER (WHERE event_domain = 'applied_events') AS applied_events_watermark_at,
           max(watermark_at) FILTER (WHERE event_domain = 'completed_events') AS completed_events_watermark_at,
           max(watermark_at) FILTER (WHERE event_domain = 'history') AS history_watermark_at,
           max(watermark_at) FILTER (WHERE event_domain = 'history_rows') AS history_rows_watermark_at,
           max(watermark_at) FILTER (WHERE event_domain = 'transactions') AS transactions_watermark_at,
           max(rows_read) FILTER (WHERE event_domain = 'transactions') AS transactions_rows_read,
           max(watermark_at) FILTER (WHERE event_domain = 'roster') AS roster_watermark_at
    FROM billing.psp_refresh_watermarks
    GROUP BY merchant_id, psp_id
) w
WHERE s.merchant_id = w.merchant_id
  AND s.psp_id = w.psp_id
  AND s.card_vault_id IS NULL;

ALTER TABLE billing.psp_sync_state
    DROP CONSTRAINT psp_sync_state_card_vault_check,
    ADD CONSTRAINT psp_sync_state_card_vault_check CHECK (card_vault_id IS NULL
        OR (read_at IS NULL AND failed_at IS NULL AND stale_since IS NULL AND caught_up_at IS NULL AND last_pull_at IS NULL
            AND vault_hydration_state IS NULL AND residual_sweep_state IS NULL
            AND events_watermark_at IS NULL AND applied_events_watermark_at IS NULL AND completed_events_watermark_at IS NULL
            AND history_watermark_at IS NULL AND history_rows_watermark_at IS NULL AND transactions_watermark_at IS NULL
            AND transactions_rows_read IS NULL AND roster_watermark_at IS NULL)),
    ADD CONSTRAINT psp_sync_state_transactions_rows_read_check CHECK (
        transactions_rows_read IS NULL OR (transactions_rows_read >= 0 AND transactions_watermark_at IS NOT NULL)
    );

COMMENT ON COLUMN billing.psp_sync_state.events_watermark_at IS 'Provider-window event discovery watermark (formerly psp_refresh_watermarks.event_domain = events).';
COMMENT ON COLUMN billing.psp_sync_state.applied_events_watermark_at IS 'Provider-window applied event watermark (formerly event_domain = applied_events).';
COMMENT ON COLUMN billing.psp_sync_state.completed_events_watermark_at IS 'Provider-window completed event watermark (formerly event_domain = completed_events).';
COMMENT ON COLUMN billing.psp_sync_state.history_watermark_at IS 'Historical transaction walk watermark (formerly event_domain = history).';
COMMENT ON COLUMN billing.psp_sync_state.history_rows_watermark_at IS 'Historical row-level transaction watermark (formerly event_domain = history_rows).';
COMMENT ON COLUMN billing.psp_sync_state.transactions_watermark_at IS 'Daily provider transaction read watermark (formerly event_domain = transactions).';
COMMENT ON COLUMN billing.psp_sync_state.transactions_rows_read IS 'Transactions answered by the latest daily read (non-NULL only when transactions_watermark_at is set).';
COMMENT ON COLUMN billing.psp_sync_state.roster_watermark_at IS 'Last completed live roster walk watermark (formerly event_domain = roster).';

DROP TABLE billing.psp_refresh_watermarks;

-- 3.2 Support bounded 90-day retention pruning of old canceled/absent provider_schedules tombstones.
CREATE INDEX provider_schedules_tombstone_retention_idx
    ON billing.provider_schedules (merchant_id, observed_at)
    WHERE status IN ('canceled', 'absent');

COMMENT ON TABLE billing.provider_schedules IS 'Read-only mirror of external recurring schedules observed at PSPs (NMI, Stripe, CCBill). Retention: canceled or absent tombstones older than 90 days whose local subscription is ended (or absent) are pruned; active, past_due, paused, and recent tombstones are kept.';

-- 3.3 Aggressive MVCC autovacuum & fillfactor tuning on high-churn transient queue tables
--     (eliminates 19 MB bloat on 93-row psp_reads and 5.2 MB bloat on 0-row mrr_recompute_queue).
ALTER TABLE billing.psp_reads
    SET (fillfactor = 70, autovacuum_vacuum_scale_factor = 0.05, autovacuum_vacuum_threshold = 50);

ALTER TABLE billing.mrr_recompute_queue
    SET (fillfactor = 70, autovacuum_vacuum_scale_factor = 0.05, autovacuum_vacuum_threshold = 50);
