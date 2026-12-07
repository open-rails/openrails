-- Persisted Layer-2 derived MRR tables, append-only per-customer recompute
-- queue, and Layer-3 incremental rollup tables.
--
-- billing.mrr_log remains the immutable append-only source of truth. Writes
-- enqueue (merchant_id, customer_id) into billing.mrr_recompute_queue in the
-- same transaction without taking customer-wide locks. The deterministic
-- projector drains the queue per customer under a transaction-scoped advisory
-- lock, replaces the customer's Layer-2 rows, and applies exact (-old, +new)
-- compensating deltas to the Layer-3 rollups.

-- Fail, and run again at the next start, rather than queue traffic behind a lock.
SET LOCAL lock_timeout = '5s';

-- Per-customer log lookup covering all kinds (level, cancel, risk) for the projector.
CREATE INDEX mrr_log_customer_projector_idx
    ON billing.mrr_log (merchant_id, customer_id, occurred_at, id);

-- ---------------------------------------------------------------------------
-- Append-only per-customer recompute queue
-- ---------------------------------------------------------------------------

CREATE TABLE billing.mrr_recompute_queue (
    id bigserial PRIMARY KEY,
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    customer_id uuid NOT NULL,
    queued_at timestamptz NOT NULL DEFAULT now()
);
COMMENT ON TABLE billing.mrr_recompute_queue IS 'Append-only queue of customers whose mrr_log rows changed and need Layer-2/Layer-3 MRR recomputation.';

CREATE INDEX mrr_recompute_queue_merchant_customer_idx
    ON billing.mrr_recompute_queue (merchant_id, customer_id, id);
CREATE INDEX mrr_recompute_queue_merchant_id_idx
    ON billing.mrr_recompute_queue (merchant_id, id);

-- ---------------------------------------------------------------------------
-- Layer-2: Persisted per-customer derived MRR relations
-- ---------------------------------------------------------------------------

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

CREATE TABLE billing.mrr_movements (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    occurred_at timestamptz NOT NULL,
    delta bigint NOT NULL CHECK (delta <> 0),
    mrr_before bigint NOT NULL CHECK (mrr_before >= 0),
    mrr_after bigint NOT NULL CHECK (mrr_after >= 0),
    logo_delta integer NOT NULL CHECK (logo_delta IN (-1, 0, 1)),
    customer_logo_delta integer NOT NULL CHECK (customer_logo_delta IN (-1, 0, 1)),
    cohort_at timestamptz NOT NULL,
    run_started_at timestamptz,
    cause text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('new', 'expansion', 'contraction', 'churn', 'reactivation', 'correction')),
    voluntary boolean,
    scheduled boolean NOT NULL,
    PRIMARY KEY (merchant_id, id, currency)
);
COMMENT ON TABLE billing.mrr_movements IS 'Persisted customer-level MRR movements projected deterministically from billing.mrr_log.';

CREATE INDEX mrr_movements_occurred_idx
    ON billing.mrr_movements (merchant_id, occurred_at, id);
CREATE INDEX mrr_movements_customer_idx
    ON billing.mrr_movements (merchant_id, customer_id, occurred_at, id);
CREATE INDEX mrr_movements_cohort_idx
    ON billing.mrr_movements (merchant_id, cohort_at, occurred_at);

CREATE TABLE billing.mrr_movement_lines (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    id uuid NOT NULL,
    movement_id uuid,
    subscription_id uuid NOT NULL,
    subscription_item_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    product_id uuid NOT NULL,
    product_group text NOT NULL,
    price_id uuid NOT NULL,
    plan_key text NOT NULL,
    occurred_at timestamptz NOT NULL,
    mrr_before bigint NOT NULL CHECK (mrr_before >= 0),
    mrr_after bigint NOT NULL CHECK (mrr_after >= 0),
    delta bigint NOT NULL CHECK (delta <> 0),
    subscriber_delta integer NOT NULL CHECK (subscriber_delta IN (-1, 0, 1)),
    sub_run_started_at timestamptz,
    cause text NOT NULL,
    imported boolean NOT NULL,
    returned boolean NOT NULL,
    scheduled boolean NOT NULL,
    PRIMARY KEY (merchant_id, id, subscription_item_id)
);
COMMENT ON TABLE billing.mrr_movement_lines IS 'Persisted subscription-item MRR movement lines projected deterministically from billing.mrr_log.';

CREATE INDEX mrr_movement_lines_occurred_idx
    ON billing.mrr_movement_lines (merchant_id, occurred_at, id);
CREATE INDEX mrr_movement_lines_customer_idx
    ON billing.mrr_movement_lines (merchant_id, customer_id, occurred_at, id);
CREATE INDEX mrr_movement_lines_movement_idx
    ON billing.mrr_movement_lines (merchant_id, movement_id)
    WHERE movement_id IS NOT NULL;
CREATE INDEX mrr_movement_lines_product_idx
    ON billing.mrr_movement_lines (merchant_id, product_id, occurred_at);

CREATE TABLE billing.mrr_cancel_episodes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    cancel_type text NOT NULL,
    decided_at timestamptz NOT NULL,
    ends_at timestamptz NOT NULL,
    stated_at timestamptz NOT NULL,
    reversed_at timestamptz,
    has_items boolean NOT NULL,
    PRIMARY KEY (merchant_id, id)
);
COMMENT ON TABLE billing.mrr_cancel_episodes IS 'Persisted subscription cancel episodes projected deterministically from billing.mrr_log.';

CREATE INDEX mrr_cancel_episodes_decided_idx
    ON billing.mrr_cancel_episodes (merchant_id, decided_at, id);
CREATE INDEX mrr_cancel_episodes_customer_idx
    ON billing.mrr_cancel_episodes (merchant_id, customer_id);
CREATE INDEX mrr_cancel_episodes_sub_idx
    ON billing.mrr_cancel_episodes (merchant_id, subscription_id, decided_at);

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

-- ---------------------------------------------------------------------------
-- Layer-3: Incremental UTC hourly rollups, daily checkpoints, cohorts, retention
-- ---------------------------------------------------------------------------

CREATE TABLE billing.mrr_rollup_hourly (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    product_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    bucket_at timestamptz NOT NULL,
    mrr_delta bigint NOT NULL DEFAULT 0,
    logo_delta bigint NOT NULL DEFAULT 0,
    customer_logo_delta bigint NOT NULL DEFAULT 0,
    new_mrr bigint NOT NULL DEFAULT 0,
    expansion_mrr bigint NOT NULL DEFAULT 0,
    contraction_mrr bigint NOT NULL DEFAULT 0,
    churn_mrr bigint NOT NULL DEFAULT 0,
    reactivation_mrr bigint NOT NULL DEFAULT 0,
    correction_mrr bigint NOT NULL DEFAULT 0,
    new_logos bigint NOT NULL DEFAULT 0,
    reactivation_logos bigint NOT NULL DEFAULT 0,
    churn_logos bigint NOT NULL DEFAULT 0,
    correction_logos bigint NOT NULL DEFAULT 0,
    voluntary_churn_logos bigint NOT NULL DEFAULT 0,
    involuntary_churn_logos bigint NOT NULL DEFAULT 0,
    chargeback_churn_logos bigint NOT NULL DEFAULT 0,
    unknown_churn_logos bigint NOT NULL DEFAULT 0,
    scheduled_churn_mrr bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (merchant_id, currency, product_id, psp_id, bucket_at)
);
COMMENT ON TABLE billing.mrr_rollup_hourly IS 'UTC 1-hour additive MRR deltas keyed by (merchant_id, currency, product_id, psp_id, bucket_at); all-zero UUID sentinel denotes all products or all PSPs.';

CREATE INDEX mrr_rollup_hourly_scope_bucket_idx
    ON billing.mrr_rollup_hourly (merchant_id, product_id, psp_id, bucket_at);

CREATE TABLE billing.mrr_checkpoint_daily (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    product_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    day_utc date NOT NULL,
    mrr bigint NOT NULL DEFAULT 0,
    logos bigint NOT NULL DEFAULT 0,
    customer_logos bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (merchant_id, currency, product_id, psp_id, day_utc)
);
COMMENT ON TABLE billing.mrr_checkpoint_daily IS 'Cumulative MRR and subscriber snapshots at 00:00 UTC of day_utc (sum of mrr_rollup_hourly strictly before day_utc 00:00 UTC).';

CREATE INDEX mrr_checkpoint_daily_scope_day_idx
    ON billing.mrr_checkpoint_daily (merchant_id, product_id, psp_id, day_utc DESC);

CREATE TABLE billing.mrr_checkpoint_watermark (
    merchant_id uuid PRIMARY KEY REFERENCES billing.merchants (id) ON DELETE CASCADE,
    dirty_from date,
    checkpoint_through date,
    projected_through_id bigint NOT NULL DEFAULT 0,
    max_log_occurred_at timestamptz,
    backfill_cursor uuid,
    backfilled_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now()
);
COMMENT ON TABLE billing.mrr_checkpoint_watermark IS 'Per-merchant MRR projector watermark tracking backfill status, dirty checkpoint start date, queue progress, and max projected mrr_log occurred_at.';

CREATE TABLE billing.mrr_cohort_monthly (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    product_id uuid NOT NULL,
    cohort_month date NOT NULL,
    activity_month date NOT NULL,
    cohort_members bigint NOT NULL DEFAULT 0,
    mrr_delta bigint NOT NULL DEFAULT 0,
    logo_delta bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (merchant_id, currency, product_id, cohort_month, activity_month),
    CONSTRAINT mrr_cohort_monthly_order_check CHECK (activity_month >= cohort_month)
);
COMMENT ON TABLE billing.mrr_cohort_monthly IS 'UTC monthly cohort retention deltas keyed by (merchant_id, currency, product_id, cohort_month, activity_month); all-zero UUID product_id denotes all products.';

CREATE INDEX mrr_cohort_monthly_scope_cohort_idx
    ON billing.mrr_cohort_monthly (merchant_id, product_id, cohort_month, activity_month);

CREATE TABLE billing.mrr_retention_monthly (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    product_id uuid NOT NULL,
    month_utc date NOT NULL,
    base_mrr_drop bigint NOT NULL DEFAULT 0,
    base_mrr_lost bigint NOT NULL DEFAULT 0,
    base_mrr_corrected bigint NOT NULL DEFAULT 0,
    base_pruned bigint NOT NULL DEFAULT 0,
    churned_voluntary bigint NOT NULL DEFAULT 0,
    churned_involuntary bigint NOT NULL DEFAULT 0,
    churned_chargeback bigint NOT NULL DEFAULT 0,
    churned_unknown bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (merchant_id, currency, product_id, month_utc)
);
COMMENT ON TABLE billing.mrr_retention_monthly IS 'UTC monthly opening-base retention and churn deltas (NRR/GRR/subscriber churn) keyed by (merchant_id, currency, product_id, month_utc); all-zero UUID product_id denotes all products.';

CREATE INDEX mrr_retention_monthly_scope_month_idx
    ON billing.mrr_retention_monthly (merchant_id, product_id, month_utc);
