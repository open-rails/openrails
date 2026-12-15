ALTER TABLE billing.duplicate_resolutions
    DROP COLUMN refunded_amount,
    DROP COLUMN refunded_at,
    DROP COLUMN status,
    DROP COLUMN updated_at;

CREATE TABLE billing.duplicate_refund_requests (
    merchant_id uuid NOT NULL,
    resolution_id uuid NOT NULL,
    idempotency_key text NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 255),
    reason text NOT NULL CHECK (octet_length(reason) BETWEEN 1 AND 1024),
    reservation_ids uuid[] NOT NULL,
    already_spent boolean NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, resolution_id, idempotency_key),
    FOREIGN KEY (merchant_id, resolution_id)
        REFERENCES billing.duplicate_resolutions (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.duplicate_refund_requests IS 'Confirmed requests to convert duplicate credit to cash, with their original refund reservations. Retention: permanent, never pruned.';

CREATE INDEX payments_duplicate_refund_resolution_idx
    ON billing.payments (merchant_id, (metadata->>'duplicate_resolution_id'))
    WHERE reversal_kind = 'refund' AND deleted_at IS NULL AND metadata ? 'duplicate_resolution_id';

ALTER TABLE billing.credit_grants
    ADD COLUMN origin_grant_id uuid,
    ADD CONSTRAINT credit_grants_origin_grant_id_fkey
        FOREIGN KEY (merchant_id, customer_id, currency, origin_grant_id)
        REFERENCES billing.credit_grants (merchant_id, customer_id, currency, id);
COMMENT ON COLUMN billing.credit_grants.origin_grant_id IS 'The original grant that funded returned credit, across any number of returns.';

CREATE INDEX credit_grants_origin_grant_idx
    ON billing.credit_grants (merchant_id, customer_id, currency, origin_grant_id)
    WHERE origin_grant_id IS NOT NULL;
