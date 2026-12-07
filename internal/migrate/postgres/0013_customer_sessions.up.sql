-- Short-lived opaque browser customer sessions (csess_), SHA-256 hashed at
-- rest. Scoped strictly to /v1/me/* routes.

CREATE TABLE billing.customer_sessions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    secret_hash bytea NOT NULL CHECK (octet_length(secret_hash) = 32),
    scopes text[] COLLATE "C" NOT NULL CHECK (
        COALESCE(array_ndims(scopes), 1) = 1
        AND cardinality(scopes) BETWEEN 1 AND 3
        AND scopes <@ ARRAY['portal', 'checkout', 'read_only']::text[]
        AND NOT ('read_only' = ANY(scopes) AND cardinality(scopes) > 1)
    ),
    created_by text NOT NULL CHECK (char_length(created_by) BETWEEN 1 AND 256),
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT customer_sessions_secret_hash_key UNIQUE (secret_hash),
    FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT customer_sessions_expiry_check CHECK (expires_at > created_at)
);

COMMENT ON TABLE billing.customer_sessions IS 'Short-lived opaque browser sessions for customers on /v1/me/*; only the SHA-256 digest of the bearer secret is stored. Retention: rows are deleted 24 hours after expires_at.';
COMMENT ON COLUMN billing.customer_sessions.secret_hash IS 'SHA-256 digest of the raw csess_ bearer secret; plaintext secrets are never stored.';

CREATE INDEX customer_sessions_customer_idx ON billing.customer_sessions (merchant_id, customer_id, created_at DESC)
    WHERE revoked_at IS NULL;

CREATE INDEX customer_sessions_expires_idx ON billing.customer_sessions (expires_at, merchant_id, id);
