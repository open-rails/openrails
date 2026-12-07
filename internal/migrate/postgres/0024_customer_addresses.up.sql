-- Customer saved addresses and default address pointer (#1651 PR 1).
-- Owner decision (2026-12-06): Customers in OpenRails can store multiple
-- addresses with a pointer to their default address (default_address_id),
-- stored strictly merchant-scoped in billing.customer_addresses.

-- Fail, and run again at the next start, rather than queue traffic behind a lock.
SET LOCAL lock_timeout = '5s';

-- Take ACCESS EXCLUSIVE lock upfront before altering billing.customers so
-- weaker locks cannot upgrade and deadlock with concurrent readers/writers.
LOCK TABLE billing.customers IN ACCESS EXCLUSIVE MODE;

CREATE TABLE billing.customer_addresses (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    label text CHECK (label IS NULL OR (label = btrim(label) AND octet_length(label) BETWEEN 1 AND 80)),
    recipient_name text NOT NULL CHECK (recipient_name = btrim(recipient_name) AND octet_length(recipient_name) BETWEEN 1 AND 200),
    phone text CHECK (phone IS NULL OR (phone = btrim(phone) AND octet_length(phone) BETWEEN 1 AND 32)),
    address jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    UNIQUE (merchant_id, customer_id, id),
    CONSTRAINT customer_addresses_customer_id_fkey FOREIGN KEY (merchant_id, customer_id)
        REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT customer_addresses_address_check CHECK (
        jsonb_typeof(address) = 'object'
        AND address - ARRAY['line1', 'line2', 'city', 'state', 'postal_code', 'country'] = '{}'::jsonb
        AND NOT jsonb_path_exists(address, 'strict $.* ? (@.type() != "string" || @ == "")')
        AND address ? 'line1'
        AND btrim(address ->> 'line1') = address ->> 'line1'
        AND octet_length(address ->> 'line1') BETWEEN 1 AND 256
        AND address ? 'country'
        AND (address ->> 'country') ~ '^[A-Z]{2}$'
    )
);

COMMENT ON TABLE billing.customer_addresses IS 'Merchant-scoped saved postal/shipping addresses for a customer; deleted on customer erasure.';
COMMENT ON COLUMN billing.customer_addresses.label IS 'Optional short label chosen by the customer or merchant (e.g. Home, Office).';
COMMENT ON COLUMN billing.customer_addresses.recipient_name IS 'Full name of the recipient at this address.';
COMMENT ON COLUMN billing.customer_addresses.phone IS 'Optional contact phone number for delivery or billing inquiries.';
COMMENT ON COLUMN billing.customer_addresses.address IS 'Structured postal address JSON object (line1, optional line2, city, state, postal_code, ISO 3166-1 alpha-2 country); non-empty strings only.';

CREATE INDEX customer_addresses_customer_created_idx
    ON billing.customer_addresses (merchant_id, customer_id, created_at, id);

ALTER TABLE billing.customers
    ADD COLUMN default_address_id uuid;

COMMENT ON COLUMN billing.customers.default_address_id IS 'Customer''s default saved address in billing.customer_addresses; cleared on address delete or customer erasure.';

ALTER TABLE billing.customers
    ADD CONSTRAINT customers_id_default_address_id_fkey
    FOREIGN KEY (merchant_id, id, default_address_id)
    REFERENCES billing.customer_addresses (merchant_id, customer_id, id)
    ON DELETE SET NULL (default_address_id)
    DEFERRABLE INITIALLY DEFERRED;
