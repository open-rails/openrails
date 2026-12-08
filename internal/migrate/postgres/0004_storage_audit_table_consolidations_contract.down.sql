-- Rollback catalog_grant_versions, invoice_counters, and customer_limits consolidations.

-- 3. Restore billing.customer_limits from billing.customers.limits.
CREATE TABLE billing.customer_limits (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    limit_key text NOT NULL CHECK (limit_key ~ '^[a-z][a-z0-9_-]{0,63}$'),
    amount bigint NOT NULL CHECK (amount >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, limit_key),
    CONSTRAINT customer_limits_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.customer_limits IS 'A customer''s own amount on one of the merchant''s limits (merchant configuration limits), in native units of the limit''s form: micro-units of its meter''s unit, or its currency''s. A limit the merchant no longer declares holds nothing back.';

INSERT INTO billing.customer_limits (merchant_id, customer_id, limit_key, amount)
SELECT c.merchant_id, c.id, e.key, e.value::bigint
FROM billing.customers c
CROSS JOIN LATERAL jsonb_each_text(c.limits) AS e(key, value)
WHERE c.limits <> '{}'::jsonb;

ALTER TABLE billing.customers
    DROP CONSTRAINT customers_limits_check,
    DROP COLUMN limits;

-- 2. Restore billing.invoice_counters from billing.merchant_document_sequences.
CREATE TABLE billing.invoice_counters (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    last_number bigint NOT NULL CHECK (last_number >= 0),
    PRIMARY KEY (merchant_id)
);
COMMENT ON TABLE billing.invoice_counters IS 'Each merchant''s invoice numbering, created by its first invoice. Finalizing an invoice takes the next number under this row''s lock, held until its transaction ends: a merchant''s numbers follow one another in commit order, and a rolled-back finalization takes none.';
COMMENT ON COLUMN billing.invoice_counters.last_number IS 'The last number issued; every numbered invoice of the merchant is at most this.';

INSERT INTO billing.invoice_counters (merchant_id, last_number)
SELECT merchant_id, next_number - 1
FROM billing.merchant_document_sequences
WHERE doc_kind = 'invoice';

DELETE FROM billing.merchant_document_sequences
WHERE doc_kind = 'invoice';

ALTER TABLE billing.merchant_document_sequences
    DROP CONSTRAINT merchant_document_sequences_doc_kind_check,
    ADD CONSTRAINT merchant_document_sequences_doc_kind_check CHECK (doc_kind IN ('credit_note'));

COMMENT ON COLUMN billing.merchant_document_sequences.doc_kind IS 'Document kind numbered by this sequence: credit_note.';
COMMENT ON COLUMN billing.invoices.number IS 'The invoice number, the merchant''s next from invoice_counters when the invoice is finalized (issued open or paid), kept through paid, void and uncollectible; NULL on a draft, and on a void invoice an earlier build never numbered. Unique per merchant. Numbers an earlier build took from a schema-wide sequence keep their gaps.';

-- 1. Restore billing.catalog_grant_versions from billing.catalog_grants.
CREATE TABLE billing.catalog_grant_versions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    revision bigint NOT NULL CHECK (revision >= 1),
    entitlements text[] COLLATE "C" NOT NULL,
    effective_from timestamptz NOT NULL,
    PRIMARY KEY (merchant_id, revision)
);
COMMENT ON TABLE billing.catalog_grant_versions IS 'Each revision of a catalog grant: the keys it granted from effective_from until the next. Allowance levels read the grants in force at each use, so a grant applies from when it was made, never before. Retention: permanent, never pruned.';

INSERT INTO billing.catalog_grant_versions (merchant_id, revision, entitlements, effective_from)
SELECT merchant_id, revision, entitlements, effective_from
FROM billing.catalog_grants;

DELETE FROM billing.catalog_grants
WHERE superseded_at IS NOT NULL;

DROP INDEX billing.catalog_grants_current_key;

ALTER TABLE billing.catalog_grants
    DROP CONSTRAINT catalog_grants_pkey,
    DROP COLUMN superseded_at,
    DROP COLUMN effective_from,
    ADD PRIMARY KEY (merchant_id);

ALTER TABLE billing.catalog_grant_versions
    ADD CONSTRAINT catalog_grant_versions_grant_fkey
    FOREIGN KEY (merchant_id) REFERENCES billing.catalog_grants (merchant_id) ON DELETE CASCADE;

COMMENT ON TABLE billing.catalog_grants IS 'Entitlement keys a merchant grants without a product to every customer, one with no customers row included.';
