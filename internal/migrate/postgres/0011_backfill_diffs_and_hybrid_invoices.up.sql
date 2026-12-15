-- Closed-period effective-dated backfill diffs and consolidated hybrid cycle
-- invoices.

-- ---------------------------------------------------------------------------
-- billing.usage_backfill_jobs: preview/confirmation lifecycle & diff digest
-- ---------------------------------------------------------------------------

ALTER TABLE billing.usage_backfill_jobs
    DROP CONSTRAINT usage_backfill_jobs_status_check,
    ADD CONSTRAINT usage_backfill_jobs_status_check CHECK (
        status IN ('queued', 'running', 'pending_confirmation', 'completed', 'discarded', 'failed')
    ),
    DROP CONSTRAINT usage_backfill_jobs_total_events_check,
    ADD CONSTRAINT usage_backfill_jobs_total_events_check CHECK (total_events >= 0),
    ADD COLUMN closed_period_mode text NOT NULL DEFAULT 'refuse' CHECK (closed_period_mode IN ('refuse', 'preview')),
    ADD COLUMN diff_digest bytea CHECK (diff_digest IS NULL OR octet_length(diff_digest) = 32),
    ADD COLUMN confirmed_at timestamptz,
    ADD COLUMN discarded_at timestamptz,
    ADD CONSTRAINT usage_backfill_jobs_pending_digest_check CHECK (
        status <> 'pending_confirmation' OR diff_digest IS NOT NULL
    ),
    ADD CONSTRAINT usage_backfill_jobs_confirmed_check CHECK (
        confirmed_at IS NULL OR status = 'completed'
    ),
    ADD CONSTRAINT usage_backfill_jobs_discarded_check CHECK (
        (status = 'discarded') = (discarded_at IS NOT NULL)
    );

COMMENT ON TABLE billing.usage_backfill_jobs IS 'Audit and status ledger of usage event backfill batches, both synchronous and asynchronous. Retention: completed, discarded, and failed jobs without persisted closed-period diffs are deleted 90 days after completed_at.';
COMMENT ON COLUMN billing.usage_backfill_jobs.closed_period_mode IS 'How closed billing periods are handled: refuse (reject with 409 usage_period_closed) or preview (compute deterministic expected-vs-billed diffs and park in pending_confirmation).';
COMMENT ON COLUMN billing.usage_backfill_jobs.diff_digest IS 'Canonical 32-byte SHA-256 digest over persisted closed-period diffs required for confirmation via apply.';
COMMENT ON COLUMN billing.usage_backfill_jobs.confirmed_at IS 'When a previewed closed-period backfill was confirmed and applied.';
COMMENT ON COLUMN billing.usage_backfill_jobs.discarded_at IS 'When a previewed closed-period backfill was explicitly discarded without modifying ClickHouse or invoices.';

DROP INDEX billing.usage_backfill_jobs_terminal_completed_at_idx;
CREATE INDEX usage_backfill_jobs_terminal_completed_at_idx
    ON billing.usage_backfill_jobs (merchant_id, COALESCE(completed_at, discarded_at, created_at))
    WHERE status IN ('completed', 'discarded', 'failed');

-- ---------------------------------------------------------------------------
-- billing.usage_backfill_diffs
-- ---------------------------------------------------------------------------

CREATE TABLE billing.usage_backfill_diffs (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    backfill_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    period_starts_at timestamptz NOT NULL,
    period_ends_at timestamptz NOT NULL,
    target_invoice_id uuid NOT NULL,
    billed_amount bigint NOT NULL,
    expected_amount bigint NOT NULL,
    diff_amount bigint NOT NULL CHECK (diff_amount = expected_amount - billed_amount),
    lines jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(lines) = 'array'),
    staged_events jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(staged_events) = 'array'),
    resolution text NOT NULL CHECK (resolution IN ('none', 'credit_note', 'adjustment_invoice')),
    credit_note_id uuid,
    adjustment_invoice_id uuid,
    applied_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT usage_backfill_diffs_scope_key UNIQUE (merchant_id, backfill_id, customer_id, currency, period_starts_at),
    CONSTRAINT usage_backfill_diffs_period_check CHECK (period_starts_at < period_ends_at),
    CONSTRAINT usage_backfill_diffs_backfill_fkey FOREIGN KEY (merchant_id, backfill_id) REFERENCES billing.usage_backfill_jobs (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT usage_backfill_diffs_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT usage_backfill_diffs_target_invoice_fkey FOREIGN KEY (merchant_id, target_invoice_id) REFERENCES billing.invoices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT usage_backfill_diffs_credit_note_fkey FOREIGN KEY (merchant_id, credit_note_id) REFERENCES billing.credit_notes (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT usage_backfill_diffs_adjustment_invoice_fkey FOREIGN KEY (merchant_id, adjustment_invoice_id) REFERENCES billing.invoices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT usage_backfill_diffs_resolution_sign_check CHECK (
        (resolution = 'none' AND diff_amount = 0)
        OR (resolution = 'credit_note' AND diff_amount < 0)
        OR (resolution = 'adjustment_invoice' AND diff_amount > 0)
    ),
    CONSTRAINT usage_backfill_diffs_applied_artifact_check CHECK (
        applied_at IS NULL
        OR (resolution = 'none' AND credit_note_id IS NULL AND adjustment_invoice_id IS NULL)
        OR (resolution = 'credit_note' AND credit_note_id IS NOT NULL AND adjustment_invoice_id IS NULL)
        OR (resolution = 'adjustment_invoice' AND adjustment_invoice_id IS NOT NULL AND credit_note_id IS NULL)
    )
);

COMMENT ON TABLE billing.usage_backfill_diffs IS 'Deterministic closed-period expected-vs-billed backfill diffs awaiting confirmation or already applied. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.usage_backfill_diffs.billed_amount IS 'Net usage amount previously billed for the closed period on target_invoice_id (including prior applied backfill diffs) in native units.';
COMMENT ON COLUMN billing.usage_backfill_diffs.expected_amount IS 'Re-rated expected usage amount for the closed period in native units.';
COMMENT ON COLUMN billing.usage_backfill_diffs.diff_amount IS 'Signed expected_amount - billed_amount delta in native units.';
COMMENT ON COLUMN billing.usage_backfill_diffs.lines IS 'Per-meter/cell/price breakdown of expected vs billed quantities and amounts in native units.';
COMMENT ON COLUMN billing.usage_backfill_diffs.staged_events IS 'Validated closed-period usage events held out of ClickHouse until explicit apply.';
COMMENT ON COLUMN billing.usage_backfill_diffs.resolution IS 'Financial settlement artifact for diff_amount: none (=0), credit_note (<0), or adjustment_invoice (>0).';

CREATE INDEX usage_backfill_diffs_backfill_idx
    ON billing.usage_backfill_diffs (merchant_id, backfill_id, customer_id, currency, period_starts_at);

CREATE INDEX usage_backfill_diffs_target_invoice_idx
    ON billing.usage_backfill_diffs (merchant_id, target_invoice_id);

-- ---------------------------------------------------------------------------
-- Consolidated hybrid cycle invoices
-- ---------------------------------------------------------------------------

ALTER TABLE billing.subscriptions
    ADD COLUMN consolidate_with_usage boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT subscriptions_consolidate_engine_check CHECK (
        NOT consolidate_with_usage OR collection_policy = 'engine'
    );

COMMENT ON COLUMN billing.subscriptions.consolidate_with_usage IS 'When true on an engine-owned subscription, aligned renewals attach onto the customer''s period usage invoice instead of issuing a standalone renewal invoice.';

CREATE INDEX subscriptions_consolidated_due_idx
    ON billing.subscriptions (current_period_ends_at, merchant_id, customer_id, id)
    WHERE consolidate_with_usage
      AND collection_policy = 'engine'
      AND deleted_at IS NULL
      AND NOT cancel_at_period_end
      AND status IN ('active', 'past_due')
      AND current_period_ends_at IS NOT NULL;
COMMENT ON INDEX billing.subscriptions_consolidated_due_idx IS 'Engine-owned subscriptions configured to consolidate onto usage invoices whose renewal boundary is due.';

ALTER TABLE billing.invoice_lines
    DROP CONSTRAINT invoice_lines_source_check,
    ADD CONSTRAINT invoice_lines_source_check CHECK (
        (source IS NULL) = (product_id IS NOT NULL AND ownership IS NOT NULL)
        AND (source IS NULL OR price_id IS NULL OR metered_quantity IS NOT NULL)
        AND source <> ''
        AND ("position" < 100 OR source IS NOT NULL OR subscription_id IS NOT NULL)
    );

CREATE UNIQUE INDEX invoice_lines_consolidated_sub_period_key
    ON billing.invoice_lines (merchant_id, subscription_id, subscription_item_id, price_id, service_starts_at)
    WHERE subscription_id IS NOT NULL
      AND subscription_item_id IS NOT NULL
      AND price_id IS NOT NULL
      AND service_starts_at IS NOT NULL
      AND (billing_interval_hours IS NOT NULL OR billing_interval_months IS NOT NULL);
COMMENT ON INDEX billing.invoice_lines_consolidated_sub_period_key IS 'At most one recurring cycle line per subscription item, price, and service start across invoices.';

-- ---------------------------------------------------------------------------
-- Restore balance check: allow non-usage consolidated lines on usage invoices
-- and account for credited_amount on open usage invoices
-- ---------------------------------------------------------------------------

CREATE OR REPLACE FUNCTION billing.check_billing_restore_balances(p_merchant uuid) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF p_merchant IS DISTINCT FROM billing.current_merchant_id() THEN
        RAISE EXCEPTION 'billing restore merchant mismatch' USING ERRCODE = '42501';
    END IF;
    IF EXISTS (SELECT 1 FROM billing.credit_grants g
            LEFT JOIN (SELECT grant_id, sum(amount) AS amount FROM billing.credit_transactions
                WHERE merchant_id = p_merchant GROUP BY grant_id) x ON x.grant_id = g.id
            WHERE g.merchant_id = p_merchant AND g.remaining <> COALESCE(x.amount, 0))
       OR EXISTS (SELECT 1 FROM (SELECT * FROM billing.credit_balances WHERE merchant_id = p_merchant) w
            FULL JOIN (SELECT customer_id, currency, sum(amount) AS amount,
                    (array_agg(ending_balance ORDER BY created_at DESC, id DESC))[1] AS ending
                FROM billing.credit_transactions WHERE merchant_id = p_merchant GROUP BY customer_id, currency) x
              ON x.customer_id = w.customer_id AND x.currency = w.currency
            WHERE w.customer_id IS NULL OR COALESCE(x.amount, 0) <> w.balance OR COALESCE(x.ending, 0) <> w.balance)
       OR EXISTS (SELECT 1 FROM (SELECT * FROM billing.receivables WHERE merchant_id = p_merchant) r
            FULL JOIN (SELECT customer_id, currency, sum(total - amount_paid - credited_amount) AS due FROM billing.invoices
                WHERE merchant_id = p_merchant AND origin = 'usage' AND status IN ('draft', 'open', 'uncollectible')
                GROUP BY customer_id, currency) i
              ON i.customer_id = r.customer_id AND i.currency = r.currency
            WHERE COALESCE(i.due, 0) <> COALESCE(r.amount_due, 0))
       OR EXISTS (SELECT 1 FROM billing.invoice_lines l
            JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id AND i.origin = 'usage'
            LEFT JOIN (SELECT line_id, sum(amount) AS amount FROM billing.usage_line_postings
                WHERE merchant_id = p_merchant GROUP BY line_id) p ON p.line_id = l.id
            WHERE l.merchant_id = p_merchant
              AND (l.metered_quantity IS NOT NULL OR l.usage_session_id IS NOT NULL OR l.source IN ('chargeback', 'price_drop', 'forgiven'))
              AND l.amount <> COALESCE(p.amount, 0)) THEN
        RAISE EXCEPTION 'billing restore balance integrity mismatch' USING ERRCODE = '23514';
    END IF;
END;
$$;
REVOKE ALL ON FUNCTION billing.check_billing_restore_balances(p_merchant uuid) FROM PUBLIC;
