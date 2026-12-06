-- Typed outbound webhook endpoints and delivery attempt records. Signing
-- secrets live exclusively in Vault KV, never in PostgreSQL; this table holds
-- only the non-secret last-4 display hint and rotation metadata.

CREATE TABLE billing.webhook_endpoints (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    url text NOT NULL CHECK (char_length(url) BETWEEN 8 AND 2048 AND url ~ '^https?://'),
    description text CHECK (description IS NULL OR (btrim(description) <> '' AND char_length(description) <= 500)),
    status text NOT NULL DEFAULT 'enabled' CHECK (status IN ('enabled', 'disabled')),
    event_types text[] COLLATE "C" NOT NULL CHECK (
        COALESCE(array_ndims(event_types), 1) = 1
        AND cardinality(event_types) BETWEEN 1 AND 64
        AND array_position(event_types, NULL::text) IS NULL
        AND NOT ('*' = ANY(event_types) AND cardinality(event_types) > 1)
    ),
    secret_hint text NOT NULL CHECK (char_length(secret_hint) BETWEEN 4 AND 16),
    secret_version integer NOT NULL DEFAULT 1 CHECK (secret_version >= 1),
    secret_rotated_at timestamptz,
    previous_secret_expires_at timestamptz,
    cursor_position bigint NOT NULL DEFAULT 0 CHECK (cursor_position >= 0),
    consecutive_failures integer NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    last_delivery_at timestamptz,
    last_failure_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT webhook_endpoints_rotation_check CHECK (previous_secret_expires_at IS NULL OR secret_rotated_at IS NOT NULL)
);

COMMENT ON TABLE billing.webhook_endpoints IS 'A merchant''s typed outbound webhook endpoints: destination URL, subscribed host event types, delivery cursor position and secret rotation metadata. Signing secrets live in Vault KV, never in PostgreSQL.';
COMMENT ON COLUMN billing.webhook_endpoints.secret_hint IS 'Last 4 characters of the active signing secret body for operator display; never carries secret material or the whsec_ prefix.';
COMMENT ON COLUMN billing.webhook_endpoints.cursor_position IS 'Event log stream position through which this endpoint has dispatched; initialized to eventlog_streams.position on creation so new endpoints never backfill historical events.';

CREATE INDEX webhook_endpoints_active_idx ON billing.webhook_endpoints (merchant_id, created_at DESC, id DESC)
    WHERE deleted_at IS NULL;

CREATE INDEX webhook_endpoints_enabled_idx ON billing.webhook_endpoints (merchant_id, id)
    WHERE deleted_at IS NULL AND status = 'enabled';

CREATE TABLE billing.webhook_deliveries (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    endpoint_id uuid NOT NULL,
    event_id text NOT NULL CHECK (btrim(event_id) <> '' AND char_length(event_id) <= 128),
    event_type text NOT NULL CHECK (btrim(event_type) <> '' AND char_length(event_type) <= 128),
    is_test boolean NOT NULL DEFAULT false,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'succeeded', 'failed')),
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_status_code integer CHECK (last_status_code IS NULL OR last_status_code BETWEEN 100 AND 599),
    last_error_detail text CHECK (last_error_detail IS NULL OR char_length(last_error_detail) <= 500),
    last_response_excerpt text CHECK (last_response_excerpt IS NULL OR char_length(last_response_excerpt) <= 1024),
    last_attempt_at timestamptz,
    next_retry_at timestamptz,
    delivered_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT webhook_deliveries_endpoint_fkey FOREIGN KEY (merchant_id, endpoint_id) REFERENCES billing.webhook_endpoints (merchant_id, id) ON DELETE CASCADE
);

COMMENT ON TABLE billing.webhook_deliveries IS 'Outbound webhook delivery attempts for a merchant''s webhook endpoints. Retention: rows are deleted 90 days after created_at.';

CREATE INDEX webhook_deliveries_endpoint_created_idx ON billing.webhook_deliveries (merchant_id, endpoint_id, created_at DESC, id DESC);
CREATE INDEX webhook_deliveries_retention_idx ON billing.webhook_deliveries (created_at, merchant_id, id);

ALTER TABLE billing.merchant_config_changes DROP CONSTRAINT merchant_config_changes_object_type_check;
ALTER TABLE billing.merchant_config_changes ADD CONSTRAINT merchant_config_changes_object_type_check
    CHECK (object_type IN ('product', 'price', 'meter', 'allowance', 'grant', 'merchant', 'messages', 'psp', 'custodian', 'controls', 'customer', 'webhook_endpoint'));
