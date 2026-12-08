-- Revert 0012_merchant_environments.up.sql.

DROP INDEX billing.merchants_paired_merchant_id_key;

DROP INDEX billing.merchants_slug_key;
CREATE UNIQUE INDEX merchants_slug_key ON billing.merchants (slug) WHERE deleted_at IS NULL;

COMMENT ON COLUMN billing.merchants.slug IS 'Public name, unique among live merchants; a renamed merchant answers only at its new name.';

ALTER TABLE billing.merchants
    DROP CONSTRAINT merchants_paired_not_self_check,
    DROP COLUMN paired_merchant_id,
    DROP COLUMN environment;
