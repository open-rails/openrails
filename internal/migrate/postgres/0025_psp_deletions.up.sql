CREATE TABLE billing.psp_deletions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants(id) ON DELETE CASCADE,
    psp_id uuid NOT NULL,
    key text NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    decided_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, psp_id),
    UNIQUE (merchant_id, key)
);
COMMENT ON TABLE billing.psp_deletions IS 'A deleted PSP whose configuration document is still to be destroyed: written with the row deletion, removed once the document at that revision is gone. Its document is never registered again meanwhile.';
COMMENT ON COLUMN billing.psp_deletions.key IS 'The lowercase document key of the deleted PSP.';
COMMENT ON COLUMN billing.psp_deletions.revision IS 'The document revision the deletion decided on; only that revision is destroyed.';
