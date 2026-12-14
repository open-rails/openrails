-- Append-only causal fact log for subscriptions and immutable provider schedule
-- observations, with deterministic backfill from existing subscription and
-- provider schedule rows.

CREATE TABLE billing.subscription_facts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    fact_type text NOT NULL CHECK (
        fact_type IN (
            'opening_agreement',
            'import_declared',
            'provider_read_settled',
            'provider_terms_observed',
            'plan_changed',
            'scheduled_change_set',
            'scheduled_change_canceled',
            'scheduled_change_applied',
            'cancel_requested',
            'resume_requested',
            'reinstate_requested',
            'payment_method_updated',
            'recurring_agreement_restored',
            'card_advice_observed',
            'renewal_skipped',
            'collection_resumed',
            'renewal_reanchored',
            'renewal_missed',
            'nmi_pass_over',
            'takeover_completed',
            'terminal_hold_recorded',
            'notice_disputed',
            'schedule_bound',
            'pruned'
        )
    ),
    effective_at timestamptz NOT NULL,
    observed_at timestamptz NOT NULL DEFAULT now(),
    tx_xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
    dedupe_key text NOT NULL CHECK (octet_length(dedupe_key) BETWEEN 1 AND 512),
    source text NOT NULL CHECK (
        source IN (
            'checkout',
            'api',
            'user',
            'admin',
            'staff',
            'system',
            'import',
            'provider',
            'webhook',
            'roster',
            'probe',
            'history',
            'action'
        )
    ),
    actor text CHECK (actor <> ''),
    executor text CHECK (executor <> ''),
    operation_id uuid,
    end_reason text CHECK (
        end_reason IN (
            'user',
            'merchant',
            'dunning_exhausted',
            'unpaid_cutoff',
            'provider_ended',
            'chargeback',
            'refund',
            'upgrade',
            'abandoned',
            'unknown'
        )
    ),
    immediate boolean,
    certainty_leg text CHECK (
        certainty_leg IN (
            'provider_confirmed_dead',
            'non_retryable_decline',
            'dunning_exhausted',
            'resume_cutoff',
            'provider_paused'
        )
    ),
    reason text CHECK (reason <> ''),
    price_id uuid,
    product_id uuid,
    subscription_item_id uuid,
    payment_method_id uuid,
    invoice_id uuid,
    payment_id uuid,
    action_id uuid,
    import_id uuid,
    payload jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(payload) = 'object'),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_facts_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id)
        REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_price_id_fkey FOREIGN KEY (merchant_id, price_id)
        REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_product_id_fkey FOREIGN KEY (merchant_id, product_id)
        REFERENCES billing.products (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_subscription_item_id_fkey FOREIGN KEY (merchant_id, subscription_id, subscription_item_id)
        REFERENCES billing.subscription_items (merchant_id, subscription_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id)
        REFERENCES billing.payment_methods (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_invoice_id_fkey FOREIGN KEY (merchant_id, invoice_id)
        REFERENCES billing.invoices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_payment_id_fkey FOREIGN KEY (merchant_id, payment_id)
        REFERENCES billing.payments (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_cancel_requested_check CHECK (
        fact_type <> 'cancel_requested' OR (end_reason IS NOT NULL AND immediate IS NOT NULL)
    )
);

COMMENT ON TABLE billing.subscription_facts IS 'Append-only causal fact log for subscriptions: opening agreements, declarations, decisions, provider settlements, term updates, card updates, and holds from which subscription state is derived. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.subscription_facts.effective_at IS 'Causal domain instant when this fact took effect.';
COMMENT ON COLUMN billing.subscription_facts.observed_at IS 'Engine-clock instant when OpenRails observed and recorded this fact.';
COMMENT ON COLUMN billing.subscription_facts.tx_xid IS 'PostgreSQL transaction id (pg_current_xact_id()) grouping same-transaction subscription facts.';
COMMENT ON COLUMN billing.subscription_facts.dedupe_key IS 'Per-(merchant, subscription, fact_type) idempotency key preventing duplicate fact appends.';
COMMENT ON COLUMN billing.subscription_facts.action_id IS 'Provenance pointer to the billing.actions row that produced this fact; intentionally un-constrained so finished operational actions remain prunable.';
COMMENT ON COLUMN billing.subscription_facts.import_id IS 'Provenance pointer to the billing.imports row that produced this fact; intentionally un-constrained so roster imports remain deletable and excluded from merchant archives.';

CREATE UNIQUE INDEX subscription_facts_dedupe_key
    ON billing.subscription_facts (merchant_id, subscription_id, fact_type, dedupe_key);
CREATE INDEX subscription_facts_sub_effective_idx
    ON billing.subscription_facts (merchant_id, subscription_id, effective_at, id);

CREATE TABLE billing.provider_schedule_observations (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    psp_id uuid NOT NULL,
    rail text NOT NULL CHECK (rail IN ('nmi', 'stripe', 'ccbill')),
    rail_subscription_id text NOT NULL CHECK (rail_subscription_id <> ''),
    rail_subscription_key text GENERATED ALWAYS AS (billing.rail_subscription_key(rail, rail_subscription_id)) STORED,
    status text NOT NULL CHECK (status IN ('active', 'past_due', 'paused', 'canceled', 'absent')),
    raw_status text CHECK (raw_status <> ''),
    remote_customer_ref text CHECK (remote_customer_ref <> ''),
    remote_plan_id text CHECK (remote_plan_id <> ''),
    remote_item_count integer CHECK (remote_item_count >= 0),
    amount bigint CHECK (amount >= 0),
    raw_amount text CHECK (raw_amount <> ''),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    interval_days integer CHECK (interval_days > 0),
    interval_months integer CHECK (interval_months > 0 AND interval_months <= 1200),
    period_starts_at timestamptz,
    next_billing_at timestamptz,
    last_billed_at timestamptz,
    started_at timestamptz,
    canceled_at timestamptz,
    end_reason text CHECK (
        end_reason IN (
            'user',
            'merchant',
            'dunning_exhausted',
            'unpaid_cutoff',
            'provider_ended',
            'chargeback',
            'refund',
            'upgrade',
            'abandoned',
            'unknown'
        )
    ),
    observed_at timestamptz NOT NULL,
    observation_source text NOT NULL CHECK (
        observation_source IN ('roster', 'probe', 'webhook', 'history', 'action', 'migration')
    ),
    exhaustive_roster boolean NOT NULL DEFAULT false,
    state_digest bytea NOT NULL CHECK (octet_length(state_digest) = 32),
    recorded_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT provider_schedule_observations_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail)
        REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT provider_schedule_observations_cadence_exclusive_check CHECK (
        NOT (interval_days IS NOT NULL AND interval_months IS NOT NULL)
    ),
    CONSTRAINT provider_schedule_observations_amount_currency_check CHECK (
        amount IS NULL OR currency IS NOT NULL
    ),
    CONSTRAINT provider_schedule_observations_exhaustive_roster_check CHECK (
        NOT exhaustive_roster OR observation_source = 'roster'
    )
);

COMMENT ON TABLE billing.provider_schedule_observations IS 'Append-only log of external recurring schedule observations from PSP rosters, probes, webhooks, history reads, and confirmed provider actions. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.provider_schedule_observations.rail_subscription_key IS 'Normalized identity of rail_subscription_id on its rail (billing.rail_subscription_key).';
COMMENT ON COLUMN billing.provider_schedule_observations.exhaustive_roster IS 'True when this observation came from a plausible exhaustive roster pass.';
COMMENT ON COLUMN billing.provider_schedule_observations.state_digest IS 'SHA-256 digest of the observed schedule state fields used for state-change deduplication.';

CREATE INDEX provider_schedule_observations_key_observed_idx
    ON billing.provider_schedule_observations (merchant_id, psp_id, rail_subscription_key, observed_at, id);
CREATE UNIQUE INDEX provider_schedule_observations_once_key
    ON billing.provider_schedule_observations (merchant_id, psp_id, rail_subscription_key, observation_source, observed_at, state_digest);

-- Deterministic backfill from pre-existing subscription and provider schedule rows.

INSERT INTO billing.subscription_facts (
    merchant_id,
    subscription_id,
    fact_type,
    effective_at,
    observed_at,
    dedupe_key,
    source,
    price_id,
    product_id,
    payment_method_id,
    payload
)
SELECT
    s.merchant_id,
    s.id,
    'opening_agreement',
    COALESCE(s.started_at, s.created_at),
    s.created_at,
    'migration:0009:opening',
    'system',
    s.price_id,
    s.product_id,
    s.payment_method_id,
    jsonb_strip_nulls(jsonb_build_object(
        'collection_policy', s.collection_policy,
        'price_id', s.price_id,
        'product_id', s.product_id,
        'quantity', s.quantity,
        'started_at', s.started_at,
        'current_period_starts_at', s.current_period_starts_at,
        'current_period_ends_at', s.current_period_ends_at,
        'calendar_anchor_at', s.calendar_anchor_at,
        'access_duration_hours_snapshot', s.access_duration_hours_snapshot,
        'provider_access_default_snapshot', s.provider_access_default_snapshot,
        'rail_subscription_id', s.rail_subscription_id,
        'provider_read_at', s.provider_read_at
    ))
FROM billing.subscriptions s
ORDER BY s.merchant_id, s.created_at, s.id
ON CONFLICT (merchant_id, subscription_id, fact_type, dedupe_key) DO NOTHING;

INSERT INTO billing.subscription_facts (
    merchant_id,
    subscription_id,
    fact_type,
    effective_at,
    observed_at,
    dedupe_key,
    source,
    end_reason,
    immediate,
    payload
)
SELECT
    s.merchant_id,
    s.id,
    'cancel_requested',
    COALESCE(s.canceled_at, s.ended_at, s.updated_at),
    COALESCE(s.canceled_at, s.updated_at),
    'migration:0009:cancel',
    'system',
    s.end_reason,
    COALESCE(s.ended_at IS NOT NULL AND s.current_period_ends_at IS NOT NULL AND s.ended_at < s.current_period_ends_at, false),
    jsonb_strip_nulls(jsonb_build_object(
        'ended_at', s.ended_at,
        'canceled_at', s.canceled_at,
        'cancel_at_period_end', s.cancel_at_period_end
    ))
FROM billing.subscriptions s
WHERE s.status = 'ended' OR s.cancel_at_period_end
ORDER BY s.merchant_id, s.updated_at, s.id
ON CONFLICT (merchant_id, subscription_id, fact_type, dedupe_key) DO NOTHING;

INSERT INTO billing.provider_schedule_observations (
    merchant_id,
    psp_id,
    rail,
    rail_subscription_id,
    status,
    raw_status,
    remote_customer_ref,
    remote_plan_id,
    remote_item_count,
    amount,
    raw_amount,
    currency,
    interval_days,
    interval_months,
    period_starts_at,
    next_billing_at,
    last_billed_at,
    started_at,
    canceled_at,
    end_reason,
    observed_at,
    observation_source,
    exhaustive_roster,
    state_digest,
    recorded_at
)
SELECT
    ps.merchant_id,
    ps.psp_id,
    ps.rail,
    ps.rail_subscription_id,
    ps.status,
    ps.raw_status,
    ps.remote_customer_ref,
    ps.remote_plan_id,
    ps.remote_item_count,
    ps.amount,
    ps.raw_amount,
    ps.currency,
    ps.interval_days,
    ps.interval_months,
    ps.period_starts_at,
    ps.next_billing_at,
    ps.last_billed_at,
    ps.started_at,
    ps.canceled_at,
    ps.end_reason,
    ps.observed_at,
    'migration',
    false,
    sha256(convert_to(concat_ws('|',
        ps.status,
        COALESCE(ps.raw_status, ''),
        COALESCE(ps.remote_customer_ref, ''),
        COALESCE(ps.remote_plan_id, ''),
        COALESCE(ps.remote_item_count::text, ''),
        COALESCE(ps.amount::text, ''),
        COALESCE(ps.raw_amount, ''),
        COALESCE(ps.currency, ''),
        COALESCE(ps.interval_days::text, ''),
        COALESCE(ps.interval_months::text, ''),
        COALESCE(to_char(ps.period_starts_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), ''),
        COALESCE(to_char(ps.next_billing_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), ''),
        COALESCE(to_char(ps.last_billed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), ''),
        COALESCE(to_char(ps.started_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), ''),
        COALESCE(to_char(ps.canceled_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), ''),
        COALESCE(ps.end_reason, '')
    ), 'UTF8')),
    ps.updated_at
FROM billing.provider_schedules ps
ORDER BY ps.merchant_id, ps.psp_id, ps.observed_at, ps.rail_subscription_key
ON CONFLICT (merchant_id, psp_id, rail_subscription_key, observation_source, observed_at, state_digest) DO NOTHING;

CREATE TRIGGER immutable_subscription_facts BEFORE DELETE OR UPDATE ON billing.subscription_facts
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_subscription_facts_truncate BEFORE TRUNCATE ON billing.subscription_facts
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TRIGGER immutable_provider_schedule_observations BEFORE DELETE OR UPDATE ON billing.provider_schedule_observations
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_provider_schedule_observations_truncate BEFORE TRUNCATE ON billing.provider_schedule_observations
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
