-- Revert 0021_product_access_pure_projection_contract.up.sql.

ALTER TABLE billing.product_access
    ADD COLUMN provisional boolean NOT NULL DEFAULT false;

ALTER TABLE billing.product_access
    ALTER COLUMN provisional DROP DEFAULT;

UPDATE billing.product_access
SET source_type = 'grace'
WHERE source_type = 'book_history';

ALTER TABLE billing.product_access
    DROP CONSTRAINT product_access_source_type_check,
    ADD CONSTRAINT product_access_source_type_check
        CHECK (source_type IN ('purchase', 'subscription', 'grace', 'grant')),
    ADD CONSTRAINT product_access_provisional_check
        CHECK (NOT provisional OR source_type = 'grace');

COMMENT ON COLUMN billing.product_access.provisional IS 'Grace a book supplied a provider-owned subscription, until a read settles it: one that dates the subscription''s paid-through ends it there, or for a live subscription where its renewal grace would end (open-ended grace ends nothing); granted_ends_at keeps the book''s end.';
