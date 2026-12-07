-- Decoupled raw usage asynchronous rating watermarks and dead-letter failures.
--
-- billing.usage_rating_watermarks tracks each merchant's ClickHouse
-- raw_usage_events ingest watermark for openrails.usage_rating.
-- billing.usage_rating_failures records unresolvable billable raw usage events
-- (unknown customer_key, missing value_property, ambiguous currency, closed
-- billing period) so nothing is ever dropped silently.

-- Fail, and run again at the next start, rather than queue traffic behind a lock.
SET LOCAL lock_timeout = '5s';

CREATE TABLE billing.usage_rating_watermarks (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    event_type text NOT NULL CHECK (event_type <> '' AND octet_length(event_type) <= 255),
    rated_through_at timestamptz NOT NULL DEFAULT to_timestamp(0),
    rechecked_through_at timestamptz NOT NULL DEFAULT to_timestamp(0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, event_type),
    CONSTRAINT usage_rating_watermarks_order_check CHECK (rechecked_through_at <= rated_through_at)
);

COMMENT ON TABLE billing.usage_rating_watermarks IS 'Per-merchant, per-event-type ClickHouse ingest watermarks for the asynchronous raw usage rating worker.';
COMMENT ON COLUMN billing.usage_rating_watermarks.event_type IS 'Effective meter event_type whose raw_usage_events stream this watermark tracks independently.';
COMMENT ON COLUMN billing.usage_rating_watermarks.rated_through_at IS 'Upper ClickHouse ingested_at watermark through which raw_usage_events has been rated for this event_type.';
COMMENT ON COLUMN billing.usage_rating_watermarks.rechecked_through_at IS 'Upper ClickHouse ingested_at watermark through which delayed raw_usage_events inserts have been rechecked for this event_type.';

CREATE TABLE billing.usage_rating_failures (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    event_id uuid NOT NULL,
    event_type text NOT NULL CHECK (event_type <> '' AND octet_length(event_type) <= 255),
    customer_key text NOT NULL DEFAULT '' CHECK (octet_length(customer_key) <= 255),
    customer_id uuid,
    occurred_at timestamptz NOT NULL,
    code text NOT NULL CHECK (code <> '' AND octet_length(code) <= 128),
    reason text NOT NULL CHECK (reason <> '' AND octet_length(reason) <= 1024),
    attempts integer NOT NULL DEFAULT 1 CHECK (attempts >= 1),
    first_failed_at timestamptz NOT NULL DEFAULT now(),
    last_failed_at timestamptz NOT NULL DEFAULT now(),
    resolved_at timestamptz,
    PRIMARY KEY (merchant_id, event_id),
    CONSTRAINT usage_rating_failures_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT
);

COMMENT ON TABLE billing.usage_rating_failures IS 'Dead-letter audit ledger of billable raw usage events that failed asynchronous rating. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.usage_rating_failures.event_id IS 'Deterministic ClickHouse event_id UUID of the raw_usage_events row that failed rating.';
COMMENT ON COLUMN billing.usage_rating_failures.code IS 'Billing error code explaining why rating failed (for example resource_not_found, usage_value_missing, usage_period_closed, invalid_param).';
COMMENT ON COLUMN billing.usage_rating_failures.resolved_at IS 'Set when a subsequent rating pass successfully rates the event.';

CREATE INDEX usage_rating_failures_unresolved_idx ON billing.usage_rating_failures (merchant_id, last_failed_at DESC, event_id DESC) WHERE resolved_at IS NULL;
CREATE INDEX usage_rating_failures_list_idx ON billing.usage_rating_failures (merchant_id, last_failed_at DESC, event_id DESC);
CREATE INDEX usage_rating_failures_customer_idx ON billing.usage_rating_failures (merchant_id, customer_id) WHERE customer_id IS NOT NULL;
