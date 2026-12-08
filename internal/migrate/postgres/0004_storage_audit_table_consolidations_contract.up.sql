-- Consolidate catalog_grant_versions into catalog_grants, invoice_counters into
-- merchant_document_sequences, and customer_limits into customers.limits.

-- 1. Merge billing.catalog_grant_versions into billing.catalog_grants.
ALTER TABLE billing.catalog_grant_versions
    DROP CONSTRAINT catalog_grant_versions_grant_fkey;

ALTER TABLE billing.catalog_grants
    DROP CONSTRAINT catalog_grants_pkey,
    ADD COLUMN effective_from timestamptz NOT NULL DEFAULT now(),
    ADD COLUMN superseded_at timestamptz,
    ADD PRIMARY KEY (merchant_id, revision);

UPDATE billing.catalog_grants g
SET effective_from = COALESCE(
    (SELECT v.effective_from
     FROM billing.catalog_grant_versions v
     WHERE v.merchant_id = g.merchant_id AND v.revision = g.revision),
    g.created_at
);

WITH all_versions AS (
    SELECT v.merchant_id, v.revision, v.entitlements, v.effective_from
    FROM billing.catalog_grant_versions v
    JOIN billing.catalog_grants g ON g.merchant_id = v.merchant_id
    UNION ALL
    SELECT g.merchant_id, g.revision, g.entitlements, g.effective_from
    FROM billing.catalog_grants g
    WHERE NOT EXISTS (
        SELECT 1 FROM billing.catalog_grant_versions v
        WHERE v.merchant_id = g.merchant_id AND v.revision = g.revision
    )
), sequenced AS (
    SELECT merchant_id, revision, entitlements, effective_from,
           LEAD(effective_from) OVER (PARTITION BY merchant_id ORDER BY revision) AS next_effective_from
    FROM all_versions
)
INSERT INTO billing.catalog_grants (merchant_id, revision, entitlements, effective_from, superseded_at, created_at, updated_at)
SELECT s.merchant_id, s.revision, s.entitlements, s.effective_from,
       COALESCE(s.next_effective_from, s.effective_from),
       s.effective_from,
       COALESCE(s.next_effective_from, s.effective_from)
FROM sequenced s
WHERE NOT EXISTS (
    SELECT 1 FROM billing.catalog_grants g
    WHERE g.merchant_id = s.merchant_id AND g.revision = s.revision
);

CREATE UNIQUE INDEX catalog_grants_current_key
    ON billing.catalog_grants (merchant_id)
    WHERE superseded_at IS NULL;

DROP TABLE billing.catalog_grant_versions;

COMMENT ON TABLE billing.catalog_grants IS 'Each revision of the entitlement keys a merchant grants without a product to every customer, one with no customers row included. The row with superseded_at IS NULL is current; historical rows remain so allowance levels read the grants in force at each use. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.catalog_grants.effective_from IS 'When this grant revision took effect.';
COMMENT ON COLUMN billing.catalog_grants.superseded_at IS 'When a newer revision replaced this one; NULL on the merchant''s current grant row.';

-- 2. Merge billing.invoice_counters into billing.merchant_document_sequences.
ALTER TABLE billing.merchant_document_sequences
    DROP CONSTRAINT merchant_document_sequences_doc_kind_check,
    ADD CONSTRAINT merchant_document_sequences_doc_kind_check CHECK (doc_kind IN ('invoice', 'credit_note'));

INSERT INTO billing.merchant_document_sequences (merchant_id, doc_kind, next_number)
SELECT merchant_id, 'invoice', last_number + 1
FROM billing.invoice_counters
ON CONFLICT (merchant_id, doc_kind) DO NOTHING;

DROP TABLE billing.invoice_counters;

COMMENT ON COLUMN billing.merchant_document_sequences.doc_kind IS 'Document kind numbered by this sequence: invoice, credit_note.';
COMMENT ON COLUMN billing.invoices.number IS 'The invoice number, the merchant''s next from merchant_document_sequences (doc_kind = ''invoice'') when the invoice is finalized (issued open or paid), kept through paid, void and uncollectible; NULL on a draft, and on a void invoice an earlier build never numbered. Unique per merchant. Numbers an earlier build took from a schema-wide sequence keep their gaps.';

-- 3. Fold billing.customer_limits into billing.customers.limits jsonb.
ALTER TABLE billing.customers
    ADD COLUMN limits jsonb NOT NULL DEFAULT '{}'::jsonb,
    ADD CONSTRAINT customers_limits_check CHECK (
        jsonb_typeof(limits) = 'object'
        AND NOT jsonb_path_exists(limits,
            'strict $.keyvalue() ? (!(@.key like_regex "^[a-z][a-z0-9_-]{0,63}$") || @.value.type() != "number" || !(@.value.string() like_regex "^[0-9]+$") || @.value > 9223372036854775807)')
    );

COMMENT ON COLUMN billing.customers.limits IS 'A customer''s own amounts on the merchant''s limits by limit key, in native units of each limit''s form: micro-units of its meter''s unit, or its currency''s. A limit the merchant no longer declares holds nothing back.';

UPDATE billing.customers c
SET limits = agg.limits
FROM (
    SELECT merchant_id, customer_id, jsonb_object_agg(limit_key, to_jsonb(amount)) AS limits
    FROM billing.customer_limits
    GROUP BY merchant_id, customer_id
) agg
WHERE c.merchant_id = agg.merchant_id AND c.id = agg.customer_id;

DROP TABLE billing.customer_limits;
