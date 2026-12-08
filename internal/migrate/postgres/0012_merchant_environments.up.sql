-- Add firewalled live/test environments and paired merchant links to
-- billing.merchants so each merchant's live and test books are distinct
-- merchant IDs sharing one slug.

ALTER TABLE billing.merchants
    ADD COLUMN environment text NOT NULL DEFAULT 'live'
        CONSTRAINT merchants_environment_check CHECK (environment IN ('live', 'test')),
    ADD COLUMN paired_merchant_id uuid
        REFERENCES billing.merchants (id) ON DELETE SET NULL,
    ADD CONSTRAINT merchants_paired_not_self_check CHECK (paired_merchant_id IS NULL OR paired_merchant_id <> id);

COMMENT ON COLUMN billing.merchants.environment IS 'The merchant book''s money environment: live (real money) or test (firewalled test/sandbox/devnet book).';
COMMENT ON COLUMN billing.merchants.paired_merchant_id IS 'The paired twin book in the other environment (live <-> test) sharing this merchant''s slug; NULL when unpaired.';
COMMENT ON COLUMN billing.merchants.slug IS 'Public name, unique per environment among active merchants; a renamed merchant answers only at its new name.';

CREATE UNIQUE INDEX merchants_paired_merchant_id_key ON billing.merchants (paired_merchant_id)
    WHERE paired_merchant_id IS NOT NULL;

DROP INDEX billing.merchants_slug_key;
CREATE UNIQUE INDEX merchants_slug_key ON billing.merchants (slug, environment) WHERE deleted_at IS NULL;
