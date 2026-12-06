-- Usage event amendments, voids, and backfill job tracking.
--
-- billing.usage_event_corrections is the append-only immutable audit,
-- concurrency, and idempotency ledger for PUT /v1/usage/events/{id} and
-- POST /v1/usage/events/{id}/void.
-- billing.usage_backfill_jobs tracks synchronous and asynchronous usage event
-- backfills (POST /v1/usage/backfills, GET /v1/usage/backfills/{id}).

-- Fail, and run again at the next start, rather than queue traffic behind a lock.
SET LOCAL lock_timeout = '5s';

CREATE TABLE billing.usage_event_corrections (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    root_event_id uuid NOT NULL,
    source text NOT NULL CHECK (octet_length(source) <= 255),
    external_id text NOT NULL CHECK (external_id <> '' AND octet_length(external_id) <= 255),
    customer_id uuid NOT NULL,
    revision integer NOT NULL CHECK (revision >= 1),
    action text NOT NULL CHECK (action IN ('amend', 'void')),
    reason text NOT NULL CHECK (btrim(reason) <> '' AND octet_length(reason) <= 1024),
    before_snapshot jsonb NOT NULL CHECK (jsonb_typeof(before_snapshot) = 'object'),
    after_snapshot jsonb CHECK (after_snapshot IS NULL OR jsonb_typeof(after_snapshot) = 'object'),
    neg_event_id uuid NOT NULL,
    pos_event_id uuid,
    idempotency_key text NOT NULL CHECK (btrim(idempotency_key) <> '' AND octet_length(idempotency_key) <= 255),
    request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT usage_event_corrections_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT usage_event_corrections_root_revision_key UNIQUE (merchant_id, root_event_id, revision),
    CONSTRAINT usage_event_corrections_idempotency_key UNIQUE (merchant_id, idempotency_key),
    CONSTRAINT usage_event_corrections_void_after_check CHECK ((action = 'void') = (after_snapshot IS NULL)),
    CONSTRAINT usage_event_corrections_void_pos_check CHECK ((action = 'void') = (pos_event_id IS NULL))
);

COMMENT ON TABLE billing.usage_event_corrections IS 'Append-only immutable audit, concurrency, and idempotency ledger of usage event amendments and voids. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.usage_event_corrections.root_event_id IS 'Deterministic ClickHouse event_id UUID of the original (merchant, source, external_id) usage event.';
COMMENT ON COLUMN billing.usage_event_corrections.revision IS 'Monotonic per-event correction revision starting at 1; UNIQUE (merchant_id, root_event_id, revision) fences concurrent edits.';
COMMENT ON COLUMN billing.usage_event_corrections.before_snapshot IS 'Active usage event state immediately before this correction (including charges, limits, and stated amount).';
COMMENT ON COLUMN billing.usage_event_corrections.after_snapshot IS 'Replacement usage event state after an amend; NULL for a void.';
COMMENT ON COLUMN billing.usage_event_corrections.neg_event_id IS 'Deterministic ClickHouse event_id of the sign = -1 compensating row.';
COMMENT ON COLUMN billing.usage_event_corrections.pos_event_id IS 'Deterministic ClickHouse event_id of the sign = +1 replacement row; NULL for a void.';

CREATE INDEX usage_event_corrections_customer_idx ON billing.usage_event_corrections (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX usage_event_corrections_root_idx ON billing.usage_event_corrections (merchant_id, root_event_id, revision DESC);

CREATE FUNCTION billing.guard_usage_event_correction_immutability() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'immutable billing facts in % cannot be modified', TG_TABLE_NAME USING ERRCODE = '23514';
    END IF;
    IF to_jsonb(NEW) - ARRAY['before_snapshot', 'after_snapshot'] = to_jsonb(OLD) - ARRAY['before_snapshot', 'after_snapshot']
       AND NEW.before_snapshot = OLD.before_snapshot - ARRAY['invoker', 'properties']
       AND (
           (OLD.after_snapshot IS NULL AND NEW.after_snapshot IS NULL)
           OR (OLD.after_snapshot IS NOT NULL AND NEW.after_snapshot = OLD.after_snapshot - ARRAY['invoker', 'properties'])
       ) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'immutable billing facts in % cannot be modified', TG_TABLE_NAME USING ERRCODE = '23514';
END;
$$;
COMMENT ON FUNCTION billing.guard_usage_event_correction_immutability() IS 'Keeps all usage event correction facts strictly immutable while permitting customer erasure to strip invoker and properties from before_snapshot and after_snapshot.';
REVOKE ALL ON FUNCTION billing.guard_usage_event_correction_immutability() FROM PUBLIC;

CREATE TRIGGER immutable_usage_event_corrections BEFORE DELETE OR UPDATE ON billing.usage_event_corrections
    FOR EACH ROW EXECUTE FUNCTION billing.guard_usage_event_correction_immutability();
CREATE TRIGGER immutable_usage_event_corrections_truncate BEFORE TRUNCATE ON billing.usage_event_corrections
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.usage_backfill_jobs (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    reason text NOT NULL CHECK (btrim(reason) <> '' AND octet_length(reason) <= 1024),
    status text NOT NULL CHECK (status IN ('queued', 'running', 'completed', 'failed')),
    total_events integer NOT NULL CHECK (total_events >= 1),
    accepted_count integer NOT NULL DEFAULT 0 CHECK (accepted_count >= 0),
    refused_count integer NOT NULL DEFAULT 0 CHECK (refused_count >= 0),
    refused_details jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(refused_details) = 'array'),
    idempotency_key text CHECK (idempotency_key IS NULL OR (btrim(idempotency_key) <> '' AND octet_length(idempotency_key) <= 255)),
    request_digest bytea CHECK (request_digest IS NULL OR octet_length(request_digest) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz,
    completed_at timestamptz,
    last_error text,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT usage_backfill_jobs_idempotency_pair_check CHECK ((idempotency_key IS NULL) = (request_digest IS NULL)),
    CONSTRAINT usage_backfill_jobs_counts_check CHECK (accepted_count + refused_count <= total_events)
);

COMMENT ON TABLE billing.usage_backfill_jobs IS 'Audit and status ledger of usage event backfill batches, both synchronous and asynchronous. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.usage_backfill_jobs.refused_details IS 'Per-event refusal records (index, id, status, error) in batch order.';

CREATE UNIQUE INDEX usage_backfill_jobs_idempotency_key ON billing.usage_backfill_jobs (merchant_id, idempotency_key) WHERE idempotency_key IS NOT NULL;
CREATE INDEX usage_backfill_jobs_created_idx ON billing.usage_backfill_jobs (merchant_id, created_at DESC, id DESC);
