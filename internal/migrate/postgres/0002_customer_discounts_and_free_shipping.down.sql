-- Rollback customer-attached discounts and free_shipping discount kind.

DROP TABLE IF EXISTS billing.customer_discounts;

ALTER TABLE billing.subscription_discounts
    DROP CONSTRAINT subscription_discounts_kind_terms_check,
    DROP CONSTRAINT subscription_discounts_kind_check,
    ADD CONSTRAINT subscription_discounts_kind_check CHECK (kind IN ('percent', 'fixed')),
    ADD CONSTRAINT subscription_discounts_kind_terms_check CHECK (
        (kind = 'percent' AND percent_bps IS NOT NULL AND amount IS NULL AND currency IS NULL)
        OR (kind = 'fixed' AND percent_bps IS NULL AND amount IS NOT NULL AND currency IS NOT NULL)
    );

ALTER TABLE billing.discounts
    DROP CONSTRAINT discounts_kind_terms_check,
    DROP CONSTRAINT discounts_kind_check,
    ADD CONSTRAINT discounts_kind_check CHECK (kind IN ('percent', 'fixed')),
    ADD CONSTRAINT discounts_kind_terms_check CHECK (
        (kind = 'percent' AND percent_bps IS NOT NULL AND amount IS NULL AND currency IS NULL)
        OR (kind = 'fixed' AND percent_bps IS NULL AND amount IS NOT NULL AND currency IS NOT NULL)
    );

COMMENT ON TABLE billing.discounts IS 'Reusable merchant discount definitions (percent in basis points or fixed amount in one currency) with immutable financial terms. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.discounts.percent_bps IS 'Percentage off in basis points (1..10000, where 10000 is 100%); NULL on a fixed discount.';
COMMENT ON COLUMN billing.discounts.amount IS 'Fixed discount amount in native currency units; NULL on a percent discount.';
