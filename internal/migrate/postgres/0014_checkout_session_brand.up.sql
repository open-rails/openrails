-- Record the originating site brand key on checkout sessions so multi-brand
-- merchants sharing one billing book stamp customer notices with the site
-- the customer purchased on instead of always falling back to the merchant slug.

ALTER TABLE billing.checkout_sessions
    ADD COLUMN brand text CHECK (brand ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$');

COMMENT ON COLUMN billing.checkout_sessions.brand IS 'Originating site brand key recorded at checkout for customer notices; NULL falls back to the merchant slug.';
