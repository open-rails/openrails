-- OpenRails PostgreSQL schema. Objects are authored in `billing`, the default
-- schema; the migrator relocates them to any other configured schema.
-- AuthKit and River are migrated separately by their own libraries.
--
-- Tables follow foreign-key order. Each is followed by its comments, the checks
-- that cannot be inline, its indexes, then its triggers with the trigger
-- functions only it uses. A foreign key that closes a cycle is added after the
-- later of its two tables.

CREATE SCHEMA IF NOT EXISTS billing;

-- ---------------------------------------------------------------------------
-- Shared functions
-- ---------------------------------------------------------------------------

CREATE FUNCTION billing.current_merchant_id() RETURNS uuid
LANGUAGE sql STABLE SET search_path TO 'billing', 'pg_catalog' AS $$
    SELECT NULLIF(current_setting('openrails.merchant_id', true), '')::uuid
$$;
COMMENT ON FUNCTION billing.current_merchant_id() IS 'The request''s merchant from the openrails.merchant_id GUC, or NULL when unset. Used only by explicitly scoped SQL and restore transaction guards. Merely setting it does not filter other queries; their merchant predicates are mandatory.';
REVOKE ALL ON FUNCTION billing.current_merchant_id() FROM PUBLIC;

-- Financial facts are immutable to ordinary DML, the schema owner included.
CREATE FUNCTION billing.reject_immutable_billing_fact() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    RAISE EXCEPTION '% is not permitted on immutable billing facts in %', TG_OP, TG_TABLE_NAME USING ERRCODE='23514';
END;
$$;

CREATE FUNCTION billing.guard_billing_fact_columns() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP='DELETE' OR (to_jsonb(NEW)-TG_ARGV) IS DISTINCT FROM (to_jsonb(OLD)-TG_ARGV) THEN
        RAISE EXCEPTION 'immutable billing facts in % cannot be rewritten', TG_TABLE_NAME USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END;
$$;

-- Used by a generated column and a check.
CREATE FUNCTION billing.rail_subscription_key(rail text, ref text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$ SELECT CASE WHEN rail = 'ccbill' THEN ltrim(ref, '0') ELSE ref END $$;
COMMENT ON FUNCTION billing.rail_subscription_key(rail text, ref text) IS 'The identity of a provider subscription id on its rail: a CCBill id without its leading zeros, any other rail''s id as spelled.';

-- Used by a check.
CREATE FUNCTION billing.entitlement_keys_valid(keys text[]) RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT COALESCE(array_ndims(keys), 1) = 1
       AND NOT EXISTS (SELECT 1 FROM unnest(keys) AS k(key) WHERE k.key IS NULL OR octet_length(k.key) > 256 OR btrim(k.key) = '')
       AND cardinality(keys) = (SELECT count(DISTINCT k.key) FROM unnest(keys) AS k(key))
$$;
COMMENT ON FUNCTION billing.entitlement_keys_valid(keys text[]) IS 'A list of entitlement keys: one dimension, each key nonblank and at most 256 bytes, none twice.';

-- ---------------------------------------------------------------------------
-- Merchants
-- ---------------------------------------------------------------------------

CREATE TABLE billing.merchants (
    id uuid NOT NULL DEFAULT uuidv7(),
    slug text NOT NULL,
    status text NOT NULL CHECK (status IN ('active', 'deleted')),
    permission_group_id text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz,
    permission_group_deleted_at timestamptz,
    catalog_revision bigint NOT NULL DEFAULT 0 CHECK (catalog_revision >= 0),
    writes text NOT NULL DEFAULT 'readonly' CHECK (writes IN ('full', 'limited', 'readonly')),
    destructive_armed boolean NOT NULL DEFAULT false,
    catalog_source text NOT NULL DEFAULT 'file' CHECK (catalog_source IN ('file', 'dashboard')),
    first_pull_completed_at timestamptz,
    manifest_bound_at timestamptz,
    allowances_folded_through timestamptz,
    customer_account_mode text NOT NULL DEFAULT 'isolated' CHECK (customer_account_mode IN ('isolated', 'shared')),
    environment text NOT NULL DEFAULT 'live' CONSTRAINT merchants_environment_check CHECK (environment IN ('live', 'test')),
    paired_merchant_id uuid REFERENCES billing.merchants (id) ON DELETE SET NULL,
    PRIMARY KEY (id),
    CONSTRAINT merchants_permission_group_deleted_check CHECK (permission_group_deleted_at IS NULL OR (deleted_at IS NOT NULL AND permission_group_id IS NOT NULL)),
    CONSTRAINT merchants_paired_not_self_check CHECK (paired_merchant_id IS NULL OR paired_merchant_id <> id)
);
COMMENT ON TABLE billing.merchants IS 'The businesses OpenRails bills for, one row per merchant: its public name (slug), status, the AuthKit group that holds its staff permissions and its operator safety switches. A new merchant is readonly, its destructive actions disarmed and its catalog from a file until an operator changes them; each change is in merchant_config_changes.';
COMMENT ON COLUMN billing.merchants.slug IS 'Public name, unique per environment among active merchants; a renamed merchant answers only at its new name.';
COMMENT ON COLUMN billing.merchants.permission_group_id IS 'The merchant''s AuthKit permission group, with no foreign key into the auth schema; NULL for a host-owned merchant without a control plane.';
COMMENT ON COLUMN billing.merchants.permission_group_deleted_at IS 'When a deleted merchant''s permission group was deleted; a deleted merchant with its group and no time here has that deletion pending, and cannot be restored once it is set.';
COMMENT ON COLUMN billing.merchants.manifest_bound_at IS 'When the standalone merchant manifest first created or bound this merchant; the manifest configures a merchant found by its name only once it holds this or has no user owner.';
COMMENT ON COLUMN billing.merchants.writes IS 'Provider writes: full runs all provider writes; limited runs customer- and staff-initiated writes while holding automated renewals, retries, and scheduled collections; readonly sends nothing.';
COMMENT ON COLUMN billing.merchants.destructive_armed IS 'Destructive convergence (cancellation, revocation, provider deletes, pull overwrites) runs only while set.';
COMMENT ON COLUMN billing.merchants.catalog_source IS 'The catalog''s one writer: file (catalog documents apply, the dashboard''s catalog writes are refused) or dashboard (the reverse).';
COMMENT ON COLUMN billing.merchants.first_pull_completed_at IS 'When a completed pull first surveyed the merchant; no destructive decision rests on older evidence.';
COMMENT ON COLUMN billing.merchants.allowances_folded_through IS 'Where the allowance fold job read ended allowance windows through: its next pass reads those that ended since. NULL before its first pass.';
COMMENT ON COLUMN billing.merchants.customer_account_mode IS 'Per-merchant customer account isolation mode: isolated (default, strictly merchant-firewalled) or shared (opts into deployment-global network profiles when network.enabled is true).';
COMMENT ON COLUMN billing.merchants.environment IS 'The merchant book''s money environment: live (real money) or test (firewalled test/sandbox/devnet book).';
COMMENT ON COLUMN billing.merchants.paired_merchant_id IS 'The paired twin book in the other environment (live <-> test) sharing this merchant''s slug; NULL when unpaired.';

CREATE UNIQUE INDEX merchants_paired_merchant_id_key ON billing.merchants (paired_merchant_id)
    WHERE paired_merchant_id IS NOT NULL;
CREATE UNIQUE INDEX merchants_permission_group_id_key ON billing.merchants (permission_group_id)
    WHERE permission_group_id IS NOT NULL;
CREATE INDEX merchants_pending_group_deletion_idx ON billing.merchants (deleted_at, id)
    WHERE deleted_at IS NOT NULL AND permission_group_id IS NOT NULL AND permission_group_deleted_at IS NULL;
CREATE UNIQUE INDEX merchants_slug_key ON billing.merchants (slug, environment) WHERE deleted_at IS NULL;

CREATE FUNCTION billing.guard_merchant_group_binding() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing' AS $$
BEGIN
    IF OLD.permission_group_id IS NOT NULL AND OLD.permission_group_id IS DISTINCT FROM NEW.permission_group_id THEN
        RAISE EXCEPTION 'merchant group binding is immutable' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER immutable_merchant_group_binding BEFORE UPDATE OF permission_group_id ON billing.merchants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_merchant_group_binding();

CREATE TABLE billing.merchant_config_changes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    occurred_at timestamptz NOT NULL DEFAULT now(),
    actor text NOT NULL CHECK (octet_length(actor) <= 4200 AND (actor ~ '^(staff|customer):.' OR actor IN ('system', 'file', 'vault'))),
    source text NOT NULL CHECK (source IN ('api', 'customer', 'console', 'catalog_apply', 'cli', 'reload', 'job', 'webhook', 'provider_read')),
    object_type text NOT NULL CHECK (object_type IN ('product', 'price', 'meter', 'allowance', 'grant', 'merchant', 'messages', 'psp', 'custodian', 'controls', 'customer', 'discount', 'discount_code', 'tax_provider', 'shipping_rate')),
    object_id text NOT NULL CHECK (octet_length(object_id) BETWEEN 1 AND 512),
    action text NOT NULL CHECK (action IN ('create', 'update', 'archive', 'unarchive', 'delete', 'key_add', 'key_remove', 'key_rename', 'move')),
    changes jsonb NOT NULL CHECK (jsonb_typeof(changes) = 'object' AND jsonb_typeof(changes->'version') = 'number' AND octet_length(changes::text) <= 262144),
    reason text CHECK (octet_length(reason) BETWEEN 1 AND 1024),
    request_id text CHECK (octet_length(request_id) BETWEEN 1 AND 128),
    operation_id uuid,
    PRIMARY KEY (merchant_id, id)
);
COMMENT ON TABLE billing.merchant_config_changes IS 'History of each configuration change to a merchant (catalog objects, PSPs, card vaults, controls, messages, settings): before and after, by whom and how. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.merchant_config_changes.actor IS 'staff:<invoker>, customer:<invoker>, or system, file or vault.';
COMMENT ON COLUMN billing.merchant_config_changes.object_id IS 'The object''s key: product:price for a price, the merchant id for the merchant and messages.';
COMMENT ON COLUMN billing.merchant_config_changes.changes IS 'The changed fields before and after, versioned; a credential reads "changed".';

CREATE INDEX merchant_config_changes_object_idx ON billing.merchant_config_changes (merchant_id, object_type, object_id, occurred_at);
CREATE INDEX merchant_config_changes_occurred_at_idx ON billing.merchant_config_changes (merchant_id, occurred_at);

-- Append-only. A merchant purge keeps it, like wallet transactions.
-- It is not in the billing restore guard: a destination records its own
-- configuration's history as soon as that configuration loads, and could
-- never delete it, so an archive's entries join it.
CREATE TRIGGER immutable_merchant_config_changes BEFORE DELETE OR UPDATE ON billing.merchant_config_changes
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_merchant_config_changes_truncate BEFORE TRUNCATE ON billing.merchant_config_changes
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.dashboard_configs (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    layout jsonb NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    updated_by text,
    PRIMARY KEY (merchant_id)
);
COMMENT ON TABLE billing.dashboard_configs IS 'A merchant''s saved staff-dashboard layout (which widgets, where); a merchant without a row sees the built-in overview.';

CREATE TABLE billing.idempotency_keys (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    operation text NOT NULL,
    idempotency_key text NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    status text NOT NULL CHECK (status IN ('processing', 'succeeded', 'failed')),
    token uuid NOT NULL,
    claims bigint NOT NULL DEFAULT 1 CHECK (claims > 0),
    result jsonb,
    error text,
    lease_expires_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, operation, idempotency_key),
    CONSTRAINT idempotency_keys_identity_check CHECK (operation <> '' AND idempotency_key <> ''),
    CONSTRAINT idempotency_keys_result_check CHECK (status = 'succeeded' OR result IS NULL),
    CONSTRAINT idempotency_keys_expiry_check CHECK (expires_at >= lease_expires_at)
);
COMMENT ON TABLE billing.idempotency_keys IS 'Idempotency-Key records of API requests, one per merchant, operation and key: the first request''s result, which a retry replays instead of acting twice. Retention: rows are deleted at expires_at.';

CREATE INDEX idempotency_keys_expires_at_idx ON billing.idempotency_keys (expires_at);

-- ---------------------------------------------------------------------------
-- Deployment-wide state
-- ---------------------------------------------------------------------------

CREATE TABLE billing.book_identity (
    singleton boolean NOT NULL CHECK (singleton),
    system_identifier text NOT NULL,
    database_oid oid NOT NULL,
    schema_oid oid NOT NULL,
    armed_by text NOT NULL CHECK (armed_by <> ''),
    armed_at timestamptz NOT NULL DEFAULT now(),
    book_id uuid NOT NULL DEFAULT uuidv7(),
    tagging_started_at timestamptz NOT NULL DEFAULT now(),
    event_store_id uuid,
    PRIMARY KEY (singleton)
);
COMMENT ON TABLE billing.book_identity IS 'This database''s billing book, one row: the PostgreSQL cluster, database and schema it was armed in, and the id tagged on provider objects it creates. A copy found anywhere else writes nothing to providers until armed.';
COMMENT ON COLUMN billing.book_identity.book_id IS 'The book''s identity, tagged on every provider object OpenRails creates; survives a dump and restore.';
COMMENT ON COLUMN billing.book_identity.tagging_started_at IS 'When tagging began; an untagged object created earlier predates it.';
COMMENT ON COLUMN billing.book_identity.event_store_id IS 'The identity of the ClickHouse event store (Deps.ClickHouse) this database''s usage lives in, recorded when one first attaches, so New refuses an empty or different ClickHouse under a database that has used one.';

-- The database it is created in holds the book.
INSERT INTO billing.book_identity (singleton, system_identifier, database_oid, schema_oid, armed_by, armed_at)
SELECT true, s.system_identifier::text, d.oid, c.relnamespace, 'migration', now()
FROM pg_control_system() s, pg_database d, pg_class c
WHERE d.datname = current_database() AND c.oid = 'billing.book_identity'::regclass;

-- One logical replica set per billing database: every process running
-- OpenRails on it registers here and heartbeats, so the set can check that
-- its members share Redis, the event store, their version and each merchant's
-- configuration. Members coordinate through this database alone.
CREATE TABLE billing.replicas (
    id uuid NOT NULL,
    version text NOT NULL CHECK (version <> ''),
    redis text CHECK (redis <> ''),
    redis_since timestamptz,
    event_store text NOT NULL CHECK (event_store <> ''),
    merchant_configs jsonb NOT NULL CHECK (jsonb_typeof(merchant_configs) = 'object'),
    merchant_config_default text NOT NULL CHECK (merchant_config_default <> ''),
    public_url text CHECK (public_url <> ''),
    started_at timestamptz NOT NULL DEFAULT now(),
    seen_at timestamptz NOT NULL,
    PRIMARY KEY (id),
    CHECK ((redis IS NULL) = (redis_since IS NULL))
);
COMMENT ON TABLE billing.replicas IS 'The processes running OpenRails on this database, each reporting what it shares with the others; a process deletes its row when it stops, and a row unseen for 10 minutes is deleted.';
COMMENT ON COLUMN billing.replicas.version IS 'The OpenRails module version the process runs.';
COMMENT ON COLUMN billing.replicas.redis IS 'The id the process''s Redis holds (openrails:replica_set:redis), or none without Redis; null until it is first read.';
COMMENT ON COLUMN billing.replicas.redis_since IS 'Since when the process has reported redis.';
COMMENT ON COLUMN billing.replicas.event_store IS 'The ClickHouse event store''s id, or none without one.';
COMMENT ON COLUMN billing.replicas.merchant_configs IS 'Each merchant the process declares, by slug: a SHA-256 of its declared document (secrets included), or vault:<mount>/<scope prefix> when Vault serves it.';
COMMENT ON COLUMN billing.replicas.merchant_config_default IS 'Where the configuration of a merchant the process does not declare comes from: vault:<mount>/<scope prefix>, or undeclared.';
COMMENT ON COLUMN billing.replicas.public_url IS 'The process''s Config.PublicURL; null without one. A provider callback registered at any live replica''s is kept.';
COMMENT ON COLUMN billing.replicas.seen_at IS 'The process''s last heartbeat.';

-- ---------------------------------------------------------------------------
-- PSPs and custodians
-- ---------------------------------------------------------------------------

CREATE TABLE billing.psps (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    key text NOT NULL,
    rail text NOT NULL CHECK (rail IN ('nmi', 'ccbill', 'stripe', 'solana')),
    environment text NOT NULL,
    account_id text NOT NULL,
    credentials_validated_at timestamptz,
    webhook_endpoint_id text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    credential_fingerprint text CHECK (credential_fingerprint ~ '^[0-9a-f]{64}$'),
    credential_duplicate_at timestamptz,
    superseded_at timestamptz,
    live boolean NOT NULL GENERATED ALWAYS AS (environment IN ('live', 'mainnet')) STORED,
    webhook_digest text CHECK (webhook_digest ~ '^[0-9a-f]{64}$'),
    live_posture_proof text CHECK (live_posture_proof ~ '^[0-9a-f]{64}$'),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT psps_id_rail_key UNIQUE (merchant_id, id, rail),
    CONSTRAINT psps_nonempty_check CHECK (btrim(key) <> '' AND btrim(account_id) <> ''),
    CONSTRAINT psps_environment_check CHECK (CASE WHEN rail = 'solana' THEN environment IN ('mainnet', 'devnet', 'testnet') ELSE environment IN ('live', 'test', 'sandbox') END),
    CONSTRAINT psps_ccbill_account_id_check CHECK (rail <> 'ccbill' OR account_id ~ '^[0-9]+$')
);
COMMENT ON TABLE billing.psps IS 'A merchant''s accounts at payment providers (PSPs), one per account on a rail (NMI, Stripe, CCBill, Solana); payments and subscriptions name theirs, and an NMI or Stripe PSP''s own card vault is a custodian bound to it. Settings and credentials stay in the merchant''s configuration.';
COMMENT ON COLUMN billing.psps.key IS 'The merchant''s name for the PSP, its document key; one current PSP holds a key.';
COMMENT ON COLUMN billing.psps.account_id IS 'Declared account on the rail (Stripe acct_, NMI gateway id, CCBill client account number, Solana signer address).';
COMMENT ON COLUMN billing.psps.credential_fingerprint IS 'HMAC-SHA256, under a Vault-held key, of the credential naming the account; cleared on archive.';
COMMENT ON COLUMN billing.psps.credential_duplicate_at IS 'When another live PSP on the rail was found declaring the same account; the PSP stays disarmed until archived or given its own.';
COMMENT ON COLUMN billing.psps.superseded_at IS 'When the key was found naming another account; the PSP then drains like an archived one.';
COMMENT ON COLUMN billing.psps.live IS 'Moves real money; a PSP''s identity is (rail, live, account_id).';
COMMENT ON COLUMN billing.psps.webhook_digest IS 'SHA-256 of the Stripe API version, event types and URL the managed endpoint was last settled at.';
COMMENT ON COLUMN billing.psps.live_posture_proof IS 'Digest of the NMI posture key last proven live. Cleared when NMI answers otherwise.';

CREATE INDEX psps_environment_rail_created_at_id_idx ON billing.psps (merchant_id, environment, rail, created_at DESC, id DESC);
CREATE UNIQUE INDEX psps_key_key ON billing.psps (merchant_id, lower(key)) WHERE superseded_at IS NULL;
CREATE UNIQUE INDEX psps_live_credential_fingerprint_key ON billing.psps (rail, environment, credential_fingerprint)
    WHERE credential_duplicate_at IS NULL AND credential_fingerprint IS NOT NULL;
CREATE UNIQUE INDEX psps_rail_live_account_id_key ON billing.psps (rail, live, account_id);

CREATE TABLE billing.card_vaults (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id uuid,
    key text,
    kind text NOT NULL CHECK (kind IN ('nmi', 'stripe', 'basis_theory', 'hyperswitch', 'platform')),
    environment text CHECK (environment IN ('live', 'test')),
    account_id text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT card_vaults_id_kind_key UNIQUE (merchant_id, id, kind),
    CONSTRAINT card_vaults_id_psp_id_key UNIQUE (merchant_id, id, psp_id),
    CONSTRAINT card_vaults_psp_id_key UNIQUE (merchant_id, psp_id),
    CONSTRAINT card_vaults_psp_id_kind_fkey FOREIGN KEY (merchant_id, psp_id, kind) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    -- A PSP's own vault is bound to its PSP, whose row names it; a neutral
    -- vault is declared by key and bound to none.
    CONSTRAINT card_vaults_binding_check CHECK (CASE WHEN kind IN ('nmi', 'stripe')
        THEN psp_id IS NOT NULL AND key IS NULL AND environment IS NULL AND account_id IS NULL
        ELSE psp_id IS NULL AND key IS NOT NULL AND environment IS NOT NULL AND account_id IS NOT NULL END),
    CONSTRAINT card_vaults_nonempty_check CHECK (btrim(key) <> '' AND btrim(account_id) <> '')
);
COMMENT ON TABLE billing.card_vaults IS 'Card vaults, one row per vault account; every saved card names one. A PSP''s own vault (NMI''s customer vault, a Stripe account''s customers) is created with its PSP and bound to it: only that PSP charges its cards. A neutral vault (Basis Theory, Hyperswitch, the merchant''s partition of the platform vault) is declared by key and its cards can be charged by any of the merchant''s PSPs it reaches. A vault account belongs to one merchant only; settings and credentials stay in the merchant''s configuration.';
COMMENT ON COLUMN billing.card_vaults.psp_id IS 'The PSP whose own vault this is; NULL for a neutral vault.';
COMMENT ON COLUMN billing.card_vaults.key IS 'Manifest key (merchants.<slug>.custodians.<key>) that PSP entries reference; NULL for a PSP''s own vault.';
COMMENT ON COLUMN billing.card_vaults.kind IS 'nmi and stripe are a PSP''s own vault; platform is the deployment''s; the others are the merchant''s vendor accounts.';
COMMENT ON COLUMN billing.card_vaults.account_id IS 'The vendor''s declared tenant id; <tenant id>/<merchant id> for platform; NULL for a PSP''s own vault.';

CREATE UNIQUE INDEX card_vaults_key_key ON billing.card_vaults (merchant_id, lower(key));
CREATE UNIQUE INDEX card_vaults_kind_environment_account_id_key ON billing.card_vaults (kind, environment, account_id);

CREATE TABLE billing.psp_sync_state (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id uuid,
    card_vault_id uuid,
    read_at timestamptz,
    failing_since timestamptz,
    failed_at timestamptz,
    failure text CHECK (failure IN ('not_configured', 'credentials_refused', 'unreachable')),
    stale_since timestamptz,
    notified_at timestamptz,
    caught_up_at timestamptz,
    catch_up jsonb CHECK (jsonb_typeof(catch_up) = 'object'),
    last_webhook_at timestamptz,
    last_pull_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    vault_hydration_state text CHECK (vault_hydration_state IN ('queued', 'completed')),
    residual_sweep_state text CHECK (residual_sweep_state IN ('queued', 'completed')),
    events_watermark_at timestamptz,
    applied_events_watermark_at timestamptz,
    completed_events_watermark_at timestamptz,
    history_watermark_at timestamptz,
    history_rows_watermark_at timestamptz,
    transactions_watermark_at timestamptz,
    transactions_rows_read integer,
    roster_watermark_at timestamptz,
    CONSTRAINT psp_sync_state_source_key UNIQUE NULLS NOT DISTINCT (merchant_id, psp_id, card_vault_id),
    CONSTRAINT psp_sync_state_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT psp_sync_state_card_vault_id_fkey FOREIGN KEY (merchant_id, card_vault_id) REFERENCES billing.card_vaults (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT psp_sync_state_source_check CHECK ((psp_id IS NULL) <> (card_vault_id IS NULL)),
    CONSTRAINT psp_sync_state_card_vault_check CHECK (card_vault_id IS NULL
        OR (read_at IS NULL AND failed_at IS NULL AND stale_since IS NULL AND caught_up_at IS NULL AND last_pull_at IS NULL
            AND vault_hydration_state IS NULL AND residual_sweep_state IS NULL
            AND events_watermark_at IS NULL AND applied_events_watermark_at IS NULL AND completed_events_watermark_at IS NULL
            AND history_watermark_at IS NULL AND history_rows_watermark_at IS NULL AND transactions_watermark_at IS NULL
            AND transactions_rows_read IS NULL AND roster_watermark_at IS NULL)),
    CONSTRAINT psp_sync_state_failing_check CHECK ((failing_since IS NULL) = (failure IS NULL) AND (failed_at IS NULL) = (failure IS NULL)
        AND failed_at >= failing_since),
    CONSTRAINT psp_sync_state_notified_check CHECK (notified_at IS NULL OR stale_since IS NOT NULL),
    CONSTRAINT psp_sync_state_caught_up_check CHECK ((caught_up_at IS NULL) = (catch_up IS NULL)),
    CONSTRAINT psp_sync_state_transactions_rows_read_check CHECK (
        transactions_rows_read IS NULL OR (transactions_rows_read >= 0 AND transactions_watermark_at IS NOT NULL)
    )
);
COMMENT ON TABLE billing.psp_sync_state IS 'Sync health of each PSP or card vault OpenRails hears from: its last read, webhook and pull, its read failures, and whether its data is stale. While stale, OpenRails draws no conclusion from its silence.';
COMMENT ON COLUMN billing.psp_sync_state.stale_since IS 'When the PSP''s record stopped being complete through now.';
COMMENT ON COLUMN billing.psp_sync_state.last_webhook_at IS 'The last verified webhook; silence is measured from it, else from created_at.';
COMMENT ON COLUMN billing.psp_sync_state.last_pull_at IS 'The last completed refresh pass, the drift gate''s previous pull.';
COMMENT ON COLUMN billing.psp_sync_state.vault_hydration_state IS 'Background vault-card hydration progress for this PSP: NULL before queued, queued while streaming, completed once exhausted.';
COMMENT ON COLUMN billing.psp_sync_state.residual_sweep_state IS 'Post-history residual sweep progress for this PSP: NULL before queued, queued while sweeping, completed once cleanly exhausted.';
COMMENT ON COLUMN billing.psp_sync_state.events_watermark_at IS 'Provider-window event discovery watermark (formerly psp_refresh_watermarks.event_domain = events).';
COMMENT ON COLUMN billing.psp_sync_state.applied_events_watermark_at IS 'Provider-window applied event watermark (formerly event_domain = applied_events).';
COMMENT ON COLUMN billing.psp_sync_state.completed_events_watermark_at IS 'Provider-window completed event watermark (formerly event_domain = completed_events).';
COMMENT ON COLUMN billing.psp_sync_state.history_watermark_at IS 'Historical transaction walk watermark (formerly event_domain = history).';
COMMENT ON COLUMN billing.psp_sync_state.history_rows_watermark_at IS 'Historical row-level transaction watermark (formerly event_domain = history_rows).';
COMMENT ON COLUMN billing.psp_sync_state.transactions_watermark_at IS 'Daily provider transaction read watermark (formerly event_domain = transactions).';
COMMENT ON COLUMN billing.psp_sync_state.transactions_rows_read IS 'Transactions answered by the latest daily read (non-NULL only when transactions_watermark_at is set).';
COMMENT ON COLUMN billing.psp_sync_state.roster_watermark_at IS 'Last completed live roster walk watermark (formerly event_domain = roster).';

CREATE INDEX psp_sync_state_stale_idx ON billing.psp_sync_state (merchant_id, psp_id)
    WHERE stale_since IS NOT NULL;

CREATE TABLE billing.solana_plans (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    psp_id uuid NOT NULL,
    rail text NOT NULL CHECK (rail = 'solana'),
    mint text NOT NULL CHECK (btrim(mint) <> ''),
    mint_symbol text NOT NULL CHECK (btrim(mint_symbol) <> ''),
    amount_base_units bigint NOT NULL CHECK (amount_base_units > 0),
    period_hours integer NOT NULL CHECK (period_hours > 0 AND period_hours <= 8760),
    treasury text NOT NULL CHECK (btrim(treasury) <> ''),
    slot integer NOT NULL CHECK (slot >= 0),
    plan_pda text NOT NULL CHECK (btrim(plan_pda) <> ''),
    plan_id text NOT NULL CHECK (btrim(plan_id) <> ''),
    plan_owner text NOT NULL CHECK (btrim(plan_owner) <> ''),
    plan_created_at bigint NOT NULL CHECK (plan_created_at >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT solana_plans_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.solana_plans IS 'Lazily minted and cached Solana on-chain subscription Plan PDAs keyed by (merchant, psp, mint, amount_base_units, period_hours, treasury, slot). Retention class: state.';
COMMENT ON COLUMN billing.solana_plans.slot IS 'Zero-based pool index disambiguating multiple Plan PDAs for identical billing terms when one subscriber wallet holds multiple subscriptions.';
COMMENT ON COLUMN billing.solana_plans.plan_pda IS 'Deterministic on-chain Plan PDA derived from (plan_owner, plan_id) on the Solana Subscriptions Delegation Program.';
COMMENT ON COLUMN billing.solana_plans.plan_id IS 'Unsigned 64-bit on-chain plan identifier formatted in base-10.';
COMMENT ON COLUMN billing.solana_plans.plan_owner IS 'Immutable on-chain Plan.Owner authority public key (base58).';
COMMENT ON COLUMN billing.solana_plans.plan_created_at IS 'On-chain Plan.terms.created_at Unix timestamp used as ghost-plan fingerprint.';

CREATE UNIQUE INDEX solana_plans_terms_slot_key
    ON billing.solana_plans (merchant_id, psp_id, mint, amount_base_units, period_hours, treasury, slot);
CREATE UNIQUE INDEX solana_plans_psp_id_plan_pda_key
    ON billing.solana_plans (merchant_id, psp_id, plan_pda);

CREATE TABLE billing.provider_schedules (
    merchant_id            uuid        NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id                 uuid        NOT NULL,
    rail                   text        NOT NULL CHECK (rail IN ('nmi', 'stripe', 'ccbill')),
    rail_subscription_id   text        NOT NULL CHECK (rail_subscription_id <> ''),
    rail_subscription_key  text        GENERATED ALWAYS AS (billing.rail_subscription_key(rail, rail_subscription_id)) STORED,
    status                 text        NOT NULL CHECK (status IN ('active', 'past_due', 'paused', 'canceled', 'absent')),
    raw_status             text        CHECK (raw_status <> ''),
    remote_customer_ref    text        CHECK (remote_customer_ref <> ''),
    remote_plan_id         text        CHECK (remote_plan_id <> ''),
    remote_item_count      integer     CHECK (remote_item_count >= 0),
    amount                 bigint      CHECK (amount >= 0),
    raw_amount             text        CHECK (raw_amount <> ''),
    currency               text        CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    interval_days          integer     CHECK (interval_days > 0),
    interval_months        integer     CHECK (interval_months > 0 AND interval_months <= 1200),
    period_starts_at       timestamptz,
    next_billing_at        timestamptz,
    last_billed_at         timestamptz,
    started_at             timestamptz,
    canceled_at            timestamptz,
    observed_at            timestamptz NOT NULL,
    observation_source     text        NOT NULL CHECK (observation_source IN ('roster', 'probe', 'webhook', 'history', 'action')),
    last_roster_seen_at    timestamptz,
    created_at             timestamptz NOT NULL DEFAULT now(),
    updated_at             timestamptz NOT NULL DEFAULT now(),
    end_reason             text,
    PRIMARY KEY (merchant_id, psp_id, rail_subscription_key),
    FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT provider_schedules_cadence_exclusive_check CHECK (NOT (interval_days IS NOT NULL AND interval_months IS NOT NULL)),
    CONSTRAINT provider_schedules_amount_currency_check CHECK (amount IS NULL OR currency IS NOT NULL),
    CONSTRAINT provider_schedules_end_reason_check CHECK (
        end_reason IN (
            'user', 'merchant', 'dunning_exhausted', 'unpaid_cutoff',
            'provider_ended', 'chargeback', 'refund', 'upgrade', 'abandoned', 'unknown'
        )
    )
);
COMMENT ON TABLE billing.provider_schedules IS 'Read-only mirror of external recurring schedules observed at PSPs (NMI, Stripe, CCBill). Retention: canceled or absent tombstones older than 90 days whose local subscription is ended (or absent) are pruned; active, past_due, paused, and recent tombstones are kept.';
COMMENT ON COLUMN billing.provider_schedules.rail_subscription_key IS 'Normalized identity of rail_subscription_id on its rail (billing.rail_subscription_key).';
COMMENT ON COLUMN billing.provider_schedules.status IS 'Normalized PSP schedule status: active, past_due, paused, canceled (explicit provider tombstone/stop), or absent (missing from a plausible exhaustive roster or E_NOT_FOUND on direct probe).';
COMMENT ON COLUMN billing.provider_schedules.raw_status IS 'Provider''s literal status string when stated; NULL when omitted or inferred.';
COMMENT ON COLUMN billing.provider_schedules.amount IS 'Recurring charge amount in native units (micros for fiat) when currency is known.';
COMMENT ON COLUMN billing.provider_schedules.raw_amount IS 'Verbatim major-unit decimal amount for rails whose recurring schedule omits currency (NMI).';
COMMENT ON COLUMN billing.provider_schedules.observed_at IS 'Engine-clock instant of the latest provider observation recorded on this row.';
COMMENT ON COLUMN billing.provider_schedules.observation_source IS 'How the latest observation arrived: roster, probe, webhook, history, or action.';
COMMENT ON COLUMN billing.provider_schedules.last_roster_seen_at IS 'Engine-clock pass start of the latest exhaustive roster that included this schedule.';

CREATE INDEX provider_schedules_psp_status_idx
    ON billing.provider_schedules (merchant_id, psp_id, status);
COMMENT ON INDEX billing.provider_schedules_psp_status_idx IS 'Lists mirrored provider schedules for a PSP filtered by status.';
CREATE INDEX provider_schedules_remote_customer_idx
    ON billing.provider_schedules (merchant_id, psp_id, remote_customer_ref)
    WHERE remote_customer_ref IS NOT NULL;
COMMENT ON INDEX billing.provider_schedules_remote_customer_idx IS 'Looks up mirrored provider schedules by PSP customer/vault reference.';
CREATE INDEX provider_schedules_roster_seen_idx
    ON billing.provider_schedules (merchant_id, psp_id, last_roster_seen_at)
    WHERE status IN ('active', 'past_due', 'paused');
COMMENT ON INDEX billing.provider_schedules_roster_seen_idx IS 'Finds live mirrored schedules omitted from a plausible exhaustive roster pass.';
CREATE INDEX provider_schedules_tombstone_retention_idx
    ON billing.provider_schedules (merchant_id, observed_at)
    WHERE status IN ('canceled', 'absent');

CREATE TABLE billing.provider_schedule_observations (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    psp_id uuid NOT NULL,
    rail text NOT NULL CHECK (rail IN ('nmi', 'stripe', 'ccbill')),
    rail_subscription_id text NOT NULL CHECK (rail_subscription_id <> ''),
    rail_subscription_key text GENERATED ALWAYS AS (billing.rail_subscription_key(rail, rail_subscription_id)) STORED,
    status text NOT NULL CHECK (status IN ('active', 'past_due', 'paused', 'canceled', 'absent')),
    raw_status text CHECK (raw_status <> ''),
    remote_customer_ref text CHECK (remote_customer_ref <> ''),
    remote_plan_id text CHECK (remote_plan_id <> ''),
    remote_item_count integer CHECK (remote_item_count >= 0),
    amount bigint CHECK (amount >= 0),
    raw_amount text CHECK (raw_amount <> ''),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    interval_days integer CHECK (interval_days > 0),
    interval_months integer CHECK (interval_months > 0 AND interval_months <= 1200),
    period_starts_at timestamptz,
    next_billing_at timestamptz,
    last_billed_at timestamptz,
    started_at timestamptz,
    canceled_at timestamptz,
    end_reason text CHECK (
        end_reason IN (
            'user',
            'merchant',
            'dunning_exhausted',
            'unpaid_cutoff',
            'provider_ended',
            'chargeback',
            'refund',
            'upgrade',
            'abandoned',
            'unknown'
        )
    ),
    observed_at timestamptz NOT NULL,
    observation_source text NOT NULL CHECK (
        observation_source IN ('roster', 'probe', 'webhook', 'history', 'action', 'migration')
    ),
    exhaustive_roster boolean NOT NULL DEFAULT false,
    state_digest bytea NOT NULL CHECK (octet_length(state_digest) = 32),
    recorded_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT provider_schedule_observations_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail)
        REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT provider_schedule_observations_cadence_exclusive_check CHECK (
        NOT (interval_days IS NOT NULL AND interval_months IS NOT NULL)
    ),
    CONSTRAINT provider_schedule_observations_amount_currency_check CHECK (
        amount IS NULL OR currency IS NOT NULL
    ),
    CONSTRAINT provider_schedule_observations_exhaustive_roster_check CHECK (
        NOT exhaustive_roster OR observation_source = 'roster'
    )
);
COMMENT ON TABLE billing.provider_schedule_observations IS 'Append-only log of external recurring schedule observations from PSP rosters, probes, webhooks, history reads, and confirmed provider actions. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.provider_schedule_observations.rail_subscription_key IS 'Normalized identity of rail_subscription_id on its rail (billing.rail_subscription_key).';
COMMENT ON COLUMN billing.provider_schedule_observations.exhaustive_roster IS 'True when this observation came from a plausible exhaustive roster pass.';
COMMENT ON COLUMN billing.provider_schedule_observations.state_digest IS 'SHA-256 digest of the observed schedule state fields used for state-change deduplication.';

CREATE INDEX provider_schedule_observations_key_observed_idx
    ON billing.provider_schedule_observations (merchant_id, psp_id, rail_subscription_key, observed_at, id);
CREATE UNIQUE INDEX provider_schedule_observations_once_key
    ON billing.provider_schedule_observations (merchant_id, psp_id, rail_subscription_key, observation_source, observed_at, state_digest);

CREATE TRIGGER immutable_provider_schedule_observations BEFORE DELETE OR UPDATE ON billing.provider_schedule_observations
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_provider_schedule_observations_truncate BEFORE TRUNCATE ON billing.provider_schedule_observations
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- ---------------------------------------------------------------------------
-- Maintenance runs and destructive controls
-- ---------------------------------------------------------------------------

CREATE TABLE billing.maintenance_runs (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    kind text NOT NULL,
    actor text CHECK (actor <> ''),
    psp_id uuid,
    started_at timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    status text NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'completed', 'failed')),
    coverage jsonb,
    expected_rows bigint CHECK (expected_rows >= 0),
    affected jsonb,
    note text,
    summary jsonb,
    inventory_manifest jsonb,
    inventory_total_rows bigint,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT maintenance_runs_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT maintenance_runs_kind_check CHECK ((
        (kind IN ('prune', 'approval', 'merchant_purge') AND btrim(actor) <> ''
         AND summary IS NULL AND inventory_manifest IS NULL AND inventory_total_rows IS NULL)
        OR (kind = 'billing_restore' AND actor = 'merchantarchive' AND status IN ('running', 'completed')
         AND psp_id IS NULL AND coverage IS NULL AND expected_rows IS NULL AND affected IS NULL
         AND note IS NULL
         AND inventory_manifest IS NULL AND inventory_total_rows IS NULL
         AND ((status = 'running' AND finished_at IS NULL AND summary IS NULL)
              OR (status = 'completed' AND finished_at IS NOT NULL AND jsonb_typeof(summary) = 'object'
                  AND summary ?& ARRAY['digest', 'rows'] AND jsonb_typeof(summary -> 'digest') = 'string'
                  AND jsonb_typeof(summary -> 'rows') = 'number' AND (summary ->> 'digest') ~ '^[0-9a-f]{64}$' AND (summary ->> 'rows')::bigint >= 0)))
        OR (kind = 'purge_inventory' AND status = 'completed' AND finished_at IS NOT NULL AND psp_id IS NULL
         AND coverage IS NULL AND expected_rows IS NULL AND affected IS NULL
         AND summary IS NULL
         AND inventory_manifest IS NOT NULL AND jsonb_typeof(inventory_manifest) = 'object'
         AND jsonb_typeof(inventory_manifest -> 'total_rows') = 'number'
         AND inventory_total_rows IS NOT NULL AND inventory_total_rows >= 0
         AND inventory_total_rows = (inventory_manifest ->> 'total_rows')::bigint)
    ) IS TRUE)
);
COMMENT ON TABLE billing.maintenance_runs IS 'Bulk maintenance runs on a merchant''s data (prune, approval, merchant purge, billing restore, purge inventory): who ran each, when and what it touched. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.maintenance_runs.coverage IS 'The coverage proof that authorized a destructive run.';
COMMENT ON COLUMN billing.maintenance_runs.inventory_manifest IS 'A purge''s row counts, secret names and omitted resources; not a backup.';

CREATE INDEX maintenance_runs_kind_started_at_idx ON billing.maintenance_runs (merchant_id, kind, started_at DESC);
-- One restore receipt per merchant: a restore lands once.
CREATE UNIQUE INDEX maintenance_runs_merchant_id_key ON billing.maintenance_runs (merchant_id)
    WHERE kind = 'billing_restore';

CREATE FUNCTION billing.require_finished_billing_restore() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NEW.kind='billing_restore' THEN
        IF NOT EXISTS (SELECT 1 FROM billing.maintenance_runs WHERE id=NEW.id AND merchant_id=NEW.merchant_id AND status='completed') THEN
            RAISE EXCEPTION 'unfinished billing restore receipts cannot commit' USING ERRCODE='23514';
        END IF;
        PERFORM billing.check_billing_restore_balances(NEW.merchant_id);
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER immutable_maintenance_run_facts BEFORE UPDATE ON billing.maintenance_runs
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('finished_at', 'status', 'summary', 'affected', 'note');
CREATE TRIGGER immutable_maintenance_runs_delete BEFORE DELETE ON billing.maintenance_runs
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_maintenance_runs_truncate BEFORE TRUNCATE ON billing.maintenance_runs
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE CONSTRAINT TRIGGER require_finished_billing_restore AFTER INSERT OR UPDATE ON billing.maintenance_runs DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION billing.require_finished_billing_restore();

CREATE TABLE billing.destructive_actions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    admission_sequence bigint NOT NULL GENERATED ALWAYS AS IDENTITY,
    kind text NOT NULL CHECK (kind IN ('refund', 'cancel_subscription', 'delete_payment_method', 'block_payment_method', 'revoke_access', 'waive_order', 'mark_uncollectible', 'catalog_change', 'configuration_change', 'erase_contact')),
    target text NOT NULL CHECK (btrim(target) <> '' AND octet_length(target) <= 2048),
    action_key text NOT NULL CHECK (btrim(action_key) <> '' AND octet_length(action_key) <= 2048),
    request_digest text NOT NULL CHECK (request_digest ~ '^[0-9a-f]{64}$'),
    origin text NOT NULL CHECK (origin IN ('staff', 'host', 'automation')),
    actor_issuer text NOT NULL CHECK (btrim(actor_issuer) <> ''),
    actor_id text NOT NULL CHECK (btrim(actor_id) <> ''),
    actor_key text NOT NULL CHECK (actor_key ~ '^[0-9a-f]{64}$'),
    credential text CHECK (credential <> ''),
    units bigint NOT NULL CHECK (units > 0 AND units <= 1000000000),
    admitted_at timestamptz NOT NULL,
    state text NOT NULL CHECK (state IN ('reserved', 'started', 'succeeded', 'no_effect', 'uncertain')),
    started_at timestamptz,
    finished_at timestamptz,
    result text CHECK (result <> '' AND octet_length(result) <= 2048),
    import_record_ids uuid[],
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT destructive_actions_admission_sequence_key UNIQUE (admission_sequence),
    CONSTRAINT destructive_actions_import_record_ids_check CHECK (import_record_ids IS NULL OR (kind = 'erase_contact' AND cardinality(import_record_ids) > 0)),
    CONSTRAINT destructive_actions_lifecycle_check CHECK (
        (state = 'reserved' AND started_at IS NULL AND finished_at IS NULL)
        OR (state IN ('started', 'uncertain') AND started_at IS NOT NULL AND finished_at IS NULL)
        OR (state = 'succeeded' AND started_at IS NOT NULL AND finished_at IS NOT NULL)
        OR (state = 'no_effect' AND finished_at IS NOT NULL)
    )
);
COMMENT ON TABLE billing.destructive_actions IS 'The record of each destructive command admitted (refund, cancellation, card removal, revocation, write-off, catalog change...): who asked, on what, and how it ended. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.destructive_actions.origin IS 'Who asked: staff, the in-process host, or named automation. Every origin spends the destructive-action quotas.';
COMMENT ON COLUMN billing.destructive_actions.import_record_ids IS 'An erasure''s: the unmatched import records naming the customer''s email when it was admitted, which it scrubs when it runs.';

-- The erasure queue drains oldest first; its budget counts finished erasures.
CREATE INDEX destructive_actions_erasure_queue_idx ON billing.destructive_actions (merchant_id, admission_sequence)
    WHERE kind = 'erase_contact' AND state IN ('reserved', 'started');
CREATE INDEX destructive_actions_erasure_recent_idx ON billing.destructive_actions (merchant_id, GREATEST(admitted_at, finished_at)) INCLUDE (units)
    WHERE kind = 'erase_contact' AND state = 'succeeded';
CREATE INDEX destructive_actions_key_history_idx ON billing.destructive_actions (merchant_id, action_key, admitted_at DESC, id DESC);
CREATE UNIQUE INDEX destructive_actions_live_key ON billing.destructive_actions (merchant_id, action_key)
    WHERE state <> 'no_effect';
CREATE INDEX destructive_actions_merchant_recent_idx ON billing.destructive_actions (merchant_id, GREATEST(admitted_at, finished_at)) INCLUDE (units)
    WHERE state = 'succeeded' AND kind <> 'erase_contact';
CREATE INDEX destructive_actions_pending_idx ON billing.destructive_actions (merchant_id, actor_key) INCLUDE (units)
    WHERE state IN ('reserved', 'started', 'uncertain');
CREATE INDEX destructive_actions_pending_target_idx ON billing.destructive_actions (merchant_id, target, actor_issuer, actor_id, request_digest)
    WHERE state IN ('reserved', 'started', 'uncertain');
CREATE INDEX destructive_actions_recent_idx ON billing.destructive_actions (GREATEST(admitted_at, finished_at)) INCLUDE (units)
    WHERE state = 'succeeded' AND kind <> 'erase_contact';

CREATE FUNCTION billing.guard_destructive_action_state() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.state IN ('succeeded','no_effect') AND NEW IS DISTINCT FROM OLD THEN
   RAISE EXCEPTION 'destructive action is final' USING ERRCODE='23514';
 END IF;
 IF OLD.started_at IS NOT NULL AND NEW.started_at IS DISTINCT FROM OLD.started_at THEN
   RAISE EXCEPTION 'destructive action start is immutable' USING ERRCODE='23514';
 END IF;
 IF OLD.state <> 'reserved' AND NEW.state='reserved' THEN
   RAISE EXCEPTION 'destructive action cannot be unstarted' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END; $$;

CREATE TRIGGER destructive_actions_immutable BEFORE UPDATE ON billing.destructive_actions
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('state', 'started_at', 'finished_at', 'result');
CREATE TRIGGER destructive_actions_no_delete BEFORE DELETE ON billing.destructive_actions
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER destructive_actions_state BEFORE UPDATE ON billing.destructive_actions
    FOR EACH ROW EXECUTE FUNCTION billing.guard_destructive_action_state();

-- The NOT NULL constraints keep the names of the table's first spelling.
-- ---------------------------------------------------------------------------
-- Customers
-- ---------------------------------------------------------------------------

-- customers_id_default_payment_method_id_fkey references payment_methods and is added after it.
CREATE TABLE billing.customers (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    issuer text CHECK (issuer = btrim(issuer) AND issuer <> ''),
    key text CHECK (key = btrim(key) AND key <> '' AND octet_length(key) <= 255),
    created_at timestamptz NOT NULL DEFAULT now(),
    signed_in_at timestamptz,
    invoice_net_terms_days integer CHECK (invoice_net_terms_days >= 0),
    invoice_collection_method text CHECK (invoice_collection_method IN ('charge_automatically', 'send_invoice')),
    invoice_po_number text CHECK (invoice_po_number <> ''),
    invoice_tax jsonb,
    invoice_billing_contacts jsonb,
    invoice_memo text CHECK (invoice_memo <> ''),
    low_balance_amounts jsonb,
    default_payment_method_id uuid,
    collection_revoked_at timestamptz,
    usage_suspended_at timestamptz,
    usage_suspension_reason text CHECK (usage_suspension_reason <> ''),
    tax_address jsonb CHECK (tax_address IS NULL OR jsonb_typeof(tax_address) = 'object'),
    tax_id_type text CHECK (btrim(tax_id_type) = tax_id_type AND octet_length(tax_id_type) BETWEEN 1 AND 64),
    tax_id_value text CHECK (btrim(tax_id_value) = tax_id_value AND octet_length(tax_id_value) BETWEEN 1 AND 128),
    tax_exempt text NOT NULL DEFAULT 'none' CHECK (tax_exempt IN ('none', 'exempt', 'reverse')),
    default_address_id uuid,
    limits jsonb NOT NULL DEFAULT '{}'::jsonb,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT customers_key_key UNIQUE (merchant_id, key),
    CONSTRAINT customers_invoice_profile_check CHECK (
        (invoice_collection_method IS NULL) = (invoice_net_terms_days IS NULL)
        AND (invoice_collection_method IS NOT NULL
             OR (invoice_po_number IS NULL AND invoice_tax IS NULL AND invoice_billing_contacts IS NULL AND invoice_memo IS NULL))
    ),
    CONSTRAINT customers_low_balance_amounts_check CHECK (
        jsonb_typeof(low_balance_amounts) = 'object'
        AND NOT jsonb_path_exists(low_balance_amounts,
            'strict $.keyvalue() ? (!(@.key like_regex "^[A-Z0-9]{3,12}$") || @.value.type() != "number" || !(@.value.string() like_regex "^[0-9]+$") || @.value > 9223372036854775807)')
    ),
    CONSTRAINT customers_usage_suspension_check CHECK ((usage_suspended_at IS NULL) = (usage_suspension_reason IS NULL)),
    CONSTRAINT customers_tax_id_pair_check CHECK ((tax_id_type IS NULL) = (tax_id_value IS NULL)),
    CONSTRAINT customers_limits_check CHECK (
        jsonb_typeof(limits) = 'object'
        AND NOT jsonb_path_exists(limits,
            'strict $.keyvalue() ? (!(@.key like_regex "^[a-z][a-z0-9_-]{0,63}$") || @.value.type() != "number" || !(@.value.string() like_regex "^[0-9]+$") || @.value > 9223372036854775807)')
    )
);
COMMENT ON TABLE billing.customers IS 'A merchant''s customers, one row each: its id is the subject id its sign-in issuer gives it (issuer NULL for the host''s own users).';
COMMENT ON COLUMN billing.customers.issuer IS 'The trusted issuer of the subject id, fixed at creation; NULL for the host''s own users.';
COMMENT ON COLUMN billing.customers.key IS 'The merchant''s own identifier for the customer, which usage and usage reads may name it by; never a UUID, so an id or key is never ambiguous. An erasure clears it.';
COMMENT ON COLUMN billing.customers.signed_in_at IS 'When the customer first signed in with a credential from its issuer, never an assertion or mapping; archives omit it.';
COMMENT ON COLUMN billing.customers.invoice_collection_method IS 'The customer''s invoice profile, copied onto its usage invoices with the other invoice_ columns; NULL has none (net 0, charged automatically).';
COMMENT ON COLUMN billing.customers.low_balance_amounts IS 'Low-balance notice thresholds by currency. A missing currency inherits the merchant''s setting, and zero disables the notice.';
COMMENT ON COLUMN billing.customers.default_payment_method_id IS 'Collects the customer''s usage invoices in every fiat currency and pays its card subscriptions that have no card of their own.';
COMMENT ON COLUMN billing.customers.collection_revoked_at IS 'When the customer revoked its collection agreement; each balance then spends only what it holds until a default card is set again.';
COMMENT ON COLUMN billing.customers.usage_suspended_at IS 'Since when the customer''s usage is refused (usage_suspended); NULL admits it. It refuses usage only.';
COMMENT ON COLUMN billing.customers.usage_suspension_reason IS 'Why the customer''s usage is suspended, as the change named it.';
COMMENT ON COLUMN billing.customers.tax_address IS 'Customer tax jurisdiction address (country, optional state, postal_code, city, line1). Cleared on customer erasure.';
COMMENT ON COLUMN billing.customers.tax_id_type IS 'Customer tax identifier kind (e.g. eu_vat, us_ein); set together with tax_id_value. Cleared on customer erasure.';
COMMENT ON COLUMN billing.customers.tax_id_value IS 'Customer tax identifier value; set together with tax_id_type. Cleared on customer erasure.';
COMMENT ON COLUMN billing.customers.tax_exempt IS 'Customer tax exemption posture: none (standard taxation), exempt (0 tax), or reverse (reverse-charge 0 tax).';
COMMENT ON COLUMN billing.customers.default_address_id IS 'Customer''s default saved address in billing.customer_addresses; cleared on address delete or customer erasure.';
COMMENT ON COLUMN billing.customers.limits IS 'A customer''s own amounts on the merchant''s limits by limit key, in native units of each limit''s form: micro-units of its meter''s unit, or its currency''s. A limit the merchant no longer declares holds nothing back.';

CREATE INDEX customers_id_idx ON billing.customers (id, merchant_id)
    WHERE issuer IS NULL AND signed_in_at IS NOT NULL;
CREATE INDEX customers_created_at_id_idx ON billing.customers (merchant_id, created_at DESC, id DESC);
COMMENT ON INDEX billing.customers_created_at_id_idx IS 'A merchant''s customers newest first, for keyset pagination in ListCustomers and ListMemberCustomers.';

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
    ADD CONSTRAINT customers_id_default_address_id_fkey
    FOREIGN KEY (merchant_id, id, default_address_id)
    REFERENCES billing.customer_addresses (merchant_id, customer_id, id)
    ON DELETE SET NULL (default_address_id)
    DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE billing.customer_sessions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    secret_hash bytea NOT NULL CHECK (octet_length(secret_hash) = 32),
    scopes text[] COLLATE "C" NOT NULL CHECK (
        COALESCE(array_ndims(scopes), 1) = 1
        AND cardinality(scopes) BETWEEN 1 AND 3
        AND scopes <@ ARRAY['portal', 'checkout', 'read_only']::text[]
        AND NOT ('read_only' = ANY(scopes) AND cardinality(scopes) > 1)
    ),
    created_by text NOT NULL CHECK (char_length(created_by) BETWEEN 1 AND 256),
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT customer_sessions_secret_hash_key UNIQUE (secret_hash),
    FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT customer_sessions_expiry_check CHECK (expires_at > created_at)
);
COMMENT ON TABLE billing.customer_sessions IS 'Short-lived opaque browser sessions for customers on /v1/me/*; only the SHA-256 digest of the bearer secret is stored. Retention: rows are deleted 24 hours after expires_at.';
COMMENT ON COLUMN billing.customer_sessions.secret_hash IS 'SHA-256 digest of the raw csess_ bearer secret; plaintext secrets are never stored.';

CREATE INDEX customer_sessions_customer_idx ON billing.customer_sessions (merchant_id, customer_id, created_at DESC)
    WHERE revoked_at IS NULL;
CREATE INDEX customer_sessions_expires_idx ON billing.customer_sessions (expires_at, merchant_id, id);

-- The built-in notifier's contacts: what imports and verified sign-in claims
-- report of the customers no live directory names.
CREATE TABLE billing.customer_contacts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    email text CHECK (email = btrim(email) AND email <> '' AND octet_length(email) <= 320),
    display_name text CHECK (display_name = btrim(display_name) AND display_name <> '' AND octet_length(display_name) <= 256),
    user_name text CHECK (user_name = btrim(user_name) AND user_name <> '' AND octet_length(user_name) <= 256),
    reported_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id),
    CONSTRAINT customer_contacts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id)
);
COMMENT ON TABLE billing.customer_contacts IS 'The built-in notifier''s contact for a customer: what the merchant''s import or the customer''s verified sign-in reported, for the customers no live directory names. An erased contact is a row with no values, dated by its erasure.';
COMMENT ON COLUMN billing.customer_contacts.reported_at IS 'The date of the last report: an import''s as_of, the sign-in claims'' or an erasure''s arrival. Undated claims leave this NULL.';
COMMENT ON COLUMN billing.customer_contacts.updated_at IS 'The last write to the contact.';

CREATE INDEX customer_contacts_email_idx ON billing.customer_contacts (merchant_id, lower(email))
    WHERE email IS NOT NULL;
CREATE INDEX customer_contacts_user_name_idx ON billing.customer_contacts (merchant_id, lower(user_name))
    WHERE user_name IS NOT NULL;
COMMENT ON INDEX billing.customer_contacts_user_name_idx IS 'Customer contacts by lowercased username within a merchant, for LandBookContacts collision checks.';

CREATE TABLE billing.psp_customers (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    remote_customer_ref text NOT NULL CHECK (btrim(remote_customer_ref) <> ''),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, psp_id),
    CONSTRAINT psp_customers_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT psp_customers_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.psp_customers IS 'A customer''s own customer record at a PSP (e.g. a Stripe cus_ id), one row per customer and PSP; two PSPs on the same rail keep separate records.';
COMMENT ON COLUMN billing.psp_customers.remote_customer_ref IS 'The PSP''s customer id (Stripe cus_), unique only within that PSP.';

CREATE UNIQUE INDEX psp_customers_psp_id_remote_customer_ref_key ON billing.psp_customers (merchant_id, psp_id, remote_customer_ref);

-- ---------------------------------------------------------------------------
-- Catalog
-- ---------------------------------------------------------------------------

CREATE TABLE billing.products (
    id uuid NOT NULL DEFAULT uuidv7(),
    key text NOT NULL,
    display_name text NOT NULL,
    description text,
    tier_group text CHECK (char_length(tier_group) BETWEEN 1 AND 100),
    tier_rank integer NOT NULL,
    archived boolean NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    revision bigint NOT NULL DEFAULT 1 CHECK (revision >= 1),
    credit_grant jsonb CHECK (credit_grant IS NULL OR (
        jsonb_typeof(credit_grant) = 'object'
        AND COALESCE((credit_grant ->> 'currency') ~ '^[A-Z0-9]{3,12}$', false)
        AND COALESCE((credit_grant ->> 'expires_after_days')::integer BETWEEN 1 AND 36500, false)
        AND ((COALESCE((credit_grant ->> 'amount')::bigint > 0, false) AND NOT COALESCE((credit_grant ->> 'from_payment')::boolean, false))
            OR (NOT (credit_grant ? 'amount') AND COALESCE((credit_grant ->> 'from_payment')::boolean, false)))
    )),
    ownership text CHECK (ownership IN ('unique', 'consumable', 'extend')),
    deleted_at timestamptz,
    required_entitlements text[] COLLATE "C" NOT NULL DEFAULT '{}' CHECK (cardinality(required_entitlements) <= 100 AND array_position(required_entitlements, NULL::text) IS NULL),
    entitlements text[] COLLATE "C" NOT NULL DEFAULT '{}' CHECK (cardinality(entitlements) <= 10000 AND billing.entitlement_keys_valid(entitlements)),
    tax_code text CHECK (btrim(tax_code) = tax_code AND octet_length(tax_code) BETWEEN 1 AND 64),
    shipping_profile text CHECK (shipping_profile IS NULL OR (btrim(shipping_profile) = shipping_profile AND octet_length(shipping_profile) BETWEEN 1 AND 64)),
    shipping_spec jsonb CHECK (shipping_spec IS NULL OR jsonb_typeof(shipping_spec) = 'object'),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT products_key_key UNIQUE (merchant_id, key),
    CONSTRAINT products_deleted_archived_check CHECK (deleted_at IS NULL OR archived)
);
COMMENT ON TABLE billing.products IS 'The things a merchant sells (catalog products): name, tier group, ownership rule, entitlements and the credit a purchase grants; prices belong to a product. A product is archived or soft-deleted, never removed. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.products.tier_group IS 'Products in one group are mutually exclusive: moving between them is an upgrade or downgrade.';
COMMENT ON COLUMN billing.products.tier_rank IS 'Higher is more premium; orders upgrades and downgrades within tier_group.';
COMMENT ON COLUMN billing.products.revision IS 'Advances when the product changes, its entitlement keys included.';
COMMENT ON COLUMN billing.products.credit_grant IS 'The credit a purchase grants; accepted purchases freeze its amount and expiry.';
COMMENT ON COLUMN billing.products.ownership IS 'How holdings combine: unique (one live, per tier group), consumable (units stack) or extend (windows queue); NULL derives it.';
COMMENT ON COLUMN billing.products.deleted_at IS 'Declaring the key again revives a deleted product.';
COMMENT ON COLUMN billing.products.required_entitlements IS 'Keys a customer must hold to order the product, in byte order.';
COMMENT ON COLUMN billing.products.entitlements IS 'Keys the product grants, in byte order: a holder holds them for each of its windows of the product, whenever each key was added; a removed key is held in none.';
COMMENT ON COLUMN billing.products.tax_code IS 'Optional vendor-neutral tax category code passed to external tax calculators.';
COMMENT ON COLUMN billing.products.shipping_profile IS 'Optional shipping profile key (e.g. standard, heavy); NULL marks a digital/non-shippable product incurring zero shipping overhead.';
COMMENT ON COLUMN billing.products.shipping_spec IS 'Optional physical package metadata (weight_grams, length_mm, width_mm, height_mm, requires_signature) passed to external shipping calculators.';

CREATE INDEX products_created_at_id_idx ON billing.products (merchant_id, created_at DESC, id DESC);
CREATE INDEX products_entitlements_idx ON billing.products USING gin (entitlements) WITH (fastupdate = off);

CREATE FUNCTION billing.guard_product_identity() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR NEW.merchant_id IS DISTINCT FROM OLD.merchant_id OR NEW.key IS DISTINCT FROM OLD.key THEN
        RAISE EXCEPTION 'product identity is immutable' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER immutable_product_identity BEFORE UPDATE ON billing.products
    FOR EACH ROW EXECUTE FUNCTION billing.guard_product_identity();
CREATE TRIGGER no_product_delete BEFORE DELETE ON billing.products
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER no_product_truncate BEFORE TRUNCATE ON billing.products
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.catalog_meters (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    key text NOT NULL CHECK (btrim(key) <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    event_type text,
    value_property text,
    aggregation text CHECK (aggregation IN ('sum', 'count', 'max', 'min', 'unique_count', 'latest')),
    unit text,
    dimensions jsonb NOT NULL,
    revision bigint NOT NULL DEFAULT 1 CHECK (revision >= 1),
    PRIMARY KEY (merchant_id, key)
);
COMMENT ON TABLE billing.catalog_meters IS 'Usage meters a merchant bills on: which usage event type each counts and how it adds them up (sum, count, max...), for metered pricing.';
COMMENT ON COLUMN billing.catalog_meters.event_type IS 'The usage event type; defaults to key.';
COMMENT ON COLUMN billing.catalog_meters.value_property IS 'The event property holding the quantity to aggregate: a key or a JSONPath; value when the meter names none, NULL for a count.';
COMMENT ON COLUMN billing.catalog_meters.dimensions IS 'Dimension name to the event property it reads (a key or a JSONPath), for filters and matrix pricing.';
COMMENT ON COLUMN billing.catalog_meters.revision IS 'Advances on every change to the meter definition.';

CREATE INDEX catalog_meters_event_type_idx ON billing.catalog_meters (merchant_id, COALESCE(NULLIF(event_type, ''::text), key));

CREATE TABLE billing.prices (
    id uuid NOT NULL DEFAULT uuidv7(),
    product_id uuid NOT NULL,
    kind text NOT NULL CHECK (kind IN ('fixed', 'metered')),
    amount bigint CHECK (amount >= 0),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    archived boolean NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    access_duration_hours integer CHECK (access_duration_hours > 0),
    key text NOT NULL CHECK (btrim(key) <> ''),
    revision bigint NOT NULL CHECK (revision >= 0),
    customer_amount jsonb,
    billing_interval_hours integer CHECK (billing_interval_hours > 0),
    quantity jsonb,
    deleted_at timestamptz,
    public_id text NOT NULL,
    provider_owned boolean NOT NULL DEFAULT false,
    provider_psp_id uuid,
    provider_snapshot jsonb,
    billing_interval_months integer,
    provider_access_default boolean NOT NULL DEFAULT false,
    sell_via text[],
    meter_key text,
    metered_terms jsonb,
    edits bigint NOT NULL CHECK (edits >= 0),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT prices_id_product_id_key UNIQUE (merchant_id, id, product_id),
    CONSTRAINT prices_product_key_revision_key UNIQUE (merchant_id, product_id, key, revision),
    CONSTRAINT prices_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT prices_provider_psp_fkey FOREIGN KEY (merchant_id, provider_psp_id) REFERENCES billing.psps (merchant_id, id),
    CONSTRAINT prices_meter_fkey FOREIGN KEY (merchant_id, meter_key) REFERENCES billing.catalog_meters (merchant_id, key) ON DELETE RESTRICT,
    CONSTRAINT prices_kind_terms_check CHECK (
        (kind = 'fixed' AND amount IS NOT NULL AND currency IS NOT NULL AND meter_key IS NULL AND metered_terms IS NULL)
        OR (kind = 'metered' AND amount IS NULL AND meter_key IS NOT NULL AND metered_terms IS NOT NULL
            AND jsonb_typeof(metered_terms) = 'object'
            AND access_duration_hours IS NULL AND billing_interval_hours IS NULL AND billing_interval_months IS NULL
            AND customer_amount IS NULL AND quantity IS NULL
            AND NOT provider_owned AND NOT provider_access_default AND sell_via IS NULL)
    ),
    CONSTRAINT prices_customer_amount_terms_check CHECK (customer_amount IS NULL OR (
        jsonb_typeof(customer_amount) = 'object' AND amount = 0
        AND billing_interval_hours IS NULL AND access_duration_hours IS NULL
        AND customer_amount ? 'min_amount' AND customer_amount ? 'max_amount'
        AND COALESCE((customer_amount ->> 'min_amount')::bigint > 0, false)
        AND COALESCE((customer_amount ->> 'max_amount')::bigint >= (customer_amount ->> 'min_amount')::bigint, false)
    )),
    CONSTRAINT prices_deleted_archived_check CHECK (deleted_at IS NULL OR archived),
    CONSTRAINT prices_provider_access_default_check CHECK (NOT provider_access_default OR (provider_owned AND access_duration_hours IS NULL)),
    CONSTRAINT prices_quantity_terms_check CHECK (quantity IS NULL OR (
        jsonb_typeof(quantity) = 'object' AND billing_interval_hours IS NOT NULL AND customer_amount IS NULL
        AND quantity ? 'min' AND quantity ? 'max'
        AND COALESCE((quantity ->> 'min')::integer >= 1, false)
        AND COALESCE((quantity ->> 'max')::integer >= (quantity ->> 'min')::integer AND (quantity ->> 'max')::integer <= 10000, false)
    )),
    CONSTRAINT prices_calendar_cadence_check CHECK (
        billing_interval_months IS NULL
        OR (billing_interval_hours IS NULL AND customer_amount IS NULL AND billing_interval_months BETWEEN 1 AND 1200)
    ),
    CONSTRAINT prices_provider_snapshot_check CHECK (
        (provider_psp_id IS NULL AND provider_snapshot IS NULL AND NOT provider_owned)
        OR (provider_owned AND provider_psp_id IS NOT NULL AND provider_snapshot IS NOT NULL AND jsonb_typeof(provider_snapshot) = 'object' AND COALESCE((provider_snapshot ->> 'psp_id') = provider_psp_id::text, false))
    ),
    CONSTRAINT prices_sell_via_check CHECK (
        sell_via IS NULL
        OR (NOT provider_owned AND cardinality(sell_via) > 0 AND sell_via <@ ARRAY['card', 'solana'])
    )
);
COMMENT ON TABLE billing.prices IS 'The prices a product sells at, fixed or metered, one immutable row per version; a retired price is archived or soft-deleted, never removed. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.prices.access_duration_hours IS 'Access each purchase grants; NULL: no expiry, whatever the billing cadence.';
COMMENT ON COLUMN billing.prices.key IS 'Product-local handle of the price''s version chain; one live version per key.';
COMMENT ON COLUMN billing.prices.edits IS 'Changes made to this version in place: archived, sell_via, deleted_at or its PSP links. Its key''s revision is its versions plus their edits.';
COMMENT ON COLUMN billing.prices.customer_amount IS 'Inclusive bounds of a customer-chosen amount; NULL: a fixed amount.';
COMMENT ON COLUMN billing.prices.billing_interval_hours IS 'Fixed-hour billing cadence; one-time when this and billing_interval_months are NULL.';
COMMENT ON COLUMN billing.prices.quantity IS 'Seat bounds {min, max} of a per-seat price; amount is per seat.';
COMMENT ON COLUMN billing.prices.deleted_at IS 'Declaring the same terms again revives a deleted price.';
COMMENT ON COLUMN billing.prices.public_id IS 'Immutable public id, product-key:price-key:v1 with percent-encoded keys.';
COMMENT ON COLUMN billing.prices.provider_owned IS 'A provider runs the price; its price_psp_bindings row names the provider object whose terms this row caches.';
COMMENT ON COLUMN billing.prices.provider_snapshot IS 'The provider object and cadence accepted for this version, kept when the binding moves to a newer one.';
COMMENT ON COLUMN billing.prices.provider_access_default IS 'Access ends at the verified provider service-period end, not after access_duration_hours.';
COMMENT ON COLUMN billing.prices.sell_via IS 'Methods our price sells through; NULL: every method the merchant has. Not a term.';

COMMENT ON COLUMN billing.prices.currency IS 'The price''s currency. Only a dynamic metered price names none: it charges each cash usage''s stated amount in that usage''s currency.';
COMMENT ON COLUMN billing.prices.metered_terms IS 'Metered pricing, allowance and filter, as accepted in this price version.';
COMMENT ON COLUMN billing.prices.meter_key IS 'The meter a metered price rates: for the holders of its product when the product is in a tier group, else for every other customer (the meter''s default). One live price per product and meter.';

CREATE UNIQUE INDEX prices_product_amount_window_key ON billing.prices
    (merchant_id, product_id, key, amount, currency, access_duration_hours, billing_interval_hours, customer_amount, billing_interval_months, provider_access_default, quantity) NULLS NOT DISTINCT
    WHERE kind = 'fixed';
CREATE UNIQUE INDEX prices_active_meter_idx ON billing.prices (merchant_id, meter_key, product_id)
    WHERE kind = 'metered' AND NOT archived;
CREATE INDEX prices_archived_created_at_id_idx ON billing.prices (merchant_id, archived, created_at DESC, id DESC);
CREATE INDEX prices_created_at_id_idx ON billing.prices (merchant_id, created_at DESC, id DESC);
CREATE UNIQUE INDEX prices_key_key ON billing.prices (merchant_id, product_id, key) WHERE NOT archived;
CREATE INDEX prices_public_id_idx ON billing.prices (merchant_id, sha256(public_id::bytea));

CREATE TRIGGER immutable_price_terms BEFORE DELETE OR UPDATE ON billing.prices
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('archived', 'updated_at', 'deleted_at', 'sell_via', 'edits');
CREATE TRIGGER no_price_truncate BEFORE TRUNCATE ON billing.prices
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- Account identity owns provider price objects. Labels live only on psps.
CREATE TABLE billing.price_psp_bindings (
    merchant_id uuid NOT NULL,
    price_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    rail text NOT NULL,
    plan_id text CHECK (btrim(plan_id) <> ''),
    price_ref text CHECK (btrim(price_ref) <> ''),
    recurring_billing_option_id text CHECK (btrim(recurring_billing_option_id) <> ''),
    plan_pda text CHECK (btrim(plan_pda) <> ''),
    flex_id text CHECK (btrim(flex_id) <> ''),
    configuration jsonb NOT NULL,
    provider_retired_at timestamptz,
    provider_seen_at timestamptz,
    PRIMARY KEY (merchant_id, price_id, psp_id),
    CONSTRAINT price_psp_bindings_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT price_psp_bindings_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT price_psp_bindings_nmi_check CHECK (rail <> 'nmi' OR (plan_id IS NOT NULL AND price_ref IS NULL AND recurring_billing_option_id IS NULL AND flex_id IS NULL AND plan_pda IS NULL)),
    CONSTRAINT price_psp_bindings_stripe_check CHECK (rail <> 'stripe' OR (price_ref IS NOT NULL AND plan_id IS NULL AND recurring_billing_option_id IS NULL AND flex_id IS NULL AND plan_pda IS NULL)),
    CONSTRAINT price_psp_bindings_ccbill_check CHECK (rail <> 'ccbill' OR ((recurring_billing_option_id IS NOT NULL OR flex_id IS NOT NULL) AND plan_id IS NULL AND price_ref IS NULL AND plan_pda IS NULL)),
    CONSTRAINT price_psp_bindings_solana_check CHECK (rail <> 'solana' OR (plan_pda IS NOT NULL AND price_ref IS NULL AND recurring_billing_option_id IS NULL AND flex_id IS NULL)),
    CONSTRAINT price_psp_bindings_configuration_identity_check CHECK (NOT (configuration ?| ARRAY['psp_id', 'rail', 'plan_id', 'price_id', 'recurring_billing_option_id', 'plan_pda', 'flex_id'])),
    CONSTRAINT price_psp_bindings_configuration_object_check CHECK (jsonb_typeof(configuration) = 'object')
);
COMMENT ON TABLE billing.price_psp_bindings IS 'Links a price to its objects at each PSP: the provider object it mirrors (NMI plan, Stripe price, CCBill FlexForm) or the Solana plan published for it.';
COMMENT ON COLUMN billing.price_psp_bindings.plan_id IS 'The NMI plan, or a Solana plan''s on-chain id beside its plan_pda.';
COMMENT ON COLUMN billing.price_psp_bindings.recurring_billing_option_id IS 'CCBill''s billing option; a CCBill link names it, its FlexForm (flex_id), or both.';
COMMENT ON COLUMN billing.price_psp_bindings.provider_retired_at IS 'When a read of the provider first saw the bound plan or price no longer sold (inactive, gone, or its Stripe product is); cleared when one sees it sold again. The price keeps resolving and billing.';
COMMENT ON COLUMN billing.price_psp_bindings.provider_seen_at IS 'When the read that last set provider_retired_at began: an older read never overwrites a newer one.';

CREATE UNIQUE INDEX price_psp_bindings_psp_id_plan_id_key ON billing.price_psp_bindings (merchant_id, psp_id, plan_id)
    WHERE plan_id IS NOT NULL;
CREATE UNIQUE INDEX price_psp_bindings_psp_id_plan_pda_key ON billing.price_psp_bindings (merchant_id, psp_id, plan_pda)
    WHERE plan_pda IS NOT NULL;
CREATE UNIQUE INDEX price_psp_bindings_psp_id_price_ref_key ON billing.price_psp_bindings (merchant_id, psp_id, price_ref)
    WHERE price_ref IS NOT NULL;
CREATE UNIQUE INDEX price_psp_bindings_psp_id_recurring_billing_option_id_key ON billing.price_psp_bindings (merchant_id, psp_id, recurring_billing_option_id)
    WHERE recurring_billing_option_id IS NOT NULL;
CREATE UNIQUE INDEX provider_price_one_binding_key ON billing.price_psp_bindings (merchant_id, price_id)
    WHERE plan_pda IS NULL AND (plan_id IS NOT NULL OR price_ref IS NOT NULL OR flex_id IS NOT NULL OR recurring_billing_option_id IS NOT NULL);

CREATE TABLE billing.price_migrations (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    from_price_id uuid,
    from_product_id uuid,
    from_price_key text CHECK (from_price_key <> ''),
    to_price_id uuid NOT NULL,
    unit_mrr bigint NOT NULL CHECK (unit_mrr >= 0),
    effective_at timestamptz NOT NULL,
    notice_ends_at timestamptz,
    acknowledged_short_notice boolean NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    canceled_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT price_migrations_from_price_id_fkey FOREIGN KEY (merchant_id, from_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT price_migrations_from_product_id_fkey FOREIGN KEY (merchant_id, from_product_id) REFERENCES billing.products (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT price_migrations_to_price_id_fkey FOREIGN KEY (merchant_id, to_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT price_migrations_source_check CHECK (
        (from_price_id IS NULL) = (from_price_key IS NOT NULL)
        AND (from_product_id IS NULL) = (from_price_key IS NULL)
    ),
    CONSTRAINT price_migrations_notice_check CHECK (notice_ends_at IS NULL OR NOT acknowledged_short_notice)
);
COMMENT ON TABLE billing.price_migrations IS 'A rule moving the subscribers of one price, or of every version of a price key but the target that existed at creation, to another price: each subscription created by created_at moves at its first renewal on or after greatest(effective_at, notice_ends_at). Moves are computed, never stored. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.price_migrations.unit_mrr IS 'What one seat of to_price_id adds to MRR.';
COMMENT ON COLUMN billing.price_migrations.notice_ends_at IS 'The end of the merchant''s notice window from created_at when the move raises a source''s cost per unit of time unacknowledged: no one moves before it.';
COMMENT ON COLUMN billing.price_migrations.canceled_at IS 'When it stopped: moves not yet applied or pushed never happen.';

CREATE INDEX price_migrations_created_at_id_idx ON billing.price_migrations (merchant_id, created_at DESC, id DESC);
CREATE INDEX price_migrations_from_key_created_at_id_idx ON billing.price_migrations (merchant_id, from_product_id, from_price_key, created_at DESC, id DESC)
    WHERE from_price_key IS NOT NULL;
CREATE INDEX price_migrations_from_price_id_idx ON billing.price_migrations (merchant_id, from_price_id)
    WHERE from_price_id IS NOT NULL;
CREATE INDEX price_migrations_to_price_id_idx ON billing.price_migrations (merchant_id, to_price_id);
-- The push scan walks the live rules.
CREATE INDEX price_migrations_live_idx ON billing.price_migrations (merchant_id, created_at, id)
    WHERE canceled_at IS NULL;

CREATE TABLE billing.catalog_allowances (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    key text NOT NULL CHECK (key ~ '^[a-z][a-z0-9_-]{0,63}$' AND key <> 'balance'),
    meter_key text CHECK (meter_key <> 'rated-spend'),
    rated_spend boolean NOT NULL,
    currency text CHECK (currency ~ '^[A-Z][A-Z0-9]{2,11}$'),
    amount bigint NOT NULL CHECK (amount >= 0),
    levels jsonb NOT NULL CHECK (jsonb_typeof(levels) = 'array' AND jsonb_array_length(levels) <= 32),
    usage_period_interval text CHECK (usage_period_interval ~ '^[1-9][0-9]{0,8} (minute|hour|day|week|month)s?$' OR usage_period_interval = 'billing_period'),
    usage_period_kind text CHECK (usage_period_kind IN ('fixed', 'rolling', 'rate')),
    overage text NOT NULL CHECK (overage IN ('refuse', 'charge')),
    overrun text NOT NULL CHECK (overrun IN ('require_estimate', 'admit_while_positive')),
    max_rollover_amount bigint NOT NULL CHECK (max_rollover_amount >= 0),
    min_rollover_amount bigint NOT NULL CHECK (min_rollover_amount >= 0 AND min_rollover_amount <= max_rollover_amount),
    preserve_overage_at_reset boolean NOT NULL,
    revision bigint NOT NULL DEFAULT 1 CHECK (revision >= 1),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, key),
    CONSTRAINT catalog_allowances_meter_key_fkey FOREIGN KEY (merchant_id, meter_key) REFERENCES billing.catalog_meters (merchant_id, key) ON DELETE RESTRICT,
    CONSTRAINT catalog_allowances_spends_check CHECK (
        meter_key IS NOT NULL AND currency IS NULL AND NOT rated_spend
        OR meter_key IS NULL AND currency IS NOT NULL),
    CONSTRAINT catalog_allowances_usage_period_check CHECK (
        (usage_period_interval IS NULL) = (usage_period_kind IS NULL)
        AND (usage_period_kind = 'fixed' OR usage_period_interval !~ 'month')
        AND (usage_period_interval <> 'billing_period' OR usage_period_kind = 'fixed')),
    CONSTRAINT catalog_allowances_rollover_check CHECK (
        max_rollover_amount = 0 AND NOT preserve_overage_at_reset
        OR NOT rated_spend AND usage_period_kind = 'fixed'),
    CONSTRAINT catalog_allowances_charge_check CHECK (
        overage = 'refuse'
        OR meter_key IS NOT NULL AND overrun = 'require_estimate' AND NOT preserve_overage_at_reset
           AND max_rollover_amount = 0 AND usage_period_interval IS NOT NULL
           AND usage_period_kind IS DISTINCT FROM 'rolling' AND usage_period_kind IS DISTINCT FROM 'rate')
);
COMMENT ON TABLE billing.catalog_allowances IS 'An allowance, a metered entitlement: what spends it (a meter''s count, rated spend, or credit in a declared unit), the amount every customer gets per usage period and the levels that raise it. A balance that refills (allowance_balances), or a counter in Redis for a refuse allowance of a day or less (rolling and rate included); on rated spend a cap on what usage cost.';
COMMENT ON COLUMN billing.catalog_allowances.overage IS 'What happens once it is used up: refuse refuses; charge includes the usage that fits it, judged at each use''s instant, and usage beyond it continues, priced by the meter''s metered price.';
COMMENT ON COLUMN billing.catalog_allowances.meter_key IS 'The declared meter it counts; NULL on rated spend or for credit.';
COMMENT ON COLUMN billing.catalog_allowances.currency IS 'The currency its amounts name: rated spend''s real currency, or a credit allowance''s declared unit; NULL on a declared meter.';
COMMENT ON COLUMN billing.catalog_allowances.amount IS 'The base: what every customer gets each usage period: micro-units (millionths) of a meter''s unit, at most 2^53, else native units of its currency.';
COMMENT ON COLUMN billing.catalog_allowances.levels IS 'In order, each {entitlement} with its amount and optional max_rollover_amount and min_rollover_amount, in the amount''s units: the last one a customer qualifies for gives its amount, else the base.';
COMMENT ON COLUMN billing.catalog_allowances.usage_period_interval IS 'How often it resets, in words (1 minute, 5 hours, 1 month) or billing_period; NULL never resets. A fixed window is the customer''s own: the interval''s grid shifted by a phase derived from the customer''s id.';
COMMENT ON COLUMN billing.catalog_allowances.max_rollover_amount IS 'At a reset what is left carries over up to this, at least min_rollover_amount: the new balance is min(max, max(min, ending)) plus the amount.';
COMMENT ON COLUMN billing.catalog_allowances.preserve_overage_at_reset IS 'An overspend (a balance below zero) carries into the next period, where otherwise a reset clears it.';

CREATE INDEX catalog_allowances_meter_key_idx ON billing.catalog_allowances (merchant_id, meter_key) WHERE meter_key IS NOT NULL;

CREATE TABLE billing.catalog_allowance_versions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    allowance_key text NOT NULL,
    revision bigint NOT NULL CHECK (revision >= 1),
    amount bigint NOT NULL CHECK (amount >= 0),
    levels jsonb NOT NULL CHECK (jsonb_typeof(levels) = 'array'),
    effective_from timestamptz NOT NULL,
    PRIMARY KEY (merchant_id, allowance_key, revision),
    CONSTRAINT catalog_allowance_versions_allowance_key_fkey FOREIGN KEY (merchant_id, allowance_key) REFERENCES billing.catalog_allowances (merchant_id, key) ON DELETE CASCADE
);
COMMENT ON TABLE billing.catalog_allowance_versions IS 'Each revision of an allowance: the amount and levels it gave from effective_from until the next. Billing judges a use of an allowance with overage charge by the revision in force at its instant, so an edit never re-judges usage before it. Retention: permanent, never pruned.';

CREATE TABLE billing.catalog_grants (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    entitlements text[] COLLATE "C" NOT NULL CHECK (cardinality(entitlements) <= 10000 AND billing.entitlement_keys_valid(entitlements)),
    revision bigint NOT NULL DEFAULT 1 CHECK (revision >= 1),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    effective_from timestamptz NOT NULL DEFAULT now(),
    superseded_at timestamptz,
    PRIMARY KEY (merchant_id, revision)
);
COMMENT ON TABLE billing.catalog_grants IS 'Each revision of the entitlement keys a merchant grants without a product to every customer, one with no customers row included. The row with superseded_at IS NULL is current; historical rows remain so allowance levels read the grants in force at each use. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.catalog_grants.entitlements IS 'The keys granted, in byte order.';
COMMENT ON COLUMN billing.catalog_grants.effective_from IS 'When this grant revision took effect.';
COMMENT ON COLUMN billing.catalog_grants.superseded_at IS 'When a newer revision replaced this one; NULL on the merchant''s current grant row.';

CREATE UNIQUE INDEX catalog_grants_current_key
    ON billing.catalog_grants (merchant_id)
    WHERE superseded_at IS NULL;

CREATE TABLE billing.shipping_rates (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    code text NOT NULL CHECK (btrim(code) = code AND octet_length(code) BETWEEN 1 AND 64),
    display_name text NOT NULL CHECK (btrim(display_name) = display_name AND octet_length(display_name) BETWEEN 1 AND 120),
    description text CHECK (description IS NULL OR (btrim(description) = description AND octet_length(description) BETWEEN 1 AND 240)),
    shipping_profile text CHECK (shipping_profile IS NULL OR (btrim(shipping_profile) = shipping_profile AND octet_length(shipping_profile) BETWEEN 1 AND 64)),
    currency text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    country text NOT NULL CHECK (country = '*' OR country ~ '^[A-Z]{2}$'),
    state text CHECK (state IS NULL OR (btrim(state) = state AND octet_length(state) BETWEEN 1 AND 64)),
    postal_code_prefix text CHECK (postal_code_prefix IS NULL OR (btrim(postal_code_prefix) = postal_code_prefix AND octet_length(postal_code_prefix) BETWEEN 1 AND 24)),
    base_amount bigint NOT NULL CHECK (base_amount >= 0),
    per_extra_unit_amount bigint NOT NULL DEFAULT 0 CHECK (per_extra_unit_amount >= 0),
    free_threshold_amount bigint CHECK (free_threshold_amount IS NULL OR free_threshold_amount >= 0),
    handling_days_min integer CHECK (handling_days_min IS NULL OR handling_days_min >= 0),
    handling_days_max integer CHECK (handling_days_max IS NULL OR handling_days_max >= 0),
    transit_days_min integer CHECK (transit_days_min IS NULL OR transit_days_min >= 0),
    transit_days_max integer CHECK (transit_days_max IS NULL OR transit_days_max >= 0),
    CHECK (handling_days_min IS NULL OR handling_days_max IS NULL OR handling_days_min <= handling_days_max),
    CHECK (transit_days_min IS NULL OR transit_days_max IS NULL OR transit_days_min <= transit_days_max),
    active boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id)
);
COMMENT ON TABLE billing.shipping_rates IS 'Merchant-configured manual shipping zone rates keyed by speed tier code, optional shipping profile, currency, and destination scope; pricing, scope, and delivery-day terms are immutable once created and only display_name, description, and active may change. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.shipping_rates.code IS 'Stable speed tier identifier (e.g. standard, express) preserved when buyers change addresses.';
COMMENT ON COLUMN billing.shipping_rates.shipping_profile IS 'Optional product shipping_profile this rate targets; NULL acts as a catch-all rate for any shippable profile.';
COMMENT ON COLUMN billing.shipping_rates.base_amount IS 'Base shipping charge in currency native units (micros for fiat) for the first shippable unit.';
COMMENT ON COLUMN billing.shipping_rates.per_extra_unit_amount IS 'Incremental shipping charge in currency native units for each additional shippable unit beyond the first.';
COMMENT ON COLUMN billing.shipping_rates.free_threshold_amount IS 'Order subtotal threshold (evaluated per shipping.free_shipping_basis) at or above which this rate charges 0.';

CREATE UNIQUE INDEX shipping_rates_active_scope_key
    ON billing.shipping_rates (merchant_id, code, shipping_profile, currency, country, state, postal_code_prefix)
    NULLS NOT DISTINCT
    WHERE active;
CREATE INDEX shipping_rates_lookup_idx
    ON billing.shipping_rates (merchant_id, currency, country, state)
    WHERE active;
CREATE INDEX shipping_rates_created_idx
    ON billing.shipping_rates (merchant_id, created_at DESC, id DESC);

CREATE TRIGGER immutable_shipping_rates BEFORE DELETE OR UPDATE ON billing.shipping_rates
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('display_name', 'description', 'active', 'updated_at');
CREATE TRIGGER immutable_shipping_rates_truncate BEFORE TRUNCATE ON billing.shipping_rates
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.discounts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    name text NOT NULL CHECK (btrim(name) <> '' AND octet_length(name) BETWEEN 1 AND 200),
    kind text NOT NULL CHECK (kind IN ('percent', 'fixed', 'free_shipping')),
    percent_bps integer CHECK (percent_bps BETWEEN 1 AND 10000),
    amount bigint CHECK (amount > 0),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    duration text NOT NULL CHECK (duration IN ('once', 'repeating', 'forever')),
    duration_cycles integer CHECK (duration_cycles BETWEEN 1 AND 1200),
    applies_to_product_ids uuid[] CHECK (
        applies_to_product_ids IS NULL
        OR (COALESCE(array_ndims(applies_to_product_ids), 1) = 1
            AND cardinality(applies_to_product_ids) BETWEEN 1 AND 100
            AND array_position(applies_to_product_ids, NULL::uuid) IS NULL)
    ),
    applies_to_price_ids uuid[] CHECK (
        applies_to_price_ids IS NULL
        OR (COALESCE(array_ndims(applies_to_price_ids), 1) = 1
            AND cardinality(applies_to_price_ids) BETWEEN 1 AND 100
            AND array_position(applies_to_price_ids, NULL::uuid) IS NULL)
    ),
    min_subtotal bigint CHECK (min_subtotal > 0),
    min_subtotal_currency text CHECK (min_subtotal_currency ~ '^[A-Z0-9]{3,12}$'),
    first_time_only boolean NOT NULL DEFAULT false,
    max_redemptions integer CHECK (max_redemptions > 0),
    max_redemptions_per_customer integer CHECK (max_redemptions_per_customer > 0),
    redeem_by timestamptz,
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'archived')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    archived_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT discounts_kind_terms_check CHECK (
        (kind = 'percent' AND percent_bps IS NOT NULL AND amount IS NULL AND currency IS NULL)
        OR (kind = 'fixed' AND percent_bps IS NULL AND amount IS NOT NULL AND currency IS NOT NULL)
        OR (kind = 'free_shipping' AND percent_bps IS NULL AND amount IS NULL AND currency IS NULL)
    ),
    CONSTRAINT discounts_repeating_cycles_check CHECK ((duration = 'repeating') = (duration_cycles IS NOT NULL)),
    CONSTRAINT discounts_min_subtotal_pair_check CHECK ((min_subtotal IS NULL) = (min_subtotal_currency IS NULL)),
    CONSTRAINT discounts_min_subtotal_currency_match_check CHECK (currency IS NULL OR min_subtotal_currency IS NULL OR currency = min_subtotal_currency),
    CONSTRAINT discounts_archived_check CHECK ((status = 'archived') = (archived_at IS NOT NULL)),
    CONSTRAINT discounts_per_customer_cap_check CHECK (max_redemptions IS NULL OR max_redemptions_per_customer IS NULL OR max_redemptions_per_customer <= max_redemptions)
);
COMMENT ON TABLE billing.discounts IS 'Reusable merchant discount definitions (percent in basis points, fixed amount in one currency, or free shipping) with immutable financial terms. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.discounts.percent_bps IS 'Percentage off in basis points (1..10000, where 10000 is 100%); NULL on fixed and free_shipping discounts.';
COMMENT ON COLUMN billing.discounts.amount IS 'Fixed discount amount in native currency units; NULL on percent and free_shipping discounts.';
COMMENT ON COLUMN billing.discounts.duration IS 'How long the discount applies: once (first invoice only), repeating (duration_cycles billing cycles on engine-owned subscriptions), or forever.';

CREATE INDEX discounts_created_idx ON billing.discounts (merchant_id, created_at DESC, id DESC);
CREATE INDEX discounts_status_created_idx ON billing.discounts (merchant_id, status, created_at DESC, id DESC);

CREATE TRIGGER immutable_discounts BEFORE DELETE OR UPDATE ON billing.discounts
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('name', 'max_redemptions', 'max_redemptions_per_customer', 'redeem_by', 'status', 'updated_at', 'archived_at');
CREATE TRIGGER immutable_discounts_truncate BEFORE TRUNCATE ON billing.discounts
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.discount_codes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    discount_id uuid NOT NULL,
    code text NOT NULL CHECK (octet_length(code) BETWEEN 1 AND 64 AND code ~ '^[A-Za-z0-9_-]+$'),
    code_normalized text GENERATED ALWAYS AS (upper(code)) STORED,
    customer_id uuid,
    max_redemptions integer CHECK (max_redemptions > 0),
    max_redemptions_per_customer integer CHECK (max_redemptions_per_customer > 0),
    expires_at timestamptz,
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'inactive')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT discount_codes_discount_id_id_key UNIQUE (merchant_id, discount_id, id),
    CONSTRAINT discount_codes_discount_fkey FOREIGN KEY (merchant_id, discount_id) REFERENCES billing.discounts (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_codes_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_codes_per_customer_cap_check CHECK (max_redemptions IS NULL OR max_redemptions_per_customer IS NULL OR max_redemptions_per_customer <= max_redemptions)
);
COMMENT ON TABLE billing.discount_codes IS 'Customer-facing promo codes pointing to reusable discounts, unique case-insensitively per merchant. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.discount_codes.code_normalized IS 'Uppercase code used for case-insensitive uniqueness and lookup.';

CREATE UNIQUE INDEX discount_codes_merchant_code_key ON billing.discount_codes (merchant_id, code_normalized);
CREATE INDEX discount_codes_discount_idx ON billing.discount_codes (merchant_id, discount_id, created_at DESC, id DESC);
CREATE INDEX discount_codes_created_idx ON billing.discount_codes (merchant_id, created_at DESC, id DESC);

-- ---------------------------------------------------------------------------
-- Payment methods
-- ---------------------------------------------------------------------------

CREATE TABLE billing.payment_methods (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    rail text NOT NULL,
    psp_id uuid,
    custodian text NOT NULL CHECK (custodian IN ('nmi', 'stripe', 'basis_theory', 'hyperswitch', 'platform')),
    card_vault_id uuid NOT NULL,
    rail_customer_ref text CHECK (rail_customer_ref <> ''),
    rail_method_ref text CHECK (rail_method_ref <> ''),
    card_brand text,
    card_last4 text CHECK (card_last4 ~ '^[0-9]{4}$'),
    card_exp_month smallint CHECK (card_exp_month BETWEEN 1 AND 12),
    card_exp_year smallint CHECK (card_exp_year BETWEEN 2000 AND 2199),
    billing_details jsonb,
    fingerprint text CHECK (fingerprint <> ''),
    network_token_id text CHECK (network_token_id <> ''),
    network_token_status text CHECK (network_token_status IN ('active', 'inactive', 'suspended', 'deleted')),
    network_token_par text CHECK (network_token_par <> ''),
    charge_via text NOT NULL CHECK (charge_via IN ('pan_proxy', 'network_token')),
    account_updater_checked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    status text NOT NULL CHECK (status IN ('requires_action', 'active', 'closed', 'replaced', 'removed', 'disputed')),
    replaced_by_id uuid,
    contact_cardholder_at timestamptz,
    setup_ref text,
    capture jsonb,
    card_changed_at timestamptz,
    version bigint NOT NULL DEFAULT 0,
    sync_status text NOT NULL DEFAULT 'verified' CHECK (sync_status IN ('verified', 'unverified', 'unconfirmed')),
    network_transaction_id text CHECK (network_transaction_id <> ''),
    erasure_operation_id uuid,
    erased_at timestamptz,
    erased_by text CHECK (erased_by IN ('customer', 'staff', 'retention', 'provider', 'purge')),
    erasure_reason text CHECK (erasure_reason IN ('owner_request', 'closed', 'compromised', 'expired', 'merchant_purge', 'provider_detached')),
    retention_due_at timestamptz,
    vault_environment text CHECK (vault_environment IN ('live', 'test', 'sandbox')),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT payment_methods_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    -- custodian and psp_id are the card_vaults row's kind and PSP: a card in a
    -- PSP's own vault names that PSP, one in a neutral vault none.
    CONSTRAINT payment_methods_card_vault_id_custodian_fkey FOREIGN KEY (merchant_id, card_vault_id, custodian) REFERENCES billing.card_vaults (merchant_id, id, kind) ON DELETE RESTRICT,
    CONSTRAINT payment_methods_card_vault_id_psp_id_fkey FOREIGN KEY (merchant_id, card_vault_id, psp_id) REFERENCES billing.card_vaults (merchant_id, id, psp_id) ON DELETE RESTRICT,
    CONSTRAINT payment_methods_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT payment_methods_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT payment_methods_replaced_by_id_fkey FOREIGN KEY (merchant_id, customer_id, replaced_by_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id),
    CONSTRAINT payment_methods_replaced_by_check CHECK ((status = 'replaced') = (replaced_by_id IS NOT NULL) AND replaced_by_id <> id),
    CONSTRAINT payment_methods_psp_vault_check CHECK ((psp_id IS NOT NULL) = (custodian IN ('nmi', 'stripe'))),
    CONSTRAINT payment_methods_capture_check CHECK (
        capture IS NULL
        OR (custodian = 'hyperswitch' AND jsonb_typeof(capture) = 'object' AND octet_length(capture::text) <= 16384)
    ),
    -- billing.BillingDetails: known keys only, every leaf a non-empty string.
    CONSTRAINT payment_methods_billing_details_check CHECK (
        jsonb_typeof(billing_details) = 'object' AND billing_details <> '{}'::jsonb
        AND billing_details - ARRAY['name', 'email', 'phone', 'address'] = '{}'::jsonb
        AND NOT jsonb_path_exists(billing_details - 'address', 'strict $.* ? (@.type() != "string" || @ == "")')
        AND CASE WHEN billing_details ? 'address' THEN jsonb_typeof(billing_details -> 'address') = 'object'
            AND billing_details -> 'address' <> '{}'::jsonb
            AND (billing_details -> 'address') - ARRAY['line1', 'line2', 'city', 'state', 'postal_code', 'country'] = '{}'::jsonb
            AND NOT jsonb_path_exists(billing_details -> 'address', 'strict $.* ? (@.type() != "string" || @ == "")') ELSE true END
    ),
    CONSTRAINT payment_methods_card_expiry_pair_check CHECK ((card_exp_month IS NULL) = (card_exp_year IS NULL)),
    CONSTRAINT payment_methods_setup_ref_check CHECK ((status = 'requires_action') = (setup_ref IS NOT NULL) AND setup_ref <> ''),
    CONSTRAINT payment_methods_erasure_state_check CHECK (
        (erased_at IS NULL AND erased_by IS NULL AND erasure_reason IS NULL)
        OR (erased_at IS NOT NULL AND erased_by IS NOT NULL AND erasure_reason IS NOT NULL AND erasure_operation_id IS NULL)
    )
);
COMMENT ON TABLE billing.payment_methods IS 'Customers'' saved cards, one row per card, each held by one vault (its custodian), with brand, last four, expiry and status.';
COMMENT ON COLUMN billing.payment_methods.rail IS 'nmi or stripe.';
COMMENT ON COLUMN billing.payment_methods.psp_id IS 'The PSP whose own vault holds the card, the only PSP that may charge it; NULL for a neutral vault''s card, which any PSP reaching the vault may charge.';
COMMENT ON COLUMN billing.payment_methods.custodian IS 'Its custodian''s kind: nmi or stripe is a PSP''s own vault; a neutral vault proxies the card to the processor at charge time.';
COMMENT ON COLUMN billing.payment_methods.rail_customer_ref IS 'NMI customer_vault_id (one per card); NULL where psp_customers holds the customer (Stripe).';
COMMENT ON COLUMN billing.payment_methods.rail_method_ref IS 'NMI billing_id, Stripe pm_, or the custodian token.';
COMMENT ON COLUMN billing.payment_methods.billing_details IS 'The billing details the customer gave with the card (billing.BillingDetails): name, email, phone and address, each a non-empty string; absent ones are left out.';
COMMENT ON COLUMN billing.payment_methods.fingerprint IS 'The holder''s fingerprint of the current card number.';
COMMENT ON COLUMN billing.payment_methods.network_token_par IS 'Payment account reference (PAR).';
COMMENT ON COLUMN billing.payment_methods.charge_via IS 'How a custodian card reaches the processor.';
COMMENT ON COLUMN billing.payment_methods.account_updater_checked_at IS 'When the vault last answered an account-updater request.';
COMMENT ON COLUMN billing.payment_methods.status IS 'requires_action awaits the bank''s authentication; only active is charged. closed, replaced, removed and disputed (charged back) are final: removed once its removal is admitted (the payment_method_delete:<id> operation erases it from its vault) or its vault reports it gone.';
COMMENT ON COLUMN billing.payment_methods.contact_cardholder_at IS 'When the issuer last asked for the cardholder to be contacted; cleared by the next change to the card.';
COMMENT ON COLUMN billing.payment_methods.setup_ref IS 'The provider setup awaiting the customer (a Stripe SetupIntent).';
COMMENT ON COLUMN billing.payment_methods.capture IS 'Custodian card-save binding: the encrypted SDK authorization until completion, then the token hash and method identity; never payment authority.';
COMMENT ON COLUMN billing.payment_methods.card_changed_at IS 'When the card last changed after its save: a new number, expiry, brand, holder handle or network token. NULL until then.';
COMMENT ON COLUMN billing.payment_methods.version IS 'Counts the card''s changes and advices (closed, contact cardholder): what a decision computed on the card compares.';
COMMENT ON COLUMN billing.payment_methods.sync_status IS 'Orthogonal provider verification standing: verified (confirmed against the PSP or created live), unverified (imported stub or flagged dirty awaiting a PSP read), or unconfirmed (a PSP read failed or returned missing/ambiguous vault state).';
COMMENT ON COLUMN billing.payment_methods.network_transaction_id IS 'The scheme transaction id (Visa TID, Mastercard Trace ID) from this card''s first approved customer-initiated charge across any gateway; written once and sent on later merchant-initiated charges.';
COMMENT ON COLUMN billing.payment_methods.erasure_operation_id IS 'In-flight method_delete action fencing this card while its vault erasure is unresolved; cleared when erasure completes or the action ends without succeeding.';
COMMENT ON COLUMN billing.payment_methods.erased_at IS 'When the card''s credential was confirmed erased from its vault (or reported detached/gone by the provider); NULL while the vault may still hold it.';
COMMENT ON COLUMN billing.payment_methods.erased_by IS 'Who initiated the confirmed erasure: customer, staff, retention, provider, or purge.';
COMMENT ON COLUMN billing.payment_methods.erasure_reason IS 'Why the credential was erased: owner_request, closed, compromised, expired, merchant_purge, or provider_detached.';
COMMENT ON COLUMN billing.payment_methods.retention_due_at IS 'Earliest instant this unerased card becomes eligible for automated retention evaluation; NULL when not scheduled.';
COMMENT ON COLUMN billing.payment_methods.vault_environment IS 'The vault account''s environment (live, test, sandbox) when the card was vaulted; NMI erasure refuses when the active PSP environment differs.';

CREATE UNIQUE INDEX payment_methods_card_vault_instrument_key ON billing.payment_methods (merchant_id, card_vault_id, rail_customer_ref, rail_method_ref) NULLS NOT DISTINCT
    WHERE rail_customer_ref IS NOT NULL OR rail_method_ref IS NOT NULL;
CREATE INDEX payment_methods_card_vault_id_network_token_id_idx ON billing.payment_methods (merchant_id, card_vault_id, network_token_id)
    WHERE network_token_id IS NOT NULL;
CREATE INDEX payment_methods_card_vault_id_rail_method_ref_idx ON billing.payment_methods (merchant_id, card_vault_id, rail_method_ref);
CREATE INDEX payment_methods_customer_id_created_at_id_idx ON billing.payment_methods (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX payment_methods_fingerprint_idx ON billing.payment_methods (merchant_id, fingerprint)
    WHERE fingerprint IS NOT NULL;
CREATE INDEX payment_methods_psp_id_refs_idx ON billing.payment_methods (merchant_id, psp_id, rail_customer_ref, rail_method_ref)
    WHERE psp_id IS NOT NULL;
CREATE INDEX payment_methods_psp_rail_method_ref_idx
    ON billing.payment_methods (merchant_id, psp_id, rail_method_ref)
    WHERE psp_id IS NOT NULL;
CREATE INDEX payment_methods_replaced_by_id_idx ON billing.payment_methods (merchant_id, replaced_by_id)
    WHERE replaced_by_id IS NOT NULL;
CREATE INDEX payment_methods_requires_action_idx ON billing.payment_methods (merchant_id, created_at)
    WHERE status = 'requires_action';
CREATE INDEX payment_methods_unverified_idx
    ON billing.payment_methods (merchant_id, psp_id, updated_at, id)
    WHERE sync_status <> 'verified';
COMMENT ON INDEX billing.payment_methods_unverified_idx IS 'O(1) dirty-record lookup for unverified or unconfirmed payment methods awaiting PSP verification.';
CREATE INDEX payment_methods_retention_due_idx
    ON billing.payment_methods (retention_due_at, merchant_id, id)
    WHERE erased_at IS NULL AND erasure_operation_id IS NULL AND retention_due_at IS NOT NULL;
COMMENT ON INDEX billing.payment_methods_retention_due_idx IS 'Cross-merchant due-work index for unerased, unfenced cards scheduled for retention evaluation.';

CREATE FUNCTION billing.guard_payment_method_status() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF OLD.status = 'requires_action' AND NEW.status IN ('requires_action', 'active', 'replaced', 'removed')
        AND (NEW.status <> 'replaced' OR OLD.capture IS NOT NULL) THEN
        RETURN NEW;
    END IF;
    IF OLD.status <> 'active' AND (NEW.status, NEW.replaced_by_id) IS DISTINCT FROM (OLD.status, OLD.replaced_by_id) THEN
        RAISE EXCEPTION 'payment method % is %, which is final', OLD.id, OLD.status USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'requires_action' AND OLD.status <> 'requires_action' THEN
        RAISE EXCEPTION 'payment method % was already saved', OLD.id USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_payment_method_status BEFORE UPDATE OF status, replaced_by_id ON billing.payment_methods
    FOR EACH ROW EXECUTE FUNCTION billing.guard_payment_method_status();

ALTER TABLE billing.customers ADD CONSTRAINT customers_id_default_payment_method_id_fkey
    FOREIGN KEY (merchant_id, id, default_payment_method_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id) ON DELETE SET NULL (default_payment_method_id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE billing.stored_card_checks (
    merchant_id uuid NOT NULL,
    payment_method_id uuid NOT NULL,
    due_at timestamptz NOT NULL,
    PRIMARY KEY (merchant_id, payment_method_id),
    CONSTRAINT stored_card_checks_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.stored_card_checks IS 'Vault-held cards (Basis Theory or the platform vault) to check for updates before their next renewal, and when each check is due; a row goes when none is due.';

CREATE INDEX stored_card_checks_due_at_idx ON billing.stored_card_checks (due_at);

CREATE TABLE billing.retired_credentials (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    custodian text NOT NULL CHECK (custodian IN ('nmi', 'stripe', 'basis_theory', 'hyperswitch', 'platform')),
    card_vault_id uuid NOT NULL,
    psp_id uuid,
    payment_method_id uuid,
    rail_customer_ref text CHECK (rail_customer_ref <> ''),
    rail_method_ref text CHECK (rail_method_ref <> ''),
    vault_environment text CHECK (vault_environment IN ('live', 'test', 'sandbox')),
    reason text NOT NULL CHECK (reason IN ('rotation', 'custody_remap')),
    retired_at timestamptz NOT NULL DEFAULT now(),
    retention_due_at timestamptz NOT NULL,
    erasure_operation_id uuid,
    erased_at timestamptz,
    erased_by text CHECK (erased_by IN ('staff', 'retention', 'provider', 'purge')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT retired_credentials_card_vault_id_custodian_fkey FOREIGN KEY (merchant_id, card_vault_id, custodian) REFERENCES billing.card_vaults (merchant_id, id, kind) ON DELETE RESTRICT,
    CONSTRAINT retired_credentials_card_vault_id_psp_id_fkey FOREIGN KEY (merchant_id, card_vault_id, psp_id) REFERENCES billing.card_vaults (merchant_id, id, psp_id) ON DELETE RESTRICT,
    CONSTRAINT retired_credentials_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT retired_credentials_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id) ON DELETE SET NULL (payment_method_id),
    CONSTRAINT retired_credentials_handle_check CHECK (rail_customer_ref IS NOT NULL OR rail_method_ref IS NOT NULL),
    CONSTRAINT retired_credentials_psp_vault_check CHECK ((psp_id IS NOT NULL) = (custodian IN ('nmi', 'stripe'))),
    CONSTRAINT retired_credentials_erasure_check CHECK (
        (erased_at IS NULL AND erased_by IS NULL)
        OR (erased_at IS NOT NULL AND erased_by IS NOT NULL AND erasure_operation_id IS NULL)
    )
);
COMMENT ON TABLE billing.retired_credentials IS 'Superseded custodian or vault handles left behind by card rotations or custody remaps, tracked until their scheduled retention erasure completes.';
COMMENT ON COLUMN billing.retired_credentials.custodian IS 'The vault kind holding this retired credential.';
COMMENT ON COLUMN billing.retired_credentials.card_vault_id IS 'The card vault row owning this retired credential.';
COMMENT ON COLUMN billing.retired_credentials.psp_id IS 'The PSP whose own vault holds the retired handle; NULL for neutral vaults.';
COMMENT ON COLUMN billing.retired_credentials.payment_method_id IS 'The payment_methods row whose rotation or remap retired this handle, if still present.';
COMMENT ON COLUMN billing.retired_credentials.rail_customer_ref IS 'Retired NMI customer_vault_id or vendor customer reference.';
COMMENT ON COLUMN billing.retired_credentials.rail_method_ref IS 'Retired NMI billing_id, Basis Theory/platform token ID, or HyperSwitch method ID.';
COMMENT ON COLUMN billing.retired_credentials.vault_environment IS 'The vault environment (live, test, sandbox) when the credential was retired.';
COMMENT ON COLUMN billing.retired_credentials.reason IS 'How the credential became superseded: rotation or custody_remap.';
COMMENT ON COLUMN billing.retired_credentials.retired_at IS 'When the credential was superseded.';
COMMENT ON COLUMN billing.retired_credentials.retention_due_at IS 'When the superseded credential becomes due for retention erasure.';
COMMENT ON COLUMN billing.retired_credentials.erasure_operation_id IS 'In-flight action fencing this retired credential while erasure is unresolved.';
COMMENT ON COLUMN billing.retired_credentials.erased_at IS 'When the retired credential was confirmed erased from its vault; NULL until then.';
COMMENT ON COLUMN billing.retired_credentials.erased_by IS 'Who erased the retired credential: staff, retention, provider, or purge.';

CREATE UNIQUE INDEX retired_credentials_handle_key
    ON billing.retired_credentials (merchant_id, card_vault_id, rail_customer_ref, rail_method_ref) NULLS NOT DISTINCT;
CREATE INDEX retired_credentials_retention_due_idx
    ON billing.retired_credentials (retention_due_at, merchant_id, id)
    WHERE erased_at IS NULL AND erasure_operation_id IS NULL;
COMMENT ON INDEX billing.retired_credentials_retention_due_idx IS 'Cross-merchant due-work index for unerased superseded credentials awaiting retention erasure.';

CREATE TABLE billing.credit_balances (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    balance bigint NOT NULL DEFAULT 0 CHECK (balance >= 0),
    opened_at timestamptz,
    low_alerted_at timestamptz,
    depleted_alerted_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    overdraft bigint NOT NULL DEFAULT 0 CHECK (overdraft >= 0),
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT credit_balances_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT credit_balances_opened_check CHECK (opened_at IS NOT NULL OR (balance = 0 AND overdraft = 0))
);
COMMENT ON TABLE billing.credit_balances IS 'A customer''s credit in one currency or one of the merchant''s units, read in one row on the admission path: what its grants hold, a unit''s overdraft, when it opened and its low-balance alerts. Credit is a closed-loop offset against the merchant''s own invoices, never withdrawn or transferred; what a customer owes is receivables''. Its first movement opens it.';
COMMENT ON COLUMN billing.credit_balances.balance IS 'Its grants'' remaining amounts: the ending_balance of its latest credit_transactions row. Moved only by balance.Post with each transaction.';
COMMENT ON COLUMN billing.credit_balances.opened_at IS 'When the customer first held the currency or unit, NULL before.';
COMMENT ON COLUMN billing.credit_balances.low_alerted_at IS 'When its low-balance alert was told, the balance at or under its low line; NULL while armed: back above the line, or its line changed.';
COMMENT ON COLUMN billing.credit_balances.depleted_alerted_at IS 'When its depleted alert was told, nothing left to spend; NULL while armed: spending capacity back.';
COMMENT ON COLUMN billing.credit_balances.overdraft IS 'What a unit''s usage took beyond its grants when it posted, settled by its grants live then or its next ones and reduced by a price fall; 0 in a real currency, whose excess is owed.';

CREATE TABLE billing.usage_accounts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    opened_at timestamptz,
    post_due_at timestamptz,
    post_checked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT usage_accounts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id)
);
COMMENT ON TABLE billing.usage_accounts IS 'A customer''s usage in one currency or unit: when it opened (the anchor of its anniversary usage periods) and when it next posts. Usage and running charges open it; its money is the wallet (a unit) or the receivable (a real currency).';
COMMENT ON COLUMN billing.usage_accounts.opened_at IS 'When the customer''s first usage or running charge in the currency opened it, NULL before: with its wallet''s opening, whichever came first, the anchor of its anniversary usage periods.';
COMMENT ON COLUMN billing.usage_accounts.post_checked_at IS 'When a posting last found nothing to post: it stays queued, and is dequeued only when a check a read lag later finds nothing either. A sync that queues it clears it, so usage a lagging read missed is posted.';
COMMENT ON COLUMN billing.usage_accounts.post_due_at IS 'When its usage next posts and its draft usage invoice is issued: an hour''s grace after the end of the period of its draft, else of its oldest unposted usage or running charge. Set when the event store stores its usage; NULL with neither, so a read asks the event store only while it is set.';

CREATE INDEX usage_accounts_post_due_at_idx ON billing.usage_accounts (post_due_at, merchant_id, customer_id, currency)
    WHERE post_due_at IS NOT NULL;
CREATE INDEX usage_accounts_queued_idx ON billing.usage_accounts (merchant_id) WHERE post_due_at IS NOT NULL;

-- A usage account anchors its anniversary periods: it is never deleted, and
-- neither its key nor when it opened changes.
CREATE FUNCTION billing.guard_usage_account() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR (NEW.merchant_id, NEW.customer_id, NEW.currency) IS DISTINCT FROM (OLD.merchant_id, OLD.customer_id, OLD.currency)
       OR OLD.opened_at IS NOT NULL AND NEW.opened_at IS DISTINCT FROM OLD.opened_at THEN
        RAISE EXCEPTION 'usage account facts in % cannot be rewritten', TG_TABLE_NAME USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_usage_account BEFORE DELETE OR UPDATE ON billing.usage_accounts
    FOR EACH ROW EXECUTE FUNCTION billing.guard_usage_account();
CREATE TRIGGER immutable_usage_accounts_truncate BEFORE TRUNCATE ON billing.usage_accounts
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- A credit balance carries its balance: it is never deleted, and neither its key nor
-- when it opened changes.
CREATE FUNCTION billing.guard_credit_balance() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR (NEW.merchant_id, NEW.customer_id, NEW.currency) IS DISTINCT FROM (OLD.merchant_id, OLD.customer_id, OLD.currency)
       OR OLD.opened_at IS NOT NULL AND NEW.opened_at IS DISTINCT FROM OLD.opened_at THEN
        RAISE EXCEPTION 'credit balance facts in % cannot be rewritten', TG_TABLE_NAME USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_credit_balance BEFORE DELETE OR UPDATE ON billing.credit_balances
    FOR EACH ROW EXECUTE FUNCTION billing.guard_credit_balance();
CREATE TRIGGER immutable_credit_balances_truncate BEFORE TRUNCATE ON billing.credit_balances
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.receivables (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    currency text NOT NULL,
    amount_due bigint NOT NULL DEFAULT 0 CHECK (amount_due >= 0),
    billing_mode text CHECK (billing_mode IN ('prepaid', 'arrears')),
    credit_limit bigint CHECK (credit_limit >= 0),
    usage_billing_anchor timestamptz,
    usage_next_bill_at timestamptz,
    usage_period_starts_at timestamptz,
    usage_minimum_invoice_amount bigint CHECK (usage_minimum_invoice_amount >= 0),
    usage_due_at timestamptz,
    due_alert_amount bigint CHECK (due_alert_amount >= 0),
    due_alerted_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    usage_collection_threshold bigint CHECK (usage_collection_threshold >= 0),
    delinquency_grace_days integer CHECK (delinquency_grace_days BETWEEN 0 AND 3650),
    delinquency_floor bigint CHECK (delinquency_floor >= 0),
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT receivables_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT receivables_currency_registry_check CHECK (
        currency IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR'))
);
COMMENT ON TABLE billing.receivables IS 'What a customer owes in one registry currency (never a merchant''s unit) and the terms it is billed on: its billing mode and credit line, its arrears billing schedule and its amount-due alert. Any writer opens it with the defaults.';
COMMENT ON COLUMN billing.receivables.amount_due IS 'What the customer''s usage invoices leave due: the sum of total - amount_paid over its draft, open and uncollectible usage invoices in the currency, moved in the transaction that changes one.';
COMMENT ON COLUMN billing.receivables.billing_mode IS 'Prepaid or billed in arrears; NULL until a settings write chooses it, read as prepaid.';
COMMENT ON COLUMN billing.receivables.credit_limit IS 'The customer''s own arrears credit line, 0 allowing no arrears; NULL is the merchant''s usage_billing credit_limit in the currency.';
COMMENT ON COLUMN billing.receivables.usage_billing_anchor IS 'The customer''s own monthly UTC anchor of a usage-billed currency''s pricing and invoicing; NULL follows the merchant''s billing_day as it is when read. Threshold payments never move it.';
COMMENT ON COLUMN billing.receivables.usage_next_bill_at IS 'The next monthly usage bill, past until its check runs; NULL while nothing is pending.';
COMMENT ON COLUMN billing.receivables.usage_period_starts_at IS 'Start of the usage pricing period its next bill ends: set when the receivable enrolls and when a scheduled bill runs, so a changed billing day moves periods only from the next bill.';
COMMENT ON COLUMN billing.receivables.usage_due_at IS 'When the receivable is next checked for billing: its bill date, unless a threshold or a reopened debt pulled it to then. NULL while nothing is pending.';
COMMENT ON COLUMN billing.receivables.due_alert_amount IS 'The customer''s own amount-due alert line; NULL inherits the merchant''s, and 0 turns it off.';
COMMENT ON COLUMN billing.receivables.due_alerted_at IS 'When its amount-due alert was told, amount_due at or over its line; NULL while armed: back under the line, or its line changed.';
COMMENT ON COLUMN billing.receivables.usage_collection_threshold IS 'The customer''s own collection threshold: its arrears are invoiced once they reach it; NULL is the merchant''s in the currency.';
COMMENT ON COLUMN billing.receivables.delinquency_grace_days IS 'The customer''s own delinquency grace, in days; NULL is the merchant''s in the currency.';
COMMENT ON COLUMN billing.receivables.delinquency_floor IS 'The customer''s own delinquency floor: the least overdue balance that makes it delinquent; NULL is the merchant''s in the currency.';

CREATE INDEX receivables_usage_due_at_idx ON billing.receivables (usage_due_at, merchant_id, customer_id, currency)
    WHERE usage_due_at IS NOT NULL;
CREATE INDEX receivables_delinquency_grace_days_idx ON billing.receivables (merchant_id, delinquency_grace_days)
    WHERE delinquency_grace_days IS NOT NULL;

-- A receivable is never deleted, and its key never changes.
CREATE FUNCTION billing.guard_receivable() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR (NEW.merchant_id, NEW.customer_id, NEW.currency) IS DISTINCT FROM (OLD.merchant_id, OLD.customer_id, OLD.currency) THEN
        RAISE EXCEPTION 'receivable facts in % cannot be rewritten', TG_TABLE_NAME USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_receivable BEFORE DELETE OR UPDATE ON billing.receivables
    FOR EACH ROW EXECUTE FUNCTION billing.guard_receivable();
CREATE TRIGGER immutable_receivables_truncate BEFORE TRUNCATE ON billing.receivables
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- ---------------------------------------------------------------------------
-- Subscriptions
-- ---------------------------------------------------------------------------

CREATE TABLE billing.subscriptions (
    id uuid NOT NULL DEFAULT uuidv7(),
    price_id uuid,
    product_id uuid NOT NULL,
    status text NOT NULL,
    rail text NOT NULL,
    collection_policy text NOT NULL CHECK (collection_policy IN ('provider', 'nmi_schedule', 'engine')),
    card_subscription boolean NOT NULL,
    rail_subscription_id text CHECK (rail_subscription_id <> ''),
    payment_method_id uuid,
    current_period_starts_at timestamptz,
    current_period_ends_at timestamptz,
    started_at timestamptz,
    ended_at timestamptz,
    canceled_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    tier_group text,
    deletion_scheduled_at timestamptz,
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    deleted_at timestamptz,
    row_version bigint NOT NULL DEFAULT 0,
    access_duration_hours_snapshot integer,
    quantity integer,
    provider_access_default_snapshot boolean NOT NULL DEFAULT false,
    rail_subscription_key text GENERATED ALWAYS AS (billing.rail_subscription_key(rail, rail_subscription_id)) STORED,
    checkout_session_id uuid,
    provider_read_at timestamptz,
    terms_source text CHECK (octet_length(terms_source) BETWEEN 1 AND 512),
    terms_price_id uuid,
    terms_amount bigint CHECK (terms_amount > 0),
    terms_currency text CHECK (terms_currency ~ '^[A-Z0-9]{3,12}$'),
    terms_cadence_hours integer CHECK (terms_cadence_hours >= 0 AND terms_cadence_hours % 24 = 0),
    terms_cadence_months integer CHECK (terms_cadence_months BETWEEN 0 AND 1200),
    terms_anchor_at timestamptz,
    terms_due_at timestamptz,
    rail_state jsonb CHECK (jsonb_typeof(rail_state) = 'object'),
    pending_from_price_id uuid,
    pending_price_id uuid,
    pending_quantity integer CHECK (pending_quantity BETWEEN 1 AND 10000),
    pending_effective_at timestamptz,
    pending_at timestamptz,
    tier_change_receipt jsonb CHECK (jsonb_typeof(tier_change_receipt) = 'object'),
    calendar_anchor_at timestamptz,
    cancel_at_period_end boolean NOT NULL DEFAULT false,
    end_reason text,
    grace_cutoff_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscriptions_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    CONSTRAINT subscriptions_terms_price_id_fkey FOREIGN KEY (merchant_id, terms_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscriptions_pending_from_price_id_fkey FOREIGN KEY (merchant_id, pending_from_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscriptions_pending_price_id_fkey FOREIGN KEY (merchant_id, pending_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscriptions_pending_check CHECK (num_nulls(pending_from_price_id, pending_price_id, pending_effective_at, pending_at) IN (0, 4) AND (pending_price_id IS NOT NULL OR pending_quantity IS NULL)),
    CONSTRAINT subscriptions_terms_check CHECK (num_nulls(terms_source, terms_price_id, terms_amount, terms_currency, terms_cadence_hours, terms_cadence_months, terms_anchor_at, terms_due_at) IN (0, 8)
        AND (terms_cadence_hours > 0) <> (terms_cadence_months > 0) AND terms_anchor_at <= terms_due_at AND (terms_cadence_months > 0 OR terms_anchor_at = terms_due_at)),
    CONSTRAINT subscriptions_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id),
    CONSTRAINT subscriptions_price_id_product_id_fkey FOREIGN KEY (merchant_id, price_id, product_id) REFERENCES billing.prices (merchant_id, id, product_id),
    CONSTRAINT subscriptions_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT subscriptions_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT subscriptions_customer_id_payment_method_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id) ON DELETE SET NULL (payment_method_id),
    CONSTRAINT subscriptions_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT subscriptions_cancel_at_period_end_check CHECK (
        NOT cancel_at_period_end
        OR (status = 'active' AND canceled_at IS NOT NULL AND end_reason IS NOT NULL AND ended_at IS NULL AND current_period_ends_at IS NOT NULL)
    ),
    CONSTRAINT subscriptions_canceled_ended_check CHECK (status <> 'ended' OR ended_at IS NOT NULL OR provider_read_at IS NULL),
    CONSTRAINT subscriptions_ended_requires_ended_at_check CHECK (status <> 'ended' OR ended_at IS NOT NULL OR (provider_read_at IS NULL AND collection_policy <> 'engine')),
    CONSTRAINT subscriptions_past_due_has_period_end_check CHECK (status <> 'past_due' OR current_period_ends_at IS NOT NULL),
    CONSTRAINT subscriptions_status_check CHECK (status IN ('active', 'past_due', 'ended')),
    CONSTRAINT subscriptions_end_reason_check CHECK (
        ((status = 'ended' OR cancel_at_period_end) AND end_reason IS NOT NULL AND end_reason IN (
            'user', 'merchant', 'dunning_exhausted', 'unpaid_cutoff',
            'provider_ended', 'chargeback', 'refund', 'upgrade', 'abandoned', 'unknown'
        ))
        OR (status <> 'ended' AND NOT cancel_at_period_end AND end_reason IS NULL)
    ),
    CONSTRAINT subscriptions_stop_pending_canceled_check CHECK (status = 'ended' OR cancel_at_period_end OR deletion_scheduled_at IS NULL),
    CONSTRAINT subscriptions_engine_binding_check CHECK (
        collection_policy <> 'engine'
        OR ((rail IN ('nmi', 'stripe') AND rail_subscription_id IS NULL) OR rail = 'solana')
    ),
    CONSTRAINT subscriptions_nmi_schedule_rail_check CHECK ((collection_policy = 'nmi_schedule') = (rail = 'nmi' AND collection_policy <> 'engine')),
    CONSTRAINT subscriptions_quantity_check CHECK (quantity IS NULL OR (quantity >= 1 AND collection_policy = 'engine' AND rail IN ('nmi', 'stripe'))),
    CONSTRAINT subscriptions_quantity_max_check CHECK (quantity <= 10000),
    CONSTRAINT subscriptions_valid_period_check CHECK (
        current_period_starts_at IS NULL
        OR current_period_ends_at IS NULL
        OR current_period_starts_at < current_period_ends_at
    ),
    CONSTRAINT subscriptions_ended_not_before_canceled_check CHECK (ended_at IS NULL OR canceled_at IS NULL OR ended_at >= canceled_at),
    CHECK (access_duration_hours_snapshot IS NULL OR access_duration_hours_snapshot > 0),
    CONSTRAINT subscriptions_provider_access_choice_check CHECK (NOT provider_access_default_snapshot OR access_duration_hours_snapshot IS NULL),
    CONSTRAINT subscriptions_started_check CHECK (started_at IS NOT NULL OR provider_read_at IS NULL),
    CONSTRAINT subscriptions_calendar_anchor_check CHECK (calendar_anchor_at IS NULL OR collection_policy = 'engine')
);
COMMENT ON TABLE billing.subscriptions IS 'Customers'' subscriptions to recurring prices, whether OpenRails or the PSP runs the billing: status, current period, card and how it ended. A dunning case lives on its renewal invoice (invoices.dunning_*).';
COMMENT ON COLUMN billing.subscriptions.price_id IS 'What the subscription bills. NULL on a provider-run subscription its source did not know the price of: it adds no MRR until its provider''s record or a later book states the price.';
COMMENT ON COLUMN billing.subscriptions.product_id IS 'Denormalized product ID for efficient user+product lookups without joining prices';
COMMENT ON COLUMN billing.subscriptions.status IS 'Top-level lifecycle: active = live paid term (will not renew when cancel_at_period_end is true); past_due = renewal unpaid, in recovery; ended = permanently over, never rebills again. Provider vocabulary is mapped onto this set at the boundary.';
COMMENT ON COLUMN billing.subscriptions.end_reason IS 'Why an ended or cancel_at_period_end subscription ends: user, merchant, dunning_exhausted, unpaid_cutoff, provider_ended, chargeback, refund, upgrade, abandoned or unknown; NULL otherwise.';
COMMENT ON COLUMN billing.subscriptions.payment_method_id IS 'The subscription''s own card. NULL on a priced card subscription (NMI, or Stripe collected by OpenRails) follows its customer''s default card.';
COMMENT ON COLUMN billing.subscriptions.card_subscription IS 'Whether a saved card OpenRails chooses pays it: an NMI subscription, or a Stripe one OpenRails collects. Written once, at insert, from its rail and collection policy; with a price and no card of its own, it charges its customer''s default card.';
COMMENT ON COLUMN billing.subscriptions.canceled_at IS 'When the cancel was decided; NULL on a canceled subscription whose source did not record when (an import). ended_at is when its access ends or ended.';
COMMENT ON COLUMN billing.subscriptions.tier_group IS 'Its product''s tier group, written with it by every write that moves its product, status or deletion (and by a product''s regrouping). Backs subscriptions_customer_id_tier_group_key: one live engine-owned subscription per (customer, tier group). Regrouping is refused while the product has a live plan change.';
COMMENT ON COLUMN billing.subscriptions.deletion_scheduled_at IS 'Set while the provider schedule of a canceling or canceled subscription may still bill: from the local cancel until its stop intent verifies the schedule gone. Holds the customer''s product and tier-group slot. On NMI it is also when the deferred delete runs.';
COMMENT ON COLUMN billing.subscriptions.psp_id IS 'The PSP account the subscription is on: a provider-run one''s, which runs its renewals; an OpenRails-run one''s, which its renewals charge through, the account its recurring agreement''s references belong to (a card a PSP''s own vault holds is that PSP''s). Its customer''s next card storing moves an OpenRails-run one on a merchant-vault card to the merchant''s preferred PSP that can charge it, with its open renewal invoices. Required.';
COMMENT ON COLUMN billing.subscriptions.tier_change_receipt IS 'On a Solana subscription a confirmed plan change replaced: the change''s transaction signature, target price, new subscription and the answer the customer got (models.SolanaTierChangeReceipt), answered again to a retried confirmation of the same transaction. NULL otherwise.';
COMMENT ON COLUMN billing.subscriptions.row_version IS 'Moves when a column UpdateSubscriptionAt writes back changes: every such write adds one, and a full-row write is refused once it has moved past its read; a staff cancel''s command is keyed by it (a re-cancel after a resume is a new command) and runs while the lifecycle staff read stands. The cancel and expiry notices are keyed by the version their decision wrote. The pending change and the terms are not written back and their readers re-check them under the row lock; provider_read_at, checkout_session_id, rail_state, tier_change_receipt and a respelling of the same provider id decide nothing: those writes leave it.';
COMMENT ON COLUMN billing.subscriptions.deleted_at IS 'Soft delete: set, the row is invisible to every live read. Set by `openrails prune`.';
COMMENT ON COLUMN billing.subscriptions.access_duration_hours_snapshot IS 'Access duration accepted for the current paid phase in hours; NULL means no scheduled expiry. Retained independently of repricing.';
COMMENT ON COLUMN billing.subscriptions.quantity IS 'Seats of a per-seat price: renewals bill the unit price times this. NULL unless the price is sold per seat; only an engine-owned NMI or Stripe subscription has seats.';
COMMENT ON COLUMN billing.subscriptions.provider_access_default_snapshot IS 'The accepted access choice for this phase: verified provider service-period end, otherwise the explicit access_duration_hours_snapshot. Existing accepted windows are never inferred to be defaults.';
COMMENT ON COLUMN billing.subscriptions.rail_subscription_key IS 'rail_subscription_id as an identity (billing.rail_subscription_key): every lookup by provider id matches it. A provider contact matching it spelled otherwise rewrites rail_subscription_id to the provider''s spelling.';
COMMENT ON COLUMN billing.subscriptions.checkout_session_id IS 'The checkout session whose payment created the subscription, kept by a membership that replaces it; NULL for one imported or started at its provider.';
COMMENT ON COLUMN billing.subscriptions.started_at IS 'When it began: as its provider states it, else the earliest evidence OpenRails holds (its period, a charge, its cancel decision, its end, its record). NULL only while no read of its provider has settled it (an import awaiting its first read).';
COMMENT ON COLUMN billing.subscriptions.current_period_starts_at IS 'When the current period began; NULL with current_period_ends_at set when no source recorded it (an import knows the paid-through, not the paid cycle''s start). Its cycle is its price''s.';
COMMENT ON COLUMN billing.subscriptions.ended_at IS 'When a canceled subscription ended: as its provider or book states it, else the last evidence that it was live (a charge of it, its cancel decision, its start). NULL while live (including when cancel_at_period_end is true) and on a canceled row awaiting its first provider read.';
COMMENT ON COLUMN billing.subscriptions.provider_read_at IS 'When a read of its provider last settled the subscription: a webhook''s or verification''s converge, or a pull''s decision. Set, an import no longer changes its end; NULL, none has (an imported row awaiting its first read).';
COMMENT ON COLUMN billing.subscriptions.terms_source IS 'With the other terms_ columns, the recurring terms a provider-run subscription''s provider last stated (NULL without; an engine-run one bills its price): from terms_due_at, each cycle bills terms_amount in terms_currency for all its seats on terms_price_id, every terms_cadence_hours or terms_cadence_months counted from terms_anchor_at (terms_due_at, or the day a calendar cadence keeps). terms_source is what accepted them (order:<invoice>, the provider''s record, a renewal, an upgrade). The terms they replaced are terms changes; the terms in force at a due are the earliest terms change taking effect after it, else these.';
COMMENT ON COLUMN billing.subscriptions.rail_state IS 'What its rail needs beyond rail_subscription_id: a CCBill subscription''s subaccount (client_subacc); a Solana subscription''s subscriber wallet (subscriber_wallet) and its plan''s creation time when it subscribed (plan_created_at, which a plan recreated at the same address no longer matches). Its plan, owner, treasury and mint are its price''s Solana binding; its rail_subscription_id is the subscription''s program account.';
COMMENT ON COLUMN billing.subscriptions.pending_price_id IS 'With the other pending_ columns, a customer''s or staff''s price or seat change waiting for the subscription''s first renewal on or after pending_effective_at (pending_quantity NULL keeps the seats), scheduled at pending_at. It applies only while the subscription still bills pending_from_price_id. Scheduling, canceling and applying it are pending_change subscription changes. A price migration''s moves are its rule''s, never here.';
COMMENT ON COLUMN billing.subscriptions.calendar_anchor_at IS 'What an engine subscription''s calendar cadence counts its periods from (calendarutil.NextBoundary): its start, or the renewal where its current calendar cadence began, written with that period. NULL on a fixed-hour cadence and on a provider-run subscription.';
COMMENT ON COLUMN billing.subscriptions.cancel_at_period_end IS 'When true, a period-end cancellation is scheduled: the subscription stays active through current_period_ends_at, will not renew, and transitions to canceled with ended_at = current_period_ends_at once the period ends.';
COMMENT ON COLUMN billing.subscriptions.grace_cutoff_at IS 'Ends derived access from the current terms or grace when verified renewal evidence does not support it. Independent and paid historical windows are evaluated separately.';

CREATE INDEX subscriptions_canceled_at_id_idx ON billing.subscriptions (merchant_id, canceled_at DESC, id DESC)
    WHERE deleted_at IS NULL AND canceled_at IS NOT NULL;
CREATE INDEX subscriptions_cancel_at_period_end_due_idx ON billing.subscriptions (current_period_ends_at, merchant_id, id)
    WHERE cancel_at_period_end AND status = 'active' AND deleted_at IS NULL;
CREATE INDEX subscriptions_checkout_session_id_idx ON billing.subscriptions (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;
CREATE INDEX subscriptions_created_at_id_idx ON billing.subscriptions (merchant_id, created_at DESC, id DESC)
    WHERE deleted_at IS NULL;
-- Engine renewals coming due: a due one nothing schedules is admitted.
CREATE INDEX subscriptions_current_period_ends_at_engine_due_global_idx
    ON billing.subscriptions (current_period_ends_at, merchant_id)
    WHERE collection_policy = 'engine'
      AND status IN ('active', 'past_due')
      AND deleted_at IS NULL;
CREATE INDEX subscriptions_current_period_ends_at_id_idx ON billing.subscriptions (merchant_id, current_period_ends_at, id)
    WHERE deleted_at IS NULL AND current_period_ends_at IS NOT NULL;
CREATE INDEX subscriptions_current_period_ends_at_period_overdue_idx ON billing.subscriptions (current_period_ends_at)
    WHERE status = 'active' AND (collection_policy = 'engine' OR provider_read_at IS NOT NULL);
-- Provider-run past_due rows, asked by id once the provider's grace passes with no read.
CREATE INDEX subscriptions_provider_past_due_idx ON billing.subscriptions (current_period_ends_at, merchant_id)
    WHERE status = 'past_due' AND collection_policy = 'provider' AND deleted_at IS NULL;
CREATE INDEX subscriptions_customer_id_created_at_id_idx ON billing.subscriptions (merchant_id, customer_id, created_at DESC, id DESC)
    WHERE deleted_at IS NULL;
-- One live engine-owned subscription per (customer, product) and per tier
-- group. A provider-owned one lands beside what the customer holds: its
-- provider bills it either way. An engine-owned one is also refused beside a
-- provider-owned one, by its writer (checkout's membership slot, a book's
-- landing).
CREATE UNIQUE INDEX subscriptions_customer_id_product_id_key ON billing.subscriptions (merchant_id, customer_id, product_id)
    WHERE collection_policy = 'engine' AND deleted_at IS NULL AND (status IN ('active', 'past_due') OR deletion_scheduled_at IS NOT NULL);
CREATE UNIQUE INDEX subscriptions_customer_id_tier_group_key ON billing.subscriptions (merchant_id, customer_id, tier_group)
    WHERE collection_policy = 'engine' AND tier_group IS NOT NULL AND deleted_at IS NULL AND (status IN ('active', 'past_due') OR deletion_scheduled_at IS NOT NULL);
CREATE INDEX subscriptions_destructive_scale_idx ON billing.subscriptions (merchant_id, customer_id, price_id)
    WHERE status IN ('active', 'past_due') AND deleted_at IS NULL;
CREATE INDEX subscriptions_ended_at_idx ON billing.subscriptions (merchant_id, ended_at)
    WHERE ended_at IS NOT NULL;
CREATE INDEX subscriptions_payment_method_id_current_period_ends_at_idx ON billing.subscriptions (merchant_id, payment_method_id, current_period_ends_at)
    WHERE deleted_at IS NULL AND payment_method_id IS NOT NULL AND status IN ('active', 'past_due');
CREATE INDEX subscriptions_payment_method_id_idx ON billing.subscriptions (merchant_id, payment_method_id)
    WHERE payment_method_id IS NOT NULL;
-- The pending changes: scheduled MRR, and the prices they hold.
CREATE INDEX subscriptions_pending_price_id_idx ON billing.subscriptions (merchant_id, pending_price_id)
    WHERE pending_price_id IS NOT NULL;
CREATE INDEX subscriptions_price_id_idx ON billing.subscriptions (merchant_id, price_id, id);
-- A price migration's pushes: provider-run subscribers of a price by period end.
CREATE INDEX subscriptions_price_id_period_end_idx ON billing.subscriptions (merchant_id, price_id, current_period_ends_at)
    WHERE collection_policy <> 'engine';
CREATE INDEX subscriptions_product_id_idx ON billing.subscriptions (merchant_id, product_id);
CREATE INDEX subscriptions_psp_id_idx ON billing.subscriptions (merchant_id, psp_id);
CREATE INDEX subscriptions_merchant_psp_active_idx
    ON billing.subscriptions (merchant_id, psp_id, id)
    WHERE deleted_at IS NULL;
CREATE INDEX subscriptions_merchant_psp_live_idx
    ON billing.subscriptions (merchant_id, psp_id, id)
    WHERE deleted_at IS NULL AND collection_policy <> 'engine' AND status IN ('active', 'past_due');
CREATE UNIQUE INDEX subscriptions_psp_id_rail_subscription_key_key ON billing.subscriptions (merchant_id, psp_id, rail_subscription_key)
    WHERE rail_subscription_key IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX subscriptions_started_at_idx ON billing.subscriptions (merchant_id, started_at);
CREATE INDEX subscriptions_status_idx ON billing.subscriptions (merchant_id, status, current_period_ends_at)
    WHERE deleted_at IS NULL AND status <> 'ended';
-- The subscriptions still waiting for their price or start, by PSP.
CREATE INDEX subscriptions_unknown_terms_idx ON billing.subscriptions (merchant_id, psp_id, started_at)
    WHERE deleted_at IS NULL AND (price_id IS NULL OR started_at IS NULL);

CREATE FUNCTION billing.preserve_subscription_collection_policy() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'billing', 'pg_catalog' AS $$
BEGIN
 IF NEW.collection_policy IS DISTINCT FROM OLD.collection_policy THEN
  IF OLD.collection_policy = 'nmi_schedule'
     AND NEW.collection_policy = 'engine'
     AND OLD.rail = 'nmi'
     AND NEW.rail = 'nmi'
     AND NEW.rail_subscription_id IS NULL THEN
   RETURN NEW;
  END IF;
  RAISE EXCEPTION 'subscription collection policy is immutable' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END;
$$;

CREATE TRIGGER subscriptions_collection_policy_immutable BEFORE UPDATE OF collection_policy ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.preserve_subscription_collection_policy();

-- Pure derivation of a subscription's dunning_state from its status,
-- collection_policy, and open renewal invoice dunning fields.
CREATE FUNCTION billing.derive_dunning_state(
    sub_status text,
    sub_collection_policy text,
    has_open_case boolean,
    inv_dunning_wait text,
    inv_dunning_resumed_at timestamptz,
    inv_dunning_declines integer,
    inv_dunning_transient_declines integer
) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN sub_status <> 'past_due' THEN NULL
        WHEN inv_dunning_wait = 'payment_method' THEN 'awaiting_method'
        WHEN inv_dunning_wait = 'advice' THEN 'issuer_deferred'
        WHEN inv_dunning_wait IS NULL
             AND inv_dunning_resumed_at IS NOT NULL
             AND COALESCE(inv_dunning_declines, 0) + COALESCE(inv_dunning_transient_declines, 0) = 0
            THEN 'resumed_backlog'
        WHEN NOT COALESCE(has_open_case, false) AND sub_collection_policy = 'engine' THEN 'awaiting_method'
        ELSE 'retrying'
    END;
$$;
COMMENT ON FUNCTION billing.derive_dunning_state(
    sub_status text,
    sub_collection_policy text,
    has_open_case boolean,
    inv_dunning_wait text,
    inv_dunning_resumed_at timestamptz,
    inv_dunning_declines integer,
    inv_dunning_transient_declines integer
) IS 'Derives a subscription''s recovery phase while status = past_due from its collection policy and open renewal invoice dunning fields; NULL otherwise.';

CREATE FUNCTION billing.subscription_is_live_engine(
    p_policy text,
    p_status text,
    p_deleted_at timestamptz,
    p_deletion_scheduled_at timestamptz
) RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT p_policy = 'engine'
       AND p_deleted_at IS NULL
       AND (p_status IN ('active', 'past_due')
            OR p_deletion_scheduled_at IS NOT NULL);
$$;
COMMENT ON FUNCTION billing.subscription_is_live_engine(p_policy text, p_status text, p_deleted_at timestamptz, p_deletion_scheduled_at timestamptz) IS 'Reports whether a subscription holds live engine-owned customer product and tier-group slots.';

CREATE TABLE billing.subscription_items (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    "position" integer NOT NULL DEFAULT 0 CHECK ("position" BETWEEN 0 AND 99),
    is_primary boolean NOT NULL DEFAULT false,
    product_id uuid NOT NULL,
    price_id uuid,
    tier_group text,
    quantity integer CHECK (quantity IS NULL OR quantity BETWEEN 1 AND 10000),
    access_duration_hours_snapshot integer CHECK (access_duration_hours_snapshot IS NULL OR access_duration_hours_snapshot > 0),
    provider_access_default_snapshot boolean NOT NULL DEFAULT false,
    rail_item_id text CHECK (rail_item_id <> ''),
    pending_price_id uuid,
    pending_quantity integer CHECK (pending_quantity BETWEEN 1 AND 10000),
    pending_remove boolean NOT NULL DEFAULT false,
    pending_effective_at timestamptz,
    pending_at timestamptz,
    subscription_live_engine boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    removed_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_items_subscription_id_id_key UNIQUE (merchant_id, subscription_id, id),
    CONSTRAINT subscription_items_subscription_id_fkey FOREIGN KEY (merchant_id, customer_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_items_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_items_price_id_product_id_fkey FOREIGN KEY (merchant_id, price_id, product_id) REFERENCES billing.prices (merchant_id, id, product_id) ON DELETE RESTRICT,
    CONSTRAINT subscription_items_pending_price_id_fkey FOREIGN KEY (merchant_id, pending_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_items_primary_price_check CHECK (is_primary OR price_id IS NOT NULL),
    CONSTRAINT subscription_items_primary_not_removed_check CHECK (NOT is_primary OR removed_at IS NULL),
    CONSTRAINT subscription_items_provider_access_choice_check CHECK (NOT provider_access_default_snapshot OR access_duration_hours_snapshot IS NULL),
    CONSTRAINT subscription_items_pending_check CHECK (
        (NOT pending_remove AND pending_price_id IS NULL AND pending_quantity IS NULL AND pending_effective_at IS NULL AND pending_at IS NULL)
        OR (
            removed_at IS NULL
            AND pending_effective_at IS NOT NULL
            AND pending_at IS NOT NULL
            AND (
                (pending_remove AND NOT is_primary AND pending_price_id IS NULL AND pending_quantity IS NULL)
                OR (NOT pending_remove AND (pending_price_id IS NOT NULL OR pending_quantity IS NOT NULL))
            )
        )
    )
);
COMMENT ON TABLE billing.subscription_items IS 'Recurring line items billed together on one subscription: one primary item mirrored with billing.subscriptions plus optional add-on items on supported rails.';
COMMENT ON COLUMN billing.subscription_items.is_primary IS 'True for the subscription''s primary plan item (position 0), mirrored with billing.subscriptions.product_id, price_id, quantity, and pending_* fields.';
COMMENT ON COLUMN billing.subscription_items.rail_item_id IS 'Provider subscription item identifier (Stripe si_...) on provider-owned Stripe subscriptions; NULL on engine-owned and other rails.';
COMMENT ON COLUMN billing.subscription_items.subscription_live_engine IS 'Mirrored from the parent subscription via billing.subscription_is_live_engine so customer-scoped product and tier-group uniqueness covers add-ons as well as primary items.';
COMMENT ON COLUMN billing.subscription_items.removed_at IS 'When a non-primary item left the subscription; NULL while live. Retained for invoice line and MRR history references.';

CREATE UNIQUE INDEX subscription_items_primary_live_key
    ON billing.subscription_items (merchant_id, subscription_id)
    WHERE is_primary AND removed_at IS NULL;
CREATE UNIQUE INDEX subscription_items_live_product_key
    ON billing.subscription_items (merchant_id, subscription_id, product_id)
    WHERE removed_at IS NULL;
CREATE UNIQUE INDEX subscription_items_live_tier_group_key
    ON billing.subscription_items (merchant_id, subscription_id, tier_group)
    WHERE tier_group IS NOT NULL AND removed_at IS NULL;
CREATE UNIQUE INDEX subscription_items_rail_item_key
    ON billing.subscription_items (merchant_id, subscription_id, rail_item_id)
    WHERE rail_item_id IS NOT NULL AND removed_at IS NULL;
CREATE UNIQUE INDEX subscription_items_customer_live_product_key
    ON billing.subscription_items (merchant_id, customer_id, product_id)
    WHERE subscription_live_engine AND removed_at IS NULL;
CREATE UNIQUE INDEX subscription_items_customer_live_tier_group_key
    ON billing.subscription_items (merchant_id, customer_id, tier_group)
    WHERE subscription_live_engine AND tier_group IS NOT NULL AND removed_at IS NULL;
CREATE INDEX subscription_items_subscription_pos_idx
    ON billing.subscription_items (merchant_id, subscription_id, "position", id)
    WHERE removed_at IS NULL;
CREATE INDEX subscription_items_price_id_idx
    ON billing.subscription_items (merchant_id, price_id)
    WHERE removed_at IS NULL AND price_id IS NOT NULL;
CREATE INDEX subscription_items_pending_idx
    ON billing.subscription_items (merchant_id, pending_effective_at)
    WHERE pending_effective_at IS NOT NULL AND removed_at IS NULL;
CREATE INDEX subscription_items_customer_product_live_idx
    ON billing.subscription_items (merchant_id, customer_id, product_id, subscription_id)
    INCLUDE (quantity, access_duration_hours_snapshot, provider_access_default_snapshot, is_primary)
    WHERE removed_at IS NULL;
CREATE INDEX subscription_items_product_customer_live_idx
    ON billing.subscription_items (merchant_id, product_id, customer_id, subscription_id)
    INCLUDE (quantity, access_duration_hours_snapshot, provider_access_default_snapshot, is_primary)
    WHERE removed_at IS NULL;

CREATE FUNCTION billing.guard_subscription_item() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    sub record;
    supports_multi boolean;
BEGIN
    IF TG_OP = 'UPDATE'
       AND pg_trigger_depth() > 1
       AND NEW.subscription_live_engine IS DISTINCT FROM OLD.subscription_live_engine
       AND NEW.merchant_id IS NOT DISTINCT FROM OLD.merchant_id
       AND NEW.id IS NOT DISTINCT FROM OLD.id
       AND NEW.subscription_id IS NOT DISTINCT FROM OLD.subscription_id
       AND NEW.customer_id IS NOT DISTINCT FROM OLD.customer_id
       AND NEW."position" IS NOT DISTINCT FROM OLD."position"
       AND NEW.is_primary IS NOT DISTINCT FROM OLD.is_primary
       AND NEW.product_id IS NOT DISTINCT FROM OLD.product_id
       AND NEW.price_id IS NOT DISTINCT FROM OLD.price_id
       AND NEW.tier_group IS NOT DISTINCT FROM OLD.tier_group
       AND NEW.quantity IS NOT DISTINCT FROM OLD.quantity
       AND NEW.access_duration_hours_snapshot IS NOT DISTINCT FROM OLD.access_duration_hours_snapshot
       AND NEW.provider_access_default_snapshot IS NOT DISTINCT FROM OLD.provider_access_default_snapshot
       AND NEW.rail_item_id IS NOT DISTINCT FROM OLD.rail_item_id
       AND NEW.pending_price_id IS NOT DISTINCT FROM OLD.pending_price_id
       AND NEW.pending_quantity IS NOT DISTINCT FROM OLD.pending_quantity
       AND NEW.pending_remove IS NOT DISTINCT FROM OLD.pending_remove
       AND NEW.pending_effective_at IS NOT DISTINCT FROM OLD.pending_effective_at
       AND NEW.pending_at IS NOT DISTINCT FROM OLD.pending_at
       AND NEW.created_at IS NOT DISTINCT FROM OLD.created_at
       AND NEW.updated_at IS NOT DISTINCT FROM OLD.updated_at
       AND NEW.removed_at IS NOT DISTINCT FROM OLD.removed_at THEN
        RETURN NEW;
    END IF;

    SELECT s.collection_policy, s.rail, s.status, s.deleted_at, s.deletion_scheduled_at
    INTO sub
    FROM billing.subscriptions s
    WHERE s.merchant_id = NEW.merchant_id
      AND s.customer_id = NEW.customer_id
      AND s.id = NEW.subscription_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'subscription item % references missing subscription %', NEW.id, NEW.subscription_id USING ERRCODE = '23503';
    END IF;
    supports_multi := (sub.collection_policy = 'engine' AND sub.rail IN ('stripe', 'nmi'))
        OR (sub.collection_policy = 'provider' AND sub.rail = 'stripe');
    IF NOT NEW.is_primary AND NOT supports_multi THEN
        RAISE EXCEPTION 'additional subscription items are only supported on engine Stripe/NMI or provider Stripe subscriptions' USING ERRCODE = '23514';
    END IF;
    IF NEW.quantity IS NOT NULL AND NOT supports_multi THEN
        RAISE EXCEPTION 'subscription item quantity is only supported on engine Stripe/NMI or provider Stripe subscriptions' USING ERRCODE = '23514';
    END IF;
    IF NEW.rail_item_id IS NOT NULL AND NOT (sub.collection_policy = 'provider' AND sub.rail = 'stripe') THEN
        RAISE EXCEPTION 'subscription item rail_item_id is only supported on provider Stripe subscriptions' USING ERRCODE = '23514';
    END IF;
    NEW.subscription_live_engine := billing.subscription_is_live_engine(
        sub.collection_policy, sub.status, sub.deleted_at, sub.deletion_scheduled_at
    );
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.guard_subscription_item() IS 'Enforces rail/policy eligibility for multi-item subscriptions, item quantities, and provider item IDs, and keeps subscription_live_engine aligned with the parent subscription.';
REVOKE ALL ON FUNCTION billing.guard_subscription_item() FROM PUBLIC;

CREATE TRIGGER guard_subscription_item BEFORE INSERT OR UPDATE ON billing.subscription_items
    FOR EACH ROW EXECUTE FUNCTION billing.guard_subscription_item();

CREATE FUNCTION billing.sync_subscription_items_live_engine() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    was_live boolean;
    now_live boolean;
BEGIN
    was_live := billing.subscription_is_live_engine(OLD.collection_policy, OLD.status, OLD.deleted_at, OLD.deletion_scheduled_at);
    now_live := billing.subscription_is_live_engine(NEW.collection_policy, NEW.status, NEW.deleted_at, NEW.deletion_scheduled_at);
    IF now_live IS DISTINCT FROM was_live THEN
        UPDATE billing.subscription_items
        SET subscription_live_engine = now_live
        WHERE merchant_id = NEW.merchant_id
          AND subscription_id = NEW.id
          AND removed_at IS NULL
          AND subscription_live_engine IS DISTINCT FROM now_live;
    END IF;
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.sync_subscription_items_live_engine() IS 'Propagates live-engine slot status changes from billing.subscriptions to live billing.subscription_items rows.';
REVOKE ALL ON FUNCTION billing.sync_subscription_items_live_engine() FROM PUBLIC;

CREATE TRIGGER sync_subscription_items_live_engine
    AFTER UPDATE OF status, deleted_at, deletion_scheduled_at, collection_policy ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.sync_subscription_items_live_engine();

CREATE TABLE billing.subscription_discounts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    discount_id uuid NOT NULL,
    discount_code_id uuid,
    name text NOT NULL CHECK (btrim(name) <> '' AND octet_length(name) BETWEEN 1 AND 200),
    kind text NOT NULL CHECK (kind IN ('percent', 'fixed', 'free_shipping')),
    percent_bps integer CHECK (percent_bps BETWEEN 1 AND 10000),
    amount bigint CHECK (amount > 0),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    duration text NOT NULL CHECK (duration IN ('repeating', 'forever')),
    duration_cycles integer CHECK (duration_cycles BETWEEN 1 AND 1200),
    cycles_applied integer NOT NULL DEFAULT 1 CHECK (cycles_applied >= 1),
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'exhausted', 'removed')),
    applied_at timestamptz NOT NULL DEFAULT now(),
    exhausted_at timestamptz,
    removed_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_discounts_subscription_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT subscription_discounts_discount_fkey FOREIGN KEY (merchant_id, discount_id) REFERENCES billing.discounts (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_discounts_code_fkey FOREIGN KEY (merchant_id, discount_id, discount_code_id) REFERENCES billing.discount_codes (merchant_id, discount_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_discounts_kind_terms_check CHECK (
        (kind = 'percent' AND percent_bps IS NOT NULL AND amount IS NULL AND currency IS NULL)
        OR (kind = 'fixed' AND percent_bps IS NULL AND amount IS NOT NULL AND currency IS NOT NULL)
        OR (kind = 'free_shipping' AND percent_bps IS NULL AND amount IS NULL AND currency IS NULL)
    ),
    CONSTRAINT subscription_discounts_repeating_cycles_check CHECK ((duration = 'repeating') = (duration_cycles IS NOT NULL)),
    CONSTRAINT subscription_discounts_cycles_check CHECK (duration_cycles IS NULL OR cycles_applied <= duration_cycles),
    CONSTRAINT subscription_discounts_lifecycle_check CHECK (
        (status = 'active' AND exhausted_at IS NULL AND removed_at IS NULL AND (duration_cycles IS NULL OR cycles_applied < duration_cycles))
        OR (status = 'exhausted' AND exhausted_at IS NOT NULL AND removed_at IS NULL AND duration_cycles IS NOT NULL AND cycles_applied = duration_cycles)
        OR (status = 'removed' AND removed_at IS NOT NULL AND exhausted_at IS NULL)
    )
);
COMMENT ON TABLE billing.subscription_discounts IS 'Frozen recurring discount terms (repeating or forever) attached to engine-owned subscriptions, counting applied billing cycles.';

CREATE UNIQUE INDEX subscription_discounts_active_sub_key ON billing.subscription_discounts (merchant_id, subscription_id)
    WHERE status = 'active';
CREATE INDEX subscription_discounts_subscription_idx ON billing.subscription_discounts (merchant_id, subscription_id, applied_at DESC, id DESC);

CREATE TABLE billing.subscription_changes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    occurred_at timestamptz NOT NULL DEFAULT now(),
    kind text NOT NULL,
    decision text,
    from_status text,
    to_status text,
    from_current_period_ends_at timestamptz,
    to_current_period_ends_at timestamptz,
    from_payment_method_id uuid,
    to_payment_method_id uuid,
    from_grace_ends_at timestamptz,
    to_grace_ends_at timestamptz,
    origin text,
    actor text,
    executor text,
    operation_id uuid,
    from_price_id uuid,
    to_price_id uuid,
    price_migration_id uuid,
    from_source text,
    from_amount bigint,
    from_currency text,
    from_cadence_hours integer,
    from_cadence_months integer,
    from_anchor_at timestamptz,
    from_due_at timestamptz,
    to_due_at timestamptz,
    to_quantity integer CHECK (to_quantity BETWEEN 1 AND 10000),
    reason text CHECK (reason <> ''),
    subscription_item_id uuid,
    from_dunning_state text,
    to_dunning_state text,
    end_reason text,
    cancel_action text,
    to_canceled_at timestamptz,
    to_ended_at timestamptz,
    from_quantity integer CHECK (from_quantity BETWEEN 1 AND 10000),
    risk_reason text,
    tx_xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_changes_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_changes_subscription_item_id_fkey FOREIGN KEY (merchant_id, subscription_id, subscription_item_id) REFERENCES billing.subscription_items (merchant_id, subscription_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_changes_from_price_id_fkey FOREIGN KEY (merchant_id, from_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_changes_to_price_id_fkey FOREIGN KEY (merchant_id, to_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_changes_price_migration_id_fkey FOREIGN KEY (merchant_id, price_migration_id) REFERENCES billing.price_migrations (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_changes_kind_check CHECK (
        kind IN (
            'status', 'card_selection', 'default_card', 'access', 'price',
            'renewal_missed', 'terms', 'price_migration_blocked',
            'pending_change', 'item_added', 'item_updated', 'item_removed',
            'reactivation', 'risk'
        )
    ),
    CONSTRAINT subscription_changes_cancel_action_check CHECK (
        cancel_action IN ('decided', 'amended', 'reversed')
    ),
    CONSTRAINT subscription_changes_cancel_check CHECK (
        CASE WHEN cancel_action IS NOT NULL THEN
            kind = 'status'
            AND (cancel_action = 'reversed') = (end_reason IS NULL)
            AND (cancel_action = 'reversed') = (to_canceled_at IS NULL)
            AND (cancel_action <> 'reversed' OR to_ended_at IS NULL)
            AND (to_ended_at IS NULL OR to_ended_at >= to_canceled_at)
        ELSE
            to_canceled_at IS NULL AND to_ended_at IS NULL
        END
    ),
    CONSTRAINT subscription_changes_risk_reason_check CHECK (
        risk_reason IN ('unverified')
    ),
    CONSTRAINT subscription_changes_risk_check CHECK (
        kind = 'risk' OR risk_reason IS NULL
    ),
    CONSTRAINT subscription_changes_status_check CHECK ((kind = 'status') = (to_status IS NOT NULL)),
    CONSTRAINT subscription_changes_price_check CHECK (
        (CASE
            WHEN kind IN ('price', 'item_added') THEN to_price_id IS NOT NULL
            WHEN kind = 'item_updated' THEN true
            WHEN kind = 'pending_change' THEN
                (subscription_item_id IS NULL AND (to_due_at IS NOT NULL) = (to_price_id IS NOT NULL))
                OR (subscription_item_id IS NOT NULL AND (to_price_id IS NULL OR to_due_at IS NOT NULL))
            ELSE to_price_id IS NULL
        END)
        AND (price_migration_id IS NULL OR kind IN ('price', 'price_migration_blocked'))
    ),
    CONSTRAINT subscription_changes_price_migration_blocked_check CHECK (kind <> 'price_migration_blocked' OR (price_migration_id IS NOT NULL AND from_price_id IS NOT NULL
        AND decision IN ('rail_requires_user_action', 'target_price_missing_rail_config', 'rail_push_failed', 'price_change_currency_mismatch', 'price_change_target_archived',
            'calendar_change_unsupported', 'nmi_interval_mismatch', 'nmi_amount_not_cent_representable', 'nmi_named_plan', 'nmi_plan_payments_unknown', 'nmi_schedule_missing'))),
    CONSTRAINT subscription_changes_renewal_missed_check CHECK (kind <> 'renewal_missed' OR (from_current_period_ends_at IS NOT NULL
        AND decision IN ('provider_skipped', 'provider_stalled', 'provider_reversed', 'provider_unrecorded', 'schedule_gone'))),
    CONSTRAINT subscription_changes_terms_check CHECK (
        (CASE
            WHEN kind = 'terms' THEN to_due_at IS NOT NULL
            WHEN kind = 'pending_change' THEN
                (subscription_item_id IS NULL AND (to_price_id IS NOT NULL) = (to_due_at IS NOT NULL))
                OR (subscription_item_id IS NOT NULL AND (to_price_id IS NULL OR to_due_at IS NOT NULL))
            ELSE to_due_at IS NULL
        END)
        AND (kind <> 'terms' OR (
            num_nulls(from_source, from_price_id, from_amount, from_currency, from_cadence_hours, from_cadence_months, from_anchor_at, from_due_at) = 0
            AND octet_length(from_source) BETWEEN 1 AND 512
            AND from_amount > 0
            AND from_currency ~ '^[A-Z0-9]{3,12}$'
            AND from_cadence_hours >= 0 AND from_cadence_hours % 24 = 0
            AND from_cadence_months BETWEEN 0 AND 1200
            AND (from_cadence_hours > 0) <> (from_cadence_months > 0)
            AND from_anchor_at <= from_due_at
            AND (from_cadence_months > 0 OR from_anchor_at = from_due_at)
        ))
    ),
    CONSTRAINT subscription_changes_item_kind_check CHECK (kind NOT IN ('item_added', 'item_updated', 'item_removed') OR subscription_item_id IS NOT NULL),
    CONSTRAINT subscription_changes_reactivation_check CHECK (kind <> 'reactivation' OR decision IS NOT NULL),
    CONSTRAINT subscription_changes_real_transition_check CHECK (
        kind <> 'status'
        OR from_status IS DISTINCT FROM to_status
        OR from_dunning_state IS DISTINCT FROM to_dunning_state
        OR from_current_period_ends_at IS DISTINCT FROM to_current_period_ends_at
        OR decision IN ('cancel', 'resume', 'reinstate')
        OR end_reason IS NOT NULL
        OR cancel_action IS NOT NULL
    ),
    CONSTRAINT subscription_changes_from_status_check CHECK (from_status IN ('active', 'past_due', 'ended')),
    CONSTRAINT subscription_changes_to_status_check CHECK (to_status IN ('active', 'past_due', 'ended')),
    CONSTRAINT subscription_changes_from_dunning_state_check CHECK (
        from_dunning_state IN ('retrying', 'awaiting_method', 'resumed_backlog', 'issuer_deferred')
    ),
    CONSTRAINT subscription_changes_to_dunning_state_check CHECK (
        to_dunning_state IN ('retrying', 'awaiting_method', 'resumed_backlog', 'issuer_deferred')
    ),
    CONSTRAINT subscription_changes_end_reason_check CHECK (
        end_reason IN (
            'user', 'merchant', 'dunning_exhausted', 'unpaid_cutoff',
            'provider_ended', 'chargeback', 'refund', 'upgrade', 'abandoned', 'unknown'
        )
    )
);
COMMENT ON TABLE billing.subscription_changes IS 'Append-only subscription change log, written by internal/subscriptionlog in the writer''s transaction: status and paid-period transitions (kind status; from_status NULL = row creation), a change of the card it renews on (kind card_selection: its own card; default_card: the customer''s default it follows), price changes (kind price; price_migration_id the migration that moved it), and a provider read''s shortening of access a book supplied (kind access: from_grace_ends_at the book''s end, NULL when open-ended; to_grace_ends_at the read''s), an NMI renewal decided missed (kind renewal_missed: from_current_period_ends_at its due, decision why; once per due), a price migration''s move that cannot be made (kind price_migration_blocked: price_migration_id the migration, from_price_id the price it stays on, decision why; once per migration), new provider terms (kind terms, written with them by observed.AcceptTerms: the from_ columns are the terms they replaced, in force until to_due_at, the first due of the new ones), and a pending change set or cleared (kind pending_change, written with it: decision scheduled, canceled or applied; a set one''s from_price_id, to_price_id, to_quantity and to_due_at are the subscription''s pending_ columns, reason a staff member''s). Before/after values are snapshots, not charging instructions. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.subscription_changes.end_reason IS 'The subscription''s end_reason at transition time; on a held provider cancel notice (decision notice_disputed), the reason that notice stated, with its detail in reason, kept for the end the provider''s read confirms.';
COMMENT ON COLUMN billing.subscription_changes.occurred_at IS 'When the change was made: a subscription write''s by its writer''s clock (the subscription''s updated_at), an import''s at the instant it records; a default-card change when recorded.';
COMMENT ON COLUMN billing.subscription_changes.subscription_item_id IS 'The subscription item affected by an item or pending change; NULL on subscription-wide changes.';
COMMENT ON COLUMN billing.subscription_changes.cancel_action IS 'Cancel episode action on a status change: decided, amended or reversed; NULL when the cancel decision did not change.';
COMMENT ON COLUMN billing.subscription_changes.to_canceled_at IS 'When the cancel was decided (decided_at); NULL on reversals and non-cancel changes.';
COMMENT ON COLUMN billing.subscription_changes.to_ended_at IS 'When the canceled subscription''s MRR ends; NULL when undated or on reversals.';
COMMENT ON COLUMN billing.subscription_changes.from_quantity IS 'Seat quantity before a price or item_updated change; NULL when unchanged or unknown.';
COMMENT ON COLUMN billing.subscription_changes.risk_reason IS 'Non-status MRR risk reason entered on kind = risk (unverified); NULL when cleared or on other kinds.';
COMMENT ON COLUMN billing.subscription_changes.tx_xid IS 'PostgreSQL transaction id (pg_current_xact_id()) grouping same-transaction subscription changes without session GUCs.';

-- Each subscription's pending changes in order: committed MRR.
CREATE INDEX subscription_changes_pending_change_idx ON billing.subscription_changes (merchant_id, subscription_id, id) WHERE kind = 'pending_change';
-- The prices pending changes hold.
CREATE INDEX subscription_changes_pending_change_from_price_id_idx ON billing.subscription_changes (merchant_id, from_price_id) WHERE kind = 'pending_change';
CREATE INDEX subscription_changes_pending_change_to_price_id_idx ON billing.subscription_changes (merchant_id, to_price_id) WHERE kind = 'pending_change';
CREATE INDEX subscription_changes_subscription_id_occurred_at_idx ON billing.subscription_changes (merchant_id, subscription_id, occurred_at, id);
-- A price migration's recorded moves: applied and blocked.
CREATE INDEX subscription_changes_price_migration_id_idx ON billing.subscription_changes (merchant_id, price_migration_id, subscription_id)
    WHERE price_migration_id IS NOT NULL;
-- A price migration's blocked move, once.
CREATE UNIQUE INDEX subscription_changes_price_migration_blocked_key ON billing.subscription_changes (merchant_id, price_migration_id, subscription_id)
    WHERE kind = 'price_migration_blocked';
-- The terms in force at a due: the earliest terms change taking effect after it.
CREATE INDEX subscription_changes_terms_idx ON billing.subscription_changes (merchant_id, subscription_id, to_due_at) WHERE kind = 'terms';
-- A renewal is decided missed once.
CREATE UNIQUE INDEX subscription_changes_renewal_missed_key ON billing.subscription_changes (merchant_id, subscription_id, from_current_period_ends_at)
    WHERE kind = 'renewal_missed';
CREATE INDEX subscription_changes_renewal_missed_due_idx ON billing.subscription_changes (merchant_id, from_current_period_ends_at, subscription_id)
    WHERE kind = 'renewal_missed';
COMMENT ON INDEX billing.subscription_changes_renewal_missed_due_idx IS 'A merchant''s recorded missed renewals by due instant, covering subscription_id for rebill cycle windows.';
-- The destructive-action breaker counts customers' own cancels.
CREATE INDEX subscription_changes_customer_cancel_idx ON billing.subscription_changes (occurred_at, merchant_id)
    WHERE kind = 'status' AND to_status = 'ended' AND origin = 'user';
CREATE INDEX subscription_changes_cancel_episodes_idx
    ON billing.subscription_changes (merchant_id, subscription_id, occurred_at, id)
    INCLUDE (cancel_action, end_reason, to_canceled_at, to_ended_at, reason, actor, origin, tx_xid)
    WHERE kind = 'status' AND cancel_action IS NOT NULL;
CREATE INDEX subscription_changes_risk_idx
    ON billing.subscription_changes (merchant_id, subscription_id, occurred_at, id)
    INCLUDE (kind, to_status, to_dunning_state, risk_reason, end_reason)
    WHERE kind = 'risk'
       OR (kind = 'status' AND (from_status = 'past_due' OR to_status = 'past_due'));

CREATE TRIGGER immutable_subscription_changes BEFORE DELETE OR UPDATE ON billing.subscription_changes
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_subscription_changes_truncate BEFORE TRUNCATE ON billing.subscription_changes
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- What OpenRails must read of a subscription at its PSP waits here, never
-- inline: one job per PSP reads the due rows oldest first, in the provider's
-- batches (NMI: 50 schedules a request), paced per account.
CREATE TABLE billing.psp_reads (
    merchant_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    reasons text[] NOT NULL CHECK (reasons <> '{}' AND reasons <@ ARRAY['import', 'resolve_schedule', 'requested', 'roster', 'unverified']),
    due_at timestamptz NOT NULL,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_read_at timestamptz,
    last_error text CHECK (last_error <> ''),
    blocked_by uuid,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, subscription_id),
    CONSTRAINT psp_reads_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT psp_reads_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT
) WITH (fillfactor = 70, autovacuum_vacuum_scale_factor = 0.05, autovacuum_vacuum_threshold = 50);
COMMENT ON TABLE billing.psp_reads IS 'Subscriptions queued for a read of their PSP, one row each (after an import or roster pull, to resolve a schedule, on request, or while unverified); one job per PSP reads them and removes what a read settled.';
COMMENT ON COLUMN billing.psp_reads.reasons IS 'Why it waits, a set: a read answers them together, and one whose condition still holds (unverified) stays.';
COMMENT ON COLUMN billing.psp_reads.due_at IS 'When the row is next read: the earliest any reason asked, or after a failed read''s backoff.';
COMMENT ON COLUMN billing.psp_reads.attempts IS 'Reads made while the row was queued. A failed read backs off.';
COMMENT ON COLUMN billing.psp_reads.blocked_by IS 'The holding incident the read waits on (a PSP''s credentials): it is not read, and nothing polls it, until the incident closes.';
CREATE INDEX psp_reads_verification_due_idx ON billing.psp_reads (due_at, merchant_id, psp_id) WHERE 'unverified' = ANY(reasons) AND blocked_by IS NULL;
CREATE INDEX psp_reads_psp_id_idx ON billing.psp_reads (merchant_id, psp_id);
COMMENT ON INDEX billing.psp_reads_psp_id_idx IS 'Queued reads of one PSP, for per-PSP counts and foreign-key enforcement without indexing due_at on blocked rows.';
CREATE INDEX psp_reads_unblocked_due_idx ON billing.psp_reads (merchant_id, psp_id, due_at, subscription_id)
    WHERE blocked_by IS NULL;
COMMENT ON INDEX billing.psp_reads_unblocked_due_idx IS 'Unblocked queued PSP reads by due instant, skipping reads parked on a holding incident.';
CREATE INDEX psp_reads_preparatory_due_idx ON billing.psp_reads (merchant_id, psp_id, due_at)
    WHERE reasons <> '{unverified}'::text[];
COMMENT ON INDEX billing.psp_reads_preparatory_due_idx IS 'Queued preparatory PSP reads (excluding verification-only rows) by due instant.';
CREATE INDEX psp_reads_blocked_by_idx ON billing.psp_reads (blocked_by, merchant_id, psp_id) WHERE blocked_by IS NOT NULL;

-- ---------------------------------------------------------------------------
-- Invoices, payments and access
-- ---------------------------------------------------------------------------

-- checkout_sessions_collection_action_id_fkey references actions and is added after it.
-- checkout_sessions_collection_id_fkey references payment_collections and is added after it.
-- checkout_sessions_invoice_id_fkey references invoices and is added after it.
-- checkout_sessions_payment_id_fkey references payments and is added after it.
CREATE TABLE billing.checkout_sessions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid,
    origin text NOT NULL CHECK (origin IN ('customer', 'merchant')),
    status text NOT NULL CHECK (status IN ('draft', 'open', 'complete', 'expired')),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    total bigint CHECK (total >= 0),
    draft_lines jsonb CHECK (jsonb_typeof(draft_lines) = 'array' AND jsonb_array_length(draft_lines) <= 100),
    revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
    idempotency_key text CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    request_digest bytea,
    lines_digest bytea CHECK (octet_length(lines_digest) = 32),
    invoice_id uuid,
    collection_id uuid,
    payment_id uuid,
    payment_method_id uuid,
    psp_id uuid,
    payment_status text NOT NULL,
    last_payment_error jsonb,
    expires_at timestamptz NOT NULL,
    completed_at timestamptz,
    expired_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    pay_url_secret_hash bytea CHECK (octet_length(pay_url_secret_hash) = 32),
    success_url text CHECK (success_url <> ''),
    cancel_url text CHECK (cancel_url <> ''),
    saved_payment_methods boolean,
    embedded boolean,
    customer_type text CHECK (customer_type IN ('new', 'returning', 'reactivated')),
    purchase_number integer CHECK (purchase_number > 0),
    opened_at timestamptz,
    submitted_at timestamptz,
    billing_country text CHECK (billing_country ~ '^[A-Z]{2}$'),
    ip_country text CHECK (ip_country ~ '^[A-Z]{2}$'),
    language text CHECK (language ~ '^[a-z]{2,8}(-[a-zA-Z0-9]{1,8})*$'),
    attribution_source text CHECK (attribution_source <> ''),
    attribution_medium text CHECK (attribution_medium <> ''),
    attribution_campaign text CHECK (attribution_campaign <> ''),
    attribution_term text CHECK (attribution_term <> ''),
    attribution_content text CHECK (attribution_content <> ''),
    attribution_referrer text CHECK (attribution_referrer <> ''),
    attribution_affiliate text CHECK (attribution_affiliate <> ''),
    subtotal bigint CHECK (subtotal >= 0),
    discount_amount bigint CHECK (discount_amount >= 0),
    discount_id uuid,
    discount_code_id uuid,
    draft_discount_code text CHECK (draft_discount_code IS NULL OR (octet_length(draft_discount_code) BETWEEN 1 AND 64 AND draft_discount_code ~ '^[A-Za-z0-9_-]+$')),
    tax_amount bigint CHECK (tax_amount >= 0),
    tax_inclusive_amount bigint CHECK (tax_inclusive_amount >= 0),
    tax_provider text CHECK (tax_provider IN ('none', 'external')),
    tax_calculation_id text CHECK (tax_calculation_id <> ''),
    tax_address jsonb CHECK (tax_address IS NULL OR jsonb_typeof(tax_address) = 'object'),
    tax_exempt text CHECK (tax_exempt IN ('none', 'exempt', 'reverse')),
    customer_tax_id jsonb CHECK (customer_tax_id IS NULL OR jsonb_typeof(customer_tax_id) = 'object'),
    collect_shipping boolean NOT NULL DEFAULT false,
    shipping_address jsonb CHECK (shipping_address IS NULL OR jsonb_typeof(shipping_address) = 'object'),
    billing_address jsonb CHECK (billing_address IS NULL OR jsonb_typeof(billing_address) = 'object'),
    shipping_options jsonb CHECK (shipping_options IS NULL OR jsonb_typeof(shipping_options) = 'array'),
    shipping_option jsonb CHECK (shipping_option IS NULL OR jsonb_typeof(shipping_option) = 'object'),
    shipping_amount bigint NOT NULL DEFAULT 0 CHECK (shipping_amount >= 0),
    shipping_provider text NOT NULL DEFAULT 'none' CHECK (shipping_provider IN ('none', 'manual', 'external')),
    shipping_quote_id text CHECK (shipping_quote_id IS NULL OR shipping_quote_id <> ''),
    shipping_quote_expires_at timestamptz,
    tax_provider_key text CHECK (tax_provider_key IS NULL OR tax_provider_key <> ''),
    tax_behavior text CHECK (tax_behavior IS NULL OR tax_behavior IN ('exclusive', 'inclusive')),
    tax_valuation jsonb CHECK (tax_valuation IS NULL OR jsonb_typeof(tax_valuation) = 'object'),
    collection_action_id uuid,
    credited_amount bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (merchant_id, id),
    UNIQUE (merchant_id, customer_id, id),
    FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    FOREIGN KEY (merchant_id, customer_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id),
    FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id),
    CONSTRAINT checkout_sessions_discount_fkey FOREIGN KEY (merchant_id, discount_id) REFERENCES billing.discounts (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT checkout_sessions_discount_code_fkey FOREIGN KEY (merchant_id, discount_id, discount_code_id) REFERENCES billing.discount_codes (merchant_id, discount_id, id) ON DELETE RESTRICT,
    CONSTRAINT checkout_sessions_collection_check CHECK (num_nonnulls(collection_id, collection_action_id) <= 1),
    CONSTRAINT checkout_sessions_credited_amount_check CHECK (
        credited_amount >= 0
        AND (
            (total IS NULL AND credited_amount = 0)
            OR (total IS NOT NULL AND credited_amount <= total)
        )
    ),
    CONSTRAINT checkout_sessions_request_check CHECK ((idempotency_key IS NOT NULL) = (request_digest IS NOT NULL)),
    CONSTRAINT checkout_sessions_customer_id_check CHECK (
        customer_id IS NOT NULL
        OR (
            origin = 'merchant'
            AND status IN ('open', 'expired')
            AND payment_status = 'requires_payment_method'
            AND collection_id IS NULL
            AND collection_action_id IS NULL
            AND payment_id IS NULL
            AND payment_method_id IS NULL
            AND invoice_id IS NULL
        )
    ),
    CONSTRAINT checkout_sessions_draft_check CHECK (
        (status = 'draft') = (draft_lines IS NOT NULL)
        AND (status = 'draft') = (currency IS NULL)
        AND (status = 'draft') = (subtotal IS NULL)
        AND (status = 'draft') = (discount_amount IS NULL)
        AND (status = 'draft') = (tax_amount IS NULL)
        AND (status = 'draft') = (tax_inclusive_amount IS NULL)
        AND (status = 'draft') = (tax_provider IS NULL)
        AND (status = 'draft') = (tax_exempt IS NULL)
        AND (status = 'draft') = (total IS NULL)
        AND (status = 'draft' OR (total = subtotal - discount_amount + shipping_amount + tax_amount AND draft_discount_code IS NULL))
        AND (status <> 'draft' OR (origin = 'customer' AND idempotency_key IS NULL AND lines_digest IS NULL
            AND collection_id IS NULL AND collection_action_id IS NULL AND payment_id IS NULL AND pay_url_secret_hash IS NULL AND purchase_number IS NULL
            AND discount_id IS NULL AND discount_code_id IS NULL AND tax_calculation_id IS NULL AND customer_tax_id IS NULL
            AND tax_provider_key IS NULL AND tax_behavior IS NULL AND tax_valuation IS NULL
            AND shipping_amount = 0 AND shipping_provider = 'none'))
    ),
    CONSTRAINT checkout_sessions_discount_check CHECK (
        (discount_amount IS NULL OR discount_amount = 0 OR discount_id IS NOT NULL)
        AND (discount_code_id IS NULL OR discount_id IS NOT NULL)
    ),
    CONSTRAINT checkout_sessions_complete_check CHECK ((status = 'complete') = (invoice_id IS NOT NULL) AND (status = 'complete') = (completed_at IS NOT NULL)),
    CONSTRAINT checkout_sessions_expired_check CHECK (status <> 'expired' OR expired_at IS NOT NULL),
    CONSTRAINT checkout_sessions_facts_check CHECK ((customer_type IS NULL) = (purchase_number IS NULL)),
    CONSTRAINT checkout_sessions_payment_check CHECK (
        CASE status
            WHEN 'draft' THEN payment_status = 'requires_payment_method'
            WHEN 'open' THEN payment_status IN ('requires_payment_method', 'requires_action', 'processing')
            WHEN 'complete' THEN payment_status = 'succeeded'
            ELSE payment_status IN ('requires_payment_method', 'succeeded')
        END
    ),
    CONSTRAINT checkout_sessions_pay_url_check CHECK (
        (pay_url_secret_hash IS NOT NULL) = (embedded IS NOT NULL AND saved_payment_methods IS NOT NULL)
        AND (pay_url_secret_hash IS NOT NULL OR (success_url IS NULL AND cancel_url IS NULL))
    )
);
COMMENT ON TABLE billing.checkout_sessions IS 'A purchase in progress: a draft the customer edits (their cart, one per customer, priced on every read), then frozen terms once they start to pay. Settlement makes a paid invoice. Retention: a draft is deleted 30 days after its last change (expires_at); an expired session with no collection or payment is deleted 90 days after expiry; all other sessions are permanent.';
COMMENT ON COLUMN billing.checkout_sessions.draft_lines IS 'A draft''s lines, [{price_id, quantity, amount}] with quantity and amount optional; NULL once frozen into checkout_session_lines.';
COMMENT ON COLUMN billing.checkout_sessions.revision IS 'Counts a draft''s changes; a freeze names the revision its customer saw, and the session keeps it. 0 on a session created from lines.';
COMMENT ON COLUMN billing.checkout_sessions.expires_at IS 'A draft''s deletion, 30 days after its last change; an open session''s payment deadline.';
COMMENT ON COLUMN billing.checkout_sessions.created_at IS 'When the session was created; for one frozen from a draft, when it froze.';
COMMENT ON COLUMN billing.checkout_sessions.tax_amount IS 'Exclusive tax added to subtotal - discount_amount; 0 when tax is disabled or inclusive.';
COMMENT ON COLUMN billing.checkout_sessions.tax_inclusive_amount IS 'Inclusive tax already contained within subtotal - discount_amount; never added to total.';
COMMENT ON COLUMN billing.checkout_sessions.tax_provider IS 'Tax engine used when freezing the checkout session: none or external.';
COMMENT ON COLUMN billing.checkout_sessions.tax_calculation_id IS 'Opaque calculation reference returned by an external TaxCalculator.';
COMMENT ON COLUMN billing.checkout_sessions.tax_address IS 'Tax jurisdiction address supplied on the draft or frozen onto the checkout session.';
COMMENT ON COLUMN billing.checkout_sessions.tax_exempt IS 'Frozen customer tax exemption posture at checkout creation: none, exempt, or reverse.';
COMMENT ON COLUMN billing.checkout_sessions.customer_tax_id IS 'Frozen customer tax identifier ({type, value}) at checkout creation; cleared on customer erasure.';
COMMENT ON COLUMN billing.checkout_sessions.collect_shipping IS 'True when this checkout session requires or collects a physical shipping address and shipping option.';
COMMENT ON COLUMN billing.checkout_sessions.shipping_address IS 'Destination shipping address snapshot on the draft or checkout session; cleared on customer erasure.';
COMMENT ON COLUMN billing.checkout_sessions.billing_address IS 'Optional billing address snapshot on the draft or checkout session; cleared on customer erasure.';
COMMENT ON COLUMN billing.checkout_sessions.shipping_options IS 'Cached quoted shipping options array reused for option switching while shipping_quote_expires_at is in the future.';
COMMENT ON COLUMN billing.checkout_sessions.shipping_option IS 'Selected shipping option snapshot (including carrier, service, code, amount, and delivery estimate).';
COMMENT ON COLUMN billing.checkout_sessions.shipping_amount IS 'Selected shipping charge added to subtotal - discount_amount before tax; 0 when no shipping applies.';
COMMENT ON COLUMN billing.checkout_sessions.shipping_provider IS 'Shipping engine used for this checkout session: none, manual, or external.';
COMMENT ON COLUMN billing.checkout_sessions.shipping_quote_id IS 'Opaque quote reference returned by an external ShippingCalculator.';
COMMENT ON COLUMN billing.checkout_sessions.shipping_quote_expires_at IS 'Timestamp after which an external shipping quote must be refreshed before payment.';
COMMENT ON COLUMN billing.checkout_sessions.tax_provider_key IS 'Per-merchant Vault tax_providers/<key> identifier that calculated tax for this checkout session; NULL when none or host-embedded.';
COMMENT ON COLUMN billing.checkout_sessions.tax_behavior IS 'Frozen tax behavior applied when pricing this checkout session: exclusive or inclusive.';
COMMENT ON COLUMN billing.checkout_sessions.tax_valuation IS 'Frozen sale-time currency valuation snapshot (e.g. SOL to USD via Pyth) used to calculate, commit, and reverse tax.';
COMMENT ON COLUMN billing.checkout_sessions.collection_id IS 'The interactive payment collection last started for the checkout session.';
COMMENT ON COLUMN billing.checkout_sessions.collection_action_id IS 'The direct charge action last started for the checkout session.';
COMMENT ON COLUMN billing.checkout_sessions.credited_amount IS 'Prepaid fiat credit balance applied to this checkout session, reducing amount due without mutating its immutable total.';

CREATE UNIQUE INDEX checkout_sessions_invoice_key ON billing.checkout_sessions (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL;
CREATE UNIQUE INDEX checkout_sessions_idempotency_key ON billing.checkout_sessions (merchant_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;
CREATE UNIQUE INDEX checkout_sessions_open_lines_key ON billing.checkout_sessions (merchant_id, customer_id, lines_digest)
    WHERE status = 'open' AND lines_digest IS NOT NULL;
CREATE UNIQUE INDEX checkout_sessions_pay_url_key ON billing.checkout_sessions (pay_url_secret_hash)
    WHERE pay_url_secret_hash IS NOT NULL;
CREATE UNIQUE INDEX checkout_sessions_draft_key ON billing.checkout_sessions (merchant_id, customer_id)
    WHERE status = 'draft';
CREATE INDEX checkout_sessions_draft_expiry_idx ON billing.checkout_sessions (expires_at)
    WHERE status = 'draft';
CREATE INDEX checkout_sessions_id_idx ON billing.checkout_sessions (id);
CREATE INDEX checkout_sessions_customer_created_idx ON billing.checkout_sessions (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX checkout_sessions_created_idx ON billing.checkout_sessions (merchant_id, created_at DESC, id DESC);
CREATE INDEX checkout_sessions_completed_idx ON billing.checkout_sessions (merchant_id, completed_at)
    WHERE purchase_number IS NOT NULL AND completed_at IS NOT NULL;
CREATE INDEX checkout_sessions_due_idx ON billing.checkout_sessions (merchant_id, expires_at)
    WHERE status = 'open' AND payment_status <> 'processing';
CREATE INDEX checkout_sessions_expired_idx
    ON billing.checkout_sessions (merchant_id, expired_at)
    WHERE status = 'expired'
      AND payment_id IS NULL
      AND collection_id IS NULL
      AND collection_action_id IS NULL;
CREATE INDEX checkout_sessions_collection_id_idx
    ON billing.checkout_sessions (merchant_id, collection_id)
    WHERE collection_id IS NOT NULL;
CREATE INDEX checkout_sessions_collection_action_id_idx
    ON billing.checkout_sessions (merchant_id, collection_action_id)
    WHERE collection_action_id IS NOT NULL;

CREATE TABLE billing.checkout_session_lines (
    merchant_id uuid NOT NULL,
    checkout_session_id uuid NOT NULL,
    "position" integer NOT NULL CHECK ("position" >= 0 AND "position" < 100),
    price_id uuid NOT NULL,
    product_id uuid NOT NULL,
    description text NOT NULL CHECK (description <> ''),
    quantity integer CHECK (quantity > 0),
    unit_amount bigint NOT NULL CHECK (unit_amount >= 0),
    amount bigint NOT NULL CHECK (amount = unit_amount * COALESCE(quantity, 1)),
    ownership text NOT NULL CHECK (ownership IN ('unique', 'consumable', 'extend')),
    claim_key text,
    billing_interval_hours integer CHECK (billing_interval_hours > 0),
    billing_interval_months integer CHECK (billing_interval_months BETWEEN 1 AND 1200),
    access_duration_hours integer CHECK (access_duration_hours > 0),
    credit_grant jsonb,
    provider_access_default boolean NOT NULL DEFAULT false,
    discount_amount bigint NOT NULL DEFAULT 0 CHECK (discount_amount >= 0 AND discount_amount <= amount),
    tax_amount bigint NOT NULL DEFAULT 0 CHECK (tax_amount >= 0),
    tax_inclusive_amount bigint NOT NULL DEFAULT 0 CHECK (tax_inclusive_amount >= 0),
    PRIMARY KEY (merchant_id, checkout_session_id, "position"),
    FOREIGN KEY (merchant_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, id) ON DELETE CASCADE,
    FOREIGN KEY (merchant_id, price_id, product_id) REFERENCES billing.prices (merchant_id, id, product_id),
    CONSTRAINT checkout_session_lines_claim_check CHECK ((claim_key IS NOT NULL) = (ownership = 'unique')),
    CONSTRAINT checkout_session_lines_access_check CHECK (NOT provider_access_default OR access_duration_hours IS NULL)
);
COMMENT ON TABLE billing.checkout_session_lines IS 'Frozen catalog terms copied to invoice lines at settlement. Retention: deleted with their checkout session.';

CREATE TABLE billing.checkout_session_tax_lines (
    merchant_id uuid NOT NULL,
    checkout_session_id uuid NOT NULL,
    "position" integer NOT NULL CHECK ("position" >= 0),
    line_position integer CHECK (line_position IS NULL OR (line_position >= 0 AND line_position < 100)),
    display_name text NOT NULL CHECK (btrim(display_name) <> '' AND octet_length(display_name) <= 200),
    jurisdiction text CHECK (jurisdiction IS NULL OR (btrim(jurisdiction) <> '' AND octet_length(jurisdiction) <= 128)),
    tax_type text NOT NULL CHECK (tax_type IN ('sales_tax', 'vat', 'gst', 'hst', 'pst', 'qst', 'other')),
    rate_ppm integer NOT NULL CHECK (rate_ppm BETWEEN 0 AND 1000000),
    inclusive boolean NOT NULL DEFAULT false,
    taxable_amount bigint NOT NULL CHECK (taxable_amount >= 0),
    tax_amount bigint NOT NULL CHECK (tax_amount >= 0),
    taxability_reason text NOT NULL DEFAULT 'standard' CHECK (taxability_reason IN ('standard', 'zero_rated', 'exempt', 'reverse_charge', 'not_subject_to_tax')),
    provider_ref text CHECK (provider_ref IS NULL OR provider_ref <> ''),
    PRIMARY KEY (merchant_id, checkout_session_id, "position"),
    CONSTRAINT checkout_session_tax_lines_session_fkey FOREIGN KEY (merchant_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT checkout_session_tax_lines_line_fkey FOREIGN KEY (merchant_id, checkout_session_id, line_position) REFERENCES billing.checkout_session_lines (merchant_id, checkout_session_id, "position") ON DELETE CASCADE
);
COMMENT ON TABLE billing.checkout_session_tax_lines IS 'Frozen tax breakdown lines copied to invoice_tax_lines at checkout settlement. Retention: deleted with their checkout session.';

ALTER TABLE billing.subscriptions ADD CONSTRAINT subscriptions_checkout_session_id_fkey
    FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED;

-- invoices_collection_action_id_fkey references actions and is added after it.
-- invoices_collection_id_fkey references payment_collections and is added after it.
-- invoices_payment_id_fkey references payments and is added after it.
CREATE TABLE billing.invoices (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    origin text NOT NULL CHECK (origin IN ('checkout', 'merchant', 'subscription', 'usage')),
    status text NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    total bigint NOT NULL,
    number bigint,
    idempotency_key text CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    request_digest bytea,
    payment_method_id uuid,
    psp_id uuid,
    collection_id uuid,
    payment_id uuid,
    reopens_payment_id uuid,
    last_payment_error jsonb,
    completed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    payment_status text NOT NULL,
    pay_url_secret_hash bytea,
    pay_url_expires_at timestamptz,
    success_url text CHECK (success_url <> ''),
    cancel_url text CHECK (cancel_url <> ''),
    saved_payment_methods boolean,
    subscription_id uuid,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    due_at timestamptz,
    voided_at timestamptz,
    amount_paid bigint,
    uncollectible_at timestamptz,
    collection_method text NOT NULL,
    po_number text CHECK (po_number <> ''),
    memo text CHECK (memo <> ''),
    tax jsonb CHECK (jsonb_typeof(tax) = 'object'),
    billing_contacts jsonb CHECK (jsonb_typeof(billing_contacts) = 'array'),
    next_collection_attempt_at timestamptz,
    dunning_declines integer,
    dunning_transient_declines integer,
    dunning_declined_at timestamptz,
    dunning_advised_at timestamptz,
    dunning_wait text,
    dunning_ends_at timestamptz,
    dunning_resumed_at timestamptz,
    collection_owner text NOT NULL DEFAULT 'engine' CHECK (collection_owner IN ('engine', 'nmi_schedule', 'provider')),
    subscription_bill_kind text,
    embedded boolean,
    checkout_session_id uuid,
    source_kind text,
    source_key text,
    subtotal bigint NOT NULL,
    discount_amount bigint NOT NULL DEFAULT 0 CHECK (discount_amount >= 0),
    discount_id uuid,
    discount_code_id uuid,
    discount_snapshot jsonb CHECK (discount_snapshot IS NULL OR jsonb_typeof(discount_snapshot) = 'object'),
    finalized_at timestamptz,
    metadata jsonb CHECK (metadata IS NULL OR jsonb_typeof(metadata) = 'object'),
    credited_amount bigint NOT NULL DEFAULT 0,
    tax_amount bigint NOT NULL DEFAULT 0 CHECK (tax_amount >= 0),
    tax_inclusive_amount bigint NOT NULL DEFAULT 0 CHECK (tax_inclusive_amount >= 0),
    tax_provider text NOT NULL DEFAULT 'none' CHECK (tax_provider IN ('none', 'external')),
    tax_calculation_id text CHECK (tax_calculation_id <> ''),
    external_tax_transaction_id text CHECK (external_tax_transaction_id <> ''),
    external_tax_void_reversal_id text CHECK (external_tax_void_reversal_id <> ''),
    tax_address jsonb CHECK (tax_address IS NULL OR jsonb_typeof(tax_address) = 'object'),
    tax_exempt text NOT NULL DEFAULT 'none' CHECK (tax_exempt IN ('none', 'exempt', 'reverse')),
    customer_tax_id jsonb CHECK (customer_tax_id IS NULL OR jsonb_typeof(customer_tax_id) = 'object'),
    shipping_address jsonb CHECK (shipping_address IS NULL OR jsonb_typeof(shipping_address) = 'object'),
    billing_address jsonb CHECK (billing_address IS NULL OR jsonb_typeof(billing_address) = 'object'),
    shipping_option jsonb CHECK (shipping_option IS NULL OR jsonb_typeof(shipping_option) = 'object'),
    shipping_amount bigint NOT NULL DEFAULT 0 CHECK (shipping_amount >= 0),
    shipping_provider text NOT NULL DEFAULT 'none' CHECK (shipping_provider IN ('none', 'manual', 'external')),
    tax_provider_key text CHECK (tax_provider_key IS NULL OR tax_provider_key <> ''),
    tax_behavior text CHECK (tax_behavior IS NULL OR tax_behavior IN ('exclusive', 'inclusive')),
    tax_valuation jsonb CHECK (tax_valuation IS NULL OR jsonb_typeof(tax_valuation) = 'object'),
    collection_action_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT invoices_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    CONSTRAINT invoices_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT invoices_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id),
    CONSTRAINT invoices_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id),
    CONSTRAINT invoices_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id),
    CONSTRAINT invoices_checkout_session_id_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT invoices_discount_fkey FOREIGN KEY (merchant_id, discount_id) REFERENCES billing.discounts (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT invoices_discount_code_fkey FOREIGN KEY (merchant_id, discount_id, discount_code_id) REFERENCES billing.discount_codes (merchant_id, discount_id, id) ON DELETE RESTRICT,
    CONSTRAINT invoices_collection_check CHECK (num_nonnulls(collection_id, collection_action_id) <= 1),
    CONSTRAINT invoices_breakdown_check CHECK ((subtotal >= 0 OR origin = 'usage') AND total = subtotal - discount_amount + shipping_amount + tax_amount),
    CONSTRAINT invoices_discount_check CHECK (
        (discount_amount = 0 OR discount_id IS NOT NULL)
        AND (discount_code_id IS NULL OR discount_id IS NOT NULL)
        AND (discount_snapshot IS NULL OR discount_id IS NOT NULL)
    ),
    CONSTRAINT invoices_number_check CHECK (
        (number IS NULL OR number >= 1)
        AND (status <> 'draft' OR number IS NULL)
        AND (status NOT IN ('open', 'paid', 'uncollectible') OR number IS NOT NULL)
    ),
    -- The registry's currencies (internal/currency); every other code is a merchant's unit.
    CONSTRAINT invoices_paid_payment_check CHECK (
        status <> 'paid' OR total = 0 OR payment_id IS NOT NULL OR credited_amount = total OR origin = 'usage' OR collection_owner <> 'engine'
        OR currency NOT IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR')
    ),
    CONSTRAINT invoices_credited_amount_check CHECK (
        credited_amount >= 0
        AND credited_amount <= GREATEST(total, 0)
        AND (amount_paid IS NULL OR amount_paid + credited_amount <= total)
    ),
    CONSTRAINT invoices_pay_url_check CHECK (
        (pay_url_secret_hash IS NULL) = (pay_url_expires_at IS NULL)
        AND (pay_url_secret_hash IS NULL) = (saved_payment_methods IS NULL)
        AND (pay_url_secret_hash IS NULL) = (embedded IS NULL)
        AND (success_url IS NULL OR pay_url_secret_hash IS NOT NULL)
        AND (cancel_url IS NULL OR pay_url_secret_hash IS NOT NULL)
        AND (pay_url_secret_hash IS NULL OR (octet_length(pay_url_secret_hash) = 32 AND origin = 'merchant' AND success_url IS NOT NULL))
    ),
    CONSTRAINT invoices_period_check CHECK (
        (origin IN ('subscription', 'usage')) = (period_starts_at IS NOT NULL AND period_ends_at IS NOT NULL AND due_at IS NOT NULL)
        AND (origin = 'subscription') = (subscription_id IS NOT NULL)
        AND (period_ends_at IS NULL OR period_ends_at > period_starts_at)
    ),
    CONSTRAINT invoices_subscription_bill_kind_check CHECK (
        subscription_bill_kind IN ('initial', 'renewal', 'adjustment')
        AND (subscription_bill_kind IS NULL OR origin = 'subscription')
    ),
    CONSTRAINT invoices_uncollectible_check CHECK (
        (status = 'uncollectible') = (uncollectible_at IS NOT NULL)
        AND (status <> 'uncollectible' OR origin = 'usage')
    ),
    -- A usage invoice's total is negative only when a volume tier's fall
    -- exceeds the rest: nothing is due, the fall was credited to the balance.
    CONSTRAINT invoices_total_check CHECK (total >= 0 OR origin = 'usage'),
    CONSTRAINT invoices_usage_check CHECK (
        (origin = 'usage') = (amount_paid IS NOT NULL AND tax IS NOT NULL AND billing_contacts IS NOT NULL)
        AND (amount_paid IS NULL OR amount_paid + credited_amount <= total)
        AND (status <> 'paid' OR amount_paid IS NULL OR amount_paid + credited_amount = total)
        AND (status <> 'draft' OR (origin IN ('usage', 'merchant') AND number IS NULL AND finalized_at IS NULL AND next_collection_attempt_at IS NULL AND pay_url_secret_hash IS NULL AND credited_amount = 0))
        AND (status = 'draft' OR finalized_at IS NOT NULL)
    ),
    -- The dunning case of a bill OpenRails collects on a schedule: a usage
    -- invoice, a merchant invoice it charges automatically, or a renewal
    -- OpenRails charges or duns (engine, nmi_schedule).
    CONSTRAINT invoices_dunning_check CHECK (
        (dunning_declines IS NOT NULL) = (origin = 'usage'
            OR (origin = 'merchant' AND collection_owner = 'engine' AND collection_method = 'charge_automatically')
            OR (origin = 'subscription' AND subscription_bill_kind = 'renewal' AND collection_owner IN ('engine', 'nmi_schedule')))
        AND (dunning_declines IS NULL) = (dunning_transient_declines IS NULL)
        AND dunning_declines >= 0 AND dunning_transient_declines >= 0
        AND (dunning_declines IS NOT NULL OR num_nonnulls(next_collection_attempt_at, dunning_declined_at, dunning_advised_at, dunning_wait, dunning_ends_at, dunning_resumed_at) = 0)
        AND dunning_wait IN ('payment_method', 'advice', 'held', 'provider')
        AND (dunning_wait IS NULL OR next_collection_attempt_at IS NULL)
        AND (dunning_wait IS NOT NULL OR dunning_ends_at IS NULL)
        AND (dunning_wait <> 'advice' OR dunning_advised_at IS NOT NULL)
        AND (dunning_wait IS NULL OR dunning_ends_at IS NOT NULL OR (dunning_wait = 'payment_method' AND origin IN ('usage', 'merchant')))
        AND (dunning_wait NOT IN ('advice', 'held', 'provider') OR origin = 'subscription')
        AND (dunning_wait <> 'provider' OR collection_owner = 'nmi_schedule')
        AND (dunning_resumed_at IS NULL OR collection_owner = 'nmi_schedule')
    ),
    CONSTRAINT invoices_paid_check CHECK ((status = 'paid') = (completed_at IS NOT NULL)),
    CONSTRAINT invoices_payment_status_check CHECK (CASE status WHEN 'draft' THEN (payment_status = 'requires_payment_method') WHEN 'open' THEN (payment_status IN ('requires_payment_method', 'requires_action', 'processing')) WHEN 'paid' THEN (payment_status = 'succeeded') ELSE (payment_status IN ('requires_payment_method', 'succeeded')) END),
    CHECK (status IN ('draft', 'open', 'paid', 'void', 'uncollectible')),
    CONSTRAINT invoices_succeeded_check CHECK ((payment_status = 'succeeded') = (status = 'paid' OR payment_id IS NOT NULL)),
    CONSTRAINT invoices_void_check CHECK ((status = 'void') = (voided_at IS NOT NULL)),
    CONSTRAINT invoices_request_digest_check CHECK (
        (idempotency_key IS NULL) = (request_digest IS NULL)
        AND (request_digest IS NULL OR octet_length(request_digest) = 32)
    ),
    CHECK (collection_method IN ('charge_automatically', 'send_invoice')),
    CONSTRAINT invoices_checkout_session_check CHECK (checkout_session_id IS NULL OR origin IN ('checkout', 'subscription')),
    CONSTRAINT invoices_source_check CHECK (
        (source_kind IS NULL) = (source_key IS NULL)
        AND (source_kind IS NULL OR psp_id IS NOT NULL)
        AND octet_length(source_kind) BETWEEN 1 AND 128
        AND octet_length(source_key) BETWEEN 1 AND 512
    )
);
COMMENT ON TABLE billing.invoices IS 'Every bill a customer pays or owes (a paid checkout''s invoice, a merchant invoice, a renewal whoever collects it, a period''s usage): its total in one currency, frozen once issued (a draft usage invoice''s grows as its period''s usage posts), and its payment state. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.invoices.origin IS 'checkout (issued paid when its checkout session completed), merchant (a bill the merchant created for the customer), subscription (a renewal of a subscription) or usage (a period''s usage and running charges, billed in arrears).';
COMMENT ON COLUMN billing.invoices.reopens_payment_id IS 'On a usage invoice of its own, the chargeback whose reopened debt it bills: issued at once, and settled again or voided when its dispute is won. NULL on every other invoice.';
COMMENT ON COLUMN billing.invoices.status IS 'draft (an editable pre-finalization merchant invoice or a usage invoice still taking its period''s usage), open (finalized and awaiting payment or payment in progress), paid (paid and fulfilled, or settled in full by credit notes), void (withdrawn by the merchant, or a renewal its subscription''s end left unowed), uncollectible (a usage invoice the merchant wrote off; collecting it reopens it).';
COMMENT ON COLUMN billing.invoices.number IS 'The invoice number, the merchant''s next from merchant_document_sequences (doc_kind = ''invoice'') when the invoice is finalized (issued open or paid), kept through paid, void and uncollectible; NULL on a draft, and on a void invoice an earlier build never numbered. Unique per merchant. Numbers an earlier build took from a schema-wide sequence keep their gaps.';
COMMENT ON COLUMN billing.invoices.payment_method_id IS 'The card the latest attempt charged; a card the attempt saved from the customer''s token stays as evidence after it is removed.';
COMMENT ON COLUMN billing.invoices.collection_id IS 'The interactive payment collection last started for the invoice.';
COMMENT ON COLUMN billing.invoices.collection_action_id IS 'The direct charge action last started for the invoice.';
COMMENT ON COLUMN billing.invoices.payment_status IS 'The payment''s own status: requires_payment_method (none yet, or the last declined: last_payment_error), requires_action, processing or succeeded. A void invoice paid late is succeeded with its payment refunded.';
COMMENT ON COLUMN billing.invoices.pay_url_secret_hash IS 'sha256 of a merchant invoice''s pay URL secret, set once; the secret is never stored.';
COMMENT ON COLUMN billing.invoices.pay_url_expires_at IS 'When the pay URL stops working; the invoice stays open after it.';
COMMENT ON COLUMN billing.invoices.success_url IS 'Where a merchant invoice''s pay URL returns once paid.';
COMMENT ON COLUMN billing.invoices.due_at IS 'When a renewal is owed: its period''s start; a usage invoice''s issue plus the customer''s net terms (a draft''s: its period''s end). An open invoice past it is overdue.';
COMMENT ON COLUMN billing.invoices.amount_paid IS 'What of a usage invoice''s total is paid: the credit its postings drew less what a fall gave back as credit (below zero when that passes its own), its payments and remittances; the total less what it still has due. Complete once it is the total.';
COMMENT ON COLUMN billing.invoices.collection_method IS 'How every bill is collected, whatever its origin: charge_automatically (OpenRails, or the provider that bills it, charges the card on file when it is due, then retries on the merchant''s current dunning policy) or send_invoice (the customer pays it by its due-by, its case''s end for a renewal; nothing is charged automatically). Set at issue: a renewal charge_automatically when its card can be charged, else send_invoice until a card is supplied; a checkout''s and a provider''s bill charge_automatically; a usage invoice by its customer''s invoice profile under the merchant''s usage terms, else send_invoice, which an open one follows when it changes; a merchant''s invoice as the merchant sends it.';
COMMENT ON COLUMN billing.invoices.next_collection_attempt_at IS 'When OpenRails next charges the bill: a usage invoice''s due date, a merchant invoice''s creation, a renewal its PSP refused for the merchant re-sent after a backoff, a resumed case''s budget day, or the next dunning retry, which the dunning decision (collection.Decline) sets from the merchant''s current policy, network advice and the case''s cap. NULL while none is scheduled (dunning_wait says why) or for a renewal before its first charge, or after one that moved no money, which its subscription''s period end makes due.';
COMMENT ON COLUMN billing.invoices.dunning_declines IS 'Declines charged against the dunning case''s retry budget: the merchant''s current policy allows its cycle''s retries plus the first charge. Only the dunning decision counts one: a stale completion, a refusal for the merchant, the customer''s own attempt, a fix-card or non-recoverable decline and a try-again answer on the quick ladder are recorded in payment_attempts but not charged, so this is not derived from them. Non-null exactly on bills OpenRails collects on a schedule.';
COMMENT ON COLUMN billing.invoices.dunning_transient_declines IS 'Try-again answers retried on the policy''s quick transient ladder, which charge nothing against the retry budget.';
COMMENT ON COLUMN billing.invoices.dunning_declined_at IS 'When the latest charged decline was made, as its provider dated it; the next retry is spaced from it by the current policy.';
COMMENT ON COLUMN billing.invoices.dunning_advised_at IS 'The earliest retry the card network''s or PSP''s advice allowed after a decline (a Mastercard retry-after, Stripe''s advice), when it moved the next retry later than the policy''s; a wait of advice when it fell at or past the next renewal. NULL when the policy set the retry.';
COMMENT ON COLUMN billing.invoices.dunning_wait IS 'Why no retry is scheduled: payment_method (a declined card the customer must replace), advice (network advice allows none before the next renewal), held (a terminal outcome the merchant''s controls hold), provider (NMI''s own schedule charges next). NULL while a retry is scheduled or none is due.';
COMMENT ON COLUMN billing.invoices.dunning_ends_at IS 'When the wait ends the case, set with it: the dunning window''s end for payment_method (none on a usage invoice), the next renewal for advice, the instant held for held, the provider''s grace for provider.';
COMMENT ON COLUMN billing.invoices.dunning_resumed_at IS 'A resumed case of an NMI schedule (a renewal missed while OpenRails was not collecting, found unpaid on a live schedule): its window runs from its first own attempt, this instant once admitted. NULL for a case opened on time, whose window runs from due_at.';
COMMENT ON COLUMN billing.invoices.collection_owner IS 'Frozen collection authority: engine, NMI schedule with existing OpenRails dunning, or provider billing. A provider bill is never a generic local charge command.';
COMMENT ON COLUMN billing.invoices.subscription_bill_kind IS 'Initial observed enrollment, renewal, or a separate adjustment bill; NULL on a provider receipt of a subscription no read has dated, or one before its start (it may be the initial). Provider bills use scoped provider identity rather than period timestamps as document identity.';
COMMENT ON COLUMN billing.invoices.embedded IS 'The merchant''s page frames the pay URL, only on its registered origins (settings payment_page.embed_origins); otherwise the customer is sent to it.';
COMMENT ON COLUMN billing.invoices.source_kind IS 'The provider bill the invoice records (a provider''s renewal, receipt or invoice); source_key is its identity on psp_id, and each identity records one invoice. NULL on an invoice OpenRails issued, a provider bill recorded onto it included.';
COMMENT ON COLUMN billing.invoices.checkout_session_id IS 'The checkout session whose completion issued the invoice (origin checkout), or that bought the subscription a renewal bills.';
COMMENT ON COLUMN billing.invoices.finalized_at IS 'When the invoice transitioned out of draft and received its immutable invoice number and financial totals; NULL while draft.';
COMMENT ON COLUMN billing.invoices.metadata IS 'Optional merchant key-value metadata attached to the invoice; editable while draft.';
COMMENT ON COLUMN billing.invoices.credited_amount IS 'Cumulative credit note applied_to_invoice_amount reducing the amount due on an open invoice without mutating its immutable total.';
COMMENT ON COLUMN billing.invoices.tax_amount IS 'Exclusive tax added to subtotal - discount_amount; 0 when tax is disabled or inclusive.';
COMMENT ON COLUMN billing.invoices.tax_inclusive_amount IS 'Inclusive tax contained within subtotal - discount_amount; never added to total.';
COMMENT ON COLUMN billing.invoices.tax_provider IS 'Tax engine used for this invoice: none or external.';
COMMENT ON COLUMN billing.invoices.tax_calculation_id IS 'Opaque calculation reference passed to an external TaxCalculator on commit.';
COMMENT ON COLUMN billing.invoices.external_tax_transaction_id IS 'External tax transaction id recorded write-once by the durable tax commit worker.';
COMMENT ON COLUMN billing.invoices.external_tax_void_reversal_id IS 'External tax reversal id recorded write-once when a committed externally-taxed invoice is voided.';
COMMENT ON COLUMN billing.invoices.tax_address IS 'Snapshot of the tax jurisdiction address applied when pricing this invoice; cleared on customer erasure.';
COMMENT ON COLUMN billing.invoices.tax_exempt IS 'Snapshot of customer tax exemption posture at invoice pricing: none, exempt, or reverse.';
COMMENT ON COLUMN billing.invoices.customer_tax_id IS 'Snapshot of customer tax identifier ({type, value}) applied to this invoice; cleared on customer erasure.';
COMMENT ON COLUMN billing.invoices.shipping_address IS 'Destination shipping address snapshot copied at settlement; cleared on customer erasure.';
COMMENT ON COLUMN billing.invoices.billing_address IS 'Optional billing address snapshot copied at settlement; cleared on customer erasure.';
COMMENT ON COLUMN billing.invoices.shipping_option IS 'Immutable selected shipping option snapshot (including delivery estimate) frozen onto the invoice.';
COMMENT ON COLUMN billing.invoices.shipping_amount IS 'Immutable shipping charge added to subtotal - discount_amount before tax; 0 when no shipping applies.';
COMMENT ON COLUMN billing.invoices.shipping_provider IS 'Immutable shipping engine used for this invoice: none, manual, or external.';
COMMENT ON COLUMN billing.invoices.tax_provider_key IS 'Immutable per-merchant Vault tax_providers/<key> identifier that calculated tax for this invoice; routes Commit and Reverse even after archival.';
COMMENT ON COLUMN billing.invoices.tax_behavior IS 'Immutable tax behavior applied when pricing this invoice: exclusive or inclusive.';
COMMENT ON COLUMN billing.invoices.tax_valuation IS 'Immutable sale-time currency valuation snapshot (e.g. SOL to USD via Pyth) used by Commit and Reverse workers.';

CREATE UNIQUE INDEX invoices_checkout_session_purchase_key ON billing.invoices (merchant_id, checkout_session_id)
    WHERE origin = 'checkout' AND checkout_session_id IS NOT NULL;
CREATE UNIQUE INDEX invoices_source_key ON billing.invoices (merchant_id, psp_id, source_kind, source_key)
    WHERE source_kind IS NOT NULL;
CREATE INDEX invoices_created_at_id_idx ON billing.invoices (merchant_id, created_at DESC, id DESC);
CREATE INDEX invoices_customer_id_created_at_id_idx ON billing.invoices (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX invoices_due_at_open_idx ON billing.invoices (merchant_id, due_at)
    WHERE status = 'open' AND payment_status <> 'processing' AND due_at IS NOT NULL;
CREATE INDEX invoices_id_idx
    ON billing.invoices (id)
    WHERE embedded IS TRUE
       OR pay_url_secret_hash IS NOT NULL
       OR collection_id IS NOT NULL
       OR collection_action_id IS NOT NULL
       OR status = 'open';
CREATE UNIQUE INDEX invoices_idempotency_key_key ON billing.invoices (merchant_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;
CREATE UNIQUE INDEX invoices_number_key ON billing.invoices (merchant_id, number) WHERE number IS NOT NULL;
CREATE UNIQUE INDEX invoices_pay_url_secret_hash_key ON billing.invoices (pay_url_secret_hash)
    WHERE pay_url_secret_hash IS NOT NULL;
CREATE INDEX invoices_payment_method_id_idx ON billing.invoices (merchant_id, payment_method_id)
    WHERE payment_method_id IS NOT NULL;
CREATE UNIQUE INDEX invoices_renewal_key ON billing.invoices (merchant_id, subscription_id, period_starts_at)
    WHERE origin = 'subscription' AND collection_owner = 'engine' AND subscription_bill_kind = 'renewal';
CREATE INDEX invoices_subscription_period_idx ON billing.invoices (merchant_id, subscription_id, period_starts_at)
    WHERE origin = 'subscription';
-- Bills due a charge: a usage invoice, a renewal's re-send or retry.
CREATE INDEX invoices_collection_due_idx ON billing.invoices (next_collection_attempt_at, merchant_id, id)
    WHERE status = 'open' AND payment_status <> 'processing' AND next_collection_attempt_at IS NOT NULL;
-- Dunning waits that end their case.
CREATE INDEX invoices_dunning_ends_idx ON billing.invoices (dunning_ends_at, merchant_id, id)
    WHERE status = 'open' AND dunning_ends_at IS NOT NULL;
CREATE INDEX invoices_usage_open_idx ON billing.invoices (merchant_id, customer_id, currency, due_at)
    WHERE origin = 'usage' AND status IN ('open', 'uncollectible');
CREATE UNIQUE INDEX invoices_usage_draft_key ON billing.invoices (merchant_id, customer_id, currency)
    WHERE origin = 'usage' AND status = 'draft' AND reopens_payment_id IS NULL;
COMMENT ON INDEX billing.invoices_usage_draft_key IS 'A customer has at most one draft usage invoice in a currency: the period postings bill into.';
CREATE INDEX invoices_usage_ends_idx ON billing.invoices (merchant_id, period_ends_at)
    WHERE origin = 'usage' AND status <> 'draft' AND reopens_payment_id IS NULL;
CREATE INDEX invoices_usage_voided_at_idx ON billing.invoices (merchant_id, voided_at)
    WHERE origin = 'usage' AND status = 'void';
COMMENT ON INDEX billing.invoices_usage_voided_at_idx IS 'Voided usage invoices by voided_at, for revenue write-off and receivable movement windows.';
CREATE UNIQUE INDEX invoices_reopens_payment_id_key ON billing.invoices (merchant_id, reopens_payment_id)
    WHERE reopens_payment_id IS NOT NULL;
COMMENT ON INDEX billing.invoices_reopens_payment_id_key IS 'A chargeback''s reopened debt is one usage invoice of its own.';
CREATE UNIQUE INDEX invoices_usage_period_key ON billing.invoices (merchant_id, customer_id, currency, period_starts_at, period_ends_at)
    WHERE origin = 'usage' AND reopens_payment_id IS NULL;
COMMENT ON INDEX billing.invoices_usage_period_key IS 'One usage invoice per customer, currency and period; a reopened debt''s own invoice is keyed by its chargeback.';
CREATE INDEX invoices_collection_id_idx
    ON billing.invoices (merchant_id, collection_id)
    WHERE collection_id IS NOT NULL;
CREATE INDEX invoices_collection_action_id_idx
    ON billing.invoices (merchant_id, collection_action_id)
    WHERE collection_action_id IS NOT NULL;
CREATE INDEX invoices_paid_sub_period_ends_idx
    ON billing.invoices (merchant_id, period_ends_at, id)
    INCLUDE (customer_id, subscription_id, period_starts_at, payment_id, subscription_bill_kind)
    WHERE status = 'paid' AND subscription_id IS NOT NULL AND period_ends_at IS NOT NULL;

CREATE FUNCTION billing.guard_finalized_invoice_facts() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF OLD.status <> 'draft' THEN
        IF NEW.status = 'draft' THEN
            RAISE EXCEPTION 'finalized invoice cannot revert to draft' USING ERRCODE = '23514';
        END IF;
        IF NEW.number IS DISTINCT FROM OLD.number
           OR NEW.finalized_at IS DISTINCT FROM OLD.finalized_at
           OR NEW.currency IS DISTINCT FROM OLD.currency
           OR NEW.discount_amount IS DISTINCT FROM OLD.discount_amount
           OR NEW.shipping_amount IS DISTINCT FROM OLD.shipping_amount
           OR NEW.shipping_provider IS DISTINCT FROM OLD.shipping_provider
           OR NEW.shipping_option IS DISTINCT FROM OLD.shipping_option
           OR NEW.tax_amount IS DISTINCT FROM OLD.tax_amount
           OR NEW.tax_inclusive_amount IS DISTINCT FROM OLD.tax_inclusive_amount
           OR NEW.tax_provider IS DISTINCT FROM OLD.tax_provider
           OR NEW.tax_provider_key IS DISTINCT FROM OLD.tax_provider_key
           OR NEW.tax_behavior IS DISTINCT FROM OLD.tax_behavior
           OR NEW.tax_valuation IS DISTINCT FROM OLD.tax_valuation
           OR NEW.tax_calculation_id IS DISTINCT FROM OLD.tax_calculation_id
           OR (OLD.external_tax_transaction_id IS NOT NULL AND NEW.external_tax_transaction_id IS DISTINCT FROM OLD.external_tax_transaction_id)
           OR (OLD.external_tax_void_reversal_id IS NOT NULL AND NEW.external_tax_void_reversal_id IS DISTINCT FROM OLD.external_tax_void_reversal_id) THEN
            RAISE EXCEPTION 'immutable facts of finalized invoice cannot be modified' USING ERRCODE = '23514';
        END IF;
        IF NEW.subtotal IS DISTINCT FROM OLD.subtotal OR NEW.total IS DISTINCT FROM OLD.total THEN
            -- Issued usage invoices allow equal write-downs (price drops and won chargeback recoveries) while open or uncollectible.
            IF NOT (
                OLD.origin = 'usage'
                AND OLD.status IN ('open', 'uncollectible')
                AND NEW.subtotal < OLD.subtotal
                AND (OLD.subtotal - NEW.subtotal) = (OLD.total - NEW.total)
            ) THEN
                RAISE EXCEPTION 'immutable amounts of finalized invoice cannot be modified' USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.guard_finalized_invoice_facts() IS 'Forbids reverting a finalized invoice to draft or mutating its number, finalized_at, currency, subtotal, discount_amount, shipping_amount, shipping_provider, shipping_option, tax_amount, tax_inclusive_amount, tax_provider, tax_provider_key, tax_behavior, tax_valuation, tax_calculation_id, write-once external tax IDs, or total (while preserving usage invoice write-downs and GDPR erasure of PII address snapshots).';
REVOKE ALL ON FUNCTION billing.guard_finalized_invoice_facts() FROM PUBLIC;

CREATE TRIGGER guard_finalized_invoice_facts BEFORE UPDATE ON billing.invoices
    FOR EACH ROW EXECUTE FUNCTION billing.guard_finalized_invoice_facts();

ALTER TABLE billing.checkout_sessions ADD CONSTRAINT checkout_sessions_invoice_id_fkey
    FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE billing.payments (
    id uuid NOT NULL DEFAULT uuidv7(),
    channel text NOT NULL CHECK (channel IN ('rail', 'manual')),
    rail text,
    transaction_id text NOT NULL,
    amount bigint NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    status text CHECK (status IN ('pending', 'succeeded', 'failed')),
    subscription_id uuid,
    refunded_payment_id uuid,
    metadata jsonb,
    occurred_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    card_brand text,
    card_last4 text,
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    psp_id uuid,
    reversal_kind text,
    token_type text,
    deleted_at timestamptz,
    invoice_id uuid,
    checkout_session_id uuid,
    refund_reason text,
    payment_method_id uuid,
    receivable_change bigint,
    receivable_change_at timestamptz,
    recovery_held bigint,
    tax_reversed_amount bigint CHECK (tax_reversed_amount IS NULL OR (reversal_kind = 'refund' AND tax_reversed_amount >= 0)),
    external_tax_reversal_id text CHECK (external_tax_reversal_id IS NULL OR (reversal_kind = 'refund' AND external_tax_reversal_id <> '')),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT payments_recovery_held_check CHECK (recovery_held IS NULL OR reversal_kind = 'dispute_reversal' AND recovery_held > 0),
    CONSTRAINT payments_receivable_change_at_check CHECK ((receivable_change IS NULL) = (receivable_change_at IS NULL)),
    CONSTRAINT payments_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    CONSTRAINT payments_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT payments_customer_id_refunded_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, refunded_payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT payments_customer_id_subscription_id_fkey FOREIGN KEY (merchant_id, customer_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, customer_id, id) ON DELETE SET NULL (subscription_id),
    CONSTRAINT payments_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT payments_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id),
    CONSTRAINT payments_checkout_session_id_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id),
    CONSTRAINT payments_payable_check CHECK (num_nonnulls(invoice_id, checkout_session_id) = 1),
    CONSTRAINT payments_customer_id_payment_method_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id) ON DELETE SET NULL (payment_method_id),
    CONSTRAINT payments_channel_psp_check CHECK (CASE WHEN (channel = 'rail') THEN (rail IS NOT NULL AND psp_id IS NOT NULL) ELSE (rail IS NULL AND psp_id IS NULL) END),
    CONSTRAINT payments_sign_check CHECK (CASE WHEN (reversal_kind IS NULL OR reversal_kind = 'dispute_reversal') THEN (amount >= 0) ELSE (amount <= 0) END),
    CONSTRAINT payments_reversal_check CHECK ((reversal_kind IS NULL) = (refunded_payment_id IS NULL)),
    CONSTRAINT payments_reversal_status_check CHECK ((status IS NULL) = (reversal_kind IS NULL)),
    CHECK (reversal_kind IS NULL OR reversal_kind IN ('refund', 'chargeback', 'dispute_reversal')),
    CHECK (token_type IS NULL OR token_type IN ('network_token', 'pan_via_proxy', 'psp_token')),
    CONSTRAINT payments_refund_reason_check CHECK ((refund_reason IS NULL) OR (refund_reason IN ('requested_by_customer', 'duplicate', 'fraudulent', 'fraud_warning', 'dispute_prevention', 'charged_after_cancel', 'overpayment', 'other', 'unknown'))),
    CONSTRAINT payments_refund_reason_kind_check CHECK ((refund_reason IS NOT NULL) = ((reversal_kind IS NOT NULL) AND (reversal_kind = 'refund'))),
    CONSTRAINT payments_receivable_change_check CHECK (receivable_change IS NULL OR reversal_kind IS NULL AND receivable_change <= 0
        OR reversal_kind = 'chargeback' AND receivable_change >= 0 OR reversal_kind = 'dispute_reversal' AND receivable_change <= 0)
);
COMMENT ON TABLE billing.payments IS 'Money that moved: one row per charge, refund, chargeback or won dispute at a PSP, or a payment the merchant recorded by hand, each tied to its invoice or checkout session. A charge is written when it settled, never before its provider call: its collection and payment attempts are the record of trying, and of a decline. What a payment bought is its invoice''s lines. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.payments.channel IS 'How the money arrived: rail (through a PSP) or manual (recorded by the merchant). Manual rows have no rail and no PSP.';
COMMENT ON COLUMN billing.payments.status IS 'A reversal''s state: pending (a refund awaiting its PSP), succeeded or failed (a refund the PSP refused). NULL on a charge, which exists only once its money moved; whether it is refunded is read from its reversals.';
COMMENT ON COLUMN billing.payments.occurred_at IS 'When the money moved at its rail (or the merchant received it): the provider''s own time where it reports one.';
COMMENT ON COLUMN billing.payments.subscription_id IS 'The subscription a charge paid a period or seats of; NULL for one-off payments.';
COMMENT ON COLUMN billing.payments.psp_id IS 'PSP that took this charge. Set exactly when channel = rail (payments_channel_psp_check).';
COMMENT ON COLUMN billing.payments.reversal_kind IS 'Discriminates mirror rows: refund | chargeback | dispute_reversal (dispute won). NULL on a charge.';
COMMENT ON COLUMN billing.payments.token_type IS 'Credential form presented to the network: network_token | pan_via_proxy | psp_token. NULL = unknown/legacy; excluded from token_type-dimensioned metrics.';
COMMENT ON COLUMN billing.payments.deleted_at IS 'Soft delete: set, the row is invisible to every live read. Set by `openrails prune`.';
COMMENT ON COLUMN billing.payments.invoice_id IS 'The bill a payment or reversal belongs to; exactly one of it and checkout_session_id is set.';
COMMENT ON COLUMN billing.payments.checkout_session_id IS 'Money that landed on an expired checkout session it could not complete, held for refund; exactly one of it and invoice_id is set.';
COMMENT ON COLUMN billing.payments.refund_reason IS 'Why a refund was made: requested_by_customer, duplicate, fraudulent, fraud_warning (an issuer''s fraud report), dispute_prevention (resolved before a dispute was filed), charged_after_cancel, other or unknown (a provider dashboard refund that names none). Set exactly on refund rows.';
COMMENT ON COLUMN billing.payments.receivable_change IS 'What the payment moved of what the customer owes: a usage invoice payment what it settled (negative, at its insert; beyond it is refunded or rounding), its chargeback what it reopened (positive) and its won dispute what it settled again (negative), each written once when the reversal is synced; NULL before, and on every other payment.';
COMMENT ON COLUMN billing.payments.recovery_held IS 'What a won dispute recovered of a reopened debt that neither a write-down nor a refund could take, up to what a chargeback of a cash payment of that debt took back: held for staff (a charge.unexpected incident), never revenue.';
COMMENT ON COLUMN billing.payments.receivable_change_at IS 'When receivable_change was written: at the payment''s insert, its reversal''s sync, or, for a won dispute whose reopened debt''s collection was in flight, when that collection ended. A won dispute''s effect on revenue and on what is owed is dated then, or at occurred_at when later.';
COMMENT ON COLUMN billing.payments.payment_method_id IS 'The saved card a charge was taken from, when its writer knows it; NULL on reversals, off-rail payments and charges no saved card names.';
COMMENT ON COLUMN billing.payments.tax_reversed_amount IS 'Pro-rata tax portion reversed by a refund payment; NULL on non-refund rows.';
COMMENT ON COLUMN billing.payments.external_tax_reversal_id IS 'External tax reversal id recorded by the durable tax reversal worker for a standalone refund.';

CREATE UNIQUE INDEX payments_channel_transaction_id_key ON billing.payments (merchant_id, channel, transaction_id)
    WHERE channel <> 'rail' AND deleted_at IS NULL;
CREATE INDEX payments_created_at_id_idx ON billing.payments (merchant_id, created_at DESC, id DESC);
CREATE INDEX payments_customer_id_created_at_id_idx ON billing.payments (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX payments_destructive_scale_idx ON billing.payments (merchant_id, customer_id, occurred_at)
    WHERE reversal_kind IS NULL AND amount > 0 AND deleted_at IS NULL;
CREATE INDEX payments_invoice_id_idx ON billing.payments (merchant_id, invoice_id) WHERE invoice_id IS NOT NULL;
CREATE INDEX payments_payment_method_id_idx ON billing.payments (merchant_id, payment_method_id) WHERE payment_method_id IS NOT NULL;
CREATE INDEX payments_psp_id_idx ON billing.payments (merchant_id, psp_id) WHERE psp_id IS NOT NULL;
CREATE UNIQUE INDEX payments_psp_id_transaction_id_key ON billing.payments (merchant_id, psp_id, transaction_id)
    WHERE psp_id IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX payments_psp_occurred_at_idx ON billing.payments (merchant_id, psp_id, occurred_at)
    WHERE psp_id IS NOT NULL AND deleted_at IS NULL;
COMMENT ON INDEX billing.payments_psp_occurred_at_idx IS 'Live payments of one PSP by occurred_at, for metrics freshness held-PSP checks.';
CREATE INDEX payments_overpayment_of_idx ON billing.payments (merchant_id, (metadata ->> 'overpayment_of'))
    WHERE refund_reason = 'overpayment' AND deleted_at IS NULL;
COMMENT ON INDEX billing.payments_overpayment_of_idx IS 'Live overpayment refunds keyed by the payment they returned excess for.';
CREATE INDEX payments_reverses_payment_id_idx ON billing.payments (merchant_id, (metadata ->> 'reverses_payment_id'))
    WHERE reversal_kind = 'dispute_reversal';
COMMENT ON INDEX billing.payments_reverses_payment_id_idx IS 'Won-dispute reversals keyed by the chargeback payment they reverse.';
CREATE INDEX payments_dispute_reversal_receivable_change_at_idx ON billing.payments (merchant_id, receivable_change_at)
    WHERE reversal_kind = 'dispute_reversal' AND receivable_change_at IS NOT NULL;
COMMENT ON INDEX billing.payments_dispute_reversal_receivable_change_at_idx IS 'Won-dispute reversals by receivable settlement time, for usage revenue and receivable windows.';
CREATE INDEX payments_occurred_at_merchant_idx ON billing.payments (merchant_id, occurred_at);
CREATE INDEX payments_occurred_at_idx ON billing.payments (occurred_at);
CREATE INDEX payments_rail_transaction_id_idx ON billing.payments (merchant_id, rail, transaction_id);
CREATE INDEX payments_refunded_payment_id_idx ON billing.payments (merchant_id, refunded_payment_id)
    WHERE refunded_payment_id IS NOT NULL;
CREATE INDEX payments_subscription_id_idx ON billing.payments (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;

CREATE FUNCTION billing.guard_payment_reversal_currency() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    orig_currency text;
BEGIN
    SELECT p.currency INTO orig_currency
    FROM billing.payments p
    WHERE p.merchant_id = NEW.merchant_id
      AND p.customer_id = NEW.customer_id
      AND p.id = NEW.refunded_payment_id;
    IF orig_currency IS NOT NULL AND orig_currency <> NEW.currency THEN
        RAISE EXCEPTION 'payment reversal currency % does not match original payment currency %', NEW.currency, orig_currency
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_payment_reversal_currency
    BEFORE INSERT OR UPDATE OF currency, refunded_payment_id ON billing.payments
    FOR EACH ROW
    WHEN (NEW.refunded_payment_id IS NOT NULL)
    EXECUTE FUNCTION billing.guard_payment_reversal_currency();

ALTER TABLE billing.invoices ADD CONSTRAINT invoices_payment_id_fkey
    FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE billing.invoices ADD CONSTRAINT invoices_reopens_payment_id_fkey
    FOREIGN KEY (merchant_id, customer_id, reopens_payment_id) REFERENCES billing.payments (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE billing.checkout_sessions ADD CONSTRAINT checkout_sessions_payment_id_fkey
    FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE billing.subscription_facts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    fact_type text NOT NULL CHECK (
        fact_type IN (
            'opening_agreement',
            'import_declared',
            'provider_read_settled',
            'provider_terms_observed',
            'plan_changed',
            'scheduled_change_set',
            'scheduled_change_canceled',
            'scheduled_change_applied',
            'cancel_requested',
            'resume_requested',
            'reinstate_requested',
            'payment_method_updated',
            'recurring_agreement_restored',
            'card_advice_observed',
            'renewal_skipped',
            'collection_resumed',
            'renewal_reanchored',
            'renewal_missed',
            'nmi_pass_over',
            'takeover_completed',
            'terminal_hold_recorded',
            'notice_disputed',
            'schedule_bound',
            'pruned'
        )
    ),
    effective_at timestamptz NOT NULL,
    observed_at timestamptz NOT NULL DEFAULT now(),
    tx_xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
    dedupe_key text NOT NULL CHECK (octet_length(dedupe_key) BETWEEN 1 AND 512),
    source text NOT NULL CHECK (
        source IN (
            'checkout',
            'api',
            'user',
            'admin',
            'staff',
            'system',
            'import',
            'provider',
            'webhook',
            'roster',
            'probe',
            'history',
            'action'
        )
    ),
    actor text CHECK (actor <> ''),
    executor text CHECK (executor <> ''),
    operation_id uuid,
    end_reason text CHECK (
        end_reason IN (
            'user',
            'merchant',
            'dunning_exhausted',
            'unpaid_cutoff',
            'provider_ended',
            'chargeback',
            'refund',
            'upgrade',
            'abandoned',
            'unknown'
        )
    ),
    immediate boolean,
    certainty_leg text CHECK (
        certainty_leg IN (
            'provider_confirmed_dead',
            'non_retryable_decline',
            'dunning_exhausted',
            'resume_cutoff',
            'provider_paused'
        )
    ),
    reason text CHECK (reason <> ''),
    price_id uuid,
    product_id uuid,
    subscription_item_id uuid,
    payment_method_id uuid,
    invoice_id uuid,
    payment_id uuid,
    action_id uuid,
    import_id uuid,
    payload jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(payload) = 'object'),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_facts_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id)
        REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_price_id_fkey FOREIGN KEY (merchant_id, price_id)
        REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_product_id_fkey FOREIGN KEY (merchant_id, product_id)
        REFERENCES billing.products (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_subscription_item_id_fkey FOREIGN KEY (merchant_id, subscription_id, subscription_item_id)
        REFERENCES billing.subscription_items (merchant_id, subscription_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id)
        REFERENCES billing.payment_methods (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_invoice_id_fkey FOREIGN KEY (merchant_id, invoice_id)
        REFERENCES billing.invoices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_payment_id_fkey FOREIGN KEY (merchant_id, payment_id)
        REFERENCES billing.payments (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_facts_cancel_requested_check CHECK (
        fact_type <> 'cancel_requested' OR (end_reason IS NOT NULL AND immediate IS NOT NULL)
    )
);
COMMENT ON TABLE billing.subscription_facts IS 'Append-only causal fact log for subscriptions: opening agreements, declarations, decisions, provider settlements, term updates, card updates, and holds from which subscription state is derived. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.subscription_facts.effective_at IS 'Causal domain instant when this fact took effect.';
COMMENT ON COLUMN billing.subscription_facts.observed_at IS 'Engine-clock instant when OpenRails observed and recorded this fact.';
COMMENT ON COLUMN billing.subscription_facts.tx_xid IS 'PostgreSQL transaction id (pg_current_xact_id()) grouping same-transaction subscription facts.';
COMMENT ON COLUMN billing.subscription_facts.dedupe_key IS 'Per-(merchant, subscription, fact_type) idempotency key preventing duplicate fact appends.';
COMMENT ON COLUMN billing.subscription_facts.action_id IS 'Provenance pointer to the billing.actions row that produced this fact; intentionally un-constrained so finished operational actions remain prunable.';
COMMENT ON COLUMN billing.subscription_facts.import_id IS 'Provenance pointer to the billing.imports row that produced this fact; intentionally un-constrained so roster imports remain deletable and excluded from merchant archives.';

CREATE UNIQUE INDEX subscription_facts_dedupe_key
    ON billing.subscription_facts (merchant_id, subscription_id, fact_type, dedupe_key);
CREATE INDEX subscription_facts_sub_effective_idx
    ON billing.subscription_facts (merchant_id, subscription_id, effective_at, id);

CREATE TRIGGER immutable_subscription_facts BEFORE DELETE OR UPDATE ON billing.subscription_facts
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_subscription_facts_truncate BEFORE TRUNCATE ON billing.subscription_facts
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.product_access (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    product_id uuid NOT NULL,
    source_type text NOT NULL CONSTRAINT product_access_source_type_check CHECK (source_type IN ('purchase', 'grant', 'book_history')),
    source_id text NOT NULL CHECK (octet_length(source_id) BETWEEN 1 AND 255),
    payment_id uuid,
    starts_at timestamptz NOT NULL,
    ends_at timestamptz,
    granted_ends_at timestamptz,
    requested_ends_at timestamptz,
    revoked_at timestamptz,
    revoke_reason text,
    deleted_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    quantity integer CHECK (quantity >= 1),
    actor text CHECK (octet_length(actor) BETWEEN 1 AND 255),
    grant_reason text CHECK (grant_reason IN ('comp', 'staff', 'import', 'migration')),
    note text CHECK (note <> ''),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT product_access_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT product_access_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT product_access_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT product_access_valid_time_window_check CHECK (ends_at IS NULL OR starts_at < ends_at),
    CONSTRAINT product_access_granted_window_check CHECK (granted_ends_at IS NULL OR (starts_at < granted_ends_at AND ends_at IS NOT NULL AND ends_at <= granted_ends_at)),
    CONSTRAINT product_access_requested_ends_at_check CHECK (requested_ends_at IS NULL OR source_type = 'grant'),
    CONSTRAINT product_access_revoke_fields_together_check CHECK ((revoked_at IS NULL) = (revoke_reason IS NULL)),
    CONSTRAINT product_access_grant_attribution_check CHECK ((source_type = 'grant') = (grant_reason IS NOT NULL) AND (grant_reason IS NULL OR actor IS NOT NULL))
);
COMMENT ON TABLE billing.product_access IS 'Independent access grants and their windows (grant, purchase, book_history): a customer holds the product for [starts_at, ends_at) unless revoked or removed. Subscription and renewal grace access windows are derived on read from canonical subscription and invoice records.';
COMMENT ON COLUMN billing.product_access.source_id IS 'The payment of a purchase, the subscription of imported book_history, or a free grant''s idempotency key.';
COMMENT ON COLUMN billing.product_access.starts_at IS 'The grant''s start, when it is recorded where no source states one.';
COMMENT ON COLUMN billing.product_access.ends_at IS 'Where access ends now: the granted end, or earlier once a cancellation, reversal or correction bounds it.';
COMMENT ON COLUMN billing.product_access.granted_ends_at IS 'The end the grant gave; accepted-period matching and an hours grant''s replay read it. Changed only when a paid pass moves a comp it overlaps to after its paid time. NULL: indefinite.';
COMMENT ON COLUMN billing.product_access.requested_ends_at IS 'The end a free grant''s request named, set once when it is recorded and never moved: its replay compares the request with it. NULL for an hours or indefinite grant and for the remainder a paid pass moves.';
COMMENT ON COLUMN billing.product_access.deleted_at IS 'A window removed before it started; it never granted access.';
COMMENT ON COLUMN billing.product_access.quantity IS 'Seats the window gives: its per-seat subscription''s quantity; NULL otherwise.';
COMMENT ON COLUMN billing.product_access.actor IS 'Who granted a free product: the operator or credential.';
COMMENT ON COLUMN billing.product_access.grant_reason IS 'Why a free product was granted: comp, staff, import or migration; set exactly on free grants.';
COMMENT ON COLUMN billing.product_access.note IS 'A free grant''s free-text note.';

CREATE INDEX product_access_closed_at_idx ON billing.product_access (merchant_id, LEAST(COALESCE(ends_at, 'infinity'::timestamp with time zone), COALESCE(revoked_at, 'infinity'::timestamp with time zone)))
    WHERE (ends_at IS NOT NULL OR revoked_at IS NOT NULL) AND deleted_at IS NULL;
CREATE INDEX product_access_customer_created_idx ON billing.product_access (merchant_id, customer_id, id);
-- When customers held products, revoked windows included: rating reads the plans held when usage occurred.
CREATE INDEX product_access_customer_windows_idx ON billing.product_access (merchant_id, customer_id, product_id, starts_at) INCLUDE (ends_at, revoked_at, quantity)
    WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX product_access_idempotency_key ON billing.product_access (merchant_id, source_id)
    WHERE source_type = 'grant' AND grant_reason <> 'migration';
COMMENT ON INDEX billing.product_access_idempotency_key IS 'A free product grant permanently owns its source id.';
CREATE UNIQUE INDEX product_access_once_key
    ON billing.product_access (merchant_id, customer_id, product_id, source_type, source_id, starts_at);
COMMENT ON INDEX billing.product_access_once_key IS 'A source grants a product once per start, removed windows included: a replay never grants it again.';
-- The members read finds open-ended windows (grants, renewal grace held
-- indefinitely) without scanning every window.
CREATE INDEX product_access_open_idx ON billing.product_access (merchant_id, starts_at)
    WHERE ends_at IS NULL AND revoked_at IS NULL AND deleted_at IS NULL;
CREATE INDEX product_access_payment_idx ON billing.product_access (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX product_access_product_idx ON billing.product_access (merchant_id, product_id, customer_id) INCLUDE (starts_at, ends_at)
    WHERE revoked_at IS NULL AND deleted_at IS NULL;
CREATE INDEX product_access_product_id_idx ON billing.product_access (merchant_id, product_id);
CREATE UNIQUE INDEX product_access_purchase_key ON billing.product_access (merchant_id, payment_id, product_id)
    WHERE source_type = 'purchase';
CREATE INDEX product_access_source_idx ON billing.product_access (merchant_id, source_type, source_id);

-- Pure scalar IMMUTABLE derivation helpers for subscription access windows.
CREATE FUNCTION billing.derive_renewal_grace(period_span interval) RETURNS interval
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN period_span IS NULL OR period_span <= interval '0' THEN interval '24 hours'
        ELSE LEAST(interval '24 hours', GREATEST(interval '2 hours', period_span / 10))
    END;
$$;
COMMENT ON FUNCTION billing.derive_renewal_grace(period_span interval) IS 'Returns the bounded renewal grace allowance min(24h, max(2h, period/10)); defaults to 24h when period is unknown or non-positive.';

CREATE FUNCTION billing.derive_sub_period_span(
    provider_access_default boolean,
    access_duration_hours integer,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer
) RETURNS interval
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN NOT COALESCE(provider_access_default, false) AND access_duration_hours IS NOT NULL AND access_duration_hours > 0
            THEN make_interval(hours => access_duration_hours)
        WHEN period_starts_at IS NOT NULL AND period_ends_at IS NOT NULL AND period_ends_at > period_starts_at
            THEN period_ends_at - period_starts_at
        WHEN period_ends_at IS NOT NULL AND billing_interval_months IS NOT NULL AND billing_interval_months > 0
            THEN period_ends_at - (((period_ends_at AT TIME ZONE 'UTC') - make_interval(months => billing_interval_months)) AT TIME ZONE 'UTC')
        WHEN billing_interval_hours IS NOT NULL AND billing_interval_hours > 0
            THEN make_interval(hours => billing_interval_hours)
        ELSE interval '0'
    END;
$$;
COMMENT ON FUNCTION billing.derive_sub_period_span(
    provider_access_default boolean,
    access_duration_hours integer,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer
) IS 'Returns a subscription item''s billing or access period length; zero interval when unknown.';

CREATE FUNCTION billing.derive_sub_period_start(
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    started_at timestamptz,
    created_at timestamptz,
    period_span interval,
    as_of timestamptz
) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN period_starts_at IS NOT NULL THEN period_starts_at
        WHEN period_ends_at IS NOT NULL AND period_span IS NOT NULL AND period_span > interval '0' THEN
            LEAST(
                CASE
                    WHEN started_at IS NOT NULL AND started_at > (period_ends_at - period_span) AND started_at < period_ends_at
                        THEN started_at
                    ELSE period_ends_at - period_span
                END,
                as_of
            )
        WHEN period_ends_at IS NOT NULL AND started_at IS NOT NULL AND started_at < period_ends_at THEN
            LEAST(started_at, as_of)
        WHEN period_ends_at IS NULL THEN
            COALESCE(started_at, created_at, as_of)
        ELSE
            LEAST(COALESCE(started_at, created_at, as_of), as_of)
    END;
$$;
COMMENT ON FUNCTION billing.derive_sub_period_start(
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    started_at timestamptz,
    created_at timestamptz,
    period_span interval,
    as_of timestamptz
) IS 'Derives a subscription period''s start instant when current_period_starts_at is omitted, backing off one period span bounded by started_at and as_of.';

CREATE FUNCTION billing.derive_sub_period_end(
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    period_starts_at timestamptz,
    period_ends_at timestamptz
) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN COALESCE(provider_access_default, false) THEN period_ends_at
        WHEN access_duration_hours IS NOT NULL AND access_duration_hours > 0 THEN
            CASE
                WHEN period_starts_at IS NOT NULL THEN period_starts_at + make_interval(hours => access_duration_hours)
                ELSE period_ends_at
            END
        WHEN calendar_anchor_at IS NOT NULL THEN period_ends_at
        ELSE period_ends_at
    END;
$$;
COMMENT ON FUNCTION billing.derive_sub_period_end(
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    period_starts_at timestamptz,
    period_ends_at timestamptz
) IS 'Derives a subscription item''s paid access window end (fail-closed to current_period_ends_at when no explicit duration applies).';

CREATE FUNCTION billing.derive_sub_matches_period(
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    is_primary boolean,
    collection_policy text,
    billing_interval_hours integer,
    period_starts_at timestamptz,
    period_ends_at timestamptz
) RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN period_ends_at IS NULL THEN false
        WHEN COALESCE(provider_access_default, false) THEN true
        WHEN access_duration_hours IS NULL THEN (NOT COALESCE(is_primary, true) AND calendar_anchor_at IS NOT NULL)
        WHEN COALESCE(is_primary, true) AND collection_policy <> 'engine' AND billing_interval_hours IS NOT NULL
            THEN access_duration_hours = billing_interval_hours
        ELSE period_starts_at IS NOT NULL
             AND (period_ends_at - period_starts_at) = make_interval(hours => access_duration_hours)
    END;
$$;
COMMENT ON FUNCTION billing.derive_sub_matches_period(
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    is_primary boolean,
    collection_policy text,
    billing_interval_hours integer,
    period_starts_at timestamptz,
    period_ends_at timestamptz
) IS 'Reports whether a subscription item''s access duration matches its billing cycle and therefore qualifies for renewal grace.';

CREATE FUNCTION billing.derive_invoice_line_end(
    bill_kind text,
    starts_at timestamptz,
    period_ends_at timestamptz,
    service_ends_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer,
    access_duration_hours integer,
    provider_access_default boolean,
    calendar_anchor_at timestamptz,
    terms_from_due_at timestamptz,
    terms_due_at timestamptz
) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    WITH base AS (
        SELECT
            CASE WHEN period_ends_at IS NOT NULL AND (starts_at IS NULL OR period_ends_at > starts_at) THEN period_ends_at END AS pe,
            CASE WHEN service_ends_at IS NOT NULL AND (starts_at IS NULL OR service_ends_at > starts_at) THEN service_ends_at END AS se,
            CASE WHEN terms_from_due_at IS NOT NULL AND (starts_at IS NULL OR terms_from_due_at > starts_at) THEN terms_from_due_at END AS tfd,
            CASE WHEN terms_due_at IS NOT NULL AND (starts_at IS NULL OR terms_due_at > starts_at) THEN terms_due_at END AS td
    ), raw AS (
        SELECT
            base.pe,
            base.se,
            CASE
                WHEN billing_interval_months IS NOT NULL AND billing_interval_months > 0 AND access_duration_hours IS NULL THEN
                    COALESCE(
                        base.pe,
                        base.se,
                        CASE WHEN starts_at IS NOT NULL THEN ((starts_at AT TIME ZONE 'UTC') + make_interval(months => billing_interval_months)) AT TIME ZONE 'UTC' END
                    )
                WHEN COALESCE(provider_access_default, false) THEN
                    COALESCE(
                        base.pe,
                        base.se,
                        base.tfd,
                        base.td,
                        CASE WHEN starts_at IS NOT NULL AND billing_interval_hours IS NOT NULL AND billing_interval_hours > 0
                            THEN starts_at + make_interval(hours => billing_interval_hours) END
                    )
                WHEN access_duration_hours IS NOT NULL AND access_duration_hours > 0 THEN
                    COALESCE(
                        CASE WHEN starts_at IS NOT NULL THEN starts_at + make_interval(hours => access_duration_hours) END,
                        base.pe,
                        base.se
                    )
                WHEN calendar_anchor_at IS NOT NULL AND base.pe IS NOT NULL THEN
                    base.pe
                ELSE
                    COALESCE(
                        base.pe,
                        base.se,
                        CASE WHEN starts_at IS NOT NULL AND billing_interval_hours IS NOT NULL AND billing_interval_hours > 0
                            THEN starts_at + make_interval(hours => billing_interval_hours) END,
                        base.tfd,
                        base.td
                    )
            END AS cand
        FROM base
    )
    SELECT CASE
        WHEN bill_kind = 'adjustment'
             AND starts_at IS NOT NULL
             AND raw.cand IS NOT NULL
             AND COALESCE(raw.pe, raw.se) IS NOT NULL
             AND raw.cand > COALESCE(raw.pe, raw.se)
             AND (
                 (billing_interval_hours IS NOT NULL AND billing_interval_hours > 0
                  AND COALESCE(raw.pe, raw.se) < starts_at + make_interval(hours => billing_interval_hours))
                 OR (billing_interval_months IS NOT NULL AND billing_interval_months > 0
                     AND COALESCE(raw.pe, raw.se) < ((starts_at AT TIME ZONE 'UTC') + make_interval(months => billing_interval_months)) AT TIME ZONE 'UTC')
                 OR ((billing_interval_hours IS NULL OR billing_interval_hours <= 0)
                     AND (billing_interval_months IS NULL OR billing_interval_months <= 0))
             )
            THEN COALESCE(raw.pe, raw.se)
        ELSE raw.cand
    END
    FROM raw;
$$;
COMMENT ON FUNCTION billing.derive_invoice_line_end(
    bill_kind text,
    starts_at timestamptz,
    period_ends_at timestamptz,
    service_ends_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer,
    access_duration_hours integer,
    provider_access_default boolean,
    calendar_anchor_at timestamptz,
    terms_from_due_at timestamptz,
    terms_due_at timestamptz
) IS 'Derives a paid subscription invoice line''s access window end, honoring explicit duration, provider default, calendar anchor, and prorated adjustments.';

CREATE FUNCTION billing.derive_sub_item_window_start(
    sub_status text,
    collection_policy text,
    cancel_at_period_end boolean,
    canceled_at timestamptz,
    provider_access_default boolean,
    access_duration_hours integer,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    started_at timestamptz,
    created_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer,
    book_as_of timestamptz,
    as_of timestamptz
) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    WITH calc AS (
        SELECT billing.derive_sub_period_start(
            period_starts_at,
            period_ends_at,
            started_at,
            created_at,
            billing.derive_sub_period_span(
                provider_access_default, access_duration_hours,
                period_starts_at, period_ends_at,
                billing_interval_months, billing_interval_hours
            ),
            as_of
        ) AS base_start
    )
    SELECT CASE
        WHEN sub_status = 'ended' AND book_as_of IS NOT NULL THEN LEAST(book_as_of, as_of)
        WHEN sub_status = 'active' AND NOT cancel_at_period_end AND canceled_at IS NULL
             AND collection_policy <> 'engine' AND period_ends_at IS NULL AND book_as_of IS NOT NULL
            THEN LEAST(book_as_of, as_of)
        WHEN sub_status = 'active' AND cancel_at_period_end AND book_as_of IS NOT NULL
             AND period_starts_at IS NULL AND period_ends_at IS NOT NULL
            THEN LEAST(book_as_of, as_of)
        WHEN sub_status = 'active' AND NOT cancel_at_period_end AND canceled_at IS NULL
             AND started_at IS NOT NULL AND started_at <= as_of AND calc.base_start > as_of
            THEN started_at
        ELSE calc.base_start
    END
    FROM calc;
$$;
COMMENT ON FUNCTION billing.derive_sub_item_window_start(
    sub_status text,
    collection_policy text,
    cancel_at_period_end boolean,
    canceled_at timestamptz,
    provider_access_default boolean,
    access_duration_hours integer,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    started_at timestamptz,
    created_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer,
    book_as_of timestamptz,
    as_of timestamptz
) IS 'Derives the effective start instant of a live or book-bridged subscription item access window.';

CREATE FUNCTION billing.derive_sub_item_window_end(
    sub_status text,
    collection_policy text,
    cancel_at_period_end boolean,
    canceled_at timestamptz,
    end_reason text,
    ended_at timestamptz,
    provider_read_at timestamptz,
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    is_primary boolean,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer,
    book_as_of timestamptz,
    keeps_book_access boolean,
    has_in_flight_collection boolean,
    period_refund_revoked boolean,
    suspend_during_dunning boolean,
    suspend_when_held boolean,
    as_of timestamptz
) RETURNS timestamptz
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    WITH calc AS (
        SELECT
            billing.derive_sub_period_end(
                provider_access_default, access_duration_hours, calendar_anchor_at,
                period_starts_at, period_ends_at
            ) AS p_end,
            billing.derive_sub_matches_period(
                provider_access_default, access_duration_hours, calendar_anchor_at,
                is_primary, collection_policy, billing_interval_hours,
                period_starts_at, period_ends_at
            ) AS matches_period,
            billing.derive_sub_period_span(
                provider_access_default, access_duration_hours,
                period_starts_at, period_ends_at,
                billing_interval_months, billing_interval_hours
            ) AS p_span
    )
    SELECT CASE
        WHEN sub_status = 'ended' THEN
            CASE
                WHEN end_reason = 'chargeback' THEN NULL::timestamptz
                WHEN book_as_of IS NOT NULL AND ended_at IS NOT NULL
                     AND ended_at > book_as_of
                     AND (ended_at > as_of OR provider_read_at IS NULL)
                    THEN ended_at
                ELSE NULL::timestamptz
            END
        WHEN COALESCE(period_refund_revoked, false) THEN NULL::timestamptz
        WHEN sub_status = 'active' THEN
            CASE
                WHEN NOT cancel_at_period_end AND canceled_at IS NULL THEN
                    CASE
                        WHEN collection_policy <> 'engine' AND period_ends_at IS NULL
                             AND book_as_of IS NOT NULL AND COALESCE(keeps_book_access, true)
                            THEN 'infinity'::timestamptz
                        WHEN calc.p_end IS NULL THEN NULL::timestamptz
                        WHEN calc.matches_period THEN
                            CASE
                                WHEN collection_policy = 'engine' AND suspend_when_held AND NOT COALESCE(has_in_flight_collection, false)
                                    THEN calc.p_end + billing.derive_renewal_grace(calc.p_span)
                                ELSE 'infinity'::timestamptz
                            END
                        ELSE calc.p_end
                    END
                ELSE
                    COALESCE(
                        calc.p_end,
                        CASE WHEN cancel_at_period_end AND book_as_of IS NOT NULL THEN period_ends_at END
                    )
            END
        WHEN sub_status = 'past_due' THEN
            CASE
                WHEN calc.p_end IS NULL THEN NULL::timestamptz
                WHEN NOT cancel_at_period_end AND canceled_at IS NULL
                     AND calc.matches_period AND NOT suspend_during_dunning
                    THEN 'infinity'::timestamptz
                ELSE calc.p_end
            END
        ELSE NULL::timestamptz
    END
    FROM calc;
$$;
COMMENT ON FUNCTION billing.derive_sub_item_window_end(
    sub_status text,
    collection_policy text,
    cancel_at_period_end boolean,
    canceled_at timestamptz,
    end_reason text,
    ended_at timestamptz,
    provider_read_at timestamptz,
    provider_access_default boolean,
    access_duration_hours integer,
    calendar_anchor_at timestamptz,
    is_primary boolean,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    billing_interval_months integer,
    billing_interval_hours integer,
    book_as_of timestamptz,
    keeps_book_access boolean,
    has_in_flight_collection boolean,
    period_refund_revoked boolean,
    suspend_during_dunning boolean,
    suspend_when_held boolean,
    as_of timestamptz
) IS 'Derives the effective end instant (infinity for open-ended grace, NULL for no access) of a live or book-bridged subscription item access window under the merchant dunning policy.';

CREATE TABLE billing.invoice_lines (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    invoice_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    position integer NOT NULL CHECK ("position" >= 0),
    price_id uuid,
    product_id uuid,
    description text NOT NULL CHECK (description <> ''),
    quantity integer CHECK (quantity >= 1),
    unit_amount bigint NOT NULL,
    amount bigint NOT NULL,
    ownership text CHECK (ownership IN ('unique', 'consumable', 'extend')),
    claim_key text,
    billing_interval_hours integer CHECK (billing_interval_hours > 0),
    access_duration_hours integer CHECK (access_duration_hours > 0),
    credit_grant jsonb,
    subscription_id uuid,
    product_access_id uuid,
    created_at timestamptz NOT NULL DEFAULT now(),
    source text,
    provider_amount boolean NOT NULL DEFAULT false,
    provider_access_default boolean NOT NULL DEFAULT false,
    billing_interval_months integer,
    service_starts_at timestamptz,
    service_ends_at timestamptz,
    service_ended_at timestamptz,
    period_starts_at timestamptz,
    period_ends_at timestamptz,
    cell text CHECK (cell <> ''),
    metered_quantity bigint CHECK (metered_quantity >= 0),
    usage_session_id uuid,
    credit bigint,
    discount_amount bigint NOT NULL DEFAULT 0 CHECK (discount_amount >= 0 AND discount_amount <= GREATEST(amount, 0)),
    tax_amount bigint NOT NULL DEFAULT 0 CHECK (tax_amount >= 0),
    tax_inclusive_amount bigint NOT NULL DEFAULT 0 CHECK (tax_inclusive_amount >= 0),
    subscription_item_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT invoice_lines_invoice_id_position_key UNIQUE (merchant_id, invoice_id, "position"),
    CONSTRAINT invoice_lines_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE CASCADE,
    CONSTRAINT invoice_lines_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id),
    CONSTRAINT invoice_lines_product_access_id_fkey FOREIGN KEY (merchant_id, product_access_id) REFERENCES billing.product_access (merchant_id, id),
    CONSTRAINT invoice_lines_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT invoice_lines_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id),
    CONSTRAINT invoice_lines_subscription_item_id_fkey FOREIGN KEY (merchant_id, subscription_id, subscription_item_id) REFERENCES billing.subscription_items (merchant_id, subscription_id, id) ON DELETE RESTRICT,
    CONSTRAINT invoice_lines_subscription_item_check CHECK (subscription_item_id IS NULL OR subscription_id IS NOT NULL),
    CONSTRAINT invoice_lines_credit_check CHECK ((credit IS NOT NULL) = (metered_quantity IS NOT NULL OR usage_session_id IS NOT NULL)),
    CONSTRAINT invoice_lines_source_check CHECK (
        (source IS NULL) = (product_id IS NOT NULL AND ownership IS NOT NULL)
        AND (source IS NULL OR price_id IS NULL OR metered_quantity IS NOT NULL)
        AND source <> ''
        AND ("position" < 100 OR source IS NOT NULL)
    ),
    -- A usage line: metered (a price version's cell in a pricing period,
    -- negative where a volume tier fell), a usage session over its span, or
    -- owed a chargeback reopened.
    CONSTRAINT invoice_lines_usage_check CHECK (
        (metered_quantity IS NOT NULL) = (source LIKE 'metered:%')
        AND (metered_quantity IS NULL OR (price_id IS NOT NULL AND period_starts_at IS NOT NULL))
        AND (cell IS NULL OR metered_quantity IS NOT NULL)
        AND (usage_session_id IS NOT NULL) = (source = 'usage_session' AND period_starts_at IS NOT NULL)
        AND (period_starts_at IS NULL) = (metered_quantity IS NULL AND usage_session_id IS NULL)
        AND (period_starts_at IS NULL) = (period_ends_at IS NULL) AND period_ends_at > period_starts_at
    ),
    CONSTRAINT invoice_lines_amount_check CHECK (
        (NOT provider_amount AND unit_amount >= 0 AND amount = (unit_amount * COALESCE(quantity, 1)))
        OR (provider_amount AND (amount >= 0 OR source = 'provider_adjustment'))
        OR (metered_quantity IS NOT NULL AND NOT provider_amount AND amount = unit_amount)
        OR (source IN ('price_drop', 'forgiven') AND NOT provider_amount AND quantity IS NULL AND amount = unit_amount)
    ),
    CONSTRAINT invoice_lines_quantified_check CHECK (quantity IS NOT NULL OR billing_interval_hours IS NOT NULL OR billing_interval_months IS NOT NULL OR source IS NOT NULL),
    CONSTRAINT invoice_lines_seats_check CHECK (quantity IS NULL OR quantity = 1 OR ownership = 'consumable' OR billing_interval_hours IS NOT NULL),
    CONSTRAINT invoice_lines_claim_key_check CHECK ((claim_key IS NOT NULL) = (ownership = 'unique')),
    CONSTRAINT invoice_lines_provider_access_choice_check CHECK (NOT provider_access_default OR access_duration_hours IS NULL),
    CONSTRAINT invoice_lines_calendar_cadence_check CHECK (billing_interval_months IS NULL OR (billing_interval_hours IS NULL AND billing_interval_months BETWEEN 1 AND 1200)),
    CONSTRAINT invoice_lines_service_check CHECK ((service_starts_at IS NULL) = (service_ends_at IS NULL) AND service_ends_at >= service_starts_at
        AND (service_ended_at IS NULL OR service_starts_at IS NOT NULL))
);
COMMENT ON TABLE billing.invoice_lines IS 'The lines of an invoice (price, quantity, amount, what it grants), frozen with the invoice (a draft usage invoice''s grow until it is issued), and what paying each produced (access, subscription, credit). Retention: deleted with their invoice.';
COMMENT ON COLUMN billing.invoice_lines.claim_key IS 'The product or tier group a unique line buys; a customer holds one live copy of it.';
COMMENT ON COLUMN billing.invoice_lines.source IS 'A usage line''s kind: metered:<meter>, usage_session, chargeback or price_drop (a fall''s cash moved to earlier invoices: positive on the draft it leaves, negative on each issued invoice it comes off); NULL on a priced line. Metered and price_drop lines are signed. An earlier build''s units:<unit> lines are units bought on account, and its forgiven lines what a merchant''s unit forgave.';
COMMENT ON COLUMN billing.invoice_lines.provider_amount IS 'The provider''s amount is authoritative (seat rounding, signed adjustments); quantity and unit_amount stay the accepted snapshot.';
COMMENT ON COLUMN billing.invoice_lines.provider_access_default IS 'Access ends at the provider''s verified service-period end, not after access_duration_hours.';
COMMENT ON COLUMN billing.invoice_lines.billing_interval_months IS 'Calendar-month cadence; the first completed invoice fixes the UTC anchor.';
COMMENT ON COLUMN billing.invoice_lines.price_id IS 'The price sold, or a metered line''s price version; NULL on another usage line and on an imported sale with no recorded price.';
COMMENT ON COLUMN billing.invoice_lines.period_starts_at IS 'A metered line''s pricing period, or the span a running charge line bills: [period_starts_at, period_ends_at).';
COMMENT ON COLUMN billing.invoice_lines.cell IS 'A metered line''s matrix cell; NULL without one.';
COMMENT ON COLUMN billing.invoice_lines.metered_quantity IS 'The usage a metered line bills, in micro-units (millionths) of its meter''s unit: its amount is its price version''s price of the period''s quantity less what earlier invoices billed of it.';
COMMENT ON COLUMN billing.invoice_lines.credit IS 'Of a metered or running charge line''s amount, what credit paid as it posted, and of a fall what came back as credit (negative); the rest was owed, or in a merchant''s unit overdrawn. NULL on any other line.';
COMMENT ON COLUMN billing.invoice_lines.subscription_item_id IS 'The subscription item this invoice line billed or produced; NULL on non-subscription lines.';
COMMENT ON COLUMN billing.invoice_lines.service_starts_at IS 'Where the service a paid line sells starts: its subscription period, its access window, or the payment instant for delivery at once. Set by fulfilment; NULL while unpaid or ungranted. Revenue is recognised over [service_starts_at, service_ends_at).';
COMMENT ON COLUMN billing.invoice_lines.service_ended_at IS 'An early end (an immediate cancellation, a revocation): the line earns the rest of its money there. Only ever moved earlier, so a closed month never changes.';

CREATE INDEX invoice_lines_price_id_idx ON billing.invoice_lines (merchant_id, price_id);
CREATE UNIQUE INDEX invoice_lines_metered_key ON billing.invoice_lines (merchant_id, invoice_id, period_starts_at, price_id, cell) NULLS NOT DISTINCT
    WHERE metered_quantity IS NOT NULL;
CREATE UNIQUE INDEX invoice_lines_usage_session_key ON billing.invoice_lines (merchant_id, invoice_id, usage_session_id)
    WHERE usage_session_id IS NOT NULL;
CREATE UNIQUE INDEX invoice_lines_chargeback_key ON billing.invoice_lines (merchant_id, invoice_id)
    WHERE source = 'chargeback';
CREATE INDEX invoice_lines_usage_session_id_idx ON billing.invoice_lines (merchant_id, usage_session_id)
    WHERE usage_session_id IS NOT NULL;
CREATE INDEX invoice_lines_usage_period_idx ON billing.invoice_lines (merchant_id, customer_id, period_starts_at)
    WHERE metered_quantity IS NOT NULL;
CREATE INDEX invoice_lines_subscription_id_idx ON billing.invoice_lines (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;
CREATE INDEX invoice_lines_product_access_id_idx ON billing.invoice_lines (merchant_id, product_access_id)
    WHERE product_access_id IS NOT NULL;
CREATE INDEX invoice_lines_service_ends_at_idx ON billing.invoice_lines (merchant_id, service_ends_at)
    WHERE service_starts_at IS NOT NULL;
COMMENT ON INDEX billing.invoice_lines_service_ends_at_idx IS 'The lines still earning after an instant: recognised and deferred revenue read them by it.';
CREATE INDEX invoice_lines_customer_product_sub_idx
    ON billing.invoice_lines (merchant_id, customer_id, product_id, service_ends_at)
    INCLUDE (invoice_id, subscription_id, subscription_item_id, service_starts_at, service_ended_at, quantity, access_duration_hours, provider_access_default, billing_interval_months, billing_interval_hours, amount)
    WHERE product_id IS NOT NULL AND source IS NULL;
CREATE INDEX invoice_lines_product_customer_sub_idx
    ON billing.invoice_lines (merchant_id, product_id, customer_id, service_ends_at)
    INCLUDE (invoice_id, subscription_id, subscription_item_id, service_starts_at, service_ended_at, quantity, access_duration_hours, provider_access_default, billing_interval_months, billing_interval_hours, amount)
    WHERE product_id IS NOT NULL AND source IS NULL;

-- A line's facts are frozen with its invoice; fulfilment sets its service once
-- and an end hook only ever moves its early end earlier.
CREATE FUNCTION billing.guard_invoice_line_service() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF OLD.service_starts_at IS NOT NULL AND (NEW.service_starts_at IS DISTINCT FROM OLD.service_starts_at OR NEW.service_ends_at IS DISTINCT FROM OLD.service_ends_at)
       OR OLD.service_ended_at IS NOT NULL AND (NEW.service_ended_at IS NULL OR NEW.service_ended_at > OLD.service_ended_at) THEN
        RAISE EXCEPTION 'an invoice line''s service is set once and its early end only moves earlier' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_invoice_line_service BEFORE UPDATE OF service_starts_at, service_ends_at, service_ended_at ON billing.invoice_lines
    FOR EACH ROW EXECUTE FUNCTION billing.guard_invoice_line_service();

CREATE TABLE billing.invoice_tax_lines (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    invoice_id uuid NOT NULL,
    "position" integer NOT NULL CHECK ("position" >= 0),
    invoice_line_id uuid,
    display_name text NOT NULL CHECK (btrim(display_name) <> '' AND octet_length(display_name) <= 200),
    jurisdiction text CHECK (jurisdiction IS NULL OR (btrim(jurisdiction) <> '' AND octet_length(jurisdiction) <= 128)),
    tax_type text NOT NULL CHECK (tax_type IN ('sales_tax', 'vat', 'gst', 'hst', 'pst', 'qst', 'other')),
    rate_ppm integer NOT NULL CHECK (rate_ppm BETWEEN 0 AND 1000000),
    inclusive boolean NOT NULL DEFAULT false,
    taxable_amount bigint NOT NULL CHECK (taxable_amount >= 0),
    tax_amount bigint NOT NULL CHECK (tax_amount >= 0),
    taxability_reason text NOT NULL DEFAULT 'standard' CHECK (taxability_reason IN ('standard', 'zero_rated', 'exempt', 'reverse_charge', 'not_subject_to_tax')),
    provider_ref text CHECK (provider_ref IS NULL OR provider_ref <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT invoice_tax_lines_invoice_position_key UNIQUE (merchant_id, invoice_id, "position"),
    CONSTRAINT invoice_tax_lines_invoice_fkey FOREIGN KEY (merchant_id, invoice_id) REFERENCES billing.invoices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT invoice_tax_lines_invoice_line_fkey FOREIGN KEY (merchant_id, invoice_line_id) REFERENCES billing.invoice_lines (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.invoice_tax_lines IS 'Immutable tax breakdown lines recorded when an invoice is finalized or settled. Retention: permanent, never pruned.';

CREATE INDEX invoice_tax_lines_invoice_line_idx ON billing.invoice_tax_lines (merchant_id, invoice_line_id) WHERE invoice_line_id IS NOT NULL;

CREATE TRIGGER immutable_invoice_tax_lines BEFORE DELETE OR UPDATE ON billing.invoice_tax_lines
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_invoice_tax_lines_truncate BEFORE TRUNCATE ON billing.invoice_tax_lines
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.usage_line_postings (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    line_id uuid NOT NULL,
    amount bigint NOT NULL,
    posted_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT usage_line_postings_line_id_fkey FOREIGN KEY (merchant_id, line_id) REFERENCES billing.invoice_lines (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.usage_line_postings IS 'What each write added to a usage invoice line (a posting, a reopened chargeback), at its instant: the line''s amount is their sum. Revenue and the receivable read usage by these, each part in its own month. Retention: deleted with their invoice line.';
COMMENT ON COLUMN billing.usage_line_postings.posted_at IS 'When the write added it: its usage accrued then, or at its line''s period end if that is earlier.';
CREATE INDEX usage_line_postings_posted_at_idx ON billing.usage_line_postings (merchant_id, posted_at);
CREATE INDEX usage_line_postings_line_id_idx ON billing.usage_line_postings (merchant_id, line_id);

CREATE TABLE billing.credit_grants (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    unit_scale smallint NOT NULL CHECK (unit_scale BETWEEN 0 AND 18),
    amount bigint NOT NULL CHECK (amount > 0),
    remaining bigint NOT NULL,
    priority smallint NOT NULL CHECK (priority BETWEEN 0 AND 255),
    funding_source text NOT NULL CHECK (funding_source IN ('purchase', 'recurring', 'grant', 'promotion', 'import')),
    paid_amount bigint NOT NULL CHECK (paid_amount >= 0),
    paid_currency text CHECK (paid_currency ~ '^[A-Z0-9]{3,12}$'),
    source text NOT NULL CHECK (octet_length(source) BETWEEN 1 AND 512),
    source_id text CHECK (octet_length(source_id) BETWEEN 1 AND 512),
    invoker text NOT NULL CHECK (octet_length(invoker) BETWEEN 1 AND 512),
    product_id uuid,
    invoice_line_id uuid,
    payment_id uuid,
    description text CHECK (description <> ''),
    effective_at timestamptz NOT NULL,
    expires_at timestamptz,
    voided_at timestamptz,
    emptied_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT credit_grants_customer_id_currency_id_key UNIQUE (merchant_id, customer_id, currency, id),
    CONSTRAINT credit_grants_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT credit_grants_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT credit_grants_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT credit_grants_invoice_line_id_fkey FOREIGN KEY (merchant_id, invoice_line_id) REFERENCES billing.invoice_lines (merchant_id, id),
    CONSTRAINT credit_grants_paid_check CHECK ((paid_amount > 0) = (paid_currency IS NOT NULL)),
    CONSTRAINT credit_grants_funding_check CHECK ((funding_source IN ('purchase', 'recurring')) = (paid_amount > 0) OR funding_source = 'import'),
    CONSTRAINT credit_grants_remaining_check CHECK (remaining BETWEEN 0 AND amount),
    CONSTRAINT credit_grants_emptied_check CHECK ((remaining = 0) = (emptied_at IS NOT NULL)),
    CONSTRAINT credit_grants_valid_window_check CHECK (expires_at IS NULL OR effective_at < expires_at),
    CONSTRAINT credit_grants_paid_currency_registry_check CHECK (paid_currency IS NULL
        OR paid_currency IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR'))
);
COMMENT ON TABLE billing.credit_grants IS 'Credit grants: credit in a currency or the merchant''s unit added to a customer''s credit balance (bought, given, imported, issued by an allowance or usage given back), each with its own expiry. Spending takes the lowest priority first, then the soonest expiry (none last), then the oldest. Its amount moves only by credit_transactions naming it. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.credit_grants.currency IS 'The credit balance the grant is in: a registry currency, or a merchant-defined unit.';
COMMENT ON COLUMN billing.credit_grants.unit_scale IS 'The decimal scale the grant''s amounts were written at: the registry''s for a currency, the merchant''s declaration for its own unit when the grant was made. A configuration that later rescales a unit with grants is caught at load.';
COMMENT ON COLUMN billing.credit_grants.amount IS 'The face value the grant delivered, in its currency.';
COMMENT ON COLUMN billing.credit_grants.remaining IS 'What is left: amount plus the credit transactions naming the grant. Only ever falls, moved by balance.Post with each transaction.';
COMMENT ON COLUMN billing.credit_grants.priority IS 'Spending order, 0 to 255, lowest first; its creator writes it: by default 1 for a free grant, 2 for a paid one.';
COMMENT ON COLUMN billing.credit_grants.emptied_at IS 'When remaining reached zero; NULL while any is left.';
COMMENT ON COLUMN billing.credit_grants.funding_source IS 'purchase and recurring were paid (a one-off invoice line, or a recurring price''s cycle); grant and promotion were given; import came from another system and may declare what was paid.';
COMMENT ON COLUMN billing.credit_grants.paid_amount IS 'What was paid for the grant, in paid_currency (a registry currency); 0 for a free grant, which has no paid_currency. Its amount is worth paid_amount - floor(paid_amount * consumed / amount). Usage given back in a currency is worth what the grant its credit first came from was (source_id), at face when no draw explains it.';
COMMENT ON COLUMN billing.credit_grants.source IS 'The label the funding named, part of its once-only key; usage_reversal for usage given back, allowance for a credit allowance''s window.';
COMMENT ON COLUMN billing.credit_grants.source_id IS 'The funding''s own id: the caller''s key, or the payment that bought the grant. Unique per customer. Usage given back names <posting>:<grant drawn>:<grant the credit first came from>, or the posting alone for what no draw explains.';
COMMENT ON COLUMN billing.credit_grants.invoker IS 'Who funded the grant: the customer, or the staff or host that granted it.';
COMMENT ON COLUMN billing.credit_grants.effective_at IS 'When the grant starts to be spendable.';
COMMENT ON COLUMN billing.credit_grants.voided_at IS 'When the grant was voided: its effective period ends there and nothing more is spent from it; its history stays.';

CREATE INDEX credit_grants_live_idx ON billing.credit_grants (merchant_id, customer_id, currency, priority, expires_at, created_at, id)
    WHERE remaining > 0;
COMMENT ON INDEX billing.credit_grants_live_idx IS 'Grants with an amount left, in spending order, for spending and expiry.';
CREATE INDEX credit_grants_expiry_due_idx ON billing.credit_grants (expires_at, merchant_id, id)
    WHERE expires_at IS NOT NULL AND remaining > 0;
CREATE INDEX credit_grants_open_idx ON billing.credit_grants (merchant_id, (COALESCE(emptied_at, 'infinity'::timestamptz)));
COMMENT ON INDEX billing.credit_grants_open_idx IS 'The grants still open at an instant: unspent credit is read by it.';
CREATE INDEX credit_grants_unit_scale_idx ON billing.credit_grants (merchant_id, currency, unit_scale);
CREATE UNIQUE INDEX credit_grants_customer_id_source_id_key ON billing.credit_grants (merchant_id, customer_id, source_id)
    WHERE source_id IS NOT NULL;
COMMENT ON INDEX billing.credit_grants_customer_id_source_id_key IS 'A funding happens at most once at its key (merchant, customer, source_id), whatever its source label.';
CREATE UNIQUE INDEX credit_grants_payment_id_key ON billing.credit_grants (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
COMMENT ON INDEX billing.credit_grants_payment_id_key IS 'A payment funds at most one grant: what it bought.';
CREATE INDEX credit_grants_customer_id_created_at_idx ON billing.credit_grants (merchant_id, customer_id, created_at, id);
CREATE INDEX credit_grants_created_at_idx ON billing.credit_grants (merchant_id, created_at);
CREATE INDEX credit_grants_product_id_idx ON billing.credit_grants (merchant_id, product_id)
    WHERE product_id IS NOT NULL;
CREATE INDEX credit_grants_allowance_idx ON billing.credit_grants (merchant_id, customer_id, currency, effective_at)
    WHERE source = 'allowance';
COMMENT ON INDEX billing.credit_grants_allowance_idx IS 'The grants credit allowances issued a customer in a unit, by window start.';

-- A grant's facts never change; its remaining amount only falls, and it is
-- emptied and voided once each.
CREATE FUNCTION billing.guard_credit_grant_facts() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR (to_jsonb(NEW) - ARRAY['remaining', 'emptied_at', 'voided_at']) IS DISTINCT FROM (to_jsonb(OLD) - ARRAY['remaining', 'emptied_at', 'voided_at'])
       OR NEW.remaining > OLD.remaining
       OR OLD.emptied_at IS NOT NULL AND NEW.emptied_at IS DISTINCT FROM OLD.emptied_at
       OR OLD.voided_at IS NOT NULL AND NEW.voided_at IS DISTINCT FROM OLD.voided_at THEN
        RAISE EXCEPTION 'credit grant facts are immutable and its remaining amount only falls' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_credit_grant_facts BEFORE DELETE OR UPDATE ON billing.credit_grants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_credit_grant_facts();
CREATE TRIGGER immutable_credit_grants_truncate BEFORE TRUNCATE ON billing.credit_grants
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.credit_transactions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    type text NOT NULL,
    grant_id uuid NOT NULL,
    amount bigint NOT NULL,
    ending_balance bigint NOT NULL CHECK (ending_balance >= 0),
    invoice_id uuid,
    payment_id uuid,
    operation text NOT NULL CHECK (octet_length(operation) BETWEEN 1 AND 512),
    source text NOT NULL CHECK (octet_length(source) BETWEEN 1 AND 512),
    source_id text NOT NULL CHECK (octet_length(source_id) BETWEEN 1 AND 512),
    invoker text CHECK (octet_length(invoker) BETWEEN 1 AND 512),
    resource text CHECK (resource <> ''),
    occurred_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT credit_transactions_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT credit_transactions_grant_id_fkey FOREIGN KEY (merchant_id, customer_id, currency, grant_id) REFERENCES billing.credit_grants (merchant_id, customer_id, currency, id),
    CONSTRAINT credit_transactions_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id),
    CONSTRAINT credit_transactions_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT credit_transactions_type_check CHECK (
        type = 'deposit' AND amount > 0
        OR type = 'spend' AND amount <> 0
        OR type IN ('expire', 'refund') AND amount < 0)
);
COMMENT ON TABLE billing.credit_transactions IS 'Every change to a customer''s credit balance, single-entry and append-only: amount moves the credit balance and the grant it names, and ending_balance is the credit balance after it. Never updated: a reversal is a new row. What a customer owes is not here: it is its usage invoices and their payments (receivables). Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.credit_transactions.type IS 'deposit (a grant''s amount added); spend (drawn from a grant, naming the invoice it paid, a usage invoice''s posting or what it owed; positive: usage given back as a new grant); expire (a grant''s rest lapsed); refund (live amounts a settled refund or chargeback withdrew).';
COMMENT ON COLUMN billing.credit_transactions.ending_balance IS 'The credit balance after this transaction, written under the customer''s lock: the next one starts from it.';
COMMENT ON COLUMN billing.credit_transactions.occurred_at IS 'When the movement happened on the clock of the write that made it, as payments are dated: revenue and balances are read at it.';
COMMENT ON COLUMN billing.credit_transactions.created_at IS 'When it was stored, under the customer''s lock: strictly increasing per customer and currency (balance.Post).';
COMMENT ON COLUMN billing.credit_transactions.resource IS 'What the movement charged for, else its source.';
COMMENT ON COLUMN billing.credit_transactions.operation IS 'The engine-composed kind of money write (capture, spend, deposit, usage_posting, ...): with source and source_id the once-only key a caller''s retry lands on.';
COMMENT ON COLUMN billing.credit_transactions.payment_id IS 'The reversal whose adjustment withdrew the amount.';
COMMENT ON COLUMN billing.credit_transactions.invoice_id IS 'The invoice the movement pays: an invoice in a merchant''s unit, a usage invoice''s posting, or what a usage invoice still had due.';

CREATE UNIQUE INDEX credit_transactions_once_key ON billing.credit_transactions (merchant_id, customer_id, currency, operation, source, source_id, type, grant_id);
COMMENT ON INDEX billing.credit_transactions_once_key IS 'Each movement happens once at its key: balance.Post inserts ON CONFLICT DO NOTHING and moves the grant and credit balance only when it inserted. grant_id is part of it (one spend leg per grant drawn).';
CREATE UNIQUE INDEX credit_transactions_grant_once_key ON billing.credit_transactions (merchant_id, grant_id, type)
    WHERE type IN ('deposit', 'expire');
COMMENT ON INDEX billing.credit_transactions_grant_once_key IS 'One deposit and one expiry per grant.';
CREATE INDEX credit_transactions_customer_id_created_at_idx ON billing.credit_transactions (merchant_id, customer_id, currency, created_at DESC, id DESC);
CREATE INDEX credit_transactions_grant_id_idx ON billing.credit_transactions (merchant_id, grant_id, id);
CREATE INDEX credit_transactions_occurred_at_idx ON billing.credit_transactions (merchant_id, occurred_at);
CREATE INDEX credit_transactions_payment_id_idx ON billing.credit_transactions (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX credit_transactions_invoice_id_idx ON billing.credit_transactions (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL;

CREATE TRIGGER immutable_credit_transactions BEFORE DELETE OR UPDATE ON billing.credit_transactions
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_credit_transactions_truncate BEFORE TRUNCATE ON billing.credit_transactions
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- A restore brings credit balances and receivables as they were: each grant's
-- remaining amount and each credit balance are what its transactions say,
-- the latest of which ends at that balance, and each receivable owes what its
-- customer's usage invoices leave due.
CREATE FUNCTION billing.check_billing_restore_balances(p_merchant uuid) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF p_merchant IS DISTINCT FROM billing.current_merchant_id() THEN
        RAISE EXCEPTION 'billing restore merchant mismatch' USING ERRCODE = '42501';
    END IF;
    IF EXISTS (SELECT 1 FROM billing.credit_grants g
            LEFT JOIN (SELECT grant_id, sum(amount) AS amount FROM billing.credit_transactions
                WHERE merchant_id = p_merchant GROUP BY grant_id) x ON x.grant_id = g.id
            WHERE g.merchant_id = p_merchant AND g.remaining <> COALESCE(x.amount, 0))
       OR EXISTS (SELECT 1 FROM (SELECT * FROM billing.credit_balances WHERE merchant_id = p_merchant) w
            FULL JOIN (SELECT customer_id, currency, sum(amount) AS amount,
                    (array_agg(ending_balance ORDER BY created_at DESC, id DESC))[1] AS ending
                FROM billing.credit_transactions WHERE merchant_id = p_merchant GROUP BY customer_id, currency) x
              ON x.customer_id = w.customer_id AND x.currency = w.currency
            WHERE w.customer_id IS NULL OR COALESCE(x.amount, 0) <> w.balance OR COALESCE(x.ending, 0) <> w.balance)
       OR EXISTS (SELECT 1 FROM (SELECT * FROM billing.receivables WHERE merchant_id = p_merchant) r
            FULL JOIN (SELECT customer_id, currency, sum(total - amount_paid) AS due FROM billing.invoices
                WHERE merchant_id = p_merchant AND origin = 'usage' AND status IN ('draft', 'open', 'uncollectible')
                GROUP BY customer_id, currency) i
              ON i.customer_id = r.customer_id AND i.currency = r.currency
            WHERE COALESCE(i.due, 0) <> COALESCE(r.amount_due, 0))
       OR EXISTS (SELECT 1 FROM billing.invoice_lines l
            JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id AND i.origin = 'usage'
            LEFT JOIN (SELECT line_id, sum(amount) AS amount FROM billing.usage_line_postings
                WHERE merchant_id = p_merchant GROUP BY line_id) p ON p.line_id = l.id
            WHERE l.merchant_id = p_merchant AND l.amount <> COALESCE(p.amount, 0)) THEN
        RAISE EXCEPTION 'billing restore balance integrity mismatch' USING ERRCODE = '23514';
    END IF;
END;
$$;
REVOKE ALL ON FUNCTION billing.check_billing_restore_balances(p_merchant uuid) FROM PUBLIC;

-- ---------------------------------------------------------------------------
-- Provider operations and payment collections
-- ---------------------------------------------------------------------------

CREATE TABLE billing.actions (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    rail text NOT NULL,
    intent_type text NOT NULL,
    subscription_id uuid,
    payment_id uuid,
    price_id uuid,
    payment_method_id uuid,
    customer_id uuid,
    invoice_id uuid,
    amount bigint CHECK (amount >= 0),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    payload jsonb,
    idempotency_key text NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    status text NOT NULL CHECK (status IN ('pending', 'in_flight', 'succeeded', 'unknown_needs_verify', 'failed_retryable', 'failed_terminal', 'superseded', 'discarded', 'expired')),
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL,
    lease_expires_at timestamptz,
    origin text NOT NULL CHECK (origin IN ('user', 'admin', 'system', 'provider')),
    origin_reason text,
    actor text,
    last_failure_reason text,
    expires_at timestamptz,
    result_evidence jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    executed_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    psp_id uuid,
    card_vault_id uuid,
    subject text CHECK (subject <> ''),
    credential text CHECK (credential <> ''),
    destructive_action_id uuid,
    sent_attempt integer CHECK (sent_attempt >= 1),
    approved_at timestamptz,
    approved_by text CHECK (approved_by <> ''),
    approval_reason text CHECK (octet_length(approval_reason) BETWEEN 1 AND 1024),
    canceled_at timestamptz,
    canceled_by text CHECK (canceled_by <> ''),
    cancel_reason text CHECK (octet_length(cancel_reason) BETWEEN 1 AND 1024),
    admitted_at timestamptz,
    blocked_by uuid,
    claim_token integer NOT NULL DEFAULT 0,
    irreversible boolean NOT NULL GENERATED ALWAYS AS (
        intent_type IN (
            'method_delete',
            'nmi_schedule_takeover',
            'nmi_vault_discard',
            'provider_cancel',
            'refund'
        )
    ) STORED,
    category text NOT NULL GENERATED ALWAYS AS (
        CASE
            WHEN intent_type IN ('subscription_collection', 'manual_rebill', 'invoice_collection', 'solana_pull', 'card_sale', 'initial_membership') THEN 'charge'
            ELSE 'provider_write'
        END
    ) STORED,
    checkout_session_id uuid,
    collection_bound_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT actions_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT actions_invoice_id_fkey FOREIGN KEY (merchant_id, invoice_id) REFERENCES billing.invoices (merchant_id, id) ON DELETE SET NULL (invoice_id),
    CONSTRAINT actions_checkout_session_id_fkey FOREIGN KEY (merchant_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, id) ON DELETE SET NULL (checkout_session_id),
    CONSTRAINT actions_card_vault_id_fkey FOREIGN KEY (merchant_id, card_vault_id) REFERENCES billing.card_vaults (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT actions_destructive_action_fkey FOREIGN KEY (merchant_id, destructive_action_id) REFERENCES billing.destructive_actions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT actions_payment_id_fkey FOREIGN KEY (merchant_id, payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE SET NULL (payment_id),
    CONSTRAINT actions_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id) ON DELETE SET NULL (payment_method_id),
    CONSTRAINT actions_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE SET NULL (price_id),
    CONSTRAINT actions_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT actions_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE SET NULL (subscription_id),
    CONSTRAINT actions_executed_check CHECK (status <> 'succeeded' OR executed_at IS NOT NULL),
    CONSTRAINT actions_addressed_check CHECK (
        rail <> 'local'
        AND intent_type NOT IN ('subscription_end', 'period_end_cancel')
        AND (psp_id IS NOT NULL OR card_vault_id IS NOT NULL)
    ),
    CONSTRAINT actions_approval_check CHECK ((approved_at IS NULL) = (approved_by IS NULL) AND (approved_at IS NULL) = (approval_reason IS NULL) AND (approved_at IS NULL OR origin = 'system')),
    CONSTRAINT actions_cancel_check CHECK ((canceled_at IS NULL) = (canceled_by IS NULL) AND (canceled_at IS NULL) = (cancel_reason IS NULL)),
    CONSTRAINT actions_blocked_check CHECK (blocked_by IS NULL OR status = 'pending'),
    CONSTRAINT actions_collection_bound_check CHECK (collection_bound_at IS NULL OR num_nonnulls(invoice_id, checkout_session_id) = 1)
);
COMMENT ON TABLE billing.actions IS 'Durable side-effect outbox of external operations OpenRails runs against a PSP or card vault (charge, refund, cancel, update a card), each written before it is tried, run once per idempotency key and tracked to a verified result. Retention: finished operational actions that did not move or refuse money, enroll a membership, confirm a recurring mandate, erase a saved card, register a checkout origin, or act as a durable migration/suppression guard (cancel, update, vault, vault discard, account updater, price migration release) are deleted 90 days after they last changed; all other actions are permanent.';
COMMENT ON COLUMN billing.actions.intent_type IS 'Registry key of the type''s executor, verifier, relevance and backoff.';
COMMENT ON COLUMN billing.actions.idempotency_key IS 'The logical action: a re-enqueue refreshes a pending one, revives a superseded or expired one, and leaves any other (including discarded).';
COMMENT ON COLUMN billing.actions.lease_expires_at IS 'An in_flight action, claimed in a commit before its provider call, becomes unknown_needs_verify past its lease; a provider read settles it before any retry.';
COMMENT ON COLUMN billing.actions.claim_token IS 'The fencing token of the claim that holds it: every claim, and every recovery of a lapsed one, increments it, and an outcome is written only by the claim whose token it still carries.';
COMMENT ON COLUMN billing.actions.executed_at IS 'When OpenRails recorded confirmation that the action took effect.';
COMMENT ON COLUMN billing.actions.origin IS 'user and admin actions run under limited writes; system actions need full.';
COMMENT ON COLUMN billing.actions.actor IS 'The invoker of a user or admin action; keys the per-invoker destructive rate ceiling.';
COMMENT ON COLUMN billing.actions.last_failure_reason IS 'Why the latest attempt did not succeed.';
COMMENT ON COLUMN billing.actions.expires_at IS 'Past it an action that has not reached its provider expires instead of firing stale; NULL leaves relevance to the type.';
COMMENT ON COLUMN billing.actions.result_evidence IS 'How the terminal status was established. Success slims it to the provider''s pointers and an operator''s resolution unless its handler keeps it.';
COMMENT ON COLUMN billing.actions.card_vault_id IS 'Set for a card-vault-addressed action (the batch account updater, hosted-vault deletes).';
COMMENT ON COLUMN billing.actions.subject IS 'Whose authority produced a user or admin action.';
COMMENT ON COLUMN billing.actions.credential IS 'How the subject proved itself, as kind:id (session:…, api_key:…).';
COMMENT ON COLUMN billing.actions.destructive_action_id IS 'The admitted command; follow-ups reuse its authority without spending another unit.';
COMMENT ON COLUMN billing.actions.admitted_at IS 'When the destructive-action breaker admitted the customer''s own card removal this action is, on the application''s clock: the breaker counts the removal by it.';
COMMENT ON COLUMN billing.actions.sent_attempt IS 'The attempt the destructive-volume breaker last admitted; an in_flight action counts against it only while this is its current attempt.';
COMMENT ON COLUMN billing.actions.approved_at IS 'When a person approved this system action; it then runs as that person''s request.';
COMMENT ON COLUMN billing.actions.approval_reason IS 'Why the approver approved it. A revive, or a re-enqueue that changes its terms, clears the approval.';
COMMENT ON COLUMN billing.actions.canceled_at IS 'When a person last canceled or discarded it before it ran; a revive keeps it, with canceled_by and cancel_reason.';
COMMENT ON COLUMN billing.actions.payment_id IS 'The payment it concerns (for example the payment a refund reverses).';
COMMENT ON COLUMN billing.actions.customer_id IS 'Optional customer context reference for the action.';
COMMENT ON COLUMN billing.actions.invoice_id IS 'Optional invoice context reference for the action, or the invoice this action collects when collection_bound_at is set.';
COMMENT ON COLUMN billing.actions.checkout_session_id IS 'Checkout session this action collects when collection_bound_at is set.';
COMMENT ON COLUMN billing.actions.collection_bound_at IS 'When this action became its invoice''s or checkout session''s live direct collection, on the application''s clock; NULL for non-collection actions or staged charges not yet bound.';
COMMENT ON COLUMN billing.actions.payment_method_id IS 'Optional payment method context reference for the action.';
COMMENT ON COLUMN billing.actions.amount IS 'Optional amount context in native units of currency.';
COMMENT ON COLUMN billing.actions.blocked_by IS 'The holding incident the action waits on (a merchant control, a breaker trip, a PSP''s credentials...), the merchant''s or the deployment''s: it has no next attempt of its own until the incident closes and wakes it.';
COMMENT ON COLUMN billing.actions.irreversible IS 'Whether the action is an irreversible provider write counted by the destructive-action breaker (intents.IsIrreversibleIntentType).';
COMMENT ON COLUMN billing.actions.category IS 'Derived operator-facing category of the action: charge or provider_write.';

CREATE INDEX actions_actor_created_at_intent_type_idx ON billing.actions (actor, created_at, intent_type)
    WHERE origin IN ('user', 'admin');
CREATE INDEX actions_card_vault_method_delete_idx ON billing.actions (merchant_id, card_vault_id, ((payload -> 'instrument'::text) ->> 'rail_method_ref'::text))
    WHERE intent_type = 'method_delete' AND card_vault_id IS NOT NULL;
CREATE INDEX actions_destructive_action_idx ON billing.actions (merchant_id, destructive_action_id)
    WHERE destructive_action_id IS NOT NULL;
CREATE UNIQUE INDEX actions_idempotency_key_key ON billing.actions (merchant_id, idempotency_key);
CREATE INDEX actions_native_vault_delete_idx ON billing.actions (merchant_id, psp_id, (payload ->> 'rail_customer_ref'::text))
    WHERE intent_type = 'method_delete' AND psp_id IS NOT NULL;
CREATE INDEX actions_next_attempt_at_idx ON billing.actions (next_attempt_at)
    WHERE status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify');
CREATE UNIQUE INDEX actions_obligation_unreleased_key ON billing.actions (merchant_id, subscription_id, (payload ->> 'order_reference'::text))
    WHERE intent_type IN ('subscription_collection', 'manual_rebill') AND status NOT IN ('failed_terminal', 'superseded', 'discarded', 'expired');
CREATE UNIQUE INDEX actions_open_subscription_collection_key ON billing.actions (merchant_id, subscription_id)
    WHERE intent_type = 'subscription_collection' AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE UNIQUE INDEX actions_open_payment_source_update_key ON billing.actions (merchant_id, subscription_id)
    WHERE intent_type = 'nmi_payment_source_update' AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE INDEX actions_invoice_id_idx ON billing.actions (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL;
CREATE INDEX actions_customer_id_idx ON billing.actions (merchant_id, customer_id)
    WHERE customer_id IS NOT NULL;
CREATE INDEX actions_payment_id_idx ON billing.actions (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX actions_origin_created_at_intent_type_idx ON billing.actions (merchant_id, origin, created_at, intent_type);
CREATE INDEX actions_irreversible_idx ON billing.actions (updated_at, merchant_id)
    WHERE destructive_action_id IS NULL AND irreversible;
CREATE INDEX actions_ccbill_refund_target_idx ON billing.actions (merchant_id, (ltrim(payload ->> 'provider_target', '0')))
    WHERE intent_type = 'refund' AND rail = 'ccbill';
CREATE INDEX actions_admitted_idx ON billing.actions (admitted_at, merchant_id)
    WHERE admitted_at IS NOT NULL;
CREATE INDEX actions_blocked_by_idx ON billing.actions (blocked_by, merchant_id, id)
    WHERE blocked_by IS NOT NULL;
CREATE INDEX actions_psp_id_idx ON billing.actions (merchant_id, psp_id)
    WHERE psp_id IS NOT NULL;
CREATE INDEX actions_in_flight_psp_idx ON billing.actions (merchant_id, psp_id)
    WHERE status = 'in_flight' AND psp_id IS NOT NULL;
CREATE UNIQUE INDEX actions_subscription_collection_slot_key ON billing.actions (merchant_id, subscription_id, (payload ->> 'previous_period_end'::text), (payload ->> 'attempt'::text))
    WHERE intent_type = 'subscription_collection';
CREATE INDEX actions_subscription_id_idx ON billing.actions (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;
CREATE UNIQUE INDEX actions_subscription_id_open_manual_rebill_key ON billing.actions (merchant_id, subscription_id)
    WHERE intent_type = 'manual_rebill' AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE UNIQUE INDEX actions_subscription_id_tier_change_subscription_key ON billing.actions (merchant_id, subscription_id)
    WHERE intent_type IN ('tier_change', 'initial_membership') AND subscription_id IS NOT NULL AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE INDEX actions_updated_at_idx ON billing.actions (merchant_id, updated_at)
    WHERE status IN ('succeeded', 'failed_terminal', 'superseded', 'discarded', 'expired')
      AND intent_type IN (
          'account_updater',
          'nmi_card_vault',
          'nmi_payment_source_update',
          'nmi_schedule_pause',
          'nmi_vault_discard',
          'price_migration_release',
          'provider_cancel',
          'stripe_resume_subscription'
      );
CREATE INDEX actions_merchant_updated_at_idx ON billing.actions (merchant_id, updated_at DESC);
CREATE INDEX actions_merchant_created_at_id_idx ON billing.actions (merchant_id, created_at DESC, id);
COMMENT ON INDEX billing.actions_merchant_created_at_id_idx IS 'A merchant''s actions newest first, for ListProviderIntents.';
CREATE INDEX actions_live_stuck_idx ON billing.actions (merchant_id, (CASE WHEN status = 'pending' AND last_failure_reason IS NULL THEN next_attempt_at ELSE created_at END))
    WHERE status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify');
CREATE UNIQUE INDEX actions_invoice_collection_live_key
    ON billing.actions (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL
      AND collection_bound_at IS NOT NULL
      AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE UNIQUE INDEX actions_checkout_session_collection_live_key
    ON billing.actions (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL
      AND collection_bound_at IS NOT NULL
      AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE INDEX actions_checkout_session_id_idx
    ON billing.actions (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;
CREATE INDEX actions_customer_collection_live_idx
    ON billing.actions (merchant_id, customer_id, collection_bound_at)
    WHERE collection_bound_at IS NOT NULL
      AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE UNIQUE INDEX actions_open_nmi_schedule_takeover_key
    ON billing.actions (merchant_id, subscription_id)
    WHERE intent_type = 'nmi_schedule_takeover'
      AND subscription_id IS NOT NULL
      AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');

ALTER TABLE billing.invoices ADD CONSTRAINT invoices_collection_action_id_fkey
    FOREIGN KEY (merchant_id, collection_action_id) REFERENCES billing.actions (merchant_id, id) ON DELETE SET NULL (collection_action_id) DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE billing.checkout_sessions ADD CONSTRAINT checkout_sessions_collection_action_id_fkey
    FOREIGN KEY (merchant_id, collection_action_id) REFERENCES billing.actions (merchant_id, id) ON DELETE SET NULL (collection_action_id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE billing.payment_collections (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    rail text NOT NULL,
    collection_type text NOT NULL CHECK (collection_type IN ('stripe_checkout', 'ccbill_flexform', 'solana_pay')),
    psp_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    invoice_id uuid,
    checkout_session_id uuid,
    payment_id uuid,
    amount bigint NOT NULL CHECK (amount >= 0),
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    reference text CHECK (reference <> ''),
    transaction_id text CHECK (transaction_id <> ''),
    status text NOT NULL CHECK (status IN ('requires_action', 'succeeded', 'failed_terminal', 'expired')),
    rail_state jsonb,
    last_failure_reason text,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz,
    bound_at timestamptz NOT NULL DEFAULT now(),
    executed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    lease_expires_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT payment_collections_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT payment_collections_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT payment_collections_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id),
    CONSTRAINT payment_collections_checkout_session_id_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id),
    CONSTRAINT payment_collections_payment_id_fkey FOREIGN KEY (merchant_id, payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE SET NULL (payment_id),
    CONSTRAINT payment_collections_payable_check CHECK (num_nonnulls(invoice_id, checkout_session_id) = 1),
    CONSTRAINT payment_collections_executed_check CHECK (status <> 'succeeded' OR executed_at IS NOT NULL),
    CONSTRAINT payment_collections_waiting_check CHECK (status <> 'requires_action' OR expires_at IS NOT NULL)
);
COMMENT ON TABLE billing.payment_collections IS 'Interactive customer payment collections (Stripe Checkout, CCBill FlexForm, Solana Pay) paying one invoice or checkout session; each invoice or checkout session has at most one live collection. Retention: a Stripe Checkout page or Solana Pay collection that expired with nothing paid is deleted 90 days after expires_at (a CCBill FlexForm link never expires, so its collection stays); all other collections are permanent.';
COMMENT ON COLUMN billing.payment_collections.collection_type IS 'Hosted page or wallet kind: stripe_checkout, ccbill_flexform, or solana_pay.';
COMMENT ON COLUMN billing.payment_collections.payment_id IS 'The payment that settled this collection.';
COMMENT ON COLUMN billing.payment_collections.amount IS 'What the collection collects, in native units of currency, frozen when written.';
COMMENT ON COLUMN billing.payment_collections.reference IS 'A Solana Pay collection''s reference, which the buyer''s transfer carries.';
COMMENT ON COLUMN billing.payment_collections.transaction_id IS 'The provider transaction that settled the collection.';
COMMENT ON COLUMN billing.payment_collections.rail_state IS 'A payment page or wallet collection''s state: its return URL, the page and its URL, a FlexForm''s terms, a Solana quote and payer. A watched Solana Pay collection also holds its watch: until watch_ends_at (7 days past its deadline, so late and second transfers are seen) the poller reads its reference''s history at next_attempt_at, from where it stopped (seen_until, scan_stack, scan_below), and offers the wallet one transaction at a time (built_transaction, built_valid_height); the watch keys are dropped when it ends.';
COMMENT ON COLUMN billing.payment_collections.bound_at IS 'When it became its invoice''s or checkout session''s collection, on the application''s clock: a payment in progress holds what it buys for a while from it.';
COMMENT ON COLUMN billing.payment_collections.lease_expires_at IS 'Active Solana Pay poller claim lease on the database clock (now()); NULL when unclaimed.';

CREATE UNIQUE INDEX payment_collections_invoice_live_key
    ON billing.payment_collections (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL AND status = 'requires_action';
CREATE UNIQUE INDEX payment_collections_checkout_session_live_key
    ON billing.payment_collections (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL AND status = 'requires_action';
CREATE INDEX payment_collections_invoice_id_idx ON billing.payment_collections (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL;
CREATE INDEX payment_collections_checkout_session_id_idx ON billing.payment_collections (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;
CREATE INDEX payment_collections_customer_unsettled_idx
    ON billing.payment_collections (merchant_id, customer_id, bound_at)
    WHERE status = 'requires_action';
CREATE INDEX payment_collections_waiting_idx ON billing.payment_collections (merchant_id, expires_at)
    WHERE status = 'requires_action';
CREATE INDEX payment_collections_solana_watch_idx ON billing.payment_collections (next_attempt_at)
    WHERE collection_type = 'solana_pay' AND rail_state ? 'watch_ends_at';
CREATE INDEX payment_collections_abandoned_idx ON billing.payment_collections (merchant_id, expires_at)
    WHERE status = 'expired' AND collection_type IN ('stripe_checkout', 'solana_pay') AND payment_id IS NULL AND transaction_id IS NULL;
CREATE INDEX payment_collections_payment_id_idx ON billing.payment_collections (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE UNIQUE INDEX payment_collections_psp_id_reference_key ON billing.payment_collections (merchant_id, psp_id, reference)
    WHERE reference IS NOT NULL;
CREATE UNIQUE INDEX payment_collections_psp_id_transaction_id_key ON billing.payment_collections (merchant_id, psp_id, transaction_id)
    WHERE transaction_id IS NOT NULL;
CREATE UNIQUE INDEX payment_collections_solana_transaction_id_key ON billing.payment_collections (transaction_id)
    WHERE rail = 'solana' AND transaction_id IS NOT NULL;
CREATE INDEX payment_collections_merchant_updated_at_idx ON billing.payment_collections (merchant_id, updated_at DESC);

ALTER TABLE billing.invoices ADD CONSTRAINT invoices_collection_id_fkey
    FOREIGN KEY (merchant_id, collection_id) REFERENCES billing.payment_collections (merchant_id, id) ON DELETE SET NULL (collection_id) DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE billing.checkout_sessions ADD CONSTRAINT checkout_sessions_collection_id_fkey
    FOREIGN KEY (merchant_id, collection_id) REFERENCES billing.payment_collections (merchant_id, id) ON DELETE SET NULL (collection_id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE billing.discount_redemptions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    discount_id uuid NOT NULL,
    discount_code_id uuid,
    customer_id uuid NOT NULL,
    checkout_session_id uuid,
    invoice_id uuid,
    subscription_id uuid,
    status text NOT NULL CHECK (status IN ('reserved', 'redeemed', 'released')),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT discount_redemptions_discount_fkey FOREIGN KEY (merchant_id, discount_id) REFERENCES billing.discounts (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_redemptions_code_fkey FOREIGN KEY (merchant_id, discount_id, discount_code_id) REFERENCES billing.discount_codes (merchant_id, discount_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_redemptions_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_redemptions_checkout_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_redemptions_invoice_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_redemptions_subscription_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_redemptions_target_check CHECK (checkout_session_id IS NOT NULL OR invoice_id IS NOT NULL),
    CONSTRAINT discount_redemptions_lifecycle_check CHECK (
        status <> 'redeemed' OR invoice_id IS NOT NULL
    )
);
COMMENT ON TABLE billing.discount_redemptions IS 'Atomic discount redemption reservations and finalized redemptions; redeemed and released rows are terminal and immutable. Retention: permanent, never pruned.';

CREATE UNIQUE INDEX discount_redemptions_active_checkout_key ON billing.discount_redemptions (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL AND status IN ('reserved', 'redeemed');
CREATE UNIQUE INDEX discount_redemptions_active_invoice_key ON billing.discount_redemptions (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL AND status IN ('reserved', 'redeemed');
CREATE INDEX discount_redemptions_discount_customer_live_idx ON billing.discount_redemptions (merchant_id, discount_id, customer_id)
    WHERE status IN ('reserved', 'redeemed');
CREATE INDEX discount_redemptions_code_customer_live_idx ON billing.discount_redemptions (merchant_id, discount_code_id, customer_id)
    WHERE discount_code_id IS NOT NULL AND status IN ('reserved', 'redeemed');
CREATE INDEX discount_redemptions_checkout_session_idx ON billing.discount_redemptions (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;
COMMENT ON INDEX billing.discount_redemptions_checkout_session_idx IS 'Discount redemptions of any status by checkout session, for expired-checkout retention sweeps.';

CREATE FUNCTION billing.guard_discount_redemption() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'discount redemptions cannot be deleted' USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN ('redeemed', 'released') THEN
        RAISE EXCEPTION 'discount redemption in terminal status % cannot be modified', OLD.status USING ERRCODE = '23514';
    END IF;
    IF NEW.merchant_id IS DISTINCT FROM OLD.merchant_id
       OR NEW.id IS DISTINCT FROM OLD.id
       OR NEW.discount_id IS DISTINCT FROM OLD.discount_id
       OR NEW.discount_code_id IS DISTINCT FROM OLD.discount_code_id
       OR NEW.customer_id IS DISTINCT FROM OLD.customer_id
       OR NEW.checkout_session_id IS DISTINCT FROM OLD.checkout_session_id THEN
        RAISE EXCEPTION 'immutable fields of discount redemption cannot be rewritten' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_discount_redemption BEFORE DELETE OR UPDATE ON billing.discount_redemptions
    FOR EACH ROW EXECUTE FUNCTION billing.guard_discount_redemption();
CREATE TRIGGER immutable_discount_redemptions_truncate BEFORE TRUNCATE ON billing.discount_redemptions
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.customer_discounts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    discount_id uuid NOT NULL,
    discount_code_id uuid,
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'redeemed', 'expired', 'revoked')),
    source text NOT NULL DEFAULT 'staff' CHECK (source IN ('staff', 'claim_link')),
    claimed_via text CHECK (claimed_via IS NULL OR (btrim(claimed_via) <> '' AND octet_length(claimed_via) <= 64)),
    expires_at timestamptz,
    checkout_session_id uuid,
    invoice_id uuid,
    redeemed_at timestamptz,
    revoked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT customer_discounts_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT customer_discounts_discount_fkey FOREIGN KEY (merchant_id, discount_id) REFERENCES billing.discounts (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT customer_discounts_code_fkey FOREIGN KEY (merchant_id, discount_id, discount_code_id) REFERENCES billing.discount_codes (merchant_id, discount_id, id) ON DELETE RESTRICT,
    CONSTRAINT customer_discounts_checkout_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id) ON DELETE SET NULL (checkout_session_id),
    CONSTRAINT customer_discounts_invoice_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT customer_discounts_source_claimed_via_check CHECK (
        (source = 'staff' AND claimed_via IS NULL)
        OR (source = 'claim_link' AND claimed_via IS NOT NULL)
    ),
    CONSTRAINT customer_discounts_lifecycle_check CHECK (
        (status = 'active' AND redeemed_at IS NULL AND revoked_at IS NULL AND invoice_id IS NULL)
        OR (status = 'redeemed' AND redeemed_at IS NOT NULL AND revoked_at IS NULL AND invoice_id IS NOT NULL)
        OR (status = 'expired' AND redeemed_at IS NULL AND revoked_at IS NULL AND checkout_session_id IS NULL AND invoice_id IS NULL)
        OR (status = 'revoked' AND revoked_at IS NOT NULL AND redeemed_at IS NULL AND checkout_session_id IS NULL AND invoice_id IS NULL)
    )
);
COMMENT ON TABLE billing.customer_discounts IS 'Discounts attached directly to a customer (by staff or via a claim-on-click campaign link) for automatic application on their next eligible checkout. Retention: expired and revoked attachments are deleted 90 days after updated_at; active and redeemed attachments are kept.';

CREATE UNIQUE INDEX customer_discounts_active_unique_idx ON billing.customer_discounts (merchant_id, customer_id, discount_id)
    WHERE status = 'active';
CREATE UNIQUE INDEX customer_discounts_checkout_session_key ON billing.customer_discounts (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;
CREATE INDEX customer_discounts_customer_active_idx ON billing.customer_discounts (merchant_id, customer_id, created_at ASC, id ASC)
    WHERE status = 'active';
CREATE INDEX customer_discounts_customer_created_idx ON billing.customer_discounts (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX customer_discounts_active_expires_at_idx
    ON billing.customer_discounts (merchant_id, expires_at)
    WHERE status = 'active' AND checkout_session_id IS NULL AND expires_at IS NOT NULL;
CREATE INDEX customer_discounts_terminal_updated_at_idx
    ON billing.customer_discounts (merchant_id, updated_at)
    WHERE status IN ('expired', 'revoked');

CREATE TABLE billing.merchant_document_sequences (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    doc_kind text NOT NULL CONSTRAINT merchant_document_sequences_doc_kind_check CHECK (doc_kind IN ('invoice', 'credit_note')),
    next_number bigint NOT NULL DEFAULT 1 CHECK (next_number >= 1),
    PRIMARY KEY (merchant_id, doc_kind)
);
COMMENT ON TABLE billing.merchant_document_sequences IS 'Per-merchant gapless document sequences (starting at 1), incremented inside the issuing transaction under row lock so rolled-back transactions leave zero gaps.';
COMMENT ON COLUMN billing.merchant_document_sequences.doc_kind IS 'Document kind numbered by this sequence: invoice, credit_note.';
COMMENT ON COLUMN billing.merchant_document_sequences.next_number IS 'Next sequence number to allocate (starts at 1).';

CREATE TABLE billing.credit_notes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    invoice_id uuid NOT NULL,
    invoice_number bigint NOT NULL CHECK (invoice_number >= 1),
    customer_id uuid NOT NULL,
    sequence_number bigint NOT NULL CHECK (sequence_number >= 1),
    number text NOT NULL CHECK (number ~ '^CN-[0-9]{6,}$'),
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    subtotal bigint NOT NULL CHECK (subtotal > 0),
    tax_amount bigint NOT NULL DEFAULT 0 CHECK (tax_amount >= 0),
    total bigint NOT NULL,
    refund_amount bigint NOT NULL DEFAULT 0 CHECK (refund_amount >= 0),
    credit_amount bigint NOT NULL DEFAULT 0 CHECK (credit_amount >= 0),
    applied_to_invoice_amount bigint NOT NULL DEFAULT 0 CHECK (applied_to_invoice_amount >= 0),
    out_of_band_amount bigint NOT NULL DEFAULT 0 CHECK (out_of_band_amount >= 0),
    refund_payment_id uuid,
    refund_action_id uuid,
    credit_grant_id uuid,
    reason text NOT NULL CHECK (reason IN ('duplicate', 'fraudulent', 'order_change', 'product_unsatisfactory', 'billing_error', 'goodwill', 'other')),
    memo text CHECK (memo IS NULL OR (btrim(memo) <> '' AND octet_length(memo) <= 2000)),
    idempotency_key text NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
    issued_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    tax_inclusive_amount bigint NOT NULL DEFAULT 0 CHECK (tax_inclusive_amount >= 0),
    external_tax_reversal_id text CHECK (external_tax_reversal_id <> ''),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT credit_notes_sequence_key UNIQUE (merchant_id, sequence_number),
    CONSTRAINT credit_notes_number_key UNIQUE (merchant_id, number),
    CONSTRAINT credit_notes_idempotency_key UNIQUE (merchant_id, idempotency_key),
    CONSTRAINT credit_notes_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT credit_notes_invoice_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT credit_notes_refund_payment_fkey FOREIGN KEY (merchant_id, refund_payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT credit_notes_refund_action_fkey FOREIGN KEY (merchant_id, refund_action_id) REFERENCES billing.actions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT credit_notes_credit_grant_fkey FOREIGN KEY (merchant_id, customer_id, currency, credit_grant_id) REFERENCES billing.credit_grants (merchant_id, customer_id, currency, id) ON DELETE RESTRICT,
    CONSTRAINT credit_notes_total_check CHECK (total > 0 AND total = subtotal + tax_amount),
    CONSTRAINT credit_notes_allocation_check CHECK (refund_amount + credit_amount + applied_to_invoice_amount + out_of_band_amount = total),
    CONSTRAINT credit_notes_credit_grant_check CHECK ((credit_amount > 0) = (credit_grant_id IS NOT NULL)),
    CONSTRAINT credit_notes_refund_link_check CHECK (
        (refund_amount = 0 AND refund_payment_id IS NULL AND refund_action_id IS NULL)
        OR (refund_amount > 0 AND (refund_payment_id IS NOT NULL OR refund_action_id IS NOT NULL))
    )
);
COMMENT ON TABLE billing.credit_notes IS 'Immutable GAAP / EU-VAT credit notes adjusting finalized invoices with gapless per-merchant CN-000001 numbering and cash refund, wallet credit balance, open-invoice reduction, or out-of-band allocations. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.credit_notes.invoice_number IS 'Snapshot of the credited invoice''s immutable sequential number at issuance.';
COMMENT ON COLUMN billing.credit_notes.sequence_number IS 'Per-merchant gapless sequence number allocated inside the issuing transaction.';
COMMENT ON COLUMN billing.credit_notes.number IS 'Human-readable credit note document number formatted as CN-000001.';
COMMENT ON COLUMN billing.credit_notes.refund_amount IS 'Portion of total returned to the customer via a durable payment refund.';
COMMENT ON COLUMN billing.credit_notes.credit_amount IS 'Portion of total credited to the customer''s credit balance via credit_grant_id.';
COMMENT ON COLUMN billing.credit_notes.applied_to_invoice_amount IS 'Portion of total applied directly to reduce the remaining amount due on an open invoice.';
COMMENT ON COLUMN billing.credit_notes.out_of_band_amount IS 'Portion of total settled outside OpenRails (bank wire, check, manual adjustment).';
COMMENT ON COLUMN billing.credit_notes.tax_inclusive_amount IS 'Inclusive tax portion reversed within subtotal (not added to total); tracks pro-rata VAT/GST reversals with zero penny drift.';
COMMENT ON COLUMN billing.credit_notes.external_tax_reversal_id IS 'External tax reversal id recorded write-once by the durable tax reversal worker.';

CREATE INDEX credit_notes_invoice_idx ON billing.credit_notes (merchant_id, invoice_id, created_at DESC, id DESC);
CREATE INDEX credit_notes_customer_idx ON billing.credit_notes (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX credit_notes_created_idx ON billing.credit_notes (merchant_id, created_at DESC, id DESC);
CREATE INDEX credit_notes_refund_payment_idx ON billing.credit_notes (merchant_id, refund_payment_id) WHERE refund_payment_id IS NOT NULL;
CREATE INDEX credit_notes_refund_action_idx ON billing.credit_notes (merchant_id, refund_action_id) WHERE refund_action_id IS NOT NULL;
CREATE INDEX credit_notes_credit_grant_idx ON billing.credit_notes (merchant_id, credit_grant_id) WHERE credit_grant_id IS NOT NULL;

CREATE FUNCTION billing.guard_credit_note_immutability() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'immutable billing facts in % cannot be modified', TG_TABLE_NAME USING ERRCODE = '23514';
    END IF;
    IF OLD.external_tax_reversal_id IS NULL
       AND NEW.external_tax_reversal_id IS NOT NULL
       AND (to_jsonb(NEW) - 'external_tax_reversal_id') IS NOT DISTINCT FROM (to_jsonb(OLD) - 'external_tax_reversal_id') THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'immutable billing facts in % cannot be modified', TG_TABLE_NAME USING ERRCODE = '23514';
END;
$$;
COMMENT ON FUNCTION billing.guard_credit_note_immutability() IS 'Keeps all credit note financial facts strictly immutable while permitting write-once recording of external_tax_reversal_id.';
REVOKE ALL ON FUNCTION billing.guard_credit_note_immutability() FROM PUBLIC;

CREATE TRIGGER immutable_credit_notes BEFORE DELETE OR UPDATE ON billing.credit_notes
    FOR EACH ROW EXECUTE FUNCTION billing.guard_credit_note_immutability();
CREATE TRIGGER immutable_credit_notes_truncate BEFORE TRUNCATE ON billing.credit_notes
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.credit_note_lines (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    credit_note_id uuid NOT NULL,
    "position" integer NOT NULL CHECK ("position" >= 0),
    type text NOT NULL,
    invoice_line_id uuid,
    description text NOT NULL CHECK (btrim(description) <> '' AND octet_length(description) <= 500),
    quantity integer CHECK (quantity IS NULL OR quantity > 0),
    unit_amount bigint NOT NULL CHECK (unit_amount > 0),
    amount bigint NOT NULL,
    tax_amount bigint NOT NULL DEFAULT 0 CHECK (tax_amount >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    tax_inclusive_amount bigint NOT NULL DEFAULT 0 CHECK (tax_inclusive_amount >= 0),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT credit_note_lines_credit_note_position_key UNIQUE (merchant_id, credit_note_id, "position"),
    CONSTRAINT credit_note_lines_credit_note_fkey FOREIGN KEY (merchant_id, credit_note_id) REFERENCES billing.credit_notes (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT credit_note_lines_invoice_line_fkey FOREIGN KEY (merchant_id, invoice_line_id) REFERENCES billing.invoice_lines (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT credit_note_lines_type_check CHECK (
        (type = 'invoice_line_item' AND invoice_line_id IS NOT NULL)
        OR (type = 'custom_line_item' AND invoice_line_id IS NULL)
    ),
    CONSTRAINT credit_note_lines_amount_check CHECK (
        amount > 0
        AND (
            (quantity IS NULL AND amount = unit_amount)
            OR (quantity IS NOT NULL AND amount = unit_amount * quantity)
        )
    )
);
COMMENT ON TABLE billing.credit_note_lines IS 'Immutable line items of a credit note, referencing either a specific invoice_lines row or a custom line item. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.credit_note_lines.tax_inclusive_amount IS 'Inclusive tax portion reversed within this credit note line amount (not added to total).';

CREATE INDEX credit_note_lines_invoice_line_idx ON billing.credit_note_lines (merchant_id, invoice_line_id) WHERE invoice_line_id IS NOT NULL;

CREATE TRIGGER immutable_credit_note_lines BEFORE DELETE OR UPDATE ON billing.credit_note_lines
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_credit_note_lines_truncate BEFORE TRUNCATE ON billing.credit_note_lines
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.webhook_events (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id uuid,
    card_vault_id uuid,
    op text NOT NULL,
    event_id text NOT NULL CHECK (octet_length(event_id) BETWEEN 1 AND 255),
    completed_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT webhook_events_psp_id_card_vault_id_op_event_id_key UNIQUE NULLS NOT DISTINCT (merchant_id, psp_id, card_vault_id, op, event_id),
    CONSTRAINT webhook_events_card_vault_id_fkey FOREIGN KEY (merchant_id, card_vault_id) REFERENCES billing.card_vaults (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT webhook_events_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT webhook_events_source_check CHECK ((psp_id IS NULL) <> (card_vault_id IS NULL))
);
COMMENT ON TABLE billing.webhook_events IS 'Webhooks applied from PSPs and card vaults, one row per event, so a redelivered event is recognised and not applied twice. Retention: completed events are deleted 90 days after completed_at.';
COMMENT ON COLUMN billing.webhook_events.op IS 'webhook.<source>.<event_type>.';

CREATE INDEX webhook_events_completed_at_idx ON billing.webhook_events (merchant_id, completed_at);

CREATE TRIGGER immutable_webhook_event_content BEFORE UPDATE ON billing.webhook_events
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.signal_counts (
    merchant_id uuid REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    signal text NOT NULL CHECK (signal ~ '^[a-z]+(\.[a-z_]+)+$'),
    subject text NOT NULL CHECK (subject <> ''),
    hour_at timestamptz NOT NULL,
    count bigint NOT NULL CHECK (count > 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT signal_counts_hour_key UNIQUE NULLS NOT DISTINCT (merchant_id, signal, subject, hour_at)
) WITH (fillfactor = 80);
COMMENT ON TABLE billing.signal_counts IS 'Hourly counts of counted signals, occurrences nothing else stores (webhooks refused or accepted, changes only a pull found): each process sums them in memory and adds its sums every few seconds. A merchant''s, or the deployment''s when merchant_id is NULL. Retention: rows are deleted 90 days after hour_at.';

CREATE INDEX signal_counts_hour_at_idx ON billing.signal_counts (merchant_id, hour_at);
CREATE INDEX signal_counts_signal_hour_merchant_idx ON billing.signal_counts (signal, hour_at, merchant_id);

-- ---------------------------------------------------------------------------
-- Payment attempts and mandates
-- ---------------------------------------------------------------------------

-- mandates_storing_attempt_id_fkey references payment_attempts and is added after it.
CREATE TABLE billing.mandates (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    payment_method_id uuid,
    psp_id uuid NOT NULL,
    rail text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('recurring', 'unscheduled', 'card_on_file')),
    subscription_id uuid,
    status text NOT NULL CHECK (status IN ('active', 'requires_reconsent', 'revoked', 'ended')),
    end_reason text,
    ended_at timestamptz,
    card_brand text CHECK (card_brand <> ''),
    initial_transaction_id text CHECK (initial_transaction_id <> ''),
    network_transaction_id text CHECK (network_transaction_id <> ''),
    transaction_link_id text CHECK (length(transaction_link_id) = 22),
    storing_attempt_id uuid,
    accepted_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT mandates_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT mandates_payment_method_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id) ON DELETE SET NULL (payment_method_id),
    CONSTRAINT mandates_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT mandates_subscription_id_fkey FOREIGN KEY (merchant_id, customer_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, customer_id, id),
    CONSTRAINT mandates_live_method_check CHECK (status IN ('revoked', 'ended') OR payment_method_id IS NOT NULL),
    CONSTRAINT mandates_scope_check CHECK ((kind = 'recurring') = (subscription_id IS NOT NULL)),
    CONSTRAINT mandates_end_check CHECK ((status IN ('revoked', 'ended')) = (end_reason IS NOT NULL) AND (end_reason IS NULL) = (ended_at IS NULL)),
    CONSTRAINT mandates_end_reason_check CHECK (
        end_reason IN ('replaced', 'brand_changed', 'closed', 'customer_revoked', 'subscription_ended', 'payment_method_removed', 'disputed')
        AND (status = 'revoked') = (end_reason = 'customer_revoked')
    )
);
COMMENT ON TABLE billing.mandates IS 'A customer''s consent to later charges on a saved card while absent (renewals, usage collection, one-click reuse), with the network references proving it. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.mandates.payment_method_id IS 'NULL only after an ended or revoked mandate''s card was deleted.';
COMMENT ON COLUMN billing.mandates.psp_id IS 'The gateway account its references belong to; a charge through another account never cites them.';
COMMENT ON COLUMN billing.mandates.kind IS 'recurring covers one subscription, unscheduled the customer''s collection on its default card, card_on_file one-click reuse.';
COMMENT ON COLUMN billing.mandates.status IS 'requires_reconsent: merchant-initiated charges wait for fresh consent.';
COMMENT ON COLUMN billing.mandates.card_brand IS 'The card brand the agreement was established on.';
COMMENT ON COLUMN billing.mandates.initial_transaction_id IS 'The provider''s id of the storing transaction (NMI transactionid, Stripe pi_ or seti_); written once.';
COMMENT ON COLUMN billing.mandates.network_transaction_id IS 'The scheme transaction id (Visa TID, Mastercard Trace ID) of the storing transaction; written once.';
COMMENT ON COLUMN billing.mandates.transaction_link_id IS 'The Mastercard Transaction Link ID of the storing transaction; written once.';
COMMENT ON COLUMN billing.mandates.storing_attempt_id IS 'The payment attempt of the storing transaction, while it is retained.';
COMMENT ON COLUMN billing.mandates.accepted_at IS 'When the customer consented; NULL when unrecorded (an imported agreement).';

CREATE UNIQUE INDEX mandates_card_on_file_live_key ON billing.mandates (merchant_id, payment_method_id, psp_id)
    WHERE kind = 'card_on_file' AND status IN ('active', 'requires_reconsent');
CREATE INDEX mandates_customer_id_created_at_id_idx ON billing.mandates (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX mandates_payment_method_id_idx ON billing.mandates (merchant_id, payment_method_id, psp_id)
    WHERE payment_method_id IS NOT NULL;
CREATE UNIQUE INDEX mandates_recurring_live_key ON billing.mandates (merchant_id, subscription_id)
    WHERE kind = 'recurring' AND status IN ('active', 'requires_reconsent');
CREATE UNIQUE INDEX mandates_unscheduled_live_key ON billing.mandates (merchant_id, customer_id)
    WHERE kind = 'unscheduled' AND status IN ('active', 'requires_reconsent');
CREATE INDEX mandates_storing_attempt_id_idx
    ON billing.mandates (merchant_id, storing_attempt_id)
    WHERE storing_attempt_id IS NOT NULL;

CREATE FUNCTION billing.guard_mandate_update() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF (to_jsonb(NEW) - ARRAY['payment_method_id', 'status', 'end_reason', 'ended_at', 'initial_transaction_id', 'network_transaction_id', 'transaction_link_id', 'storing_attempt_id', 'updated_at'])
       IS DISTINCT FROM (to_jsonb(OLD) - ARRAY['payment_method_id', 'status', 'end_reason', 'ended_at', 'initial_transaction_id', 'network_transaction_id', 'transaction_link_id', 'storing_attempt_id', 'updated_at'])
       OR (OLD.payment_method_id IS NOT NULL AND NEW.payment_method_id IS NOT NULL AND NEW.payment_method_id <> OLD.payment_method_id)
       OR (OLD.initial_transaction_id IS NOT NULL AND NEW.initial_transaction_id IS DISTINCT FROM OLD.initial_transaction_id)
       OR (OLD.network_transaction_id IS NOT NULL AND NEW.network_transaction_id IS DISTINCT FROM OLD.network_transaction_id)
       OR (OLD.transaction_link_id IS NOT NULL AND NEW.transaction_link_id IS DISTINCT FROM OLD.transaction_link_id)
       OR (OLD.status IN ('revoked', 'ended') AND (NEW.status, NEW.end_reason, NEW.ended_at) IS DISTINCT FROM (OLD.status, OLD.end_reason, OLD.ended_at)) THEN
        RAISE EXCEPTION 'mandate % changes what it recorded', OLD.id USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_mandate_update BEFORE UPDATE ON billing.mandates
    FOR EACH ROW EXECUTE FUNCTION billing.guard_mandate_update();

CREATE TABLE billing.payment_attempts (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    rail text NOT NULL,
    kind text NOT NULL,
    owner text NOT NULL CHECK (owner IN ('engine', 'nmi_schedule', 'provider', 'none')),
    card_entry text NOT NULL CHECK (card_entry IN ('new', 'saved')),
    source text NOT NULL CHECK (source IN ('openrails', 'provider_schedule', 'external')),
    observed_via text NOT NULL CHECK (observed_via IN ('response', 'webhook', 'pull')),
    reason text,
    action text,
    response_code text,
    response_text text,
    transaction_id text,
    avs_result text,
    cvv_result text,
    card_brand text,
    card_last4 text,
    token_type text,
    amount bigint NOT NULL CHECK (amount >= 0),
    currency text,
    attempted_at timestamptz NOT NULL,
    purchase_id uuid,
    purchase_target text,
    subscription_id uuid,
    payment_method_id uuid,
    payment_id uuid,
    action_id uuid,
    step text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    renewal_due_at timestamptz,
    provider_listed_at timestamptz,
    card_bin text CHECK (card_bin ~ '^[0-9]{6,8}$'),
    issuer_code text,
    issuer_text text,
    mandate_id uuid,
    sent_initial_transaction_id text CHECK (sent_initial_transaction_id <> ''),
    invoice_id uuid,
    checkout_session_id uuid,
    outcome text NOT NULL,
    decline_cause text,
    advice_code text,
    network_advice_code text,
    client_network text CHECK (client_network ~ '^[A-Za-z0-9_-]{22}$'),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT payment_attempts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT payment_attempts_mandate_id_fkey FOREIGN KEY (merchant_id, mandate_id) REFERENCES billing.mandates (merchant_id, id) ON DELETE SET NULL (mandate_id),
    CONSTRAINT payment_attempts_invoice_id_fkey FOREIGN KEY (merchant_id, invoice_id) REFERENCES billing.invoices (merchant_id, id) ON DELETE SET NULL (invoice_id),
    CONSTRAINT payment_attempts_checkout_session_id_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id),
    CONSTRAINT payment_attempts_payable_check CHECK (num_nonnulls(invoice_id, checkout_session_id) <= 1),
    CONSTRAINT payment_attempts_payment_id_fkey FOREIGN KEY (merchant_id, payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE SET NULL (payment_id),
    CONSTRAINT payment_attempts_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id) ON DELETE SET NULL (payment_method_id),
    CONSTRAINT payment_attempts_action_id_fkey FOREIGN KEY (merchant_id, action_id) REFERENCES billing.actions (merchant_id, id) ON DELETE SET NULL (action_id),
    CONSTRAINT payment_attempts_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT payment_attempts_renewal_check CHECK (
        (kind IN ('rebill', 'dunning_retry', 'customer_retry')) = (renewal_due_at IS NOT NULL)
        AND (renewal_due_at IS NULL OR subscription_id IS NOT NULL)
        AND (provider_listed_at IS NULL OR renewal_due_at IS NOT NULL)
    ),
    CHECK (kind IN ('verify', 'initial', 'upgrade', 'rebill', 'dunning_retry', 'customer_retry', 'collection')),
    CONSTRAINT payment_attempts_outcome_check CHECK (outcome IN ('approved', 'declined', 'refused', 'error')),
    CONSTRAINT payment_attempts_decline_cause_check CHECK (decline_cause IN ('customer', 'issuer', 'fraud', 'merchant', 'processing', 'unknown')),
    CONSTRAINT payment_attempts_refusal_check CHECK (
        (outcome = 'approved') = (decline_cause IS NULL) AND (decline_cause IS NULL) = (reason IS NULL) AND (reason IS NULL) = (action IS NULL)
        AND (decline_cause = 'merchant') = (outcome = 'refused') AND (decline_cause = 'processing') = (outcome = 'error')
    ),
    CONSTRAINT payment_attempts_advice_check CHECK (
        advice_code <> '' AND length(advice_code) <= 32 AND network_advice_code <> '' AND length(network_advice_code) <= 8
    ),
    CHECK (action IS NULL OR action IN ('retry', 'fix_payment_method', 'non_recoverable')),
    CONSTRAINT payment_attempts_text_check CHECK (length(response_text) <= 128),
    CONSTRAINT payment_attempts_last4_check CHECK (card_last4 ~ '^[0-9]{4}$'),
    CHECK (token_type IN ('network_token', 'pan_via_proxy', 'psp_token')),
    CONSTRAINT payment_attempts_currency_check CHECK (currency ~ '^[A-Z0-9]{3,12}$' OR (currency IS NULL AND amount = 0)),
    CONSTRAINT payment_attempts_purchase_check CHECK ((purchase_id IS NULL) = (purchase_target IS NULL)),
    CONSTRAINT payment_attempts_issuer_check CHECK (length(issuer_code) <= 32 AND length(issuer_text) <= 128)
);
COMMENT ON TABLE billing.payment_attempts IS 'Every authorization a PSP answered (card checks, first charges, renewals, retries), approved or declined, with its response codes; never the card number or CVV. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.payment_attempts.subscription_id IS 'The subscription the attempt renews or would create. No foreign key: a declined first charge names a subscription that is never written.';
COMMENT ON COLUMN billing.payment_attempts.renewal_due_at IS 'A rebill or retry''s renewal: the paid period of subscription_id that came due then. A renewal is its subscription''s attempts for one due.';
COMMENT ON COLUMN billing.payment_attempts.provider_listed_at IS 'When a read of the PSP first listed the rebill under its subscription: a CCBill rebill reported by an unsigned callback is confirmed then.';
COMMENT ON COLUMN billing.payment_attempts.issuer_code IS 'The issuer''s raw answer (NMI processor_response_code); response_code is the gateway''s.';
COMMENT ON COLUMN billing.payment_attempts.mandate_id IS 'The mandate whose references the attempt sent: a merchant-initiated charge, or a customer-present one on a stored credential.';
COMMENT ON COLUMN billing.payment_attempts.sent_initial_transaction_id IS 'The initial transaction id the attempt sent the provider, verbatim.';
COMMENT ON COLUMN billing.payment_attempts.outcome IS 'approved; declined (the issuer said no); refused (the merchant or its gateway refused it before the issuer); error (it did not complete).';
COMMENT ON COLUMN billing.payment_attempts.decline_cause IS 'Who or what refused it: customer, issuer (discretion), fraud, merchant (or its gateway), processing or unknown. Follows the reason; null on approvals.';
COMMENT ON COLUMN billing.payment_attempts.advice_code IS 'The PSP''s advice on the refusal, verbatim (Stripe advice_code).';
COMMENT ON COLUMN billing.payment_attempts.network_advice_code IS 'The card network''s advice, verbatim (Mastercard''s Merchant Advice Code).';
COMMENT ON COLUMN billing.payment_attempts.client_network IS 'A keyed hash (HMAC-SHA256, its first 16 bytes in unpadded base64url) of the client network the customer attempted from: an IPv6 /64, an IPv4 /24. Its key is the merchant''s for the attempt''s UTC day, kept in the abuse state (never here) and gone within two days: equal hashes on one day are one network; no address can be read back. NULL when no customer was present or the address was unknown.';

CREATE INDEX payment_attempts_attempted_at_time_idx ON billing.payment_attempts (merchant_id, attempted_at);
CREATE INDEX payment_attempts_customer_id_purchase_target_attempted_at_idx ON billing.payment_attempts (merchant_id, customer_id, purchase_target, attempted_at)
    WHERE purchase_target IS NOT NULL;
CREATE INDEX payment_attempts_renewal_due_at_idx ON billing.payment_attempts (merchant_id, subscription_id, renewal_due_at, attempted_at)
    WHERE renewal_due_at IS NOT NULL;
CREATE INDEX payment_attempts_merchant_renewal_due_at_idx ON billing.payment_attempts (merchant_id, renewal_due_at, subscription_id)
    WHERE renewal_due_at IS NOT NULL;
COMMENT ON INDEX billing.payment_attempts_merchant_renewal_due_at_idx IS 'A merchant''s renewal attempts by due instant, covering subscription_id for rebill cycle windows.';
-- The CCBill callback rebills no read has listed yet.
CREATE INDEX payment_attempts_unlisted_callback_idx ON billing.payment_attempts (merchant_id, psp_id, ltrim(transaction_id, '0'))
    WHERE rail = 'ccbill' AND observed_via = 'webhook' AND renewal_due_at IS NOT NULL AND provider_listed_at IS NULL;
CREATE INDEX payment_attempts_invoice_id_attempted_at_idx ON billing.payment_attempts (merchant_id, invoice_id, attempted_at)
    WHERE invoice_id IS NOT NULL;
CREATE INDEX payment_attempts_payment_id_idx ON billing.payment_attempts (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX payment_attempts_payment_method_id_attempted_at_idx ON billing.payment_attempts (merchant_id, payment_method_id, attempted_at)
    WHERE payment_method_id IS NOT NULL;
CREATE UNIQUE INDEX payment_attempts_action_id_step_key ON billing.payment_attempts (merchant_id, action_id, step)
    WHERE action_id IS NOT NULL;
CREATE UNIQUE INDEX payment_attempts_psp_id_transaction_id_key ON billing.payment_attempts (merchant_id, psp_id, transaction_id)
    WHERE transaction_id IS NOT NULL;
CREATE INDEX payment_attempts_purchase_id_attempted_at_idx ON billing.payment_attempts (merchant_id, purchase_id, attempted_at)
    WHERE purchase_id IS NOT NULL;
CREATE INDEX payment_attempts_subscription_id_attempted_at_idx ON billing.payment_attempts (merchant_id, subscription_id, attempted_at)
    WHERE subscription_id IS NOT NULL;
CREATE INDEX payment_attempts_checkout_session_id_idx
    ON billing.payment_attempts (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;

ALTER TABLE billing.mandates ADD CONSTRAINT mandates_storing_attempt_id_fkey
    FOREIGN KEY (merchant_id, storing_attempt_id) REFERENCES billing.payment_attempts (merchant_id, id) ON DELETE SET NULL (storing_attempt_id);

-- ---------------------------------------------------------------------------
-- Disputes
-- ---------------------------------------------------------------------------

CREATE TABLE billing.disputes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    psp_id uuid NOT NULL,
    rail text NOT NULL,
    provider_ref text NOT NULL CHECK (provider_ref <> ''),
    customer_id uuid,
    payment_id uuid,
    kind text NOT NULL CHECK (kind IN ('inquiry', 'chargeback', 'prevented', 'fraud_warning', 'unknown')),
    network text NOT NULL CHECK (network IN ('visa', 'mastercard', 'amex', 'discover', 'jcb', 'diners', 'unionpay', 'other', 'unknown')),
    reason text NOT NULL CHECK (reason IN ('fraud', 'unrecognized', 'not_received', 'canceled_recurring', 'not_as_described', 'credit_not_processed', 'duplicate', 'processing_error', 'authorization', 'other', 'unknown')),
    reason_code text CHECK (reason_code <> ''),
    provider_reason text CHECK (provider_reason <> ''),
    amount bigint CHECK (amount > 0),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    status text NOT NULL CHECK (status IN ('open', 'won', 'lost', 'closed', 'unreported')),
    disputed_at timestamptz NOT NULL,
    chargeback_at timestamptz,
    closed_at timestamptz,
    reversal_payment_id uuid,
    recovery_payment_id uuid,
    absorbed_refund_ref text CHECK (absorbed_refund_ref <> ''),
    observed_via text NOT NULL CHECK (observed_via IN ('notice', 'pull')),
    actionable boolean,
    response text CHECK (response IN ('pending', 'recorded', 'refunded', 'nothing_to_refund', 'disputed')),
    ended_at timestamptz,
    responded_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    sync_status text NOT NULL DEFAULT 'verified' CHECK (sync_status IN ('verified', 'unverified', 'unconfirmed')),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT disputes_psp_id_provider_ref_key UNIQUE (merchant_id, psp_id, provider_ref),
    CONSTRAINT disputes_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT disputes_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT disputes_customer_id_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT disputes_customer_id_reversal_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, reversal_payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT disputes_customer_id_recovery_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, recovery_payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT disputes_payment_check CHECK (payment_id IS NULL OR customer_id IS NOT NULL),
    CONSTRAINT disputes_money_check CHECK (payment_id IS NOT NULL OR (reversal_payment_id IS NULL AND recovery_payment_id IS NULL)),
    CONSTRAINT disputes_amount_currency_check CHECK ((amount IS NULL) = (currency IS NULL)),
    CONSTRAINT disputes_chargeback_check CHECK ((kind = 'chargeback') = (chargeback_at IS NOT NULL)),
    CONSTRAINT disputes_outcome_check CHECK (CASE kind WHEN 'chargeback' THEN true WHEN 'fraud_warning' THEN status = 'unreported' ELSE status IN ('open', 'closed') END),
    CONSTRAINT disputes_closed_check CHECK ((closed_at IS NOT NULL) = (status IN ('won', 'lost', 'closed'))),
    CONSTRAINT disputes_fraud_warning_check CHECK (CASE WHEN kind = 'fraud_warning'
        THEN payment_id IS NOT NULL AND amount IS NOT NULL AND actionable IS NOT NULL AND response IS NOT NULL
            AND recovery_payment_id IS NULL AND (response = 'refunded') = (reversal_payment_id IS NOT NULL)
        ELSE actionable IS NULL AND response IS NULL AND ended_at IS NULL END)
);
COMMENT ON TABLE billing.disputes IS 'What a processor reports about a charge, one row per provider case: an inquiry, a chargeback, a dispute resolved before it was filed, or an issuer''s fraud warning; with its status, the payments that moved its money and the response OpenRails took. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.disputes.provider_ref IS 'The rail''s case id: a Stripe dispute or early fraud warning, an NMI chargeback (else entry: and a digest of the batch entry''s own fields, never its charge) or a CCBill transaction (else the subscription).';
COMMENT ON COLUMN billing.disputes.payment_id IS 'The disputed charge; NULL when the rail''s report matched no single charge (customer_id is then the customer the report named, or NULL when it named none).';
COMMENT ON COLUMN billing.disputes.kind IS 'prevented: resolved before filing (an RDR refund or a Compelling Evidence 3.0 block); fraud_warning: an issuer''s fraud report (Visa TC40, Mastercard SAFE) the rail passed on; unknown: nothing is booked. Network ratios count chargebacks, and Visa''s fraud warnings too.';
COMMENT ON COLUMN billing.disputes.reason IS 'The reason family of reason_code or provider_reason; fraud for a fraud warning.';
COMMENT ON COLUMN billing.disputes.reason_code IS 'The network''s reason code (Visa 10.4, Mastercard 4853), verbatim.';
COMMENT ON COLUMN billing.disputes.provider_reason IS 'The provider''s reason, verbatim; a fraud warning''s fraud type.';
COMMENT ON COLUMN billing.disputes.amount IS 'NULL, with currency, when the report named no currency it could be matched in.';
COMMENT ON COLUMN billing.disputes.status IS 'closed: an inquiry or prevention that never became a chargeback; unreported: the rail reports no outcome (an NMI or CCBill chargeback, a fraud warning).';
COMMENT ON COLUMN billing.disputes.chargeback_at IS 'When the case became a chargeback; it dates the chargeback in network ratios.';
COMMENT ON COLUMN billing.disputes.reversal_payment_id IS 'The negative payments row that took the charge''s money back: a chargeback, an RDR refund or a fraud warning''s refund.';
COMMENT ON COLUMN billing.disputes.recovery_payment_id IS 'The positive payments row that returned a won dispute''s money.';
COMMENT ON COLUMN billing.disputes.absorbed_refund_ref IS 'The provider refund an RDR resolution absorbed, so it is booked once.';
COMMENT ON COLUMN billing.disputes.observed_via IS 'A case a pull found is acted on only once the merchant is armed.';
COMMENT ON COLUMN billing.disputes.actionable IS 'A fraud warning: whether the charge could still be refunded to head off a dispute, while every report of it says so.';
COMMENT ON COLUMN billing.disputes.response IS 'A fraud warning''s response: pending (awaiting the merchant''s refund policy), recorded (the report only), refunded, nothing_to_refund, or disputed (a dispute or chargeback decides the charge).';
COMMENT ON COLUMN billing.disputes.ended_at IS 'A fraud warning: when the charge was refunded, what it paid for ended and its card blocked.';
COMMENT ON COLUMN billing.disputes.responded_at IS 'When the automatic response (card blocked, its other provider-billed subscriptions canceled at period end) finished.';
COMMENT ON COLUMN billing.disputes.sync_status IS 'Orthogonal provider verification standing: verified (confirmed against the PSP or received live), unverified (imported or flagged dirty awaiting a PSP read), or unconfirmed (a PSP read failed or returned missing/ambiguous dispute state).';

CREATE INDEX disputes_disputed_at_id_idx ON billing.disputes (merchant_id, disputed_at DESC, id DESC);
CREATE INDEX disputes_customer_id_disputed_at_idx ON billing.disputes (merchant_id, customer_id, disputed_at DESC)
    WHERE customer_id IS NOT NULL;
CREATE INDEX disputes_payment_id_idx ON billing.disputes (merchant_id, payment_id) WHERE payment_id IS NOT NULL;
CREATE INDEX disputes_chargeback_at_idx ON billing.disputes (merchant_id, chargeback_at) WHERE chargeback_at IS NOT NULL;
CREATE INDEX disputes_closed_at_idx ON billing.disputes (merchant_id, closed_at) WHERE closed_at IS NOT NULL;
CREATE INDEX disputes_waiting_idx ON billing.disputes (merchant_id, id)
    WHERE responded_at IS NULL AND (kind = 'chargeback' OR response IN ('pending', 'refunded', 'nothing_to_refund'));
CREATE INDEX disputes_unverified_idx
    ON billing.disputes (merchant_id, psp_id, id)
    WHERE sync_status <> 'verified';
COMMENT ON INDEX billing.disputes_unverified_idx IS 'Dirty-record lookup for unverified or unconfirmed disputes awaiting PSP verification.';

-- ---------------------------------------------------------------------------
-- Imports and history
-- ---------------------------------------------------------------------------

-- A merchant's book (POST /v1/merchant/billing-import, one row, its latest
-- run) or one of its PSPs' roster reads, landed through the same book.
CREATE TABLE billing.imports (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    kind text NOT NULL CHECK (kind IN ('book', 'roster')),
    psp_id uuid,
    rail text,
    status text NOT NULL,
    as_of timestamptz,
    imported integer NOT NULL CHECK (imported >= 0),
    updated integer NOT NULL CHECK (updated >= 0),
    skipped integer NOT NULL CHECK (skipped >= 0),
    blocked integer NOT NULL CHECK (blocked >= 0),
    rules jsonb CHECK (jsonb_typeof(rules) = 'array'),
    history_since timestamptz,
    history_through timestamptz,
    applied_at timestamptz,
    error text,
    error_code text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT imports_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT imports_kind_fields_check CHECK (CASE kind
        WHEN 'book' THEN status = 'landed' AND as_of IS NOT NULL AND psp_id IS NULL AND rail IS NULL AND rules IS NULL
            AND history_since IS NULL AND history_through IS NULL AND applied_at IS NULL
        ELSE status IN ('pulling', 'pulled', 'applying', 'applied', 'failed') AND psp_id IS NOT NULL AND rail IS NOT NULL AND rules IS NOT NULL END),
    CONSTRAINT imports_error_check CHECK ((status = 'failed') = (error IS NOT NULL) AND (error IS NULL OR error <> '')),
    CONSTRAINT imports_error_code_check CHECK (
        error_code IS NULL
        OR (status = 'failed' AND error_code IN ('psp_credentials_rejected', 'psp_not_readable', 'pull_roster_implausible'))
    )
);
COMMENT ON TABLE billing.imports IS 'Runs that bring a merchant''s existing customers, cards and subscriptions into OpenRails: its one book import and each PSP roster pull, with counts and status.';
COMMENT ON COLUMN billing.imports.error_code IS 'Set when pulling again would fail the same way; pull_roster_implausible: the roster listed under a tenth of the PSP''s live subscriptions.';
CREATE UNIQUE INDEX imports_book_key ON billing.imports (merchant_id) WHERE kind = 'book';
CREATE INDEX imports_created_at_id_idx ON billing.imports (merchant_id, created_at DESC, id DESC);
CREATE UNIQUE INDEX imports_in_flight_key ON billing.imports (merchant_id, psp_id)
    WHERE status IN ('pulling', 'applying');
CREATE INDEX imports_psp_id_idx ON billing.imports (merchant_id, psp_id, created_at DESC, id DESC) WHERE psp_id IS NOT NULL;

-- What each source id brought and what it landed as, across runs.
CREATE TABLE billing.import_records (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    import_id uuid NOT NULL,
    kind text NOT NULL CHECK (kind IN ('customer', 'subscription', 'transaction', 'payment_method', 'grant', 'purchase')),
    source_id text NOT NULL CHECK (source_id <> '' AND octet_length(source_id) <= 300),
    psp_id uuid,
    provider_ref text CHECK (provider_ref <> '' AND octet_length(provider_ref) <= 256),
    customer_id uuid,
    object_id uuid,
    state text NOT NULL CHECK (state IN ('unmatched', 'linked', 'conflict', 'landed', 'awaiting_schedule', 'awaiting_read', 'read', 'unresolved', 'blocked', 'ended')),
    reason text CHECK (reason <> ''),
    customer_ref text CHECK (customer_ref <> ''),
    subscription_ref text CHECK (subscription_ref <> ''),
    occurred_at timestamptz,
    facts jsonb CHECK (jsonb_typeof(facts) = 'object'),
    data jsonb CHECK (jsonb_typeof(data) = 'object'),
    linked_via text CHECK (linked_via <> ''),
    manual_customer_id uuid,
    manual_price_id uuid,
    pending_end jsonb CHECK (jsonb_typeof(pending_end) = 'object'),
    applied_as_of timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    first_active_as_of timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT import_records_source_key UNIQUE (merchant_id, kind, source_id),
    CONSTRAINT import_records_import_id_fkey FOREIGN KEY (merchant_id, import_id) REFERENCES billing.imports (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT import_records_manual_price_id_fkey FOREIGN KEY (merchant_id, manual_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT import_records_manual_price_check CHECK (manual_price_id IS NULL OR kind = 'subscription'),
    CONSTRAINT import_records_reason_required_check CHECK (state NOT IN ('conflict', 'blocked', 'unresolved') OR reason IS NOT NULL),
    CONSTRAINT import_records_state_fields_check CHECK (CASE state
        WHEN 'unmatched' THEN customer_id IS NULL AND object_id IS NULL
        WHEN 'linked' THEN customer_id IS NOT NULL AND object_id IS NULL
        WHEN 'conflict' THEN true
        WHEN 'blocked' THEN object_id IS NULL
        ELSE customer_id IS NOT NULL AND object_id IS NOT NULL END),
    CONSTRAINT import_records_read_check CHECK (state NOT IN ('awaiting_schedule', 'awaiting_read', 'read', 'unresolved') OR kind = 'subscription'),
    CONSTRAINT import_records_ended_check CHECK (state <> 'ended' OR kind = 'grant'),
    CONSTRAINT import_records_pending_end_subscription_check CHECK (pending_end IS NULL OR (kind = 'subscription' AND object_id IS NOT NULL)),
    CONSTRAINT import_records_first_active_as_of_check CHECK (first_active_as_of IS NULL OR kind = 'subscription')
);
COMMENT ON TABLE billing.import_records IS 'One row per imported source record (customer, subscription, card, grant...): what it became in OpenRails and its state, kept across import runs. Retention: settled non-subscription records (customer, transaction, payment_method, grant, purchase in landed or ended state) have their raw facts and data payloads scrubbed 180 days after updated_at; provenance rows and subscription records are kept.';
COMMENT ON COLUMN billing.import_records.applied_as_of IS 'Evidence time of the latest applied declaration of a subscription.';
COMMENT ON COLUMN billing.import_records.first_active_as_of IS 'Earliest book evidence time (as_of) that declared a subscription active (without an end), kept via LEAST across re-declarations so unread provisional access stays anchored and order-independent.';
COMMENT ON COLUMN billing.import_records.object_id IS 'What the record landed as: a subscription, payment method, access window or customer.';
COMMENT ON COLUMN billing.import_records.facts IS 'A roster record''s identity facts (email, username, order id, vault ids), read by its rules.';
COMMENT ON COLUMN billing.import_records.manual_customer_id IS 'The customer the merchant linked a roster record to by hand; it wins over every rule.';
COMMENT ON COLUMN billing.import_records.pending_end IS 'A book''s end reason and decision date, held while a provider read keeps the subscription live. When its provider ends it, both apply where the end states no reason (provider, unknown) and the date alone where the end has none, never to a chargeback; any other cancel that says why drops it.';
COMMENT ON COLUMN billing.import_records.manual_price_id IS 'The provider price the merchant picked for a roster subscription whose provider names no plan (CCBill).';
CREATE INDEX import_records_import_kind_idx ON billing.import_records (merchant_id, import_id, kind, id);
-- A PSP's catch-up counts its imported subscriptions by read state.
CREATE INDEX import_records_psp_read_idx ON billing.import_records (merchant_id, psp_id, object_id)
    INCLUDE (state, updated_at)
    WHERE kind = 'subscription' AND state IN ('awaiting_schedule', 'awaiting_read', 'read', 'unresolved');
COMMENT ON INDEX billing.import_records_psp_read_idx IS 'Imported subscriptions awaiting or settled by a provider read, ordered by object_id and covering state and updated_at for sort-free ProviderReadProgress.';
CREATE INDEX import_records_import_customer_idx ON billing.import_records (merchant_id, import_id, customer_id, kind, id)
    WHERE customer_id IS NOT NULL
      AND (facts IS NOT NULL OR data IS NOT NULL)
      AND state NOT IN ('unmatched', 'conflict', 'blocked');
COMMENT ON INDEX billing.import_records_import_customer_idx IS 'Linked and landed roster import records by customer, for batched roster apply.';
CREATE INDEX import_records_customer_id_idx ON billing.import_records (merchant_id, customer_id)
    WHERE customer_id IS NOT NULL;
COMMENT ON INDEX billing.import_records_customer_id_idx IS 'Imported records linked to a customer, for customer contact erasure.';
CREATE INDEX import_records_manual_customer_id_idx ON billing.import_records (merchant_id, manual_customer_id)
    WHERE manual_customer_id IS NOT NULL;
COMMENT ON INDEX billing.import_records_manual_customer_id_idx IS 'Imported records manually linked to a customer, for customer contact erasure.';
CREATE INDEX import_records_unmatched_idx ON billing.import_records (merchant_id, id)
    WHERE customer_id IS NULL AND manual_customer_id IS NULL;
COMMENT ON INDEX billing.import_records_unmatched_idx IS 'Unmatched import records by merchant, for email-matched erasure discovery and scrubbing.';
CREATE INDEX import_records_manual_price_id_idx ON billing.import_records (merchant_id, manual_price_id)
    WHERE manual_price_id IS NOT NULL;
COMMENT ON INDEX billing.import_records_manual_price_id_idx IS 'Imported subscription records with a manually chosen price, for price-reference checks.';
CREATE INDEX import_records_import_state_idx ON billing.import_records (merchant_id, import_id, state, kind, id);
CREATE INDEX import_records_object_id_idx ON billing.import_records (merchant_id, object_id) WHERE object_id IS NOT NULL;
-- A plan's staged subscriptions: mapping it clears what waited on it, and
-- states its terms where its provider no longer has it.
CREATE INDEX import_records_plan_idx ON billing.import_records (merchant_id, psp_id, (data->>'plan'))
    WHERE kind = 'subscription' AND (data->>'plan') IS NOT NULL;
CREATE INDEX import_records_settled_payload_idx
    ON billing.import_records (merchant_id, updated_at)
    WHERE kind IN ('customer', 'transaction', 'payment_method', 'grant', 'purchase')
      AND state IN ('landed', 'ended')
      AND (facts IS NOT NULL OR data IS NOT NULL);

-- ---------------------------------------------------------------------------
-- Usage, balances and admission
-- ---------------------------------------------------------------------------

CREATE TABLE billing.usage_sessions (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    reference text NOT NULL CHECK (reference <> '' AND reference = btrim(reference) AND octet_length(reference) <= 255),
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    rate_per_hour bigint NOT NULL CHECK (rate_per_hour > 0 AND rate_per_hour <= 1000000000000),
    overdraft_amount bigint NOT NULL CHECK (overdraft_amount >= 0),
    resource text CHECK (resource <> '' AND octet_length(resource) <= 255),
    started_at timestamptz NOT NULL,
    stopped_at timestamptz,
    posted_through_at timestamptz NOT NULL,
    posted_amount bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT usage_sessions_reference_key UNIQUE (merchant_id, reference),
    CONSTRAINT usage_sessions_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT usage_sessions_posted_check CHECK (posted_through_at >= started_at AND posted_amount >= 0),
    -- A stop posts nothing: a stopped charge is posted through its stop later.
    CONSTRAINT usage_sessions_stopped_at_check CHECK (stopped_at IS NULL OR posted_through_at <= stopped_at)
);
COMMENT ON TABLE billing.usage_sessions IS 'Usage sessions billed by the hour while something runs (a host''s resource), at rate_per_hour from start until stopped; postings move what accrued to the balance. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.usage_sessions.reference IS 'The host''s name for the charge; a repeated start or stop matches on it.';
COMMENT ON COLUMN billing.usage_sessions.overdraft_amount IS 'How far below zero a prepaid customer''s capacity may reach; the smallest across its running charges applies.';
COMMENT ON COLUMN billing.usage_sessions.posted_amount IS 'What has been posted to the balance through posted_through_at.';

CREATE INDEX usage_sessions_active_idx ON billing.usage_sessions (merchant_id, id DESC)
    WHERE stopped_at IS NULL;
CREATE INDEX usage_sessions_customer_id_currency_idx ON billing.usage_sessions (merchant_id, customer_id, currency)
    WHERE stopped_at IS NULL;
CREATE INDEX usage_sessions_unposted_idx ON billing.usage_sessions (merchant_id, customer_id, currency)
    WHERE stopped_at IS DISTINCT FROM posted_through_at;

CREATE TRIGGER immutable_usage_session_facts BEFORE DELETE OR UPDATE ON billing.usage_sessions
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('stopped_at', 'posted_through_at', 'posted_amount', 'updated_at');

ALTER TABLE billing.invoice_lines ADD CONSTRAINT invoice_lines_usage_session_id_fkey
    FOREIGN KEY (merchant_id, usage_session_id) REFERENCES billing.usage_sessions (merchant_id, id);


CREATE TABLE billing.allowance_balances (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    meter_key text NOT NULL,
    allowance_key text NOT NULL CHECK (allowance_key ~ '^[a-z][a-z0-9_-]{0,63}$'),
    remaining bigint NOT NULL,
    amount bigint NOT NULL CHECK (amount >= 0),
    max_rollover_amount bigint NOT NULL CHECK (max_rollover_amount >= 0),
    min_rollover_amount bigint NOT NULL CHECK (min_rollover_amount >= 0),
    preserve_overage_at_reset boolean NOT NULL,
    window_starts_at timestamptz NOT NULL,
    window_ends_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, allowance_key),
    CONSTRAINT allowance_balances_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT allowance_balances_meter_key_fkey FOREIGN KEY (merchant_id, meter_key) REFERENCES billing.catalog_meters (merchant_id, key) ON DELETE RESTRICT,
    CONSTRAINT allowance_balances_check CHECK (window_ends_at > window_starts_at)
);
COMMENT ON TABLE billing.allowance_balances IS 'A customer''s grant of one metered entitlement, folded through the start of its window: the balance is remaining less the event store''s usage of the window and every later one, each closed window refreshing it, so reads write nothing. A fold (the fold job once a window closes, or the next exact Consume or staff refill) burns closed windows into it under the customer lock, once; a reversal gives back to remaining without one; a customer whose usage is never folded and who never consumes exactly has no row.';
COMMENT ON COLUMN billing.allowance_balances.allowance_key IS 'The catalog allowance the grant is of: allowances on one meter each keep their own.';
COMMENT ON COLUMN billing.allowance_balances.remaining IS 'Micro-units of the meter''s unit held at window_starts_at less the exact consumptions since; the event store''s usage of the window is not in it.';
COMMENT ON COLUMN billing.allowance_balances.amount IS 'The amount the window was issued with, as the customer''s levels gave it. With the rollover amounts and preserve_overage_at_reset, the terms it was last settled under: windows that close before the current one reset under them, and only the current one takes the customer''s terms now (a changed amount moves it by the difference), so a level never pays out for periods before the customer had it.';
COMMENT ON COLUMN billing.allowance_balances.window_starts_at IS 'The start of the window remaining is held in: every window before it is folded, and usage the event store places before it is not counted.';
COMMENT ON COLUMN billing.allowance_balances.window_ends_at IS 'The window''s end, when it refreshes; NULL for a lifetime allowance.';

CREATE INDEX allowance_balances_allowance_key_idx ON billing.allowance_balances (merchant_id, allowance_key);
COMMENT ON INDEX billing.allowance_balances_allowance_key_idx IS 'Whether an allowance has balances, before its meter or usage period may change.';

CREATE TABLE billing.allowance_charge_checkpoints (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    meter_key text NOT NULL,
    checkpoint_at timestamptz NOT NULL,
    windows jsonb NOT NULL CHECK (jsonb_typeof(windows) = 'array'),
    excess jsonb NOT NULL CHECK (jsonb_typeof(excess) = 'array'),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, meter_key),
    CONSTRAINT allowance_charge_checkpoints_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT allowance_charge_checkpoints_meter_key_fkey FOREIGN KEY (merchant_id, meter_key) REFERENCES billing.catalog_meters (merchant_id, key) ON DELETE CASCADE
);
COMMENT ON TABLE billing.allowance_charge_checkpoints IS 'Where a customer''s meter that allowances with overage charge include stood at checkpoint_at, a midnight older than the ingest window, so no usage before it still arrives: billing walks the meter''s charged usage from it, not from the start. The fold job moves it forward, at most daily, never back.';
COMMENT ON COLUMN billing.allowance_charge_checkpoints.windows IS 'Each allowance''s window that ends after checkpoint_at, with the meter''s usage of it so far: [{allowance, period, starts_at, ends_at, used}], used in micro-units as a string.';
COMMENT ON COLUMN billing.allowance_charge_checkpoints.excess IS 'What the allowances left billable before checkpoint_at of each priced line of a pricing period still read: [{currency, period_starts_at, price_id, cell, units}], units in micro-units as a string.';

CREATE TABLE billing.allowance_log (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL,
    customer_id uuid NOT NULL,
    meter_key text NOT NULL,
    type text NOT NULL,
    allowance_key text NOT NULL CHECK (allowance_key ~ '^(limit:)?[a-z][a-z0-9_-]{0,63}$'),
    units bigint NOT NULL CHECK (units BETWEEN -9007199254740992 AND 9007199254740992),
    idempotency_key text CHECK (octet_length(idempotency_key) BETWEEN 1 AND 255),
    source_id text CHECK (octet_length(source_id) BETWEEN 1 AND 255),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (merchant_id, id, allowance_key, type),
    CONSTRAINT allowance_log_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT allowance_log_meter_key_fkey FOREIGN KEY (merchant_id, meter_key) REFERENCES billing.catalog_meters (merchant_id, key) ON DELETE RESTRICT,
    CONSTRAINT allowance_log_type_check CHECK (
        type = 'consume' AND units <= 0 AND idempotency_key IS NOT NULL AND source_id IS NULL
        OR type = 'reversal' AND units >= 0 AND idempotency_key IS NULL AND source_id IS NULL
        OR type = 'refill' AND units >= 0 AND idempotency_key IS NULL AND source_id IS NOT NULL
        OR type = 'fold' AND idempotency_key IS NULL AND source_id IS NULL)
);
COMMENT ON TABLE billing.allowance_log IS 'Changes to allowance balances, append-only: a Consume''s take of each allowance (one row per allowance, sharing the consumption''s id), its reversal (the same id), a staff refill, and a fold of closed windows'' synced usage and refreshes. Synced usage itself is recorded by its events, not here. Retention: rows are deleted 90 days after created_at.';
COMMENT ON COLUMN billing.allowance_log.id IS 'The consumption (csm_ on the wire), shared by its rows and their reversal; a refill''s own id.';
COMMENT ON COLUMN billing.allowance_log.units IS 'The change to remaining: what a consume took (negative), what a reversal gave back (zero once the window it was taken in ended), what a refill added, what a fold moved (the closed windows'' usage burnt, then their refreshes).';
COMMENT ON COLUMN billing.allowance_log.allowance_key IS 'The catalog allowance that applied when it was written.';
COMMENT ON COLUMN billing.allowance_log.idempotency_key IS 'The Idempotency-Key that took a consume: a retry with it for the customer replays it.';
COMMENT ON COLUMN billing.allowance_log.source_id IS 'A staff refill''s source_id: a retry with it replays the refill.';
COMMENT ON COLUMN billing.allowance_log.created_at IS 'When it happened, on the engine clock: a consume''s consumed_at, a reversal''s reversed_at.';

CREATE UNIQUE INDEX allowance_log_idempotency_key ON billing.allowance_log (merchant_id, customer_id, idempotency_key, allowance_key)
    WHERE type = 'consume';
CREATE UNIQUE INDEX allowance_log_source_id_key ON billing.allowance_log (merchant_id, customer_id, source_id)
    WHERE type = 'refill';
CREATE INDEX allowance_log_created_at_idx ON billing.allowance_log (merchant_id, created_at);
CREATE INDEX allowance_log_allowance_key_idx ON billing.allowance_log (merchant_id, allowance_key);

CREATE TABLE billing.usage_streams (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_sync_at timestamptz NOT NULL,
    stored_at timestamptz NOT NULL,
    closed_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT usage_streams_last_sync_at_check CHECK (last_sync_at >= created_at),
    CONSTRAINT usage_streams_closed_at_check CHECK (closed_at IS NULL OR closed_at >= created_at)
);
COMMENT ON TABLE billing.usage_streams IS 'A usage gate''s session: its usage holds, liveness and close, and the bound on what it may resend. Its events are in the event store, identified by their own ids; a sync stores them there before it commits here. It is live 10 seconds after each sync. Retention: rows are deleted 61 days after last_sync_at.';
COMMENT ON COLUMN billing.usage_streams.id IS 'The UUID the gate chose; ust_ on the wire.';
COMMENT ON COLUMN billing.usage_streams.stored_at IS 'When the stream was created or a first send (a sync not marked as a resend) last stored events, by the database''s clock. A gate marks every sync carrying an event it sent before, so every event a later sync carries was first sent after it: an earlier copy is looked for no further back than it and the events'' timestamps, and events whose later of the two is older than the store keeps raw events (less a day) are refused as usage_expired.';
COMMENT ON COLUMN billing.usage_streams.closed_at IS 'Events sent on a closed stream are still stored.';

CREATE INDEX usage_streams_last_sync_at_idx ON billing.usage_streams (merchant_id, last_sync_at);

-- The posted usage positions: how much of the event store's running totals
-- (usage_periods) postings have taken. Pending usage is those totals less
-- these, priced.
CREATE TABLE billing.usage_totals (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    period_starts_at timestamptz NOT NULL,
    period_ends_at timestamptz NOT NULL,
    meter_key text NOT NULL CHECK (btrim(meter_key) <> ''),
    cell text NOT NULL,
    price_id uuid NOT NULL,
    quantity bigint NOT NULL CHECK (quantity >= 0),
    stated bigint NOT NULL CHECK (stated >= 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, currency, period_starts_at, meter_key, cell, price_id),
    CONSTRAINT usage_totals_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT usage_totals_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id),
    CONSTRAINT usage_totals_period_check CHECK (period_ends_at > period_starts_at)
);
COMMENT ON TABLE billing.usage_totals IS 'Posted usage positions per customer, currency, pricing period (its start), meter cell and price version: the quantity and stated amount postings took of the event store''s running totals (usage_periods); written only by postings. Retention: rows are deleted two days after their period is last read, 113 days after period_starts_at.';
COMMENT ON COLUMN billing.usage_totals.cell IS 'The meter''s matrix cell; empty without one.';
COMMENT ON COLUMN billing.usage_totals.price_id IS 'The immutable price version in force for the usage: posting prices the period''s quantity with its terms, so a later version never re-rates it.';
COMMENT ON COLUMN billing.usage_totals.quantity IS 'The running total the postings took, in micro-units (millionths) of the meter''s unit: the next takes the event store''s total less it.';
COMMENT ON COLUMN billing.usage_totals.period_ends_at IS 'The period''s end as the last posting billed it, from the account; a period is named by its start.';

CREATE INDEX usage_totals_closed_idx ON billing.usage_totals (merchant_id, period_starts_at);

CREATE TABLE billing.usage_event_corrections (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    root_event_id uuid NOT NULL,
    source text NOT NULL CHECK (octet_length(source) <= 255),
    external_id text NOT NULL CHECK (external_id <> '' AND octet_length(external_id) <= 255),
    customer_id uuid NOT NULL,
    revision integer NOT NULL CHECK (revision >= 1),
    action text NOT NULL CHECK (action IN ('amend', 'void')),
    reason text NOT NULL CHECK (btrim(reason) <> '' AND octet_length(reason) <= 1024),
    before_snapshot jsonb NOT NULL CHECK (jsonb_typeof(before_snapshot) = 'object'),
    after_snapshot jsonb CHECK (after_snapshot IS NULL OR jsonb_typeof(after_snapshot) = 'object'),
    neg_event_id uuid NOT NULL,
    pos_event_id uuid,
    idempotency_key text NOT NULL CHECK (btrim(idempotency_key) <> '' AND octet_length(idempotency_key) <= 255),
    request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT usage_event_corrections_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT usage_event_corrections_root_revision_key UNIQUE (merchant_id, root_event_id, revision),
    CONSTRAINT usage_event_corrections_idempotency_key UNIQUE (merchant_id, idempotency_key),
    CONSTRAINT usage_event_corrections_void_after_check CHECK ((action = 'void') = (after_snapshot IS NULL)),
    CONSTRAINT usage_event_corrections_void_pos_check CHECK ((action = 'void') = (pos_event_id IS NULL))
);
COMMENT ON TABLE billing.usage_event_corrections IS 'Append-only immutable audit, concurrency, and idempotency ledger of usage event amendments and voids. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.usage_event_corrections.root_event_id IS 'Deterministic ClickHouse event_id UUID of the original (merchant, source, external_id) usage event.';
COMMENT ON COLUMN billing.usage_event_corrections.revision IS 'Monotonic per-event correction revision starting at 1; UNIQUE (merchant_id, root_event_id, revision) fences concurrent edits.';
COMMENT ON COLUMN billing.usage_event_corrections.before_snapshot IS 'Active usage event state immediately before this correction (including charges, limits, and stated amount).';
COMMENT ON COLUMN billing.usage_event_corrections.after_snapshot IS 'Replacement usage event state after an amend; NULL for a void.';
COMMENT ON COLUMN billing.usage_event_corrections.neg_event_id IS 'Deterministic ClickHouse event_id of the sign = -1 compensating row.';
COMMENT ON COLUMN billing.usage_event_corrections.pos_event_id IS 'Deterministic ClickHouse event_id of the sign = +1 replacement row; NULL for a void.';

CREATE INDEX usage_event_corrections_customer_idx ON billing.usage_event_corrections (merchant_id, customer_id, created_at DESC, id DESC);

CREATE FUNCTION billing.guard_usage_event_correction_immutability() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'immutable billing facts in % cannot be modified', TG_TABLE_NAME USING ERRCODE = '23514';
    END IF;
    IF to_jsonb(NEW) - ARRAY['before_snapshot', 'after_snapshot'] = to_jsonb(OLD) - ARRAY['before_snapshot', 'after_snapshot']
       AND NEW.before_snapshot = OLD.before_snapshot - ARRAY['invoker', 'properties']
       AND (
           (OLD.after_snapshot IS NULL AND NEW.after_snapshot IS NULL)
           OR (OLD.after_snapshot IS NOT NULL AND NEW.after_snapshot = OLD.after_snapshot - ARRAY['invoker', 'properties'])
       ) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'immutable billing facts in % cannot be modified', TG_TABLE_NAME USING ERRCODE = '23514';
END;
$$;
COMMENT ON FUNCTION billing.guard_usage_event_correction_immutability() IS 'Keeps all usage event correction facts strictly immutable while permitting customer erasure to strip invoker and properties from before_snapshot and after_snapshot.';
REVOKE ALL ON FUNCTION billing.guard_usage_event_correction_immutability() FROM PUBLIC;

CREATE TRIGGER immutable_usage_event_corrections BEFORE DELETE OR UPDATE ON billing.usage_event_corrections
    FOR EACH ROW EXECUTE FUNCTION billing.guard_usage_event_correction_immutability();
CREATE TRIGGER immutable_usage_event_corrections_truncate BEFORE TRUNCATE ON billing.usage_event_corrections
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.usage_backfill_jobs (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    reason text NOT NULL CHECK (btrim(reason) <> '' AND octet_length(reason) <= 1024),
    status text NOT NULL CHECK (status IN ('queued', 'running', 'completed', 'failed')),
    total_events integer NOT NULL CHECK (total_events >= 1),
    accepted_count integer NOT NULL DEFAULT 0 CHECK (accepted_count >= 0),
    refused_count integer NOT NULL DEFAULT 0 CHECK (refused_count >= 0),
    refused_details jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(refused_details) = 'array'),
    idempotency_key text CHECK (idempotency_key IS NULL OR (btrim(idempotency_key) <> '' AND octet_length(idempotency_key) <= 255)),
    request_digest bytea CHECK (request_digest IS NULL OR octet_length(request_digest) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz,
    completed_at timestamptz,
    last_error text,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT usage_backfill_jobs_idempotency_pair_check CHECK ((idempotency_key IS NULL) = (request_digest IS NULL)),
    CONSTRAINT usage_backfill_jobs_counts_check CHECK (accepted_count + refused_count <= total_events)
);
COMMENT ON TABLE billing.usage_backfill_jobs IS 'Audit and status ledger of usage event backfill batches, both synchronous and asynchronous. Retention: completed and failed jobs are deleted 90 days after completed_at.';
COMMENT ON COLUMN billing.usage_backfill_jobs.refused_details IS 'Per-event refusal records (index, id, status, error) in batch order.';

CREATE UNIQUE INDEX usage_backfill_jobs_idempotency_key ON billing.usage_backfill_jobs (merchant_id, idempotency_key) WHERE idempotency_key IS NOT NULL;
CREATE INDEX usage_backfill_jobs_terminal_completed_at_idx
    ON billing.usage_backfill_jobs (merchant_id, COALESCE(completed_at, created_at))
    WHERE status IN ('completed', 'failed');

CREATE TABLE billing.usage_rating_watermarks (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    event_type text NOT NULL CHECK (event_type <> '' AND octet_length(event_type) <= 255),
    rated_through_at timestamptz NOT NULL DEFAULT to_timestamp(0),
    rechecked_through_at timestamptz NOT NULL DEFAULT to_timestamp(0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, event_type),
    CONSTRAINT usage_rating_watermarks_order_check CHECK (rechecked_through_at <= rated_through_at)
);
COMMENT ON TABLE billing.usage_rating_watermarks IS 'Per-merchant, per-event-type ClickHouse ingest watermarks for the asynchronous raw usage rating worker.';
COMMENT ON COLUMN billing.usage_rating_watermarks.event_type IS 'Effective meter event_type whose raw_usage_events stream this watermark tracks independently.';
COMMENT ON COLUMN billing.usage_rating_watermarks.rated_through_at IS 'Upper ClickHouse ingested_at watermark through which raw_usage_events has been rated for this event_type.';
COMMENT ON COLUMN billing.usage_rating_watermarks.rechecked_through_at IS 'Upper ClickHouse ingested_at watermark through which delayed raw_usage_events inserts have been rechecked for this event_type.';

CREATE TABLE billing.usage_rating_failures (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    event_id uuid NOT NULL,
    event_type text NOT NULL CHECK (event_type <> '' AND octet_length(event_type) <= 255),
    customer_key text NOT NULL DEFAULT '' CHECK (octet_length(customer_key) <= 255),
    customer_id uuid,
    occurred_at timestamptz NOT NULL,
    code text NOT NULL CHECK (code <> '' AND octet_length(code) <= 128),
    reason text NOT NULL CHECK (reason <> '' AND octet_length(reason) <= 1024),
    attempts integer NOT NULL DEFAULT 1 CHECK (attempts >= 1),
    first_failed_at timestamptz NOT NULL DEFAULT now(),
    last_failed_at timestamptz NOT NULL DEFAULT now(),
    resolved_at timestamptz,
    PRIMARY KEY (merchant_id, event_id),
    CONSTRAINT usage_rating_failures_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.usage_rating_failures IS 'Dead-letter audit ledger of billable raw usage events that failed asynchronous rating. Retention: resolved or expired failures are deleted 90 days after resolved_at.';
COMMENT ON COLUMN billing.usage_rating_failures.event_id IS 'Deterministic ClickHouse event_id UUID of the raw_usage_events row that failed rating.';
COMMENT ON COLUMN billing.usage_rating_failures.code IS 'Billing error code explaining why rating failed (for example resource_not_found, usage_value_missing, usage_period_closed, invalid_param).';
COMMENT ON COLUMN billing.usage_rating_failures.resolved_at IS 'Set when a subsequent rating pass successfully rates the event.';

CREATE INDEX usage_rating_failures_unresolved_idx ON billing.usage_rating_failures (merchant_id, last_failed_at DESC, event_id DESC) WHERE resolved_at IS NULL;
CREATE INDEX usage_rating_failures_list_idx ON billing.usage_rating_failures (merchant_id, last_failed_at DESC, event_id DESC);
CREATE INDEX usage_rating_failures_customer_idx ON billing.usage_rating_failures (merchant_id, customer_id) WHERE customer_id IS NOT NULL;
CREATE INDEX usage_rating_failures_customer_key_idx
    ON billing.usage_rating_failures (merchant_id, customer_key)
    WHERE customer_key <> '';
CREATE INDEX usage_rating_failures_resolved_idx
    ON billing.usage_rating_failures (merchant_id, resolved_at)
    WHERE resolved_at IS NOT NULL;

-- ---------------------------------------------------------------------------
-- Notifications and events
-- ---------------------------------------------------------------------------

CREATE TABLE billing.eventlog_streams (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    epoch uuid NOT NULL DEFAULT uuidv7(),
    position bigint NOT NULL DEFAULT 0,
    head_id text CHECK (head_id <> ''),
    pruned_through bigint NOT NULL DEFAULT 0,
    pruned_id text CHECK (pruned_id <> ''),
    recorded_at timestamptz,
    PRIMARY KEY (merchant_id)
);
COMMENT ON TABLE billing.eventlog_streams IS 'Each merchant''s event stream, created when it is registered: its epoch, head and prune floor, and the lock appends take.';
COMMENT ON COLUMN billing.eventlog_streams.recorded_at IS 'When its last fact was recorded; the next is recorded at least a microsecond later, so recorded_at orders a merchant''s facts in commit order.';

CREATE TABLE billing.eventlog_events (
    merchant_id uuid NOT NULL REFERENCES billing.eventlog_streams (merchant_id) ON DELETE CASCADE,
    position bigint NOT NULL,
    id text NOT NULL,
    source text NOT NULL CHECK (source IN ('host', 'notification')),
    event_type text NOT NULL,
    occurred_at timestamptz NOT NULL,
    recorded_at timestamptz NOT NULL,
    subject_type text NOT NULL,
    subject_id text CHECK (subject_id <> ''),
    data jsonb NOT NULL,
    erased_at timestamptz,
    PRIMARY KEY (merchant_id, "position"),
    CONSTRAINT eventlog_events_id_key UNIQUE (merchant_id, id),
    CONSTRAINT eventlog_events_erased_check CHECK ((subject_id IS NULL) = (erased_at IS NOT NULL))
);
COMMENT ON TABLE billing.eventlog_events IS 'Each merchant''s event log: the facts hosts and readers consume (host facts, customer notifications), in order. Retention: events expire after the configured event retention, independently of reader progress.';
COMMENT ON COLUMN billing.eventlog_events.erased_at IS 'When a customer''s erasure or merchant purge cleared the fact''s subject and data; its position and id stay for cursors and deduplication, and no read lists it.';

CREATE INDEX eventlog_merchant_retention ON billing.eventlog_events (merchant_id, recorded_at, "position");
CREATE INDEX eventlog_merchant_subject ON billing.eventlog_events (merchant_id, subject_id, event_type)
    WHERE subject_id IS NOT NULL AND (source = 'notification' OR event_type = 'customer.erased');

-- A fact changes once, by its erasure: subject and data cleared, the rest kept.
CREATE FUNCTION billing.eventlog_immutable() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'pg_temp' AS $$
BEGIN
    IF OLD.erased_at IS NULL AND NEW.erased_at IS NOT NULL AND NEW.subject_id IS NULL AND NEW.data = '{}'::jsonb
       AND to_jsonb(NEW) - ARRAY['erased_at', 'subject_id', 'data'] = to_jsonb(OLD) - ARRAY['erased_at', 'subject_id', 'data'] THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'retained event facts are immutable';
END $$;

CREATE TRIGGER eventlog_immutable BEFORE UPDATE ON billing.eventlog_events
    FOR EACH ROW EXECUTE FUNCTION billing.eventlog_immutable();

-- ---------------------------------------------------------------------------
-- Incidents
-- ---------------------------------------------------------------------------

-- A merchant's incident, or the deployment's (merchant_id NULL): one episode
-- at a time of one problem type about one subject, with the records it is
-- about in incident_items.
CREATE TABLE billing.incidents (
    id uuid NOT NULL DEFAULT uuidv7() PRIMARY KEY,
    merchant_id uuid REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    type text NOT NULL CHECK (type ~ '^[a-z]+(\.[a-z0-9_]+){1,2}$'),
    rail text,
    psp_id uuid,
    subject text NOT NULL,
    severity text NOT NULL CHECK (severity IN ('critical', 'high', 'medium', 'low')),
    state text NOT NULL CHECK (state IN ('open', 'resolved', 'dismissed')),
    needs_person boolean NOT NULL,
    episode integer NOT NULL DEFAULT 1 CHECK (episode >= 1),
    action text CHECK (action <> ''),
    evidence jsonb CHECK (jsonb_typeof(evidence) = 'object' AND octet_length(evidence::text) <= 65536),
    items_dropped bigint NOT NULL DEFAULT 0 CHECK (items_dropped >= 0),
    opened_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    resolved_at timestamptz,
    resolved_by text CHECK (resolved_by <> ''),
    reason text CHECK (reason <> ''),
    expires_at timestamptz,
    acknowledged_at timestamptz,
    acknowledged_by text CHECK (acknowledged_by <> ''),
    snoozed_until timestamptz,
    last_seen_run uuid,
    import_id uuid,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT incidents_id_type_key UNIQUE (id, type),
    CONSTRAINT incidents_merchant_id_id_key UNIQUE (merchant_id, id),
    CONSTRAINT incidents_identity_key UNIQUE NULLS NOT DISTINCT (merchant_id, type, psp_id, subject),
    CONSTRAINT incidents_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT incidents_import_id_fkey FOREIGN KEY (merchant_id, import_id) REFERENCES billing.imports (merchant_id, id) ON DELETE SET NULL (import_id),
    CONSTRAINT incidents_psp_check CHECK ((rail IS NULL) = (psp_id IS NULL) AND (psp_id IS NULL OR merchant_id IS NOT NULL)),
    CONSTRAINT incidents_resolved_check CHECK ((state = 'open') = (resolved_at IS NULL)),
    CONSTRAINT incidents_acknowledged_check CHECK ((acknowledged_at IS NULL) = (acknowledged_by IS NULL)),
    CONSTRAINT incidents_deployment_check CHECK (merchant_id IS NOT NULL OR import_id IS NULL)
);
COMMENT ON TABLE billing.incidents IS 'Problems that need a person, or that OpenRails is repairing: one row per problem type and subject (a cause, a PSP, a configuration key...), each opening an episode, closing when its last item clears or someone resolves or dismisses it. A merchant''s, or the deployment''s when merchant_id is NULL. Retention: resolved incidents are deleted 12 months (366 days) after they were resolved and last seen.';
COMMENT ON COLUMN billing.incidents.type IS 'The problem type (internal/incidents registry): its severity, who resolves it, and the holds and actions it declares.';
COMMENT ON COLUMN billing.incidents.subject IS 'What the incident is about within its type and PSP: empty for one per type and PSP, else a cause key, a configuration key or a record.';
COMMENT ON COLUMN billing.incidents.state IS 'open; resolved (its cause cleared, or a person resolved it); dismissed (a person accepted it, with reason: it stays dismissed while its items stay open, and resolves when they clear).';
COMMENT ON COLUMN billing.incidents.needs_person IS 'Whether the episode waits on a person; false while OpenRails repairs it. Only an open episode that needs a person is told (a notice); a closed one keeps its last value.';
COMMENT ON COLUMN billing.incidents.action IS 'What to do about it, in the raiser''s words.';
COMMENT ON COLUMN billing.incidents.evidence IS 'The latest evidence: provider, local, remote, intent, resolution; never a person''s details or card data.';
COMMENT ON COLUMN billing.incidents.resolved_by IS 'Who resolved or dismissed it; NULL when OpenRails did.';
COMMENT ON COLUMN billing.incidents.reason IS 'Why a person resolved or dismissed it; a failed action''s error.';
COMMENT ON COLUMN billing.incidents.expires_at IS 'When an episode its type resolves by timeout ends by itself (a breaker trip, a day after it tripped), unless a person resolves it sooner.';
COMMENT ON COLUMN billing.incidents.snoozed_until IS 'Hides the episode until then, unless it grows graver; a new episode clears it, as it clears an acknowledgement.';
COMMENT ON COLUMN billing.incidents.last_seen_run IS 'The PSP read that last raised a pull.* incident: a complete read resolves those it did not raise.';
COMMENT ON COLUMN billing.incidents.import_id IS 'The import an import.review incident names; NULL once it is deleted.';

-- Lookups by type lead with it: a deployment's incident has no merchant.
CREATE INDEX incidents_subject_idx ON billing.incidents (type, subject);
CREATE INDEX incidents_open_idx ON billing.incidents (merchant_id, type, psp_id)
    WHERE state = 'open';
CREATE INDEX incidents_deployment_idx ON billing.incidents (type, id)
    WHERE merchant_id IS NULL;
CREATE INDEX incidents_import_id_idx ON billing.incidents (merchant_id, import_id)
    WHERE import_id IS NOT NULL;
-- What PSP reads found that a read still holds: open, or dismissed until a
-- read stops listing it.
CREATE INDEX incidents_pull_idx ON billing.incidents (merchant_id, psp_id, type)
    WHERE type LIKE 'pull.%' AND state <> 'resolved';
CREATE INDEX incidents_resolved_idx ON billing.incidents (merchant_id, GREATEST(resolved_at, last_seen_at))
    WHERE state = 'resolved';

-- The records an incident is about.
CREATE TABLE billing.incident_items (
    incident_id uuid NOT NULL,
    merchant_id uuid REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    type text NOT NULL,
    key text NOT NULL CHECK (key <> '' AND octet_length(key) <= 512),
    body jsonb CHECK (jsonb_typeof(body) = 'object' AND octet_length(body::text) <= 16384),
    last_seen_at timestamptz NOT NULL,
    cleared_at timestamptz,
    dismissed_at timestamptz,
    dismissed_by text CHECK (dismissed_by <> ''),
    action text CHECK (action ~ '^[a-z][a-z_]*$'),
    acted_by text CHECK (acted_by <> ''),
    acted_at timestamptz,
    intent_ids uuid[] CHECK (cardinality(intent_ids) > 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (incident_id, key),
    CONSTRAINT incident_items_incident_fkey FOREIGN KEY (incident_id, type) REFERENCES billing.incidents (id, type) ON DELETE CASCADE,
    CONSTRAINT incident_items_merchant_fkey FOREIGN KEY (merchant_id, incident_id) REFERENCES billing.incidents (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT incident_items_dismissed_check CHECK ((dismissed_at IS NULL) = (dismissed_by IS NULL) AND (dismissed_at IS NULL OR cleared_at IS NOT NULL)),
    CONSTRAINT incident_items_acted_check CHECK ((action IS NULL) = (acted_by IS NULL) AND (action IS NULL) = (acted_at IS NULL) AND (intent_ids IS NULL OR action IS NOT NULL))
);
COMMENT ON TABLE billing.incident_items IS 'The records (subscriptions, payments, operations, provider facts...) an incident is about, each open until it clears; the incident resolves when its last item clears. A body is redacted: provider ids, codes and amounts, never a person''s details or card data. An orphan''s item keeps the provider fact its cause holds (blocks.Keep). Retention: deleted with their incident; a kept body is dropped when its item is placed, and 540 days after it was last seen, its open item then clearing.';
COMMENT ON COLUMN billing.incident_items.type IS 'The incident''s type, for lookups of an item by type.';
COMMENT ON COLUMN billing.incident_items.key IS 'The record, in the raiser''s words: a subscription, payment, operation or provider object.';
COMMENT ON COLUMN billing.incident_items.dismissed_at IS 'When a person dismissed the item: it stays cleared, and its key seen again raises nothing.';
COMMENT ON COLUMN billing.incident_items.action IS 'The incident action a person approved on the item (refund_charge, cancel_provider_schedule...), with who and when.';
COMMENT ON COLUMN billing.incident_items.intent_ids IS 'The provider operations the approved action queued: the item clears once every one succeeded.';
CREATE INDEX incident_items_open_idx ON billing.incident_items (type, key)
    WHERE cleared_at IS NULL;
CREATE INDEX incident_items_open_incident_idx ON billing.incident_items (incident_id)
    WHERE cleared_at IS NULL;
CREATE INDEX incident_items_dismissed_idx ON billing.incident_items (type, key)
    WHERE dismissed_at IS NOT NULL;
CREATE INDEX incident_items_intents_idx ON billing.incident_items USING gin (intent_ids)
    WHERE intent_ids IS NOT NULL AND cleared_at IS NULL;
-- The kept bodies of orphan items, by age, for their retention.
CREATE INDEX incident_items_kept_idx ON billing.incident_items (merchant_id, last_seen_at)
    WHERE body ? 'event' OR body ? 'transaction';

CREATE TABLE billing.duplicate_resolutions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    incident_id uuid,
    customer_id uuid NOT NULL,
    kept_subscription_id uuid NOT NULL,
    duplicate_subscription_id uuid NOT NULL,
    credit_grant_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    credit_amount bigint NOT NULL CHECK (credit_amount > 0),
    refunded_amount bigint NOT NULL DEFAULT 0 CHECK (refunded_amount >= 0 AND refunded_amount <= credit_amount),
    status text NOT NULL CHECK (status IN ('credited', 'partially_refunded', 'refunded')),
    created_at timestamptz NOT NULL DEFAULT now(),
    refunded_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT duplicate_resolutions_incident_dup_key UNIQUE (merchant_id, incident_id, duplicate_subscription_id),
    CONSTRAINT duplicate_resolutions_dup_sub_key UNIQUE (merchant_id, duplicate_subscription_id),
    CONSTRAINT duplicate_resolutions_incident_fkey FOREIGN KEY (merchant_id, incident_id) REFERENCES billing.incidents (merchant_id, id) ON DELETE SET NULL (incident_id),
    CONSTRAINT duplicate_resolutions_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT duplicate_resolutions_kept_sub_fkey FOREIGN KEY (merchant_id, kept_subscription_id) REFERENCES billing.subscriptions (merchant_id, id),
    CONSTRAINT duplicate_resolutions_dup_sub_fkey FOREIGN KEY (merchant_id, duplicate_subscription_id) REFERENCES billing.subscriptions (merchant_id, id),
    CONSTRAINT duplicate_resolutions_credit_grant_fkey FOREIGN KEY (merchant_id, credit_grant_id) REFERENCES billing.credit_grants (merchant_id, id),
    CONSTRAINT duplicate_resolutions_refund_state_check CHECK (
        (status = 'credited' AND refunded_amount = 0 AND refunded_at IS NULL)
        OR (status IN ('partially_refunded', 'refunded') AND refunded_amount > 0 AND refunded_at IS NOT NULL)
    )
);
COMMENT ON TABLE billing.duplicate_resolutions IS 'Duplicate-billing credit resolutions linking a stopped duplicate subscription, the kept subscription, and the prepaid fiat credit grant issued to the customer, tracking cash refund conversions. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.duplicate_resolutions.incident_id IS 'The drift.duplicate_billing incident item resolved; cleared if the resolved incident is pruned or omitted on merchant archive restore.';
COMMENT ON COLUMN billing.duplicate_resolutions.customer_id IS 'Customer receiving the prepaid credit grant (kept subscription customer, including cross-account email duplicates).';
COMMENT ON COLUMN billing.duplicate_resolutions.credit_amount IS 'Total overlap overpayment credit issued in native units of currency.';
COMMENT ON COLUMN billing.duplicate_resolutions.refunded_amount IS 'Cumulative native-unit amount debited from credit_grant_id and converted into cash refunds.';
COMMENT ON COLUMN billing.duplicate_resolutions.status IS 'Resolution state: credited, partially_refunded, or refunded.';

CREATE INDEX duplicate_resolutions_merchant_created_idx
    ON billing.duplicate_resolutions (merchant_id, created_at DESC, id DESC);
CREATE INDEX duplicate_resolutions_customer_idx
    ON billing.duplicate_resolutions (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX duplicate_resolutions_incident_idx
    ON billing.duplicate_resolutions (merchant_id, incident_id)
    WHERE incident_id IS NOT NULL;
CREATE INDEX duplicate_resolutions_kept_sub_idx
    ON billing.duplicate_resolutions (merchant_id, kept_subscription_id);
CREATE INDEX duplicate_resolutions_credit_grant_idx
    ON billing.duplicate_resolutions (merchant_id, credit_grant_id);

-- ---------------------------------------------------------------------------
-- Customer notices
-- ---------------------------------------------------------------------------

-- A merchant's notice destination that fails: one notice at a time calls it,
-- on backoff, each in turn; the rest wait for its next call.
CREATE TABLE billing.notice_circuits (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    endpoint text NOT NULL CHECK (endpoint <> ''),
    digest text CHECK (digest <> ''),
    opened_at timestamptz NOT NULL DEFAULT now(),
    failures integer NOT NULL CHECK (failures > 0),
    next_call_at timestamptz NOT NULL,
    last_probe_event_id text NOT NULL CHECK (last_probe_event_id <> ''),
    PRIMARY KEY (merchant_id, endpoint)
);
COMMENT ON TABLE billing.notice_circuits IS 'A merchant''s notice destination that failed its last call, until a call at its configuration succeeds, which deletes the row: one notice at a time calls it, and the notice whose call failed lets another take the next. A configuration change deletes the rows of the endpoints it changed.';
COMMENT ON COLUMN billing.notice_circuits.endpoint IS 'The destination among the merchant''s: default, issuer:<issuer> or host.';
COMMENT ON COLUMN billing.notice_circuits.digest IS 'The endpoint''s configuration when it last failed; NULL for the host''s publisher.';
COMMENT ON COLUMN billing.notice_circuits.opened_at IS 'When it first failed, kept across configurations: a day later its incident is raised.';
COMMENT ON COLUMN billing.notice_circuits.failures IS 'Calls failed in a row at this configuration; the next waits longer, to an hour.';
COMMENT ON COLUMN billing.notice_circuits.next_call_at IS 'When a notice may call it next; a call in flight holds it a lease ahead.';
COMMENT ON COLUMN billing.notice_circuits.last_probe_event_id IS 'The fact (ntf_<id>) whose notice called last: it lets another notice call next.';

-- ---------------------------------------------------------------------------
-- MRR
-- ---------------------------------------------------------------------------

CREATE TABLE billing.mrr_movements (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    occurred_at timestamptz NOT NULL,
    delta bigint NOT NULL CHECK (delta <> 0),
    mrr_before bigint NOT NULL CHECK (mrr_before >= 0),
    mrr_after bigint NOT NULL CHECK (mrr_after >= 0),
    logo_delta integer NOT NULL CHECK (logo_delta IN (-1, 0, 1)),
    customer_logo_delta integer NOT NULL CHECK (customer_logo_delta IN (-1, 0, 1)),
    cohort_at timestamptz NOT NULL,
    cause text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('new', 'expansion', 'contraction', 'churn', 'reactivation', 'correction')),
    voluntary boolean,
    scheduled boolean NOT NULL,
    stated_at timestamptz NOT NULL,
    PRIMARY KEY (merchant_id, id, currency)
);
COMMENT ON TABLE billing.mrr_movements IS 'Rebuildable customer-level MRR movements derived deterministically from primary billing truth.';
COMMENT ON COLUMN billing.mrr_movements.stated_at IS 'When the movement was known/decided (<= occurred_at); enables exact as-of filtering on future scheduled movements.';

CREATE INDEX mrr_movements_occurred_idx
    ON billing.mrr_movements (merchant_id, occurred_at, id)
    INCLUDE (customer_id, currency, delta, mrr_before, mrr_after, logo_delta, customer_logo_delta, cohort_at, kind, voluntary, cause, scheduled, stated_at);
CREATE INDEX mrr_movements_cohort_idx
    ON billing.mrr_movements (merchant_id, cohort_at, occurred_at, id)
    INCLUDE (customer_id, currency, delta, logo_delta, stated_at);
CREATE INDEX mrr_movements_customer_idx
    ON billing.mrr_movements (merchant_id, customer_id, occurred_at, id)
    INCLUDE (currency, mrr_after, stated_at);

CREATE TABLE billing.mrr_movement_lines (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    id uuid NOT NULL,
    movement_id uuid,
    subscription_id uuid NOT NULL,
    subscription_item_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    product_id uuid NOT NULL,
    price_id uuid NOT NULL,
    occurred_at timestamptz NOT NULL,
    mrr_before bigint NOT NULL CHECK (mrr_before >= 0),
    mrr_after bigint NOT NULL CHECK (mrr_after >= 0),
    delta bigint NOT NULL CHECK (delta <> 0),
    subscriber_delta integer NOT NULL CHECK (subscriber_delta IN (-1, 0, 1)),
    cause text NOT NULL,
    scheduled boolean NOT NULL,
    stated_at timestamptz NOT NULL,
    seq smallint NOT NULL DEFAULT 0,
    PRIMARY KEY (merchant_id, id, subscription_item_id)
);
COMMENT ON TABLE billing.mrr_movement_lines IS 'Rebuildable subscription-item MRR movement lines derived deterministically from primary billing truth.';
COMMENT ON COLUMN billing.mrr_movement_lines.stated_at IS 'When the line was known/decided (<= occurred_at); enables exact as-of filtering on future scheduled ends.';
COMMENT ON COLUMN billing.mrr_movement_lines.seq IS 'Same-instant tie-breaker (0 = leave/normal, 1 = enter) for in-place product or currency swaps.';

CREATE INDEX mrr_movement_lines_occurred_idx
    ON billing.mrr_movement_lines (merchant_id, occurred_at, id)
    INCLUDE (movement_id, subscription_id, subscription_item_id, customer_id, psp_id, currency, product_id, price_id, mrr_before, mrr_after, delta, subscriber_delta, cause, scheduled, stated_at, seq);
CREATE INDEX mrr_movement_lines_product_idx
    ON billing.mrr_movement_lines (merchant_id, product_id, occurred_at, id)
    INCLUDE (customer_id, subscription_id, subscription_item_id, movement_id, currency, price_id, delta, subscriber_delta, mrr_before, mrr_after, cause, psp_id, scheduled, stated_at, seq);
CREATE INDEX mrr_movement_lines_sub_idx
    ON billing.mrr_movement_lines (merchant_id, subscription_id, subscription_item_id, occurred_at DESC, seq DESC, id DESC)
    INCLUDE (movement_id, customer_id, psp_id, currency, product_id, price_id, mrr_before, mrr_after, delta, subscriber_delta, cause, scheduled, stated_at);
CREATE INDEX mrr_movement_lines_psp_idx
    ON billing.mrr_movement_lines (merchant_id, psp_id)
    INCLUDE (subscription_id);
CREATE INDEX mrr_movement_lines_customer_idx
    ON billing.mrr_movement_lines (merchant_id, customer_id, occurred_at, id);
CREATE INDEX mrr_movement_lines_movement_idx
    ON billing.mrr_movement_lines (merchant_id, movement_id)
    WHERE movement_id IS NOT NULL;
