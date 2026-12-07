-- Trust tiers are gone: OpenRails earns no tier from what a customer paid,
-- and no catalog grant or allowance level names one. A trust system outside
-- OpenRails sets each customer's own limits.

-- A live declaration naming a tier would lose what it grants without a word:
-- apply the catalog without it first.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM billing.catalog_allowances a CROSS JOIN LATERAL jsonb_array_elements(a.levels) AS lv WHERE lv ? 'tier') THEN
        RAISE EXCEPTION 'an allowance level names a trust tier: apply the catalog without tier levels before this upgrade';
    END IF;
    IF EXISTS (SELECT 1 FROM billing.catalog_grants WHERE tier <> '' AND cardinality(entitlements) > 0) THEN
        RAISE EXCEPTION 'the catalog grants keys to a trust tier (tier_entitlements): apply the catalog without them before this upgrade';
    END IF;
END
$$;

DELETE FROM billing.catalog_grants WHERE tier <> '';
ALTER TABLE billing.catalog_grant_versions DROP CONSTRAINT catalog_grant_versions_tier_fkey;
ALTER TABLE billing.catalog_grant_versions DROP CONSTRAINT catalog_grant_versions_pkey;
ALTER TABLE billing.catalog_grant_versions DROP COLUMN tier;
ALTER TABLE billing.catalog_grant_versions ADD PRIMARY KEY (merchant_id, revision);
ALTER TABLE billing.catalog_grants DROP CONSTRAINT catalog_grants_pkey;
ALTER TABLE billing.catalog_grants DROP COLUMN tier;
ALTER TABLE billing.catalog_grants ADD PRIMARY KEY (merchant_id);
ALTER TABLE billing.catalog_grant_versions ADD CONSTRAINT catalog_grant_versions_grant_fkey
    FOREIGN KEY (merchant_id) REFERENCES billing.catalog_grants (merchant_id) ON DELETE CASCADE;
COMMENT ON TABLE billing.catalog_grants IS 'Entitlement keys a merchant grants without a product to every customer, one with no customers row included.';
COMMENT ON COLUMN billing.catalog_allowances.levels IS 'In order, each {entitlement} with its amount and optional max_rollover_amount and min_rollover_amount, in the amount''s units: the last one a customer qualifies for gives its amount, else the base.';

DROP TABLE billing.tier_changes;
ALTER TABLE billing.receivables
    DROP COLUMN assigned_tier,
    DROP COLUMN earned_tier,
    DROP COLUMN tier_next_at,
    DROP COLUMN tier_rules_generation;
COMMENT ON TABLE billing.receivables IS 'What a customer owes in one registry currency (never a merchant''s unit) and the terms it is billed on: its billing mode and credit line, its arrears billing schedule and its amount-due alert. Any writer opens it with the defaults.';

ALTER TABLE billing.merchants
    DROP COLUMN tier_rules_revision,
    DROP COLUMN tier_rules_digest,
    DROP COLUMN tier_rules_generation;
