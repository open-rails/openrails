-- Opt-in deployment-global customer profiles ("Shop Pay" model) sibling schema.
-- Migrated ONLY when cross-merchant network profiles are explicitly enabled.
-- {{schema}} is rendered to the configured sibling schema (default: billing_network).
--
-- Hard isolation guardrails:
--   * Zero cross-schema foreign keys into billing.*.
--   * Saved addresses and saved payment methods strictly require a claimed profile
--     (enforced by Store guards + profile default-pointer constraints).
--   * Per-merchant customer_links mint distinct random customer_id UUIDs so
--     merchants cannot correlate shoppers across stores.

CREATE SCHEMA IF NOT EXISTS {{schema}};

CREATE TABLE {{schema}}.profiles (
    id uuid PRIMARY KEY,
    issuer text NOT NULL CHECK (btrim(issuer) <> ''),
    tenant_id uuid NOT NULL,
    subject uuid,
    email text CHECK (email IS NULL OR btrim(email) <> ''),
    phone text CHECK (phone IS NULL OR btrim(phone) <> ''),
    full_name text CHECK (full_name IS NULL OR btrim(full_name) <> ''),
    default_address_id uuid,
    default_payment_method_id uuid,
    terms_version text CHECK (terms_version IS NULL OR btrim(terms_version) <> ''),
    claimed_at timestamptz,
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'deleting', 'deleted')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK ((claimed_at IS NULL) = (subject IS NULL)),
    CHECK (claimed_at IS NOT NULL OR (default_address_id IS NULL AND default_payment_method_id IS NULL))
);

CREATE UNIQUE INDEX profiles_claimed_subject_uidx
    ON {{schema}}.profiles (issuer, tenant_id, subject)
    WHERE subject IS NOT NULL;

CREATE UNIQUE INDEX profiles_unclaimed_email_uidx
    ON {{schema}}.profiles (issuer, tenant_id, lower(email))
    WHERE claimed_at IS NULL AND email IS NOT NULL;

COMMENT ON TABLE {{schema}}.profiles IS 'Deployment-global customer profiles in the opt-in network schema. Unclaimed guest rows have subject IS NULL and claimed_at IS NULL.';

CREATE TABLE {{schema}}.addresses (
    profile_id uuid NOT NULL REFERENCES {{schema}}.profiles (id) ON DELETE CASCADE,
    id uuid NOT NULL,
    label text NOT NULL DEFAULT '' CHECK (char_length(label) <= 64),
    recipient_name text NOT NULL DEFAULT '' CHECK (char_length(recipient_name) <= 255),
    phone text NOT NULL DEFAULT '' CHECK (char_length(phone) <= 64),
    address jsonb NOT NULL CHECK (
        jsonb_typeof(address) = 'object'
        AND (address - ARRAY['line1', 'line2', 'city', 'state', 'postal_code', 'country']) = '{}'::jsonb
        AND jsonb_typeof(address->'line1') = 'string'
        AND btrim(address->>'line1') <> ''
        AND jsonb_typeof(address->'country') = 'string'
        AND (address->>'country') ~ '^[A-Z]{2}$'
    ),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (profile_id, id)
);

CREATE INDEX addresses_profile_created_idx
    ON {{schema}}.addresses (profile_id, created_at ASC, id ASC);

ALTER TABLE {{schema}}.profiles
    ADD CONSTRAINT profiles_default_address_fk
    FOREIGN KEY (id, default_address_id)
    REFERENCES {{schema}}.addresses (profile_id, id)
    ON DELETE SET NULL (default_address_id)
    DEFERRABLE INITIALLY DEFERRED;

COMMENT ON TABLE {{schema}}.addresses IS 'Saved shipping/billing addresses owned by a claimed network profile.';

CREATE TABLE {{schema}}.payment_methods (
    profile_id uuid NOT NULL REFERENCES {{schema}}.profiles (id) ON DELETE CASCADE,
    id uuid NOT NULL,
    vault_namespace text NOT NULL CHECK (btrim(vault_namespace) <> ''),
    vault_token_ref text CHECK (vault_token_ref IS NULL OR btrim(vault_token_ref) <> ''),
    token_ref_hash text CHECK (token_ref_hash IS NULL OR token_ref_hash ~ '^[0-9a-f]{64}$'),
    card_brand text NOT NULL DEFAULT '',
    card_last4 text NOT NULL DEFAULT '' CHECK (card_last4 = '' OR card_last4 ~ '^[0-9]{4}$'),
    card_exp_month smallint NOT NULL DEFAULT 0 CHECK (card_exp_month = 0 OR card_exp_month BETWEEN 1 AND 12),
    card_exp_year smallint NOT NULL DEFAULT 0 CHECK (card_exp_year = 0 OR card_exp_year BETWEEN 2000 AND 9999),
    fingerprint text NOT NULL DEFAULT '',
    billing_details jsonb CHECK (billing_details IS NULL OR jsonb_typeof(billing_details) = 'object'),
    terms_version text NOT NULL DEFAULT '',
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'removing', 'removed')),
    created_at timestamptz NOT NULL DEFAULT now(),
    removed_at timestamptz,
    PRIMARY KEY (profile_id, id),
    UNIQUE (vault_namespace, token_ref_hash),
    CHECK ((status = 'removed') = (vault_token_ref IS NULL)),
    CHECK ((status = 'removed') = (token_ref_hash IS NULL)),
    CHECK ((status = 'removed') = (billing_details IS NULL)),
    CHECK ((status = 'removed') = (removed_at IS NOT NULL))
);

CREATE INDEX payment_methods_profile_created_idx
    ON {{schema}}.payment_methods (profile_id, created_at ASC, id ASC)
    WHERE status <> 'removed';

ALTER TABLE {{schema}}.profiles
    ADD CONSTRAINT profiles_default_payment_method_fk
    FOREIGN KEY (id, default_payment_method_id)
    REFERENCES {{schema}}.payment_methods (profile_id, id)
    ON DELETE SET NULL (default_payment_method_id)
    DEFERRABLE INITIALLY DEFERRED;

COMMENT ON TABLE {{schema}}.payment_methods IS 'Network-vaulted payment methods owned by a claimed profile. Removed methods clear vault_token_ref, token_ref_hash, and billing_details.';

CREATE TABLE {{schema}}.customer_links (
    id uuid PRIMARY KEY,
    profile_id uuid NOT NULL REFERENCES {{schema}}.profiles (id) ON DELETE CASCADE,
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    method text NOT NULL CHECK (method IN ('checkout', 'connect', 'sign_in')),
    terms_version text NOT NULL DEFAULT '',
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'revoked')),
    linked_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz,
    revoked_by text CHECK (revoked_by IS NULL OR revoked_by IN ('customer', 'account_deleted', 'merchant_left', 'merchant_erased')),
    CHECK ((status = 'revoked') = (revoked_at IS NOT NULL AND revoked_by IS NOT NULL))
);

CREATE UNIQUE INDEX customer_links_active_profile_merchant_uidx
    ON {{schema}}.customer_links (profile_id, merchant_id)
    WHERE status = 'active';

CREATE UNIQUE INDEX customer_links_active_merchant_customer_uidx
    ON {{schema}}.customer_links (merchant_id, customer_id)
    WHERE status = 'active';

CREATE INDEX customer_links_profile_linked_idx
    ON {{schema}}.customer_links (profile_id, linked_at ASC, id ASC);

COMMENT ON TABLE {{schema}}.customer_links IS 'Explicit per-merchant customer links with zero cross-schema foreign keys into billing.customers.';

CREATE TABLE {{schema}}.provisioned_methods (
    profile_id uuid NOT NULL,
    network_payment_method_id uuid NOT NULL,
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    payment_method_id uuid NOT NULL,
    removed boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    removed_at timestamptz,
    PRIMARY KEY (profile_id, network_payment_method_id, merchant_id, payment_method_id),
    FOREIGN KEY (profile_id, network_payment_method_id)
        REFERENCES {{schema}}.payment_methods (profile_id, id)
        ON DELETE CASCADE,
    CHECK (removed = (removed_at IS NOT NULL))
);

CREATE INDEX provisioned_methods_merchant_active_idx
    ON {{schema}}.provisioned_methods (merchant_id, customer_id)
    WHERE NOT removed;

CREATE INDEX provisioned_methods_network_pm_active_idx
    ON {{schema}}.provisioned_methods (profile_id, network_payment_method_id)
    WHERE NOT removed;

COMMENT ON TABLE {{schema}}.provisioned_methods IS 'Tracks merchant-scoped billing.payment_methods provisioned from network cards, with zero cross-schema foreign keys into billing.payment_methods.';
