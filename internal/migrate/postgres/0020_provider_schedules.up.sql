-- Add billing.provider_schedules: a pure read-only mirror of external recurring
-- schedules observed at PSPs (NMI, Stripe, CCBill). Engine-owned subscriptions
-- (and Solana) never appear here.

CREATE TABLE billing.provider_schedules (
    merchant_id            uuid        NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id                 uuid        NOT NULL,
    rail                   text        NOT NULL CHECK (rail IN ('nmi', 'stripe', 'ccbill')),
    rail_subscription_id   text        NOT NULL CHECK (rail_subscription_id <> ''),
    rail_subscription_key  text        GENERATED ALWAYS AS (billing.rail_subscription_key(rail, rail_subscription_id)) STORED,
    status                 text        NOT NULL CHECK (status IN ('active', 'past_due', 'paused', 'canceled', 'absent')),
    raw_status             text        CHECK (raw_status <> ''),
    remote_customer_ref    text        CHECK (remote_customer_ref <> ''),
    remote_plan_id         text        CHECK (remote_plan_id <> ''),
    remote_item_count      integer     CHECK (remote_item_count >= 0),
    amount                 bigint      CHECK (amount >= 0),
    raw_amount             text        CHECK (raw_amount <> ''),
    currency               text        CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    interval_days          integer     CHECK (interval_days > 0),
    interval_months        integer     CHECK (interval_months > 0 AND interval_months <= 1200),
    period_starts_at       timestamptz,
    next_billing_at        timestamptz,
    last_billed_at         timestamptz,
    started_at             timestamptz,
    canceled_at            timestamptz,
    cancel_kind            text        CHECK (cancel_kind IN ('user', 'merchant', 'expired', 'chargeback', 'provider', 'unknown')),
    raw_payload            jsonb       CHECK (jsonb_typeof(raw_payload) = 'object'),
    observed_at            timestamptz NOT NULL,
    observation_source     text        NOT NULL CHECK (observation_source IN ('roster', 'probe', 'webhook', 'history', 'action')),
    last_roster_seen_at    timestamptz,
    created_at             timestamptz NOT NULL DEFAULT now(),
    updated_at             timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, psp_id, rail_subscription_key),
    FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT provider_schedules_cadence_exclusive_check CHECK (NOT (interval_days IS NOT NULL AND interval_months IS NOT NULL)),
    CONSTRAINT provider_schedules_amount_currency_check CHECK (amount IS NULL OR currency IS NOT NULL)
);

COMMENT ON TABLE billing.provider_schedules IS 'Read-only mirror of external recurring schedules observed at PSPs (NMI, Stripe, CCBill); strictly empty for engine-owned subscriptions. Updated only by PSP rosters, probes, webhooks, history reads, and confirmed provider-cancel actions.';
COMMENT ON COLUMN billing.provider_schedules.rail_subscription_key IS 'Normalized identity of rail_subscription_id on its rail (billing.rail_subscription_key).';
COMMENT ON COLUMN billing.provider_schedules.status IS 'Normalized PSP schedule status: active, past_due, paused, canceled (explicit provider tombstone/stop), or absent (missing from a plausible exhaustive roster or E_NOT_FOUND on direct probe).';
COMMENT ON COLUMN billing.provider_schedules.raw_status IS 'Provider''s literal status string when stated; NULL when omitted or inferred.';
COMMENT ON COLUMN billing.provider_schedules.amount IS 'Recurring charge amount in native units (micros for fiat) when currency is known.';
COMMENT ON COLUMN billing.provider_schedules.raw_amount IS 'Verbatim major-unit decimal amount for rails whose recurring schedule omits currency (NMI).';
COMMENT ON COLUMN billing.provider_schedules.raw_payload IS 'Sanitized provider schedule record (PANs, secrets, and personal contact fields stripped) for forensics.';
COMMENT ON COLUMN billing.provider_schedules.observed_at IS 'Engine-clock instant of the latest provider observation recorded on this row.';
COMMENT ON COLUMN billing.provider_schedules.observation_source IS 'How the latest observation arrived: roster, probe, webhook, history, or action.';
COMMENT ON COLUMN billing.provider_schedules.last_roster_seen_at IS 'Engine-clock pass start of the latest exhaustive roster that included this schedule.';

CREATE INDEX provider_schedules_psp_status_idx
    ON billing.provider_schedules (merchant_id, psp_id, status);
COMMENT ON INDEX billing.provider_schedules_psp_status_idx IS 'Lists mirrored provider schedules for a PSP filtered by status.';

CREATE INDEX provider_schedules_remote_customer_idx
    ON billing.provider_schedules (merchant_id, psp_id, remote_customer_ref)
    WHERE remote_customer_ref IS NOT NULL;
COMMENT ON INDEX billing.provider_schedules_remote_customer_idx IS 'Looks up mirrored provider schedules by PSP customer/vault reference.';

CREATE INDEX provider_schedules_roster_seen_idx
    ON billing.provider_schedules (merchant_id, psp_id, last_roster_seen_at)
    WHERE status IN ('active', 'past_due', 'paused');
COMMENT ON INDEX billing.provider_schedules_roster_seen_idx IS 'Finds live mirrored schedules omitted from a plausible exhaustive roster pass.';
