ALTER TABLE billing.actions ADD COLUMN dispatch_at timestamptz;
COMMENT ON COLUMN billing.actions.dispatch_at IS 'The earliest dispatch slot after a hold releases this action, on the database clock.';
COMMENT ON TABLE billing.actions IS 'Durable side-effect outbox of external operations OpenRails runs against a PSP or card vault (charge, refund, cancel, update a card), each written before it is tried, run once per idempotency key and tracked to a verified result. Retention: finished operational actions that did not move or refuse money, enroll a membership, confirm a recurring mandate, erase a saved card, register a checkout origin, or act as a durable migration/suppression guard (cancel, update, vault, vault discard, account updater, price migration release) are deleted 90 days after they last changed, except provider stops referenced by open incident items; all other actions are permanent.';

CREATE TABLE billing.incident_notice_groups (
    merchant_id uuid NOT NULL REFERENCES billing.merchants(id) ON DELETE CASCADE,
    id uuid NOT NULL DEFAULT uuidv7(),
    type text NOT NULL,
    psp_id uuid,
    cycle bigint NOT NULL CHECK (cycle > 0),
    opened_at timestamptz NOT NULL,
    open boolean NOT NULL,
    withdrawn_through bigint NOT NULL CHECK (withdrawn_through BETWEEN 0 AND cycle),
    PRIMARY KEY (merchant_id, id),
    UNIQUE NULLS NOT DISTINCT (merchant_id, type, psp_id),
    FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps(merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.incident_notice_groups IS 'The current inbox cycle and withdrawal progress of a merchant incident group.';
