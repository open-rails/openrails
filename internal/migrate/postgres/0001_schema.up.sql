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

-- Retention is the one path that deletes an append-only fact. The cleanup job
-- names the table in openrails.retention_table for its transaction, and the row must
-- be older than the period the trigger declares: TG_ARGV[0] is the timestamp
-- column the period counts from, TG_ARGV[1] the period, in UTC days whatever the
-- session's time zone.
CREATE FUNCTION billing.guard_retention_delete() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF current_setting('openrails.retention_table', true) IS NOT DISTINCT FROM TG_TABLE_NAME::text
       AND (to_jsonb(OLD)->>TG_ARGV[0])::timestamptz < ((now() AT TIME ZONE 'UTC') - TG_ARGV[1]::interval) AT TIME ZONE 'UTC' THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION '% rows are deleted only by retention, % after %', TG_TABLE_NAME, TG_ARGV[1], TG_ARGV[0] USING ERRCODE='23514';
END;
$$;
COMMENT ON FUNCTION billing.guard_retention_delete() IS 'Refuses every DELETE except the retention sweep''s: the transaction names the table in openrails.retention_table and the row is past the period the trigger declares.';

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
    tier_rules_revision bigint NOT NULL DEFAULT 0,
    tier_rules_digest text CHECK (tier_rules_digest IS NULL OR length(tier_rules_digest) = 64),
    tier_rules_generation bigint NOT NULL DEFAULT 0 CHECK (tier_rules_generation >= 0),
    writes text NOT NULL DEFAULT 'readonly' CHECK (writes IN ('full', 'limited', 'readonly')),
    rebills_held boolean NOT NULL DEFAULT true,
    destructive_armed boolean NOT NULL DEFAULT false,
    catalog_source text NOT NULL DEFAULT 'file' CHECK (catalog_source IN ('file', 'dashboard')),
    first_pull_completed_at timestamptz,
    manifest_bound_at timestamptz,
    cancel_window_started_at timestamptz,
    cancels_in_window integer NOT NULL DEFAULT 0 CHECK (cancels_in_window >= 0),
    allowances_folded_through timestamptz,
    PRIMARY KEY (id),
    CONSTRAINT merchants_permission_group_deleted_check CHECK (permission_group_deleted_at IS NULL OR (deleted_at IS NOT NULL AND permission_group_id IS NOT NULL))
);
COMMENT ON TABLE billing.merchants IS 'The businesses OpenRails bills for, one row per merchant: its public name (slug), status, the AuthKit group that holds its staff permissions and its operator safety switches. A new merchant is readonly, its rebills held, its destructive actions disarmed and its catalog from a file until an operator changes them; each change is in merchant_config_changes.';
COMMENT ON COLUMN billing.merchants.slug IS 'Public name, unique among live merchants; a renamed merchant answers only at its new name.';
COMMENT ON COLUMN billing.merchants.permission_group_id IS 'The merchant''s AuthKit permission group, with no foreign key into the auth schema; NULL for a host-owned merchant without a control plane.';
COMMENT ON COLUMN billing.merchants.permission_group_deleted_at IS 'When a deleted merchant''s permission group was deleted; a deleted merchant with its group and no time here has that deletion pending, and cannot be restored once it is set.';
COMMENT ON COLUMN billing.merchants.manifest_bound_at IS 'When the standalone merchant manifest first created or bound this merchant; the manifest configures a merchant found by its name only once it holds this or has no user owner.';
COMMENT ON COLUMN billing.merchants.tier_rules_revision IS 'The configuration revision whose trust rules are active: an older load cannot publish over them.';
COMMENT ON COLUMN billing.merchants.tier_rules_digest IS 'The digest of the active trust rules; NULL when there are none.';
COMMENT ON COLUMN billing.merchants.tier_rules_generation IS 'Counts the changes of the active trust rules: a customer tier computed under an earlier generation awaits recomputation.';
COMMENT ON COLUMN billing.merchants.writes IS 'Provider writes: limited holds what the system initiates; readonly sends nothing.';
COMMENT ON COLUMN billing.merchants.rebills_held IS 'While set, merchant-initiated charges (renewals, rebills, dunning retries, usage collection) wait; customer-initiated ones never do.';
COMMENT ON COLUMN billing.merchants.destructive_armed IS 'Destructive convergence (cancellation, revocation, provider deletes, pull overwrites) runs only while set.';
COMMENT ON COLUMN billing.merchants.catalog_source IS 'The catalog''s one writer: file (catalog documents apply, the dashboard''s catalog writes are refused) or dashboard (the reverse).';
COMMENT ON COLUMN billing.merchants.first_pull_completed_at IS 'When a completed pull first surveyed the merchant; no destructive decision rests on older evidence.';
COMMENT ON COLUMN billing.merchants.cancel_window_started_at IS 'When the hour began that the merchant''s convergence cancellations are counted in; NULL before its first.';
COMMENT ON COLUMN billing.merchants.allowances_folded_through IS 'Where the allowance fold job read ended allowance windows through: its next pass reads those that ended since. NULL before its first pass.';
COMMENT ON COLUMN billing.merchants.cancels_in_window IS 'The cancellations convergence admitted in that hour, by every pass, read batch and replica: one that would take them past the cancellation cap of the merchant''s book applies none.';

CREATE UNIQUE INDEX merchants_permission_group_id_key ON billing.merchants (permission_group_id)
    WHERE permission_group_id IS NOT NULL;
CREATE INDEX merchants_pending_group_deletion_idx ON billing.merchants (deleted_at, id)
    WHERE deleted_at IS NOT NULL AND permission_group_id IS NOT NULL AND permission_group_deleted_at IS NULL;
CREATE UNIQUE INDEX merchants_slug_key ON billing.merchants (slug) WHERE deleted_at IS NULL;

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
    object_type text NOT NULL CHECK (object_type IN ('product', 'price', 'meter', 'allowance', 'grant', 'merchant', 'messages', 'psp', 'custodian', 'controls')),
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
    created_at timestamptz NOT NULL DEFAULT now(),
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
    event_store_attached_at timestamptz,
    PRIMARY KEY (singleton),
    CHECK ((event_store_id IS NULL) = (event_store_attached_at IS NULL))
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
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT psps_id_rail_key UNIQUE (merchant_id, id, rail),
    CONSTRAINT psps_nonempty_check CHECK (btrim(key) <> '' AND btrim(account_id) <> ''),
    CONSTRAINT psps_environment_check CHECK (CASE WHEN rail = 'solana' THEN environment IN ('mainnet', 'devnet', 'testnet') ELSE environment IN ('live', 'test', 'sandbox') END)
);
COMMENT ON TABLE billing.psps IS 'A merchant''s accounts at payment providers (PSPs), one per account on a rail (NMI, Stripe, CCBill, Solana); payments and subscriptions name theirs, and an NMI or Stripe PSP''s own card vault is a custodian bound to it. Settings and credentials stay in the merchant''s configuration.';
COMMENT ON COLUMN billing.psps.key IS 'The merchant''s name for the PSP, its document key; one current PSP holds a key.';
COMMENT ON COLUMN billing.psps.account_id IS 'Declared account on the rail (Stripe acct_, NMI gateway id, CCBill account-subaccount, Solana signer address).';
COMMENT ON COLUMN billing.psps.credential_fingerprint IS 'HMAC-SHA256, under a Vault-held key, of the credential naming the account; cleared on archive.';
COMMENT ON COLUMN billing.psps.credential_duplicate_at IS 'When another live PSP on the rail was found declaring the same account; the PSP stays disarmed until archived or given its own.';
COMMENT ON COLUMN billing.psps.superseded_at IS 'When the key was found naming another account; the PSP then drains like an archived one.';
COMMENT ON COLUMN billing.psps.live IS 'Moves real money; a PSP''s identity is (rail, live, account_id).';
COMMENT ON COLUMN billing.psps.webhook_digest IS 'SHA-256 of the Stripe API version, event types and URL the managed endpoint was last settled at.';

CREATE INDEX psps_environment_rail_created_at_id_idx ON billing.psps (merchant_id, environment, rail, created_at DESC, id DESC);
CREATE UNIQUE INDEX psps_key_key ON billing.psps (merchant_id, lower(key)) WHERE superseded_at IS NULL;
CREATE UNIQUE INDEX psps_live_credential_fingerprint_key ON billing.psps (rail, environment, credential_fingerprint)
    WHERE credential_duplicate_at IS NULL AND credential_fingerprint IS NOT NULL;
CREATE UNIQUE INDEX psps_rail_live_account_id_key ON billing.psps (rail, live, account_id);

CREATE TABLE billing.custodians (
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
    CONSTRAINT custodians_id_kind_key UNIQUE (merchant_id, id, kind),
    CONSTRAINT custodians_id_psp_id_key UNIQUE (merchant_id, id, psp_id),
    CONSTRAINT custodians_psp_id_key UNIQUE (merchant_id, psp_id),
    CONSTRAINT custodians_psp_id_kind_fkey FOREIGN KEY (merchant_id, psp_id, kind) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    -- A PSP's own vault is bound to its PSP, whose row names it; a neutral
    -- vault is declared by key and bound to none.
    CONSTRAINT custodians_binding_check CHECK (CASE WHEN kind IN ('nmi', 'stripe')
        THEN psp_id IS NOT NULL AND key IS NULL AND environment IS NULL AND account_id IS NULL
        ELSE psp_id IS NULL AND key IS NOT NULL AND environment IS NOT NULL AND account_id IS NOT NULL END),
    CONSTRAINT custodians_nonempty_check CHECK (btrim(key) <> '' AND btrim(account_id) <> '')
);
COMMENT ON TABLE billing.custodians IS 'Card vaults, one row per vault account; every saved card names one. A PSP''s own vault (NMI''s customer vault, a Stripe account''s customers) is created with its PSP and bound to it: only that PSP charges its cards. A neutral vault (Basis Theory, Hyperswitch, the merchant''s partition of the platform vault) is declared by key and its cards can be charged by any of the merchant''s PSPs it reaches. A vault account belongs to one merchant only; settings and credentials stay in the merchant''s configuration.';
COMMENT ON COLUMN billing.custodians.psp_id IS 'The PSP whose own vault this is; NULL for a neutral vault.';
COMMENT ON COLUMN billing.custodians.key IS 'Manifest key (merchants.<slug>.custodians.<key>) that PSP entries reference; NULL for a PSP''s own vault.';
COMMENT ON COLUMN billing.custodians.kind IS 'nmi and stripe are a PSP''s own vault; platform is the deployment''s; the others are the merchant''s vendor accounts.';
COMMENT ON COLUMN billing.custodians.account_id IS 'The vendor''s declared tenant id; <tenant id>/<merchant id> for platform; NULL for a PSP''s own vault.';

CREATE UNIQUE INDEX custodians_key_key ON billing.custodians (merchant_id, lower(key));
CREATE UNIQUE INDEX custodians_kind_environment_account_id_key ON billing.custodians (kind, environment, account_id);

CREATE TABLE billing.psp_refresh_watermarks (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id uuid NOT NULL,
    event_domain text NOT NULL CHECK (event_domain IN ('events', 'applied_events', 'completed_events', 'history', 'history_rows', 'transactions', 'roster')),
    watermark_at timestamptz NOT NULL,
    rows_read integer CHECK (rows_read >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, psp_id, event_domain),
    CONSTRAINT psp_refresh_watermarks_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.psp_refresh_watermarks IS 'How far OpenRails has read each PSP''s records, one cursor per kind of read (events, history, daily transactions...); a failed or partial read never moves one.';
COMMENT ON COLUMN billing.psp_refresh_watermarks.event_domain IS 'What watermark_at marks: provider-window progress (events, applied_events, completed_events), history read depth (history, history_rows), the daily transaction read, or the last walk of the live roster.';
COMMENT ON COLUMN billing.psp_refresh_watermarks.rows_read IS 'Transactions the latest daily read answered (transactions only).';

CREATE TABLE billing.psp_sync_state (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id uuid,
    custodian_id uuid,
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
    CONSTRAINT psp_sync_state_source_key UNIQUE NULLS NOT DISTINCT (merchant_id, psp_id, custodian_id),
    CONSTRAINT psp_sync_state_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT psp_sync_state_custodian_id_fkey FOREIGN KEY (merchant_id, custodian_id) REFERENCES billing.custodians (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT psp_sync_state_source_check CHECK ((psp_id IS NULL) <> (custodian_id IS NULL)),
    CONSTRAINT psp_sync_state_custodian_check CHECK (custodian_id IS NULL
        OR (read_at IS NULL AND failed_at IS NULL AND stale_since IS NULL AND caught_up_at IS NULL AND last_pull_at IS NULL)),
    CONSTRAINT psp_sync_state_failing_check CHECK ((failing_since IS NULL) = (failure IS NULL) AND (failed_at IS NULL) = (failure IS NULL)
        AND failed_at >= failing_since),
    CONSTRAINT psp_sync_state_notified_check CHECK (notified_at IS NULL OR stale_since IS NOT NULL),
    CONSTRAINT psp_sync_state_caught_up_check CHECK ((caught_up_at IS NULL) = (catch_up IS NULL))
);
COMMENT ON TABLE billing.psp_sync_state IS 'Sync health of each PSP or card vault OpenRails hears from: its last read, webhook and pull, its read failures, and whether its data is stale. While stale, OpenRails draws no conclusion from its silence.';
COMMENT ON COLUMN billing.psp_sync_state.stale_since IS 'When the PSP''s record stopped being complete through now.';
COMMENT ON COLUMN billing.psp_sync_state.last_webhook_at IS 'The last verified webhook; silence is measured from it, else from created_at.';
COMMENT ON COLUMN billing.psp_sync_state.last_pull_at IS 'The last completed refresh pass, the drift gate''s previous pull.';

CREATE INDEX psp_sync_state_stale_idx ON billing.psp_sync_state (merchant_id, psp_id)
    WHERE stale_since IS NOT NULL;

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
    completion_sequence bigint,
    result text CHECK (result <> '' AND octet_length(result) <= 2048),
    import_record_ids uuid[],
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT destructive_actions_admission_sequence_key UNIQUE (admission_sequence),
    CONSTRAINT destructive_actions_import_record_ids_check CHECK (import_record_ids IS NULL OR (kind = 'erase_contact' AND cardinality(import_record_ids) > 0)),
    CONSTRAINT destructive_actions_lifecycle_check CHECK (
        (state = 'reserved' AND started_at IS NULL AND finished_at IS NULL)
        OR (state IN ('started', 'uncertain') AND started_at IS NOT NULL AND finished_at IS NULL)
        OR (state = 'succeeded' AND started_at IS NOT NULL AND finished_at IS NOT NULL AND completion_sequence IS NOT NULL)
        OR (state = 'no_effect' AND finished_at IS NOT NULL)
    )
);
COMMENT ON TABLE billing.destructive_actions IS 'The record of each destructive command admitted (refund, cancellation, card removal, revocation, write-off, catalog change...): who asked, on what, and how it ended. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.destructive_actions.origin IS 'Who asked: staff, the in-process host, or named automation. Every origin spends the destructive-action quotas.';
COMMENT ON COLUMN billing.destructive_actions.import_record_ids IS 'An erasure''s: the unmatched import records naming the customer''s email when it was admitted, which it scrubs when it runs.';

CREATE INDEX destructive_actions_completion_sequence_idx ON billing.destructive_actions (completion_sequence)
    WHERE completion_sequence IS NOT NULL;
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
 IF OLD.completion_sequence IS NOT NULL AND NEW.completion_sequence IS DISTINCT FROM OLD.completion_sequence THEN
   RAISE EXCEPTION 'destructive action outcome order is immutable' USING ERRCODE='23514';
 END IF;
 IF NEW.state<>'succeeded' AND NEW.completion_sequence IS NOT NULL THEN
   RAISE EXCEPTION 'only successful actions have a completion sequence' USING ERRCODE='23514';
 END IF;
 IF OLD.state <> 'reserved' AND NEW.state='reserved' THEN
   RAISE EXCEPTION 'destructive action cannot be unstarted' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END; $$;

CREATE TRIGGER destructive_actions_immutable BEFORE UPDATE ON billing.destructive_actions
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('state', 'started_at', 'finished_at', 'completion_sequence', 'result');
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

CREATE INDEX customers_id_idx ON billing.customers (id, merchant_id);

-- The built-in notifier's contacts: what imports and verified sign-in claims
-- report of the customers no live directory names.
CREATE TABLE billing.notifier_contacts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    email text CHECK (email = btrim(email) AND email <> '' AND octet_length(email) <= 320),
    display_name text CHECK (display_name = btrim(display_name) AND display_name <> '' AND octet_length(display_name) <= 256),
    user_name text CHECK (user_name = btrim(user_name) AND user_name <> '' AND octet_length(user_name) <= 256),
    reported_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id),
    CONSTRAINT notifier_contacts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id)
);
COMMENT ON TABLE billing.notifier_contacts IS 'The built-in notifier''s contact for a customer: what the merchant''s import or the customer''s verified sign-in reported, for the customers no live directory names. An erased contact is a row with no values, dated by its erasure.';
COMMENT ON COLUMN billing.notifier_contacts.reported_at IS 'The date of the last report: an import''s as_of, the sign-in claims'' or an erasure''s arrival. Undated claims leave this NULL.';
COMMENT ON COLUMN billing.notifier_contacts.updated_at IS 'The last write to the contact.';

CREATE INDEX notifier_contacts_email_idx ON billing.notifier_contacts (merchant_id, lower(email))
    WHERE email IS NOT NULL;

CREATE TABLE billing.psp_customers (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    remote_customer_ref text NOT NULL CHECK (btrim(remote_customer_ref) <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT psp_customers_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT psp_customers_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.psp_customers IS 'A customer''s own customer record at a PSP (e.g. a Stripe cus_ id), one row per customer and PSP; two PSPs on the same rail keep separate records.';
COMMENT ON COLUMN billing.psp_customers.remote_customer_ref IS 'The PSP''s customer id (Stripe cus_), unique only within that PSP.';

CREATE UNIQUE INDEX psp_customers_customer_id_psp_id_key ON billing.psp_customers (merchant_id, customer_id, psp_id);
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

CREATE INDEX products_created_at_id_idx ON billing.products (merchant_id, created_at DESC, id DESC);
CREATE INDEX products_entitlements_idx ON billing.products USING gin (entitlements) WITH (fastupdate = off);
-- A unit has one list price per currency: its one live pay-any-amount product there.
CREATE UNIQUE INDEX products_unit_list_price_key ON billing.products (merchant_id, (credit_grant ->> 'currency'), (credit_grant -> 'unit_price' ->> 'currency'))
    WHERE deleted_at IS NULL AND NOT archived AND COALESCE((credit_grant ->> 'from_payment')::boolean, false);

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
    usage_period_anchor text CHECK (usage_period_anchor IN ('calendar', 'subscription', 'first_use')),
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
        (usage_period_interval IS NULL) = (usage_period_anchor IS NULL)
        AND (usage_period_interval IS NULL) = (usage_period_kind IS NULL)
        AND (usage_period_kind = 'fixed' OR usage_period_anchor = 'calendar' AND usage_period_interval !~ 'month')
        AND (usage_period_interval <> 'billing_period' OR usage_period_kind = 'fixed' AND usage_period_anchor = 'calendar')),
    CONSTRAINT catalog_allowances_rated_spend_check CHECK (NOT rated_spend OR usage_period_anchor IS DISTINCT FROM 'first_use'),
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
COMMENT ON COLUMN billing.catalog_allowances.levels IS 'In order, each {tier} or {entitlement} with its amount and optional max_rollover_amount and min_rollover_amount, in the amount''s units: the last one a customer qualifies for gives its amount, else the base.';
COMMENT ON COLUMN billing.catalog_allowances.usage_period_interval IS 'How often it resets, in words (1 minute, 5 hours, 1 month) or billing_period; NULL never resets.';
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
    tier text NOT NULL CHECK (tier = '' OR octet_length(tier) BETWEEN 1 AND 64 AND tier = btrim(tier)),
    entitlements text[] COLLATE "C" NOT NULL CHECK (cardinality(entitlements) <= 10000 AND billing.entitlement_keys_valid(entitlements)),
    revision bigint NOT NULL DEFAULT 1 CHECK (revision >= 1),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, tier)
);
COMMENT ON TABLE billing.catalog_grants IS 'Entitlement keys a merchant grants without a product: to every customer, or to one trust tier''s customers.';
COMMENT ON COLUMN billing.catalog_grants.tier IS 'The trust tier granted; '''' grants every customer, one with no customers row included.';
COMMENT ON COLUMN billing.catalog_grants.entitlements IS 'The keys granted, in byte order.';

CREATE INDEX catalog_grants_entitlements_idx ON billing.catalog_grants USING gin (entitlements) WITH (fastupdate = off);

CREATE TABLE billing.catalog_grant_versions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    tier text NOT NULL,
    revision bigint NOT NULL CHECK (revision >= 1),
    entitlements text[] COLLATE "C" NOT NULL,
    effective_from timestamptz NOT NULL,
    PRIMARY KEY (merchant_id, tier, revision),
    CONSTRAINT catalog_grant_versions_tier_fkey FOREIGN KEY (merchant_id, tier) REFERENCES billing.catalog_grants (merchant_id, tier) ON DELETE CASCADE
);
COMMENT ON TABLE billing.catalog_grant_versions IS 'Each revision of a catalog grant: the keys it granted from effective_from until the next. Allowance levels read the grants in force at each use, so a grant applies from when it was made, never before. Retention: permanent, never pruned.';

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
    custodian_id uuid NOT NULL,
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
    card_change_source text CHECK (card_change_source IN ('customer_edit', 'stripe_updater', 'nmi_acu', 'basis_theory_updater', 'hyperswitch_updater', 'network_token', 'provider_read')),
    version bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT payment_methods_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    -- custodian and psp_id are the custodian row's kind and PSP: a card in a
    -- PSP's own vault names that PSP, one in a neutral vault none.
    CONSTRAINT payment_methods_custodian_id_custodian_fkey FOREIGN KEY (merchant_id, custodian_id, custodian) REFERENCES billing.custodians (merchant_id, id, kind) ON DELETE RESTRICT,
    CONSTRAINT payment_methods_custodian_id_psp_id_fkey FOREIGN KEY (merchant_id, custodian_id, psp_id) REFERENCES billing.custodians (merchant_id, id, psp_id) ON DELETE RESTRICT,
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
    CONSTRAINT payment_methods_card_change_check CHECK ((card_changed_at IS NULL) = (card_change_source IS NULL))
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
COMMENT ON COLUMN billing.payment_methods.card_change_source IS 'Who reported that change; provider_read is OpenRails reading the holder.';
COMMENT ON COLUMN billing.payment_methods.version IS 'Counts the card''s changes and advices (closed, contact cardholder): what a decision computed on the card compares.';

CREATE UNIQUE INDEX payment_methods_custodian_instrument_key ON billing.payment_methods (merchant_id, custodian_id, rail_customer_ref, rail_method_ref) NULLS NOT DISTINCT
    WHERE rail_customer_ref IS NOT NULL OR rail_method_ref IS NOT NULL;
CREATE INDEX payment_methods_custodian_id_network_token_id_idx ON billing.payment_methods (merchant_id, custodian_id, network_token_id)
    WHERE network_token_id IS NOT NULL;
CREATE INDEX payment_methods_custodian_id_rail_method_ref_idx ON billing.payment_methods (merchant_id, custodian_id, rail_method_ref);
CREATE INDEX payment_methods_customer_id_created_at_id_idx ON billing.payment_methods (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX payment_methods_fingerprint_idx ON billing.payment_methods (merchant_id, fingerprint)
    WHERE fingerprint IS NOT NULL;
CREATE INDEX payment_methods_psp_id_refs_idx ON billing.payment_methods (merchant_id, psp_id, rail_customer_ref, rail_method_ref)
    WHERE psp_id IS NOT NULL;
CREATE INDEX payment_methods_rail_rail_method_ref_idx ON billing.payment_methods (rail, rail_method_ref);
CREATE INDEX payment_methods_replaced_by_id_idx ON billing.payment_methods (merchant_id, replaced_by_id)
    WHERE replaced_by_id IS NOT NULL;
CREATE INDEX payment_methods_requires_action_idx ON billing.payment_methods (merchant_id, created_at)
    WHERE status = 'requires_action';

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

CREATE TABLE billing.wallets (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    balance bigint NOT NULL DEFAULT 0 CHECK (balance >= 0),
    opened_at timestamptz,
    low_alerted_at timestamptz,
    depleted_alerted_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT wallets_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT wallets_opened_check CHECK (opened_at IS NOT NULL OR balance = 0),
    CONSTRAINT wallets_currency_unit_check CHECK (currency NOT IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR'))
);
COMMENT ON TABLE billing.wallets IS 'A customer''s wallet in one of the merchant''s units, never a real currency (real currency lives only in receivables), read in one row on the admission path: what its grants hold, when it opened and its low-balance alerts. Its first movement opens it.';
COMMENT ON COLUMN billing.wallets.balance IS 'Its grants'' remaining amounts: the ending_balance of its latest wallet_transactions row. Moved only by balance.Post with each transaction.';
COMMENT ON COLUMN billing.wallets.opened_at IS 'When the customer first held the unit, NULL before.';
COMMENT ON COLUMN billing.wallets.low_alerted_at IS 'When its low-balance alert was told, the balance at or under its low line; NULL while armed: back above the line, or its line changed.';
COMMENT ON COLUMN billing.wallets.depleted_alerted_at IS 'When its depleted alert was told, nothing left to spend; NULL while armed: spending capacity back.';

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

-- A wallet carries its balance: it is never deleted, and neither its key nor
-- when it opened changes.
CREATE FUNCTION billing.guard_wallet() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR (NEW.merchant_id, NEW.customer_id, NEW.currency) IS DISTINCT FROM (OLD.merchant_id, OLD.customer_id, OLD.currency)
       OR OLD.opened_at IS NOT NULL AND NEW.opened_at IS DISTINCT FROM OLD.opened_at THEN
        RAISE EXCEPTION 'wallet facts in % cannot be rewritten', TG_TABLE_NAME USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_wallet BEFORE DELETE OR UPDATE ON billing.wallets
    FOR EACH ROW EXECUTE FUNCTION billing.guard_wallet();
CREATE TRIGGER immutable_wallets_truncate BEFORE TRUNCATE ON billing.wallets
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.receivables (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    currency text NOT NULL,
    amount_due bigint NOT NULL DEFAULT 0 CHECK (amount_due >= 0),
    billing_mode text CHECK (billing_mode IN ('prepaid', 'arrears')),
    credit_limit bigint CHECK (credit_limit >= 0),
    assigned_tier text CHECK (assigned_tier <> ''),
    earned_tier text CHECK (earned_tier <> ''),
    tier_next_at timestamptz,
    tier_rules_generation bigint CHECK (tier_rules_generation >= 0),
    usage_billing_anchor timestamptz,
    usage_next_bill_at timestamptz,
    usage_period_starts_at timestamptz,
    usage_minimum_invoice_amount bigint CHECK (usage_minimum_invoice_amount >= 0),
    usage_due_at timestamptz,
    due_alert_amount bigint CHECK (due_alert_amount >= 0),
    due_alerted_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT receivables_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT receivables_currency_registry_check CHECK (
        currency IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR'))
);
COMMENT ON TABLE billing.receivables IS 'What a customer owes in one registry currency (never a merchant''s unit) and the terms it is billed on: its billing mode and credit line, its trust tier, its arrears billing schedule and its amount-due alert. Any writer opens it with the defaults.';
COMMENT ON COLUMN billing.receivables.amount_due IS 'What the customer''s usage invoices leave due: the sum of total - amount_paid over its draft, open and uncollectible usage invoices in the currency, moved in the transaction that changes one.';
COMMENT ON COLUMN billing.receivables.billing_mode IS 'Prepaid or billed in arrears; NULL until a settings write chooses it, read as prepaid.';
COMMENT ON COLUMN billing.receivables.credit_limit IS 'The customer''s own arrears credit line, 0 allowing no arrears; NULL follows its billing policy''s cap, else the merchant''s usage terms.';
COMMENT ON COLUMN billing.receivables.assigned_tier IS 'The trust tier staff assigned; NULL for none.';
COMMENT ON COLUMN billing.receivables.earned_tier IS 'The last tier earned under the merchant''s rules; it serves while a refresh is due. NULL until first computed.';
COMMENT ON COLUMN billing.receivables.tier_next_at IS 'When the earned tier is next evaluated: its next age threshold, or when a refresh fell due. Set with no earned tier, its first evaluation is pending.';
COMMENT ON COLUMN billing.receivables.tier_rules_generation IS 'The merchants.tier_rules_generation earned_tier was computed under; NULL until first computed.';
COMMENT ON COLUMN billing.receivables.usage_billing_anchor IS 'The customer''s own monthly UTC anchor of a usage-billed currency''s pricing and invoicing; NULL follows the merchant''s billing_day as it is when read. Threshold payments never move it.';
COMMENT ON COLUMN billing.receivables.usage_next_bill_at IS 'The next monthly usage bill, past until its check runs; NULL while nothing is pending.';
COMMENT ON COLUMN billing.receivables.usage_period_starts_at IS 'Start of the usage pricing period its next bill ends: set when the receivable enrolls and when a scheduled bill runs, so a changed billing day moves periods only from the next bill.';
COMMENT ON COLUMN billing.receivables.usage_due_at IS 'When the receivable is next checked for billing: its bill date, unless a threshold or a reopened debt pulled it to then. NULL while nothing is pending.';
COMMENT ON COLUMN billing.receivables.due_alert_amount IS 'The customer''s own amount-due alert line; NULL inherits the merchant''s, and 0 turns it off.';
COMMENT ON COLUMN billing.receivables.due_alerted_at IS 'When its amount-due alert was told, amount_due at or over its line; NULL while armed: back under the line, or its line changed.';

CREATE INDEX receivables_tier_next_at_idx ON billing.receivables (merchant_id, tier_next_at)
    WHERE tier_next_at IS NOT NULL;
CREATE INDEX receivables_tier_rules_generation_idx ON billing.receivables (merchant_id, tier_rules_generation)
    WHERE tier_rules_generation IS NOT NULL;
CREATE INDEX receivables_usage_due_at_idx ON billing.receivables (usage_due_at, merchant_id, customer_id, currency)
    WHERE usage_due_at IS NOT NULL;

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

CREATE TABLE billing.tier_changes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    currency text NOT NULL,
    changed_at timestamptz NOT NULL,
    assigned_tier text CHECK (assigned_tier <> ''),
    earned_tier text CHECK (earned_tier <> ''),
    PRIMARY KEY (merchant_id, customer_id, currency, changed_at),
    CONSTRAINT tier_changes_receivable_fkey FOREIGN KEY (merchant_id, customer_id, currency) REFERENCES billing.receivables (merchant_id, customer_id, currency) ON DELETE CASCADE
);
COMMENT ON TABLE billing.tier_changes IS 'A change to a customer''s trust tiers in one currency: the tier staff assigned and the tier it earned, as its receivable held them from changed_at on. Written by the statement that changes them; allowance levels read the tiers in force at each use. Retention: permanent, never pruned.';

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
    cancel_type text,
    provider_order_ref text CHECK (provider_order_ref <> ''),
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
    unverified_reason text,
    provider_ended_at timestamptz,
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
    CONSTRAINT subscriptions_canceled_has_type_check CHECK (status <> 'canceled' OR cancel_type IS NOT NULL),
    CONSTRAINT subscriptions_past_due_has_period_end_check CHECK (status <> 'past_due' OR current_period_ends_at IS NOT NULL),
    CHECK (status IN ('pending', 'active', 'past_due', 'awaiting_method', 'canceled', 'unverified')),
    CONSTRAINT subscriptions_stop_pending_canceled_check CHECK (status = 'canceled' OR deletion_scheduled_at IS NULL),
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
    CHECK (cancel_type IN ('user', 'merchant', 'expired', 'chargeback', 'upgrade', 'provider', 'abandoned', 'unknown')),
    CHECK (access_duration_hours_snapshot IS NULL OR access_duration_hours_snapshot > 0),
    CONSTRAINT subscriptions_provider_access_choice_check CHECK (NOT provider_access_default_snapshot OR access_duration_hours_snapshot IS NULL),
    CONSTRAINT subscriptions_unverified_reason_check
        CHECK ((status = 'unverified') = (unverified_reason IS NOT NULL) AND (unverified_reason IS NULL OR unverified_reason IN ('awaiting_provider', 'unconfirmed'))),
    CONSTRAINT subscriptions_provider_ended_canceled_check CHECK (status = 'canceled' OR provider_ended_at IS NULL),
    CONSTRAINT subscriptions_started_check CHECK (started_at IS NOT NULL OR provider_read_at IS NULL)
);
COMMENT ON TABLE billing.subscriptions IS 'Customers'' subscriptions to recurring prices, whether OpenRails or the PSP runs the billing: status, current period, card and how it ended. A dunning case lives on its renewal invoice (invoices.dunning_*).';
COMMENT ON COLUMN billing.subscriptions.price_id IS 'What the subscription bills. NULL on a provider-run subscription its source did not know the price of: it adds no MRR until its provider''s record or a later book states the price.';
COMMENT ON COLUMN billing.subscriptions.product_id IS 'Denormalized product ID for efficient user+product lookups without joining prices';
COMMENT ON COLUMN billing.subscriptions.status IS 'Local lifecycle, answering one question: will we attempt to rebill? pending = not started; active/past_due/awaiting_method = yes; unverified = the provider must tell us; canceled = never again, with cancel_type saying why. Provider vocabulary is mapped onto this set at the boundary.';
COMMENT ON COLUMN billing.subscriptions.payment_method_id IS 'The subscription''s own card. NULL on a priced card subscription (NMI, or Stripe collected by OpenRails) follows its customer''s default card.';
COMMENT ON COLUMN billing.subscriptions.card_subscription IS 'Whether a saved card OpenRails chooses pays it: an NMI subscription, or a Stripe one OpenRails collects. Written once, at insert, from its rail and collection policy; with a price and no card of its own, it charges its customer''s default card.';
COMMENT ON COLUMN billing.subscriptions.canceled_at IS 'When the cancel was decided; NULL on a canceled subscription whose source did not record when (an import). ended_at is when its access ends or ended.';
COMMENT ON COLUMN billing.subscriptions.cancel_type IS 'Why a canceled subscription ended: user or merchant (a decided cancel), chargeback, expired (a failed payment: dunning spent, a non-recoverable decline, or a lapse), provider (its provider ended it, saying no more), abandoned (its first payment never completed), upgrade, or unknown (its source recorded the end, not why; a provider read refines it).';
COMMENT ON COLUMN billing.subscriptions.tier_group IS 'Its product''s tier group, written with it by every write that moves its product, status or deletion (and by a product''s regrouping). Backs subscriptions_customer_id_tier_group_key: one live engine-owned subscription per (customer, tier group). Regrouping is refused while the product has a live plan change.';
COMMENT ON COLUMN billing.subscriptions.deletion_scheduled_at IS 'Set while the provider schedule of a canceled subscription may still bill: from the local cancel until its stop intent verifies the schedule gone. Holds the customer''s product and tier-group slot. On NMI it is also when the deferred delete runs.';
COMMENT ON COLUMN billing.subscriptions.psp_id IS 'The PSP account the subscription is on: a provider-run one''s, which runs its renewals; an OpenRails-run one''s, which its renewals charge through, the account its recurring agreement''s references belong to (a card a PSP''s own vault holds is that PSP''s). Its customer''s next card storing moves an OpenRails-run one on a merchant-vault card to the merchant''s preferred PSP that can charge it, with its open renewal invoices. Required.';
COMMENT ON COLUMN billing.subscriptions.tier_change_receipt IS 'On a Solana subscription a confirmed plan change replaced: the change''s transaction signature, target price, new subscription and the answer the customer got (models.SolanaTierChangeReceipt), answered again to a retried confirmation of the same transaction. NULL otherwise.';
COMMENT ON COLUMN billing.subscriptions.provider_order_ref IS 'On an NMI schedule OpenRails enrolled: the order its first sale carried (intents.NMIEnrollmentOrder), by which an NMI event that names the order and not yet the schedule finds it. NULL for every other subscription.';
COMMENT ON COLUMN billing.subscriptions.row_version IS 'Moves when a column UpdateSubscriptionAt writes back changes: every such write adds one, and a full-row write is refused once it has moved past its read; a staff cancel''s command is keyed by it (a re-cancel after a resume is a new command) and runs while the lifecycle staff read stands. The cancel and expiry notices are keyed by the version their decision wrote. The pending change and the terms are not written back and their readers re-check them under the row lock; provider_read_at, checkout_session_id, rail_state, tier_change_receipt and a respelling of the same provider id decide nothing: those writes leave it.';
COMMENT ON COLUMN billing.subscriptions.deleted_at IS 'Soft delete: set, the row is invisible to every live read. Set by `openrails prune`.';
COMMENT ON COLUMN billing.subscriptions.access_duration_hours_snapshot IS 'Access duration accepted for the current paid phase in hours; NULL means no scheduled expiry. Retained independently of repricing.';
COMMENT ON COLUMN billing.subscriptions.quantity IS 'Seats of a per-seat price: renewals bill the unit price times this. NULL unless the price is sold per seat; only an engine-owned NMI or Stripe subscription has seats.';
COMMENT ON COLUMN billing.subscriptions.provider_access_default_snapshot IS 'The accepted access choice for this phase: verified provider service-period end, otherwise the explicit access_duration_hours_snapshot. Existing accepted windows are never inferred to be defaults.';
COMMENT ON COLUMN billing.subscriptions.rail_subscription_key IS 'rail_subscription_id as an identity (billing.rail_subscription_key): every lookup by provider id matches it. A provider contact matching it spelled otherwise rewrites rail_subscription_id to the provider''s spelling.';
COMMENT ON COLUMN billing.subscriptions.checkout_session_id IS 'The checkout session whose payment created the subscription, kept by a membership that replaces it; NULL for one imported or started at its provider.';
COMMENT ON COLUMN billing.subscriptions.unverified_reason IS 'Why an unverified subscription is: awaiting_provider (no read of its provider since it became unverified: our record is stale) or unconfirmed (its provider was read and could not tell). NULL unless unverified.';
COMMENT ON COLUMN billing.subscriptions.provider_ended_at IS 'When OpenRails ended the subscription at its provider ahead of its paid period''s end: a Stripe subscription canceled while not paid up, or found delinquent when its cancel is sent, is ended at once, which stops the retries of its open invoice. Set, the cancel is final; access still runs to ended_at. NULL otherwise.';
COMMENT ON COLUMN billing.subscriptions.started_at IS 'When it began: as its provider states it, else the earliest evidence OpenRails holds (its period, a charge, its cancel decision, its end, its record). NULL only while no read of its provider has settled it (an import awaiting its first read).';
COMMENT ON COLUMN billing.subscriptions.current_period_starts_at IS 'When the current period began; NULL with current_period_ends_at set when no source recorded it (an import knows the paid-through, not the paid cycle''s start). Its cycle is its price''s.';
COMMENT ON COLUMN billing.subscriptions.ended_at IS 'When it ended or ends: as its provider or book states it, else the last evidence that it was live (a charge of it, its cancel decision, its start). NULL on a canceled row only while no read of its provider has settled it.';
COMMENT ON COLUMN billing.subscriptions.provider_read_at IS 'When a read of its provider last settled the subscription: a webhook''s or verification''s converge, or a pull''s decision. Set, an import no longer changes its end; NULL, none has (an imported row awaiting its first read).';
COMMENT ON COLUMN billing.subscriptions.terms_source IS 'With the other terms_ columns, the recurring terms a provider-run subscription''s provider last stated (NULL without; an engine-run one bills its price): from terms_due_at, each cycle bills terms_amount in terms_currency for all its seats on terms_price_id, every terms_cadence_hours or terms_cadence_months counted from terms_anchor_at (terms_due_at, or the day a calendar cadence keeps). terms_source is what accepted them (order:<invoice>, the provider''s record, a renewal, an upgrade). The terms they replaced are terms changes; the terms in force at a due are the earliest terms change taking effect after it, else these.';
COMMENT ON COLUMN billing.subscriptions.rail_state IS 'What its rail needs beyond rail_subscription_id: a Solana subscription''s subscriber wallet (subscriber_wallet) and its plan''s creation time when it subscribed (plan_created_at, which a plan recreated at the same address no longer matches). Its plan, owner, treasury and mint are its price''s Solana binding; its rail_subscription_id is the subscription''s program account.';
COMMENT ON COLUMN billing.subscriptions.pending_price_id IS 'With the other pending_ columns, a customer''s or staff''s price or seat change waiting for the subscription''s first renewal on or after pending_effective_at (pending_quantity NULL keeps the seats), scheduled at pending_at. It applies only while the subscription still bills pending_from_price_id. Scheduling, canceling and applying it are pending_change subscription changes. A price migration''s moves are its rule''s, never here.';

CREATE INDEX subscriptions_canceled_at_id_idx ON billing.subscriptions (merchant_id, canceled_at DESC, id DESC)
    WHERE deleted_at IS NULL AND canceled_at IS NOT NULL;
CREATE INDEX subscriptions_canceled_at_idx ON billing.subscriptions (merchant_id, canceled_at)
    WHERE canceled_at IS NOT NULL;
CREATE INDEX subscriptions_checkout_session_id_idx ON billing.subscriptions (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;
CREATE INDEX subscriptions_created_at_id_idx ON billing.subscriptions (merchant_id, created_at DESC, id DESC)
    WHERE deleted_at IS NULL;
-- Engine renewals coming due: a due one nothing schedules is admitted.
CREATE INDEX subscriptions_current_period_ends_at_engine_due_global_idx ON billing.subscriptions (current_period_ends_at, merchant_id)
    WHERE collection_policy = 'engine' AND status IN ('active', 'awaiting_method') AND deleted_at IS NULL;
CREATE INDEX subscriptions_current_period_ends_at_id_idx ON billing.subscriptions (merchant_id, current_period_ends_at, id)
    WHERE deleted_at IS NULL AND current_period_ends_at IS NOT NULL;
CREATE INDEX subscriptions_current_period_ends_at_period_overdue_idx ON billing.subscriptions (current_period_ends_at)
    WHERE status = 'active';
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
    WHERE collection_policy = 'engine' AND deleted_at IS NULL AND (status IN ('active', 'pending', 'past_due', 'awaiting_method', 'unverified') OR deletion_scheduled_at IS NOT NULL);
CREATE UNIQUE INDEX subscriptions_customer_id_tier_group_key ON billing.subscriptions (merchant_id, customer_id, tier_group)
    WHERE collection_policy = 'engine' AND tier_group IS NOT NULL AND deleted_at IS NULL AND (status IN ('active', 'pending', 'past_due', 'awaiting_method', 'unverified') OR deletion_scheduled_at IS NOT NULL);
CREATE INDEX subscriptions_destructive_scale_idx ON billing.subscriptions (merchant_id, customer_id, price_id)
    WHERE status IN ('active', 'past_due') AND deleted_at IS NULL;
CREATE INDEX subscriptions_ended_at_idx ON billing.subscriptions (merchant_id, ended_at)
    WHERE ended_at IS NOT NULL;
CREATE INDEX subscriptions_payment_method_id_current_period_ends_at_idx ON billing.subscriptions (merchant_id, payment_method_id, current_period_ends_at)
    WHERE deleted_at IS NULL AND payment_method_id IS NOT NULL AND status IN ('active', 'past_due', 'awaiting_method');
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
-- An NMI event naming its enrollment's order.
CREATE INDEX subscriptions_provider_order_ref_idx ON billing.subscriptions (merchant_id, psp_id, provider_order_ref)
    WHERE provider_order_ref IS NOT NULL;
CREATE INDEX subscriptions_psp_id_idx ON billing.subscriptions (merchant_id, psp_id);
CREATE UNIQUE INDEX subscriptions_psp_id_rail_subscription_key_key ON billing.subscriptions (merchant_id, psp_id, rail_subscription_key)
    WHERE rail_subscription_key IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX subscriptions_started_at_idx ON billing.subscriptions (merchant_id, started_at);
CREATE INDEX subscriptions_status_idx ON billing.subscriptions (merchant_id, status, current_period_ends_at)
    WHERE deleted_at IS NULL AND status <> 'canceled';
-- The subscriptions still waiting for their price or start, by PSP.
CREATE INDEX subscriptions_unknown_terms_idx ON billing.subscriptions (merchant_id, psp_id, started_at)
    WHERE deleted_at IS NULL AND (price_id IS NULL OR started_at IS NULL);

CREATE FUNCTION billing.preserve_subscription_collection_policy() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'billing', 'pg_catalog' AS $$
BEGIN
 IF NEW.collection_policy IS DISTINCT FROM OLD.collection_policy THEN
  RAISE EXCEPTION 'subscription collection policy is immutable' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END;
$$;

CREATE TRIGGER subscriptions_collection_policy_immutable BEFORE UPDATE OF collection_policy ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.preserve_subscription_collection_policy();

CREATE TABLE billing.subscription_changes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    occurred_at timestamptz NOT NULL DEFAULT now(),
    kind text NOT NULL,
    decision text,
    from_status text,
    to_status text,
    cancel_type text,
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
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_changes_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_changes_from_price_id_fkey FOREIGN KEY (merchant_id, from_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_changes_to_price_id_fkey FOREIGN KEY (merchant_id, to_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_changes_price_migration_id_fkey FOREIGN KEY (merchant_id, price_migration_id) REFERENCES billing.price_migrations (merchant_id, id) ON DELETE RESTRICT,
    CHECK (kind IN ('status', 'card_selection', 'default_card', 'access', 'price', 'renewal_missed', 'terms', 'price_migration_blocked', 'pending_change')),
    CONSTRAINT subscription_changes_status_check CHECK ((kind = 'status') = (to_status IS NOT NULL)),
    CONSTRAINT subscription_changes_price_check CHECK ((kind = 'price' OR kind = 'pending_change' AND to_due_at IS NOT NULL) = (to_price_id IS NOT NULL) AND (price_migration_id IS NULL OR kind IN ('price', 'price_migration_blocked'))),
    CONSTRAINT subscription_changes_price_migration_blocked_check CHECK (kind <> 'price_migration_blocked' OR (price_migration_id IS NOT NULL AND from_price_id IS NOT NULL
        AND decision IN ('rail_requires_user_action', 'target_price_missing_rail_config', 'rail_push_failed', 'price_change_currency_mismatch', 'price_change_target_archived',
            'calendar_change_unsupported', 'nmi_interval_mismatch', 'nmi_amount_not_cent_representable', 'nmi_named_plan', 'nmi_plan_payments_unknown', 'nmi_schedule_missing'))),
    CONSTRAINT subscription_changes_renewal_missed_check CHECK (kind <> 'renewal_missed' OR (from_current_period_ends_at IS NOT NULL
        AND decision IN ('provider_skipped', 'provider_stalled', 'provider_reversed', 'provider_unrecorded', 'schedule_gone'))),
    CONSTRAINT subscription_changes_terms_check CHECK ((kind = 'terms' OR kind = 'pending_change' AND to_price_id IS NOT NULL) = (to_due_at IS NOT NULL) AND (kind <> 'terms' OR num_nulls(from_source, from_price_id, from_amount,
        from_currency, from_cadence_hours, from_cadence_months, from_anchor_at, from_due_at) = 0 AND octet_length(from_source) BETWEEN 1 AND 512 AND from_amount > 0
        AND from_currency ~ '^[A-Z0-9]{3,12}$' AND from_cadence_hours >= 0 AND from_cadence_hours % 24 = 0 AND from_cadence_months BETWEEN 0 AND 1200
        AND (from_cadence_hours > 0) <> (from_cadence_months > 0) AND from_anchor_at <= from_due_at AND (from_cadence_months > 0 OR from_anchor_at = from_due_at))),
    CONSTRAINT subscription_changes_real_transition_check CHECK (
        kind <> 'status'
        OR from_status IS DISTINCT FROM to_status
        OR from_current_period_ends_at IS DISTINCT FROM to_current_period_ends_at
    ),
    CHECK (from_status IN ('pending', 'active', 'past_due', 'awaiting_method', 'canceled', 'unverified')),
    CHECK (to_status IN ('pending', 'active', 'past_due', 'awaiting_method', 'canceled', 'unverified')),
    CHECK (cancel_type IN ('user', 'merchant', 'expired', 'chargeback', 'upgrade', 'provider', 'abandoned', 'unknown'))
);
COMMENT ON TABLE billing.subscription_changes IS 'Append-only subscription change log, written by internal/subscriptionlog in the writer''s transaction: status and paid-period transitions (kind status; from_status NULL = row creation), a change of the card it renews on (kind card_selection: its own card; default_card: the customer''s default it follows), price changes (kind price; price_migration_id the migration that moved it), and a provider read''s shortening of access a book supplied (kind access: from_grace_ends_at the book''s end, NULL when open-ended; to_grace_ends_at the read''s), an NMI renewal decided missed (kind renewal_missed: from_current_period_ends_at its due, decision why; once per due), a price migration''s move that cannot be made (kind price_migration_blocked: price_migration_id the migration, from_price_id the price it stays on, decision why; once per migration), new provider terms (kind terms, written with them by observed.AcceptTerms: the from_ columns are the terms they replaced, in force until to_due_at, the first due of the new ones), and a pending change set or cleared (kind pending_change, written with it: decision scheduled, canceled or applied; a set one''s from_price_id, to_price_id, to_quantity and to_due_at are the subscription''s pending_ columns, reason a staff member''s). Before/after values are snapshots, not charging instructions. Retention: rows are deleted 25 months (761 days) after occurred_at, by the cleanup job only; terms and pending changes are permanent.';
COMMENT ON COLUMN billing.subscription_changes.cancel_type IS 'The subscription''s cancel_type at transition time (meaningful for to_status=canceled).';
COMMENT ON COLUMN billing.subscription_changes.occurred_at IS 'When the change was made: a subscription write''s by its writer''s clock (the subscription''s updated_at), an import''s at the instant it records; a default-card change when recorded.';

-- The cleanup's: every change but the permanent terms and pending changes.
CREATE INDEX subscription_changes_occurred_at_idx ON billing.subscription_changes (merchant_id, occurred_at) WHERE kind NOT IN ('terms', 'pending_change');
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
-- The destructive-action breaker counts customers' own cancels.
CREATE INDEX subscription_changes_customer_cancel_idx ON billing.subscription_changes (occurred_at, merchant_id)
    WHERE kind = 'status' AND to_status = 'canceled' AND origin = 'user';

CREATE TRIGGER immutable_subscription_changes BEFORE UPDATE ON billing.subscription_changes
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER retained_subscription_changes BEFORE DELETE ON billing.subscription_changes
    FOR EACH ROW EXECUTE FUNCTION billing.guard_retention_delete('occurred_at', '761 days');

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
);
COMMENT ON TABLE billing.psp_reads IS 'Subscriptions queued for a read of their PSP, one row each (after an import or roster pull, to resolve a schedule, on request, or while unverified); one job per PSP reads them and removes what a read settled.';
COMMENT ON COLUMN billing.psp_reads.reasons IS 'Why it waits, a set: a read answers them together, and one whose condition still holds (unverified) stays.';
COMMENT ON COLUMN billing.psp_reads.due_at IS 'When the row is next read: the earliest any reason asked, or after a failed read''s backoff.';
COMMENT ON COLUMN billing.psp_reads.attempts IS 'Reads made while the row was queued. A failed read backs off.';
COMMENT ON COLUMN billing.psp_reads.blocked_by IS 'The holding incident the read waits on (a PSP''s credentials): it is not read, and nothing polls it, until the incident closes.';
CREATE INDEX psp_reads_verification_due_idx ON billing.psp_reads (due_at, merchant_id, psp_id) WHERE 'unverified' = ANY(reasons) AND blocked_by IS NULL;
CREATE INDEX psp_reads_due_idx ON billing.psp_reads (merchant_id, psp_id, due_at, subscription_id);
CREATE INDEX psp_reads_blocked_by_idx ON billing.psp_reads (blocked_by, merchant_id, psp_id) WHERE blocked_by IS NOT NULL;

-- ---------------------------------------------------------------------------
-- Invoices, payments and access
-- ---------------------------------------------------------------------------

CREATE SEQUENCE billing.invoice_number_seq START WITH 1001 CACHE 64;
SELECT setval('billing.invoice_number_seq'::regclass, 1000);
COMMENT ON SEQUENCE billing.invoice_number_seq IS 'Source of invoices.number, one per schema, starting at 1001. A number is taken when an invoice completes; nextval never blocks and is not rolled back, so numbers may skip or arrive out of order. Unique per merchant by invoices_number_key. A restore raises it past the restored numbers.';

CREATE TABLE billing.checkout_sessions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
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
    operation_id uuid,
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
    PRIMARY KEY (merchant_id, id),
    UNIQUE (merchant_id, customer_id, id),
    FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    FOREIGN KEY (merchant_id, customer_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id),
    FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id),
    CONSTRAINT checkout_sessions_request_check CHECK ((idempotency_key IS NOT NULL) = (request_digest IS NOT NULL)),
    CONSTRAINT checkout_sessions_draft_check CHECK (
        (status = 'draft') = (draft_lines IS NOT NULL)
        AND (status = 'draft') = (currency IS NULL)
        AND (status = 'draft') = (total IS NULL)
        AND (status <> 'draft' OR (origin = 'customer' AND idempotency_key IS NULL AND lines_digest IS NULL
            AND operation_id IS NULL AND payment_id IS NULL AND pay_url_secret_hash IS NULL AND purchase_number IS NULL))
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
COMMENT ON TABLE billing.checkout_sessions IS 'A purchase in progress: a draft the customer edits (their cart, one per customer, priced on every read), then frozen terms once they start to pay. Settlement makes a paid invoice. Retention: a draft is deleted 30 days after its last change (expires_at); an expired session with no collection or payment is deleted 397 days after expiry; all other sessions are permanent.';
COMMENT ON COLUMN billing.checkout_sessions.draft_lines IS 'A draft''s lines, [{price_id, quantity, amount}] with quantity and amount optional; NULL once frozen into checkout_session_lines.';
COMMENT ON COLUMN billing.checkout_sessions.revision IS 'Counts a draft''s changes; a freeze names the revision its customer saw, and the session keeps it. 0 on a session created from lines.';
COMMENT ON COLUMN billing.checkout_sessions.expires_at IS 'A draft''s deletion, 30 days after its last change; an open session''s payment deadline.';
COMMENT ON COLUMN billing.checkout_sessions.created_at IS 'When the session was created; for one frozen from a draft, when it froze.';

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
CREATE INDEX checkout_sessions_expired_idx ON billing.checkout_sessions (merchant_id, expired_at)
    WHERE status = 'expired' AND payment_id IS NULL AND operation_id IS NULL;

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
    PRIMARY KEY (merchant_id, checkout_session_id, "position"),
    FOREIGN KEY (merchant_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, id) ON DELETE CASCADE,
    FOREIGN KEY (merchant_id, price_id, product_id) REFERENCES billing.prices (merchant_id, id, product_id),
    CONSTRAINT checkout_session_lines_claim_check CHECK ((claim_key IS NOT NULL) = (ownership = 'unique')),
    CONSTRAINT checkout_session_lines_access_check CHECK (NOT provider_access_default OR access_duration_hours IS NULL)
);
COMMENT ON TABLE billing.checkout_session_lines IS 'Frozen catalog terms copied to invoice lines at settlement. Retention: deleted with their checkout session.';

ALTER TABLE billing.subscriptions ADD CONSTRAINT subscriptions_checkout_session_id_fkey
    FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED;

-- invoices_operation_id_fkey references provider_intents and is added after it.
-- invoices_payment_id_fkey references payments and is added after it.
CREATE TABLE billing.invoices (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    origin text NOT NULL CHECK (origin IN ('checkout', 'merchant', 'subscription', 'usage')),
    status text NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    total bigint NOT NULL,
    number bigint CHECK (number >= 1),
    idempotency_key text CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    request_digest bytea,
    payment_method_id uuid,
    psp_id uuid,
    operation_id uuid,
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
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT invoices_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    CONSTRAINT invoices_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT invoices_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id),
    CONSTRAINT invoices_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id),
    CONSTRAINT invoices_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id),
    CONSTRAINT invoices_checkout_session_id_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED,
    -- The registry's currencies (internal/currency); every other code is a merchant's unit.
    CONSTRAINT invoices_paid_payment_check CHECK (status <> 'paid' OR total = 0 OR payment_id IS NOT NULL OR origin = 'usage' OR collection_owner <> 'engine'
        OR currency NOT IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR')),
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
        AND (amount_paid IS NULL OR amount_paid BETWEEN LEAST(total, 0) AND total)
        AND (status <> 'paid' OR amount_paid IS NULL OR amount_paid = total)
        AND (status <> 'draft' OR (origin = 'usage' AND number IS NULL AND next_collection_attempt_at IS NULL))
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
    CONSTRAINT invoices_paid_check CHECK ((status = 'paid') = (number IS NOT NULL AND completed_at IS NOT NULL)),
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
COMMENT ON COLUMN billing.invoices.status IS 'draft (a usage invoice still taking its period''s usage, issued at the period''s end), open (the bill awaits payment or its payment is in progress), paid (paid and fulfilled), void (withdrawn by the merchant, or a renewal its subscription''s end left unowed), uncollectible (a usage invoice the merchant wrote off; collecting it reopens it).';
COMMENT ON COLUMN billing.invoices.number IS 'The invoice number, taken from invoice_number_seq when the invoice completes; unique per merchant, not consecutive.';
COMMENT ON COLUMN billing.invoices.payment_method_id IS 'The card the latest attempt charged; a card the attempt saved from the customer''s token stays as evidence after it is removed.';
COMMENT ON COLUMN billing.invoices.operation_id IS 'The collection last started for the invoice.';
COMMENT ON COLUMN billing.invoices.payment_status IS 'The payment''s own status: requires_payment_method (none yet, or the last declined: last_payment_error), requires_action, processing or succeeded. A void invoice paid late is succeeded with its payment refunded.';
COMMENT ON COLUMN billing.invoices.pay_url_secret_hash IS 'sha256 of a merchant invoice''s pay URL secret, set once; the secret is never stored.';
COMMENT ON COLUMN billing.invoices.pay_url_expires_at IS 'When the pay URL stops working; the invoice stays open after it.';
COMMENT ON COLUMN billing.invoices.success_url IS 'Where a merchant invoice''s pay URL returns once paid.';
COMMENT ON COLUMN billing.invoices.due_at IS 'When a renewal is owed: its period''s start; a usage invoice''s issue plus the customer''s net terms (a draft''s: its period''s end). An open invoice past it is overdue.';
COMMENT ON COLUMN billing.invoices.amount_paid IS 'What of a usage invoice''s total is paid: the grants its postings drew, funding that repaid its owed, its payments and remittances; the total less what it still has due. Complete once it is the total.';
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
COMMENT ON CONSTRAINT invoices_paid_payment_check ON billing.invoices IS 'A paid invoice was paid by its payment, unless it was free, is a usage invoice, is collected by a provider, or is in a merchant''s unit: the customer''s balance paid it, in credit_spend legs naming the invoice.';

CREATE UNIQUE INDEX invoices_checkout_session_purchase_key ON billing.invoices (merchant_id, checkout_session_id)
    WHERE origin = 'checkout' AND checkout_session_id IS NOT NULL;
CREATE UNIQUE INDEX invoices_source_key ON billing.invoices (merchant_id, psp_id, source_kind, source_key)
    WHERE source_kind IS NOT NULL;
CREATE INDEX invoices_created_at_id_idx ON billing.invoices (merchant_id, created_at DESC, id DESC);
CREATE INDEX invoices_customer_id_created_at_id_idx ON billing.invoices (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX invoices_customer_purchases_idx ON billing.invoices (merchant_id, customer_id)
    WHERE status = 'paid' AND (origin IN ('checkout', 'merchant') OR subscription_bill_kind = 'initial');
CREATE INDEX invoices_due_at_open_idx ON billing.invoices (merchant_id, due_at)
    WHERE status = 'open' AND payment_status <> 'processing' AND due_at IS NOT NULL;
CREATE INDEX invoices_id_idx ON billing.invoices (id);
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
CREATE UNIQUE INDEX invoices_reopens_payment_id_key ON billing.invoices (merchant_id, reopens_payment_id)
    WHERE reopens_payment_id IS NOT NULL;
COMMENT ON INDEX billing.invoices_reopens_payment_id_key IS 'A chargeback''s reopened debt is one usage invoice of its own.';
CREATE UNIQUE INDEX invoices_usage_period_key ON billing.invoices (merchant_id, customer_id, currency, period_starts_at, period_ends_at)
    WHERE origin = 'usage' AND reopens_payment_id IS NULL;
COMMENT ON INDEX billing.invoices_usage_period_key IS 'One usage invoice per customer, currency and period; a reopened debt''s own invoice is keyed by its chargeback.';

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
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT payments_recovery_held_check CHECK (recovery_held IS NULL OR reversal_kind = 'dispute_reversal' AND recovery_held > 0),
    CONSTRAINT payments_receivable_change_at_check CHECK ((receivable_change IS NULL) = (receivable_change_at IS NULL)),
    CONSTRAINT payments_customer_id_currency_id_key UNIQUE (merchant_id, customer_id, currency, id),
    CONSTRAINT payments_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    CONSTRAINT payments_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT payments_customer_id_currency_refunded_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, currency, refunded_payment_id) REFERENCES billing.payments (merchant_id, customer_id, currency, id),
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
CREATE INDEX payments_occurred_at_merchant_idx ON billing.payments (merchant_id, occurred_at);
CREATE INDEX payments_occurred_at_idx ON billing.payments (occurred_at);
CREATE INDEX payments_rail_transaction_id_idx ON billing.payments (merchant_id, rail, transaction_id);
CREATE INDEX payments_refunded_payment_id_idx ON billing.payments (merchant_id, refunded_payment_id)
    WHERE refunded_payment_id IS NOT NULL;
CREATE INDEX payments_subscription_id_idx ON billing.payments (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;

ALTER TABLE billing.invoices ADD CONSTRAINT invoices_payment_id_fkey
    FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE billing.invoices ADD CONSTRAINT invoices_reopens_payment_id_fkey
    FOREIGN KEY (merchant_id, customer_id, reopens_payment_id) REFERENCES billing.payments (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE billing.checkout_sessions ADD CONSTRAINT checkout_sessions_payment_id_fkey
    FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE billing.product_access (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    product_id uuid NOT NULL,
    source_type text NOT NULL CHECK (source_type IN ('purchase', 'subscription', 'grace', 'grant')),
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
    provisional boolean NOT NULL,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT product_access_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT product_access_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT product_access_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT product_access_valid_time_window_check CHECK (ends_at IS NULL OR starts_at < ends_at),
    CONSTRAINT product_access_granted_window_check CHECK (granted_ends_at IS NULL OR (starts_at < granted_ends_at AND ends_at IS NOT NULL AND ends_at <= granted_ends_at)),
    CONSTRAINT product_access_requested_ends_at_check CHECK (requested_ends_at IS NULL OR source_type = 'grant'),
    CONSTRAINT product_access_revoke_fields_together_check CHECK ((revoked_at IS NULL) = (revoke_reason IS NULL)),
    CONSTRAINT product_access_grant_attribution_check CHECK ((source_type = 'grant') = (grant_reason IS NOT NULL) AND (grant_reason IS NULL OR actor IS NOT NULL)),
    CONSTRAINT product_access_provisional_check CHECK (NOT provisional OR source_type = 'grace')
);
COMMENT ON TABLE billing.product_access IS 'Each access grant and its window: a customer holds the product for [starts_at, ends_at) unless revoked or removed. Ending access updates the row; who revoked is in destructive_actions.';
COMMENT ON COLUMN billing.product_access.source_id IS 'The payment of a purchase, the subscription of a period or grace, or a free grant''s idempotency key.';
COMMENT ON COLUMN billing.product_access.starts_at IS 'The grant''s start, when it is recorded where no source states one.';
COMMENT ON COLUMN billing.product_access.ends_at IS 'Where access ends now: the granted end, or earlier once a cancellation, reversal or correction bounds it.';
COMMENT ON COLUMN billing.product_access.granted_ends_at IS 'The end the grant gave; accepted-period matching and an hours grant''s replay read it. Changed only when a paid pass moves a comp it overlaps to after its paid time. NULL: indefinite.';
COMMENT ON COLUMN billing.product_access.requested_ends_at IS 'The end a free grant''s request named, set once when it is recorded and never moved: its replay compares the request with it. NULL for an hours or indefinite grant and for the remainder a paid pass moves.';
COMMENT ON COLUMN billing.product_access.deleted_at IS 'A window removed before it started; it never granted access.';
COMMENT ON COLUMN billing.product_access.quantity IS 'Seats the window gives: its per-seat subscription''s quantity; NULL otherwise.';
COMMENT ON COLUMN billing.product_access.actor IS 'Who granted a free product: the operator or credential.';
COMMENT ON COLUMN billing.product_access.grant_reason IS 'Why a free product was granted: comp, staff, import or migration; set exactly on free grants.';
COMMENT ON COLUMN billing.product_access.note IS 'A free grant''s free-text note.';
COMMENT ON COLUMN billing.product_access.provisional IS 'Grace a book supplied a provider-owned subscription, until a read settles it: one that dates the subscription''s paid-through ends it there, or for a live subscription where its renewal grace would end (open-ended grace ends nothing); granted_ends_at keeps the book''s end.';

CREATE INDEX product_access_closed_at_idx ON billing.product_access (merchant_id, LEAST(COALESCE(ends_at, 'infinity'::timestamp with time zone), COALESCE(revoked_at, 'infinity'::timestamp with time zone)))
    WHERE (ends_at IS NOT NULL OR revoked_at IS NOT NULL) AND deleted_at IS NULL;
CREATE INDEX product_access_customer_created_idx ON billing.product_access (merchant_id, customer_id, id);
CREATE INDEX product_access_customer_idx ON billing.product_access (merchant_id, customer_id, product_id) INCLUDE (starts_at, ends_at, quantity)
    WHERE revoked_at IS NULL AND deleted_at IS NULL;
-- When customers held products, revoked windows included: rating reads the plans held when usage occurred.
CREATE INDEX product_access_customer_windows_idx ON billing.product_access (merchant_id, customer_id, product_id, starts_at) INCLUDE (ends_at, revoked_at)
    WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX product_access_idempotency_key ON billing.product_access (merchant_id, source_id)
    WHERE source_type = 'grant' AND grant_reason <> 'migration';
COMMENT ON INDEX billing.product_access_idempotency_key IS 'A free product grant permanently owns its source id.';
CREATE UNIQUE INDEX product_access_once_key ON billing.product_access (merchant_id, customer_id, product_id, source_type, source_id, starts_at)
    WHERE source_type <> 'grace';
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
    forgiven bigint,
    running_charge_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT invoice_lines_invoice_id_position_key UNIQUE (merchant_id, invoice_id, "position"),
    CONSTRAINT invoice_lines_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE CASCADE,
    CONSTRAINT invoice_lines_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id),
    CONSTRAINT invoice_lines_product_access_id_fkey FOREIGN KEY (merchant_id, product_access_id) REFERENCES billing.product_access (merchant_id, id),
    CONSTRAINT invoice_lines_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT invoice_lines_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id),
    CONSTRAINT invoice_lines_source_check CHECK (
        (source IS NULL) = (product_id IS NOT NULL AND ownership IS NOT NULL)
        AND (source IS NULL OR price_id IS NULL OR metered_quantity IS NOT NULL)
        AND source <> ''
        AND ("position" < 100 OR source IS NOT NULL)
    ),
    -- A usage line: metered (a price version's cell in a pricing period,
    -- negative where a volume tier fell), a running charge over its span, or
    -- owed a chargeback reopened.
    CONSTRAINT invoice_lines_usage_check CHECK (
        (metered_quantity IS NOT NULL) = (source LIKE 'metered:%')
        AND (metered_quantity IS NULL OR (price_id IS NOT NULL AND forgiven IS NOT NULL AND period_starts_at IS NOT NULL))
        AND (forgiven IS NULL OR metered_quantity IS NOT NULL)
        AND (cell IS NULL OR metered_quantity IS NOT NULL)
        AND (running_charge_id IS NOT NULL) = (source = 'running_charge' AND period_starts_at IS NOT NULL)
        AND (period_starts_at IS NULL) = (metered_quantity IS NULL AND running_charge_id IS NULL)
        AND (period_starts_at IS NULL) = (period_ends_at IS NULL) AND period_ends_at > period_starts_at
    ),
    CONSTRAINT invoice_lines_amount_check CHECK (
        (NOT provider_amount AND unit_amount >= 0 AND amount = (unit_amount * COALESCE(quantity, 1)))
        OR (provider_amount AND (amount >= 0 OR source = 'provider_adjustment'))
        OR (metered_quantity IS NOT NULL AND NOT provider_amount AND amount = unit_amount)
        OR (source = 'price_drop' AND NOT provider_amount AND quantity IS NULL AND amount = unit_amount)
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
COMMENT ON COLUMN billing.invoice_lines.source IS 'A usage line''s kind: metered:<meter>, running_charge, chargeback, failed_usage (what failed usage held beyond its grace windows), units:<unit> (a merchant''s units bought on account) or price_drop (a fall credited to earlier invoices: positive on the draft it leaves, negative on each issued invoice it comes off); NULL on a priced line. Metered and price_drop lines are signed.';
COMMENT ON COLUMN billing.invoice_lines.provider_amount IS 'The provider''s amount is authoritative (seat rounding, signed adjustments); quantity and unit_amount stay the accepted snapshot.';
COMMENT ON COLUMN billing.invoice_lines.provider_access_default IS 'Access ends at the provider''s verified service-period end, not after access_duration_hours.';
COMMENT ON COLUMN billing.invoice_lines.billing_interval_months IS 'Calendar-month cadence; the first completed invoice fixes the UTC anchor.';
COMMENT ON COLUMN billing.invoice_lines.price_id IS 'The price sold, or a metered line''s price version; NULL on another usage line and on an imported sale with no recorded price.';
COMMENT ON COLUMN billing.invoice_lines.period_starts_at IS 'A metered line''s pricing period, or the span a running charge line bills: [period_starts_at, period_ends_at).';
COMMENT ON COLUMN billing.invoice_lines.cell IS 'A metered line''s matrix cell; NULL without one.';
COMMENT ON COLUMN billing.invoice_lines.metered_quantity IS 'The usage a metered line bills, in micro-units (millionths) of its meter''s unit: its amount is its price version''s price of the period''s quantity less what earlier invoices billed of it.';
COMMENT ON COLUMN billing.invoice_lines.forgiven IS 'Of a metered line''s amount, what a merchant''s unit could not take (negative: forgiveness a fall took back); the invoice''s total excludes it.';
COMMENT ON COLUMN billing.invoice_lines.service_starts_at IS 'Where the service a paid line sells starts: its subscription period, its access window, or the payment instant for delivery at once. Set by fulfilment; NULL while unpaid or ungranted. Revenue is recognised over [service_starts_at, service_ends_at).';
COMMENT ON COLUMN billing.invoice_lines.service_ended_at IS 'An early end (an immediate cancellation, a revocation): the line earns the rest of its money there. Only ever moved earlier, so a closed month never changes.';

CREATE INDEX invoice_lines_price_id_idx ON billing.invoice_lines (merchant_id, price_id);
CREATE UNIQUE INDEX invoice_lines_metered_key ON billing.invoice_lines (merchant_id, invoice_id, period_starts_at, price_id, cell) NULLS NOT DISTINCT
    WHERE metered_quantity IS NOT NULL;
CREATE UNIQUE INDEX invoice_lines_running_charge_key ON billing.invoice_lines (merchant_id, invoice_id, running_charge_id)
    WHERE running_charge_id IS NOT NULL;
CREATE UNIQUE INDEX invoice_lines_chargeback_key ON billing.invoice_lines (merchant_id, invoice_id)
    WHERE source = 'chargeback';
CREATE UNIQUE INDEX invoice_lines_failed_usage_key ON billing.invoice_lines (merchant_id, invoice_id)
    WHERE source = 'failed_usage';
CREATE INDEX invoice_lines_running_charge_id_idx ON billing.invoice_lines (merchant_id, running_charge_id)
    WHERE running_charge_id IS NOT NULL;
-- What a period forgave: read when a fall takes it back.
CREATE INDEX invoice_lines_forgiven_idx ON billing.invoice_lines (merchant_id, customer_id, period_starts_at)
    WHERE forgiven <> 0;
CREATE INDEX invoice_lines_subscription_id_idx ON billing.invoice_lines (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;
CREATE INDEX invoice_lines_product_access_id_idx ON billing.invoice_lines (merchant_id, product_access_id)
    WHERE product_access_id IS NOT NULL;
CREATE INDEX invoice_lines_service_ends_at_idx ON billing.invoice_lines (merchant_id, service_ends_at)
    WHERE service_starts_at IS NOT NULL;
COMMENT ON INDEX billing.invoice_lines_service_ends_at_idx IS 'The lines still earning after an instant: recognised and deferred revenue read them by it.';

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
COMMENT ON TABLE billing.usage_line_postings IS 'What each write added to a usage invoice line (a posting, failed usage''s included, a reopened chargeback), at its instant: the line''s amount is their sum. Revenue and the receivable read usage by these, each part in its own month. Retention: deleted with their invoice line.';
COMMENT ON COLUMN billing.usage_line_postings.posted_at IS 'When the write added it: its usage accrued then, or at its line''s period end if that is earlier.';
CREATE INDEX usage_line_postings_posted_at_idx ON billing.usage_line_postings (merchant_id, posted_at);
CREATE INDEX usage_line_postings_line_id_idx ON billing.usage_line_postings (merchant_id, line_id);

CREATE TABLE billing.wallet_grants (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    unit_scale smallint NOT NULL CHECK (unit_scale BETWEEN 0 AND 18),
    amount bigint NOT NULL CHECK (amount > 0),
    remaining bigint NOT NULL,
    priority smallint NOT NULL CHECK (priority BETWEEN 0 AND 255),
    funding_source text NOT NULL CHECK (funding_source IN ('purchase', 'grant', 'promotion', 'import')),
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
    CONSTRAINT wallet_grants_customer_id_currency_id_key UNIQUE (merchant_id, customer_id, currency, id),
    CONSTRAINT wallet_grants_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT wallet_grants_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT wallet_grants_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT wallet_grants_invoice_line_id_fkey FOREIGN KEY (merchant_id, invoice_line_id) REFERENCES billing.invoice_lines (merchant_id, id),
    CONSTRAINT wallet_grants_paid_check CHECK ((paid_amount > 0) = (paid_currency IS NOT NULL)),
    CONSTRAINT wallet_grants_funding_check CHECK ((funding_source = 'purchase') = (paid_amount > 0) OR funding_source = 'import'),
    CONSTRAINT wallet_grants_remaining_check CHECK (remaining BETWEEN 0 AND amount),
    CONSTRAINT wallet_grants_emptied_check CHECK ((remaining = 0) = (emptied_at IS NOT NULL)),
    CONSTRAINT wallet_grants_valid_window_check CHECK (expires_at IS NULL OR effective_at < expires_at),
    CONSTRAINT wallet_grants_currency_unit_check CHECK (currency NOT IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR')),
    CONSTRAINT wallet_grants_paid_currency_registry_check CHECK (paid_currency IS NULL
        OR paid_currency IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR'))
);
COMMENT ON TABLE billing.wallet_grants IS 'Wallet grants: prepaid money or units added to a customer''s wallet (bought, given, imported or usage given back), each with its own expiry. Spending takes the lowest priority first, then the soonest expiry (none last), then the oldest. Its amount moves only by wallet_transactions naming it. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.wallet_grants.currency IS 'The wallet the grant is in: a registry currency, or a merchant-defined unit.';
COMMENT ON COLUMN billing.wallet_grants.unit_scale IS 'The decimal scale the grant''s amounts were written at: the registry''s for a currency, the merchant''s declaration for its own unit when the grant was made. A configuration that later rescales a unit with grants is caught at load.';
COMMENT ON COLUMN billing.wallet_grants.amount IS 'The face value the grant delivered, in its currency.';
COMMENT ON COLUMN billing.wallet_grants.remaining IS 'What is left: amount plus the wallet transactions naming the grant. Only ever falls, moved by balance.Post with each transaction.';
COMMENT ON COLUMN billing.wallet_grants.priority IS 'Spending order, 0 to 255, lowest first; its creator writes it: by default 1 for a free grant, 2 for a paid one.';
COMMENT ON COLUMN billing.wallet_grants.emptied_at IS 'When remaining reached zero; NULL while any is left.';
COMMENT ON COLUMN billing.wallet_grants.funding_source IS 'purchase was paid by a one-off invoice line; grant and promotion were given; import came from another system and may declare what was paid.';
COMMENT ON COLUMN billing.wallet_grants.paid_amount IS 'What was paid for the grant, in paid_currency (a registry currency); 0 for a free grant, which has no paid_currency. Its amount is worth paid_amount - floor(paid_amount * consumed / amount). A grant of usage given back (source usage_reversal) is worth its amount at face.';
COMMENT ON COLUMN billing.wallet_grants.source IS 'The label the funding named, part of its once-only key; usage_reversal for usage given back.';
COMMENT ON COLUMN billing.wallet_grants.source_id IS 'The funding''s own id: the caller''s key, or the payment that bought the grant. Unique per customer.';
COMMENT ON COLUMN billing.wallet_grants.invoker IS 'Who funded the grant: the customer, or the staff or host that granted it.';
COMMENT ON COLUMN billing.wallet_grants.effective_at IS 'When the grant starts to be spendable.';
COMMENT ON COLUMN billing.wallet_grants.voided_at IS 'When the grant was voided: its effective period ends there and nothing more is spent from it; its history stays.';

CREATE INDEX wallet_grants_live_idx ON billing.wallet_grants (merchant_id, customer_id, currency, priority, expires_at, created_at, id)
    WHERE remaining > 0;
COMMENT ON INDEX billing.wallet_grants_live_idx IS 'Grants with an amount left, in spending order, for spending and expiry.';
CREATE INDEX wallet_grants_expiry_due_idx ON billing.wallet_grants (expires_at, merchant_id, id)
    WHERE expires_at IS NOT NULL AND remaining > 0;
CREATE INDEX wallet_grants_open_idx ON billing.wallet_grants (merchant_id, (COALESCE(emptied_at, 'infinity'::timestamptz)));
COMMENT ON INDEX billing.wallet_grants_open_idx IS 'The grants still open at an instant: unspent credit is read by it.';
CREATE INDEX wallet_grants_unit_scale_idx ON billing.wallet_grants (merchant_id, currency, unit_scale);
CREATE UNIQUE INDEX wallet_grants_customer_id_source_id_key ON billing.wallet_grants (merchant_id, customer_id, source_id)
    WHERE source_id IS NOT NULL;
COMMENT ON INDEX billing.wallet_grants_customer_id_source_id_key IS 'A funding happens at most once at its key (merchant, customer, source_id), whatever its source label.';
CREATE UNIQUE INDEX wallet_grants_payment_id_key ON billing.wallet_grants (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
COMMENT ON INDEX billing.wallet_grants_payment_id_key IS 'A payment funds at most one grant: what it bought.';
CREATE INDEX wallet_grants_customer_id_created_at_idx ON billing.wallet_grants (merchant_id, customer_id, created_at, id);
CREATE INDEX wallet_grants_created_at_idx ON billing.wallet_grants (merchant_id, created_at);
CREATE INDEX wallet_grants_product_id_idx ON billing.wallet_grants (merchant_id, product_id)
    WHERE product_id IS NOT NULL;

-- A grant's facts never change; its remaining amount only falls, and it is
-- emptied and voided once each.
CREATE FUNCTION billing.guard_wallet_grant_facts() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR (to_jsonb(NEW) - ARRAY['remaining', 'emptied_at', 'voided_at']) IS DISTINCT FROM (to_jsonb(OLD) - ARRAY['remaining', 'emptied_at', 'voided_at'])
       OR NEW.remaining > OLD.remaining
       OR OLD.emptied_at IS NOT NULL AND NEW.emptied_at IS DISTINCT FROM OLD.emptied_at
       OR OLD.voided_at IS NOT NULL AND NEW.voided_at IS DISTINCT FROM OLD.voided_at THEN
        RAISE EXCEPTION 'wallet grant facts are immutable and its remaining amount only falls' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_wallet_grant_facts BEFORE DELETE OR UPDATE ON billing.wallet_grants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_wallet_grant_facts();
CREATE TRIGGER immutable_wallet_grants_truncate BEFORE TRUNCATE ON billing.wallet_grants
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.wallet_transactions (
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
    CONSTRAINT wallet_transactions_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT wallet_transactions_grant_id_fkey FOREIGN KEY (merchant_id, customer_id, currency, grant_id) REFERENCES billing.wallet_grants (merchant_id, customer_id, currency, id),
    CONSTRAINT wallet_transactions_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id),
    CONSTRAINT wallet_transactions_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT wallet_transactions_type_check CHECK (
        type = 'deposit' AND amount > 0
        OR type = 'spend' AND amount <> 0
        OR type IN ('expire', 'refund') AND amount < 0)
);
COMMENT ON TABLE billing.wallet_transactions IS 'Every change to a customer''s wallet, single-entry and append-only: amount moves the wallet''s balance and the grant it names, and ending_balance is the wallet''s balance after it. Never updated: a reversal is a new row. What a customer owes is not here: it is its usage invoices and their payments (receivables). Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.wallet_transactions.type IS 'deposit (a grant''s amount added); spend (drawn from a grant, naming the invoice it paid, a usage invoice''s posting or what it owed; positive: usage given back as a new grant); expire (a grant''s rest lapsed); refund (live amounts a settled refund or chargeback withdrew).';
COMMENT ON COLUMN billing.wallet_transactions.ending_balance IS 'The wallet''s balance after this transaction, written under the customer''s lock: the next one starts from it.';
COMMENT ON COLUMN billing.wallet_transactions.occurred_at IS 'When the movement happened on the clock of the write that made it, as payments are dated: revenue and balances are read at it.';
COMMENT ON COLUMN billing.wallet_transactions.created_at IS 'When it was stored, under the customer''s lock: strictly increasing per customer and currency (balance.Post).';
COMMENT ON COLUMN billing.wallet_transactions.resource IS 'What the movement charged for, else its source.';
COMMENT ON COLUMN billing.wallet_transactions.operation IS 'The engine-composed kind of money write (capture, spend, deposit, usage_posting, ...): with source and source_id the once-only key a caller''s retry lands on.';
COMMENT ON COLUMN billing.wallet_transactions.payment_id IS 'The reversal whose adjustment withdrew the amount.';
COMMENT ON COLUMN billing.wallet_transactions.invoice_id IS 'The invoice the movement pays: an invoice in a merchant''s unit, a usage invoice''s posting, or what a usage invoice still had due.';

CREATE UNIQUE INDEX wallet_transactions_once_key ON billing.wallet_transactions (merchant_id, customer_id, currency, operation, source, source_id, type, grant_id);
COMMENT ON INDEX billing.wallet_transactions_once_key IS 'Each movement happens once at its key: balance.Post inserts ON CONFLICT DO NOTHING and moves the grant and wallet only when it inserted. grant_id is part of it (one spend leg per grant drawn).';
CREATE UNIQUE INDEX wallet_transactions_grant_once_key ON billing.wallet_transactions (merchant_id, grant_id, type)
    WHERE type IN ('deposit', 'expire');
COMMENT ON INDEX billing.wallet_transactions_grant_once_key IS 'One deposit and one expiry per grant.';
CREATE INDEX wallet_transactions_customer_id_created_at_idx ON billing.wallet_transactions (merchant_id, customer_id, currency, created_at DESC, id);
CREATE INDEX wallet_transactions_customer_id_source_idx ON billing.wallet_transactions (merchant_id, customer_id, source);
CREATE INDEX wallet_transactions_grant_id_idx ON billing.wallet_transactions (merchant_id, grant_id, id);
CREATE INDEX wallet_transactions_occurred_at_idx ON billing.wallet_transactions (merchant_id, occurred_at);
CREATE INDEX wallet_transactions_payment_id_idx ON billing.wallet_transactions (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX wallet_transactions_invoice_id_idx ON billing.wallet_transactions (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL;

CREATE TRIGGER immutable_wallet_transactions BEFORE DELETE OR UPDATE ON billing.wallet_transactions
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_wallet_transactions_truncate BEFORE TRUNCATE ON billing.wallet_transactions
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- A restore brings wallets and receivables as they were: each grant's
-- remaining amount and each wallet's balance are what its transactions say,
-- the latest of which ends at that balance, and each receivable owes what its
-- customer's usage invoices leave due.
CREATE FUNCTION billing.check_billing_restore_balances(p_merchant uuid) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF p_merchant IS DISTINCT FROM billing.current_merchant_id() THEN
        RAISE EXCEPTION 'billing restore merchant mismatch' USING ERRCODE = '42501';
    END IF;
    IF EXISTS (SELECT 1 FROM billing.wallet_grants g
            LEFT JOIN (SELECT grant_id, sum(amount) AS amount FROM billing.wallet_transactions
                WHERE merchant_id = p_merchant GROUP BY grant_id) x ON x.grant_id = g.id
            WHERE g.merchant_id = p_merchant AND g.remaining <> COALESCE(x.amount, 0))
       OR EXISTS (SELECT 1 FROM (SELECT * FROM billing.wallets WHERE merchant_id = p_merchant) w
            FULL JOIN (SELECT customer_id, currency, sum(amount) AS amount,
                    (array_agg(ending_balance ORDER BY created_at DESC, id DESC))[1] AS ending
                FROM billing.wallet_transactions WHERE merchant_id = p_merchant GROUP BY customer_id, currency) x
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
-- Provider operations
-- ---------------------------------------------------------------------------

CREATE TABLE billing.provider_intents (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    rail text NOT NULL,
    intent_type text NOT NULL,
    subscription_id uuid,
    payment_id uuid,
    price_id uuid,
    payload jsonb,
    idempotency_key text NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    status text NOT NULL CHECK (status IN ('pending', 'in_flight', 'requires_action', 'succeeded', 'unknown_needs_verify', 'failed_retryable', 'failed_terminal', 'superseded', 'expired')),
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
    custodian_id uuid,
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
    customer_id uuid,
    invoice_id uuid,
    checkout_session_id uuid,
    amount bigint CHECK (amount >= 0),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    reference text CHECK (reference <> ''),
    transaction_id text CHECK (transaction_id <> ''),
    rail_state jsonb,
    bound_at timestamptz,
    claim_token integer NOT NULL DEFAULT 0,
    irreversible boolean NOT NULL GENERATED ALWAYS AS (
        intent_type IN (
            'method_delete',
            'nmi_vault_discard',
            'provider_cancel',
            'refund'
        )
    ) STORED,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT provider_intents_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT provider_intents_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id),
    CONSTRAINT provider_intents_checkout_session_id_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id),
    CONSTRAINT provider_intents_custodian_id_fkey FOREIGN KEY (merchant_id, custodian_id) REFERENCES billing.custodians (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT provider_intents_destructive_action_fkey FOREIGN KEY (merchant_id, destructive_action_id) REFERENCES billing.destructive_actions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT provider_intents_payment_id_fkey FOREIGN KEY (merchant_id, payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE SET NULL (payment_id),
    CONSTRAINT provider_intents_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE SET NULL (price_id),
    CONSTRAINT provider_intents_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT provider_intents_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE SET NULL (subscription_id),
    CONSTRAINT provider_intents_executed_check CHECK (status <> 'succeeded' OR executed_at IS NOT NULL),
    CONSTRAINT provider_intents_addressed_check CHECK (psp_id IS NOT NULL OR custodian_id IS NOT NULL),
    -- A person's approval of a waiting system-initiated operation: it then
    -- runs as that person's request once writes allow it.
    CONSTRAINT provider_intents_approval_check CHECK ((approved_at IS NULL) = (approved_by IS NULL) AND (approved_at IS NULL) = (approval_reason IS NULL) AND (approved_at IS NULL OR origin = 'system')),
    -- A person's cancel or denial of it before it ran: kept by a revive,
    -- replaced only by the next cancel.
    CONSTRAINT provider_intents_cancel_check CHECK ((canceled_at IS NULL) = (canceled_by IS NULL) AND (canceled_at IS NULL) = (cancel_reason IS NULL)),
    -- Only waiting work waits on a cause.
    CONSTRAINT provider_intents_blocked_check CHECK (blocked_by IS NULL OR status = 'pending'),
    -- A collection pays one invoice or checkout session of its customer,
    -- through one PSP, on terms frozen when it was written.
    CONSTRAINT provider_intents_collection_check CHECK (
        num_nonnulls(invoice_id, checkout_session_id) <= 1
        AND (num_nonnulls(invoice_id, checkout_session_id) = 1) = (bound_at IS NOT NULL)
        AND (num_nonnulls(invoice_id, checkout_session_id) = 0
             OR (customer_id IS NOT NULL AND psp_id IS NOT NULL AND amount IS NOT NULL AND currency IS NOT NULL))
    ),
    -- Only a collection waits on its customer, and only until its deadline.
    CONSTRAINT provider_intents_waiting_check CHECK (status <> 'requires_action' OR (expires_at IS NOT NULL AND num_nonnulls(invoice_id, checkout_session_id) = 1))
);
COMMENT ON TABLE billing.provider_intents IS 'Operations OpenRails asks a PSP or card vault to take (charge, open a payment page, refund, cancel, update a card...), each written before it is tried, run once per idempotency key and tracked to a verified result; a row is the record of its operation: what, where, who asked, when it ran and its outcome. A collection pays one invoice or checkout session, and each has at most one live collection. Retention: a Stripe Checkout page or Solana Pay collection that expired with nothing paid is deleted 90 days after expires_at (a CCBill FlexForm link never expires, so its collection stays); finished operations that only instructed a provider (cancel, update, archive, vault, token, account updater) are deleted 25 months (761 days) after they last changed; an operation that moved or refused money, enrolled a membership or erased a card is permanent.';
COMMENT ON COLUMN billing.provider_intents.intent_type IS 'Registry key of the type''s executor, verifier, relevance and backoff.';
COMMENT ON COLUMN billing.provider_intents.idempotency_key IS 'The logical intent: a re-enqueue refreshes a pending one, revives a superseded or expired one, and leaves any other.';
COMMENT ON COLUMN billing.provider_intents.lease_expires_at IS 'An in_flight intent, claimed in a commit before its provider call, becomes unknown_needs_verify past its lease; a provider read settles it before any retry.';
COMMENT ON COLUMN billing.provider_intents.claim_token IS 'The fencing token of the claim that holds it: every claim, and every recovery of a lapsed one, increments it, and an outcome is written only by the claim whose token it still carries.';
COMMENT ON COLUMN billing.provider_intents.executed_at IS 'When OpenRails recorded the provider''s confirmation that the write took effect.';
COMMENT ON COLUMN billing.provider_intents.origin IS 'user and admin intents run under limited writes; system intents need full.';
COMMENT ON COLUMN billing.provider_intents.actor IS 'The invoker of a user or admin intent; keys the per-invoker destructive rate ceiling.';
COMMENT ON COLUMN billing.provider_intents.last_failure_reason IS 'Why the latest attempt did not succeed.';
COMMENT ON COLUMN billing.provider_intents.status IS 'requires_action waits on the customer (a payment page or wallet) until expires_at and is settled by the provider''s answer or expired; the runner owns every other unfinished status.';
COMMENT ON COLUMN billing.provider_intents.expires_at IS 'Past it an operation that has not reached its provider expires instead of firing stale: a collection waiting on its customer, or a relevance window; NULL leaves relevance to the type.';
COMMENT ON COLUMN billing.provider_intents.result_evidence IS 'How the terminal status was established. Success slims it to the provider''s pointers and an operator''s resolution unless its handler keeps it.';
COMMENT ON COLUMN billing.provider_intents.custodian_id IS 'Set for a custodian-addressed intent (the batch account updater).';
COMMENT ON COLUMN billing.provider_intents.subject IS 'Whose authority produced a user or admin intent.';
COMMENT ON COLUMN billing.provider_intents.credential IS 'How the subject proved itself, as kind:id (session:…, api_key:…).';
COMMENT ON COLUMN billing.provider_intents.destructive_action_id IS 'The admitted command; follow-ups reuse its authority without spending another unit.';
COMMENT ON COLUMN billing.provider_intents.admitted_at IS 'When the destructive-action breaker admitted the customer''s own card removal this operation is, on the application''s clock: the breaker counts the removal by it.';
COMMENT ON COLUMN billing.provider_intents.sent_attempt IS 'The attempt the destructive-volume breaker last admitted; an in_flight intent counts against it only while this is its current attempt.';
COMMENT ON COLUMN billing.provider_intents.approved_at IS 'When a person approved this system operation; it then runs as that person''s request.';
COMMENT ON COLUMN billing.provider_intents.approval_reason IS 'Why the approver approved it. A revive, or a re-enqueue that changes its terms, clears the approval.';
COMMENT ON COLUMN billing.provider_intents.canceled_at IS 'When a person last canceled or denied it before it ran; a revive keeps it, with canceled_by and cancel_reason.';
COMMENT ON COLUMN billing.provider_intents.payment_id IS 'The payment it concerns: the one a refund reverses, or the one a collection settled.';
COMMENT ON COLUMN billing.provider_intents.customer_id IS 'The customer whose invoice or checkout session a collection pays.';
COMMENT ON COLUMN billing.provider_intents.amount IS 'What a collection collects, in native units of currency, frozen when written.';
COMMENT ON COLUMN billing.provider_intents.reference IS 'A Solana Pay collection''s reference, which the buyer''s transfer carries.';
COMMENT ON COLUMN billing.provider_intents.transaction_id IS 'The provider transaction that settled a collection.';
COMMENT ON COLUMN billing.provider_intents.rail_state IS 'A payment page or wallet collection''s state: its return URL, the page and its URL, a FlexForm''s terms, a Solana quote and payer. A watched Solana Pay collection also holds its watch: until watch_ends_at (7 days past its deadline, so late and second transfers are seen) the poller reads its reference''s history at next_attempt_at, from where it stopped (seen_until, scan_stack, scan_below), and offers the wallet one transaction at a time (built_transaction, built_valid_height); the watch keys are dropped when it ends.';
COMMENT ON COLUMN billing.provider_intents.bound_at IS 'When it became its invoice''s or checkout session''s collection, on the application''s clock: a payment in progress holds what it buys for a while from it.';
COMMENT ON COLUMN billing.provider_intents.blocked_by IS 'The holding incident the operation waits on (a merchant control, a breaker trip, a PSP''s credentials...), the merchant''s or the deployment''s: it has no next attempt of its own until the incident closes and wakes it.';
COMMENT ON COLUMN billing.provider_intents.irreversible IS 'Whether the operation is an irreversible provider write counted by the destructive-action breaker (intents.IsIrreversibleIntentType).';

CREATE INDEX provider_intents_actor_created_at_intent_type_idx ON billing.provider_intents (actor, created_at, intent_type)
    WHERE origin IN ('user', 'admin');
-- Exact handle lookup serves both pending exclusion and permanent erasure history.
CREATE INDEX provider_intents_custodian_method_delete_idx ON billing.provider_intents (merchant_id, custodian_id, ((payload -> 'instrument'::text) ->> 'rail_method_ref'::text))
    WHERE intent_type = 'method_delete' AND custodian_id IS NOT NULL;
CREATE INDEX provider_intents_destructive_action_idx ON billing.provider_intents (merchant_id, destructive_action_id)
    WHERE destructive_action_id IS NOT NULL;
CREATE UNIQUE INDEX provider_intents_idempotency_key_key ON billing.provider_intents (merchant_id, idempotency_key);
CREATE INDEX provider_intents_native_vault_delete_idx ON billing.provider_intents (merchant_id, psp_id, (payload ->> 'rail_customer_ref'::text))
    WHERE intent_type = 'method_delete' AND psp_id IS NOT NULL;
CREATE INDEX provider_intents_next_attempt_at_idx ON billing.provider_intents (next_attempt_at)
    WHERE status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify');
CREATE UNIQUE INDEX provider_intents_obligation_unreleased_key ON billing.provider_intents (merchant_id, subscription_id, (payload ->> 'order_reference'::text))
    WHERE intent_type IN ('subscription_collection', 'manual_rebill') AND status NOT IN ('failed_terminal', 'superseded', 'expired');
CREATE UNIQUE INDEX provider_intents_open_subscription_collection_key ON billing.provider_intents (merchant_id, subscription_id)
    WHERE intent_type = 'subscription_collection' AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
-- One open card swap per NMI subscription: a second while one is unresolved
-- would race it at NMI and leave the local card apart from the billed one.
CREATE UNIQUE INDEX provider_intents_open_payment_source_update_key ON billing.provider_intents (merchant_id, subscription_id)
    WHERE intent_type = 'nmi_payment_source_update' AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
-- One live collection per invoice and per checkout session: the lock that
-- serializes paying it.
CREATE UNIQUE INDEX provider_intents_invoice_live_key ON billing.provider_intents (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL AND status IN ('pending', 'in_flight', 'requires_action', 'unknown_needs_verify', 'failed_retryable');
CREATE UNIQUE INDEX provider_intents_checkout_session_live_key ON billing.provider_intents (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL AND status IN ('pending', 'in_flight', 'requires_action', 'unknown_needs_verify', 'failed_retryable');
CREATE INDEX provider_intents_invoice_id_idx ON billing.provider_intents (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL;
CREATE INDEX provider_intents_checkout_session_id_idx ON billing.provider_intents (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;
CREATE INDEX provider_intents_customer_id_idx ON billing.provider_intents (merchant_id, customer_id)
    WHERE customer_id IS NOT NULL;
-- A customer's live collections by start: a recent one is a payment in
-- progress, which refuses another payment of what it buys.
CREATE INDEX provider_intents_customer_unsettled_idx ON billing.provider_intents (merchant_id, customer_id, bound_at)
    WHERE customer_id IS NOT NULL AND status IN ('pending', 'in_flight', 'requires_action', 'unknown_needs_verify', 'failed_retryable');
-- Collections waiting on their customer, by deadline: the expiry pass.
CREATE INDEX provider_intents_waiting_idx ON billing.provider_intents (merchant_id, expires_at)
    WHERE status = 'requires_action';
-- Solana Pay collections whose reference the poller watches, by next read.
CREATE INDEX provider_intents_solana_watch_idx ON billing.provider_intents (next_attempt_at)
    WHERE intent_type = 'solana_pay' AND rail_state ? 'watch_ends_at';
-- Stripe pages and Solana wallets that expired with nothing paid: retention.
-- A CCBill FlexForm link never expires, so its collection is kept.
CREATE INDEX provider_intents_abandoned_idx ON billing.provider_intents (merchant_id, expires_at)
    WHERE status = 'expired' AND intent_type IN ('stripe_checkout', 'solana_pay') AND payment_id IS NULL AND transaction_id IS NULL;
CREATE INDEX provider_intents_payment_id_idx ON billing.provider_intents (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE UNIQUE INDEX provider_intents_psp_id_reference_key ON billing.provider_intents (merchant_id, psp_id, reference)
    WHERE reference IS NOT NULL;
CREATE UNIQUE INDEX provider_intents_psp_id_transaction_id_key ON billing.provider_intents (merchant_id, psp_id, transaction_id)
    WHERE transaction_id IS NOT NULL;
-- One landed Solana transfer settles one collection, across merchants.
CREATE UNIQUE INDEX provider_intents_solana_transaction_id_key ON billing.provider_intents (transaction_id)
    WHERE rail = 'solana' AND transaction_id IS NOT NULL;
CREATE INDEX provider_intents_origin_created_at_intent_type_idx ON billing.provider_intents (merchant_id, origin, created_at, intent_type);
-- The destructive-action breaker counts irreversible provider writes no
-- admitted command owns (intents.IsIrreversibleIntentType).
CREATE INDEX provider_intents_irreversible_idx ON billing.provider_intents (updated_at, merchant_id)
    WHERE destructive_action_id IS NULL AND irreversible;
-- A CCBill refund by the subscription it refunds, as CCBill's Refund notice
-- names it.
CREATE INDEX provider_intents_ccbill_refund_target_idx ON billing.provider_intents (merchant_id, (ltrim(payload ->> 'provider_target', '0')))
    WHERE intent_type = 'refund' AND rail = 'ccbill';
CREATE INDEX provider_intents_admitted_idx ON billing.provider_intents (admitted_at, merchant_id)
    WHERE admitted_at IS NOT NULL;
-- A holding incident's release reads only what it holds, in creation order.
CREATE INDEX provider_intents_blocked_by_idx ON billing.provider_intents (blocked_by, merchant_id, id)
    WHERE blocked_by IS NOT NULL;
CREATE INDEX provider_intents_psp_id_idx ON billing.provider_intents (merchant_id, psp_id)
    WHERE psp_id IS NOT NULL;
CREATE UNIQUE INDEX provider_intents_subscription_collection_slot_key ON billing.provider_intents (merchant_id, subscription_id, (payload ->> 'previous_period_end'::text), (payload ->> 'attempt'::text))
    WHERE intent_type = 'subscription_collection';
CREATE INDEX provider_intents_subscription_id_idx ON billing.provider_intents (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;

ALTER TABLE billing.invoices ADD CONSTRAINT invoices_operation_id_fkey
    FOREIGN KEY (merchant_id, operation_id) REFERENCES billing.provider_intents (merchant_id, id) ON DELETE SET NULL (operation_id) DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE billing.checkout_sessions ADD CONSTRAINT checkout_sessions_operation_id_fkey
    FOREIGN KEY (merchant_id, operation_id) REFERENCES billing.provider_intents (merchant_id, id) ON DELETE SET NULL (operation_id) DEFERRABLE INITIALLY DEFERRED;
CREATE UNIQUE INDEX provider_intents_subscription_id_open_manual_rebill_key ON billing.provider_intents (merchant_id, subscription_id)
    WHERE intent_type = 'manual_rebill' AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE UNIQUE INDEX provider_intents_subscription_id_tier_change_subscription_key ON billing.provider_intents (merchant_id, subscription_id)
    WHERE intent_type IN ('tier_change', 'initial_membership') AND subscription_id IS NOT NULL AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
-- What retention deletes: finished intents that only carried an instruction to
-- a provider. Intents that moved or refused money, enrolled a membership or
-- erased a card are the record of that and are not in this index.
CREATE INDEX provider_intents_updated_at_idx ON billing.provider_intents (merchant_id, updated_at)
    WHERE status IN ('succeeded', 'failed_terminal', 'superseded', 'expired') AND intent_type IN ('provider_cancel', 'stripe_resume_subscription', 'nmi_payment_source_update', 'nmi_schedule_pause', 'nmi_card_vault', 'account_updater');
CREATE INDEX provider_intents_merchant_updated_at_idx ON billing.provider_intents (merchant_id, updated_at DESC);
CREATE INDEX provider_intents_live_stuck_idx ON billing.provider_intents (merchant_id, (CASE WHEN status = 'pending' AND last_failure_reason IS NULL THEN next_attempt_at ELSE created_at END))
    WHERE status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify');

CREATE TABLE billing.webhook_events (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id uuid,
    custodian_id uuid,
    op text NOT NULL,
    event_id text NOT NULL CHECK (octet_length(event_id) BETWEEN 1 AND 255),
    created_at timestamptz NOT NULL DEFAULT now(),
    completed_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT webhook_events_psp_id_custodian_id_op_event_id_key UNIQUE NULLS NOT DISTINCT (merchant_id, psp_id, custodian_id, op, event_id),
    CONSTRAINT webhook_events_custodian_id_fkey FOREIGN KEY (merchant_id, custodian_id) REFERENCES billing.custodians (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT webhook_events_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT webhook_events_source_check CHECK ((psp_id IS NULL) <> (custodian_id IS NULL))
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
);
COMMENT ON TABLE billing.signal_counts IS 'Hourly counts of counted signals, occurrences nothing else stores (webhooks refused or accepted, changes only a pull found): each process sums them in memory and adds its sums every few seconds. A merchant''s, or the deployment''s when merchant_id is NULL. Retention: rows are deleted 90 days after hour_at.';

CREATE INDEX signal_counts_hour_at_idx ON billing.signal_counts (merchant_id, hour_at);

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
    provider_intent_id uuid,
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
    CONSTRAINT payment_attempts_provider_intent_id_fkey FOREIGN KEY (merchant_id, provider_intent_id) REFERENCES billing.provider_intents (merchant_id, id) ON DELETE SET NULL (provider_intent_id),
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
COMMENT ON TABLE billing.payment_attempts IS 'Every authorization a PSP answered (card checks, first charges, renewals, retries), approved or declined, with its response codes; never the card number or CVV. Retention: rows are deleted 25 months (761 days) after attempted_at.';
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
-- The CCBill callback rebills no read has listed yet.
CREATE INDEX payment_attempts_unlisted_callback_idx ON billing.payment_attempts (merchant_id, psp_id, ltrim(transaction_id, '0'))
    WHERE rail = 'ccbill' AND observed_via = 'webhook' AND renewal_due_at IS NOT NULL AND provider_listed_at IS NULL;
CREATE INDEX payment_attempts_invoice_id_attempted_at_idx ON billing.payment_attempts (merchant_id, invoice_id, attempted_at)
    WHERE invoice_id IS NOT NULL;
CREATE INDEX payment_attempts_payment_id_idx ON billing.payment_attempts (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX payment_attempts_payment_method_id_idx ON billing.payment_attempts (merchant_id, payment_method_id)
    WHERE payment_method_id IS NOT NULL;
CREATE UNIQUE INDEX payment_attempts_provider_intent_id_step_key ON billing.payment_attempts (merchant_id, provider_intent_id, step)
    WHERE provider_intent_id IS NOT NULL;
CREATE UNIQUE INDEX payment_attempts_psp_id_transaction_id_key ON billing.payment_attempts (merchant_id, psp_id, transaction_id)
    WHERE transaction_id IS NOT NULL;
CREATE INDEX payment_attempts_purchase_id_attempted_at_idx ON billing.payment_attempts (merchant_id, purchase_id, attempted_at)
    WHERE purchase_id IS NOT NULL;
CREATE INDEX payment_attempts_subscription_id_attempted_at_idx ON billing.payment_attempts (merchant_id, subscription_id, attempted_at)
    WHERE subscription_id IS NOT NULL;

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

CREATE INDEX disputes_disputed_at_id_idx ON billing.disputes (merchant_id, disputed_at DESC, id DESC);
CREATE INDEX disputes_customer_id_disputed_at_idx ON billing.disputes (merchant_id, customer_id, disputed_at DESC)
    WHERE customer_id IS NOT NULL;
CREATE INDEX disputes_payment_id_idx ON billing.disputes (merchant_id, payment_id) WHERE payment_id IS NOT NULL;
CREATE INDEX disputes_chargeback_at_idx ON billing.disputes (merchant_id, chargeback_at) WHERE chargeback_at IS NOT NULL;
CREATE INDEX disputes_closed_at_idx ON billing.disputes (merchant_id, closed_at) WHERE closed_at IS NOT NULL;
CREATE INDEX disputes_waiting_idx ON billing.disputes (merchant_id, id)
    WHERE responded_at IS NULL AND (kind = 'chargeback' OR response IN ('pending', 'refunded', 'nothing_to_refund'));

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
    apply_requested_by text CHECK (apply_requested_by <> ''),
    error text,
    error_code text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT imports_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT imports_kind_fields_check CHECK (CASE kind
        WHEN 'book' THEN status = 'landed' AND as_of IS NOT NULL AND psp_id IS NULL AND rail IS NULL AND rules IS NULL
            AND history_since IS NULL AND history_through IS NULL AND applied_at IS NULL AND apply_requested_by IS NULL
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
    CONSTRAINT import_records_pending_end_subscription_check CHECK (pending_end IS NULL OR (kind = 'subscription' AND object_id IS NOT NULL))
);
COMMENT ON TABLE billing.import_records IS 'One row per imported source record (customer, subscription, card, grant...): what it became in OpenRails and its state, kept across import runs.';
COMMENT ON COLUMN billing.import_records.applied_as_of IS 'Evidence time of the latest applied declaration of a subscription.';
COMMENT ON COLUMN billing.import_records.object_id IS 'What the record landed as: a subscription, payment method, access window or customer.';
COMMENT ON COLUMN billing.import_records.facts IS 'A roster record''s identity facts (email, username, order id, vault ids), read by its rules.';
COMMENT ON COLUMN billing.import_records.manual_customer_id IS 'The customer the merchant linked a roster record to by hand; it wins over every rule.';
COMMENT ON COLUMN billing.import_records.pending_end IS 'A book''s end reason and decision date, held while a provider read keeps the subscription live. When its provider ends it, both apply where the end states no reason (provider, unknown) and the date alone where the end has none, never to a chargeback; any other cancel that says why drops it.';
COMMENT ON COLUMN billing.import_records.manual_price_id IS 'The provider price the merchant picked for a roster subscription whose provider names no plan (CCBill).';
-- An import finding's cause counts its subscriptions on one PSP.
CREATE INDEX import_records_cause_idx ON billing.import_records (merchant_id, psp_id, state, reason)
    WHERE kind = 'subscription' AND state IN ('unresolved', 'conflict');
CREATE INDEX import_records_import_kind_idx ON billing.import_records (merchant_id, import_id, kind, id);
-- A PSP's catch-up counts its imported subscriptions by read state.
CREATE INDEX import_records_psp_read_idx ON billing.import_records (merchant_id, psp_id, state, updated_at)
    WHERE kind = 'subscription' AND state IN ('awaiting_schedule', 'awaiting_read', 'read', 'unresolved');
CREATE INDEX import_records_import_state_idx ON billing.import_records (merchant_id, import_id, state, kind, id);
CREATE INDEX import_records_object_id_idx ON billing.import_records (merchant_id, object_id) WHERE object_id IS NOT NULL;
-- A plan's staged subscriptions: mapping it clears what waited on it, and
-- states its terms where its provider no longer has it.
CREATE INDEX import_records_plan_idx ON billing.import_records (merchant_id, psp_id, (data->>'plan'))
    WHERE kind = 'subscription';

-- ---------------------------------------------------------------------------
-- Usage, balances and admission
-- ---------------------------------------------------------------------------

CREATE TABLE billing.running_charges (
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
    CONSTRAINT running_charges_reference_key UNIQUE (merchant_id, reference),
    CONSTRAINT running_charges_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT running_charges_posted_check CHECK (posted_through_at >= started_at AND posted_amount >= 0),
    -- A stop posts nothing: a stopped charge is posted through its stop later.
    CONSTRAINT running_charges_stopped_at_check CHECK (stopped_at IS NULL OR posted_through_at <= stopped_at)
);
COMMENT ON TABLE billing.running_charges IS 'Charges billed by the hour while something runs (a host''s resource), at rate_per_hour from start until stopped; postings move what accrued to the balance. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.running_charges.reference IS 'The host''s name for the charge; a repeated start or stop matches on it.';
COMMENT ON COLUMN billing.running_charges.overdraft_amount IS 'How far below zero a prepaid customer''s capacity may reach; the smallest across its running charges applies.';
COMMENT ON COLUMN billing.running_charges.posted_amount IS 'What has been posted to the balance through posted_through_at.';

CREATE INDEX running_charges_active_idx ON billing.running_charges (merchant_id, id DESC)
    WHERE stopped_at IS NULL;
CREATE INDEX running_charges_customer_id_currency_idx ON billing.running_charges (merchant_id, customer_id, currency)
    WHERE stopped_at IS NULL;
CREATE INDEX running_charges_unposted_idx ON billing.running_charges (merchant_id, customer_id, currency)
    WHERE stopped_at IS DISTINCT FROM posted_through_at;

CREATE TRIGGER immutable_running_charge_facts BEFORE DELETE OR UPDATE ON billing.running_charges
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('stopped_at', 'posted_through_at', 'posted_amount', 'updated_at');

ALTER TABLE billing.invoice_lines ADD CONSTRAINT invoice_lines_running_charge_id_fkey
    FOREIGN KEY (merchant_id, running_charge_id) REFERENCES billing.running_charges (merchant_id, id);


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
    window_ends_at timestamptz CHECK (window_ends_at >= window_starts_at),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, allowance_key),
    CONSTRAINT allowance_balances_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT allowance_balances_meter_key_fkey FOREIGN KEY (merchant_id, meter_key) REFERENCES billing.catalog_meters (merchant_id, key) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.allowance_balances IS 'A customer''s grant of one metered entitlement, folded through the start of its window: the balance is remaining less the event store''s usage of the window and every later one, each closed window refreshing it, so reads write nothing. A fold (the fold job once a window closes, or the next exact Consume or staff refill) burns closed windows into it under the customer lock, once; a reversal gives back to remaining without one; a customer whose usage is never folded and who never consumes exactly has no row.';
COMMENT ON COLUMN billing.allowance_balances.allowance_key IS 'The catalog allowance the grant is of: allowances on one meter each keep their own.';
COMMENT ON COLUMN billing.allowance_balances.remaining IS 'Micro-units of the meter''s unit held at window_starts_at less the exact consumptions since; the event store''s usage of the window is not in it.';
COMMENT ON COLUMN billing.allowance_balances.amount IS 'The amount the window was issued with, as the customer''s levels gave it. With the rollover amounts and preserve_overage_at_reset, the terms it was last settled under: windows that close before the current one reset under them, and only the current one takes the customer''s terms now (a changed amount moves it by the difference), so a level never pays out for periods before the customer had it.';
COMMENT ON COLUMN billing.allowance_balances.window_starts_at IS 'The start of the window remaining is held in: every window before it is folded, and usage the event store places before it is not counted.';
COMMENT ON COLUMN billing.allowance_balances.window_ends_at IS 'The window''s end, when it refreshes; NULL for a lifetime allowance, equal to window_starts_at when a session or first-use window closed and none is open.';

CREATE INDEX allowance_balances_allowance_key_idx ON billing.allowance_balances (merchant_id, allowance_key);
COMMENT ON INDEX billing.allowance_balances_allowance_key_idx IS 'Whether an allowance has balances, before its meter or usage period may change.';

CREATE TABLE billing.charge_checkpoints (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    meter_key text NOT NULL,
    checkpoint_at timestamptz NOT NULL,
    windows jsonb NOT NULL CHECK (jsonb_typeof(windows) = 'array'),
    excess jsonb NOT NULL CHECK (jsonb_typeof(excess) = 'array'),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, meter_key),
    CONSTRAINT charge_checkpoints_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT charge_checkpoints_meter_key_fkey FOREIGN KEY (merchant_id, meter_key) REFERENCES billing.catalog_meters (merchant_id, key) ON DELETE CASCADE
);
COMMENT ON TABLE billing.charge_checkpoints IS 'Where a customer''s meter that allowances with overage charge include stood at checkpoint_at, a midnight older than the ingest window, so no usage before it still arrives: billing walks the meter''s charged usage from it, not from the start. The fold job moves it forward, at most daily, never back.';
COMMENT ON COLUMN billing.charge_checkpoints.windows IS 'Each allowance''s window that ends after checkpoint_at, with the meter''s usage of it so far: [{allowance, period, starts_at, ends_at, used}], used in micro-units as a string.';
COMMENT ON COLUMN billing.charge_checkpoints.excess IS 'What the allowances left billable before checkpoint_at of each priced line of a pricing period still read: [{currency, period_starts_at, price_id, cell, units}], units in micro-units as a string.';

CREATE TABLE billing.allowance_log (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL,
    customer_id uuid NOT NULL,
    meter_key text NOT NULL,
    type text NOT NULL,
    allowance_key text NOT NULL CHECK (allowance_key ~ '^[a-z][a-z0-9_-]{0,63}$'),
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
CREATE INDEX allowance_log_meter_key_idx ON billing.allowance_log (merchant_id, meter_key);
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

-- The posted failed-usage positions: what postings charged of each family
-- of a customer's overlapping grace windows, read from the event store
-- (limit_usage), recorded on the window ending last. The next posting
-- charges what the family holds beyond its graces less their sum.
CREATE TABLE billing.failed_usage_totals (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    window_key text NOT NULL CHECK (btrim(window_key) <> ''),
    window_starts_at timestamptz NOT NULL,
    window_ends_at timestamptz NOT NULL,
    charged bigint NOT NULL CHECK (charged > 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, currency, window_key, window_starts_at, window_ends_at),
    CONSTRAINT failed_usage_totals_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT failed_usage_totals_window_check CHECK (window_ends_at > window_starts_at)
);
COMMENT ON TABLE billing.failed_usage_totals IS 'Posted failed-usage positions per customer, currency and grace window (the billing policy''s key and the window''s span): what postings charged of the family of overlapping windows it ended last in, a family''s posted charge being the sum over its windows; written only by postings, so a resend, a replayed posting or a restore never charges a family twice. Retention: rows are deleted two days after their window is last read, 113 days after window_ends_at.';
COMMENT ON COLUMN billing.failed_usage_totals.charged IS 'What postings charged of the window''s family while it ended last, in micros of its currency (never a merchant''s unit): what the family''s windows hold beyond their graces, each failure once.';

CREATE INDEX failed_usage_totals_ended_idx ON billing.failed_usage_totals (merchant_id, window_ends_at);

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
    version integer NOT NULL,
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

CREATE INDEX eventlog_expired_merchants ON billing.eventlog_events (recorded_at, merchant_id, "position");
CREATE INDEX eventlog_merchant_retention ON billing.eventlog_events (merchant_id, recorded_at, "position");
CREATE INDEX eventlog_merchant_type_position ON billing.eventlog_events (merchant_id, event_type, "position");
CREATE INDEX eventlog_merchant_subject ON billing.eventlog_events (merchant_id, subject_id, event_type);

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
    snoozed_by text CHECK (snoozed_by <> ''),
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
    CONSTRAINT incidents_snoozed_check CHECK ((snoozed_until IS NULL) = (snoozed_by IS NULL)),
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

CREATE TABLE billing.mrr_log (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    kind text NOT NULL CHECK (kind IN ('level', 'cancel', 'risk')),
    occurred_at timestamptz NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    change_id uuid NOT NULL,
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    product_id uuid,
    price_id uuid,
    mrr_before bigint CHECK (mrr_before BETWEEN 0 AND 1000000000000000),
    mrr bigint CHECK (mrr BETWEEN 0 AND 1000000000000000),
    cause text CHECK (cause IN ('subscribed', 'resumed', 'renewed', 'price_change', 'seat_change', 'prune')),
    imported boolean,
    returned boolean,
    action text CHECK (action IN ('decided', 'reversed', 'amended')),
    cancel_type text CHECK (cancel_type IN ('user', 'merchant', 'expired', 'chargeback', 'upgrade', 'provider', 'abandoned', 'unknown')),
    decided_at timestamptz,
    ends_at timestamptz,
    reason text CHECK (reason <> ''),
    actor text CHECK (actor <> ''),
    origin text CHECK (origin <> ''),
    risk_reason text CHECK (risk_reason IN ('past_due', 'needs_payment_method', 'unverified')),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT mrr_log_subscription_id_fkey FOREIGN KEY (merchant_id, customer_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT mrr_log_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT mrr_log_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT mrr_log_level_check CHECK (CASE WHEN kind = 'level'
        THEN num_nonnulls(currency, product_id, price_id, mrr_before, mrr, cause, imported, returned) = 8 AND mrr <> mrr_before AND (NOT returned OR mrr_before = 0)
        ELSE num_nonnulls(currency, product_id, price_id, mrr_before, mrr, cause, imported, returned) = 0 END),
    CONSTRAINT mrr_log_cancel_check CHECK (CASE WHEN kind = 'cancel'
        THEN action IS NOT NULL AND (action = 'reversed') = (cancel_type IS NULL) AND (action = 'reversed') = (decided_at IS NULL)
            AND (action <> 'reversed' OR num_nonnulls(ends_at, reason) = 0) AND (ends_at IS NULL OR ends_at >= decided_at)
        ELSE num_nonnulls(action, cancel_type, decided_at, ends_at, reason, actor, origin) = 0 END),
    CONSTRAINT mrr_log_risk_check CHECK (kind = 'risk' OR risk_reason IS NULL)
);
COMMENT ON TABLE billing.mrr_log IS 'Each subscription''s monthly recurring revenue (MRR) facts as they change: its level, its cancel decisions and the reason its MRR is at risk. Movements, churn, cancellations and at-risk MRR are computed from it when read. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.mrr_log.kind IS 'level: what the subscription adds while live changed; cancel: a cancel decided, reversed (a resume) or amended; risk: the reason its MRR is at risk changed.';
COMMENT ON COLUMN billing.mrr_log.occurred_at IS 'The business instant of the change: its writer''s, a subscription''s start, or a bill''s period start in history a read of its provider wrote. Never ahead of the write.';
COMMENT ON COLUMN billing.mrr_log.change_id IS 'One per writing transaction: a customer''s rows of one transaction at one instant are one movement; imported history joins its other changes at its instant.';
COMMENT ON COLUMN billing.mrr_log.mrr IS 'What the subscription adds to MRR while live, in currency for product_id, after the change; mrr_before before it. A move to another product or currency leaves one (mrr 0) and enters the other.';
COMMENT ON COLUMN billing.mrr_log.imported IS 'History a read of its provider wrote: its next restate replaces it.';
COMMENT ON COLUMN billing.mrr_log.returned IS 'Entering from none, the customer had paid for an earlier subscription: a first MRR then is a reactivation. Kept because the payments that show it are pruned.';
COMMENT ON COLUMN billing.mrr_log.decided_at IS 'When the cancel was decided: as its source dates it, else the earliest evidence (its end, or when it was recorded).';
COMMENT ON COLUMN billing.mrr_log.ends_at IS 'When the canceled subscription''s MRR ends; NULL when no source dated it, which ends it at decided_at. An upgrade ends it at decided_at. Nothing is written then.';
COMMENT ON COLUMN billing.mrr_log.reason IS 'A staff member''s or the system''s reason for the cancel.';
COMMENT ON COLUMN billing.mrr_log.risk_reason IS 'Why its MRR is at risk from its status from now on: past_due, needs_payment_method or unverified (unconfirmed by a read); NULL when healthy. Canceled at its period end it keeps the reason until its MRR ends.';

-- Every read: one index-only scan of a merchant's facts by subscription and time.
CREATE INDEX mrr_log_subscription_id_idx ON billing.mrr_log (merchant_id, subscription_id, occurred_at, id)
    INCLUDE (customer_id, kind, change_id, currency, product_id, price_id, mrr_before, mrr, cause, imported, returned, action, cancel_type, decided_at, ends_at, risk_reason);
CREATE INDEX mrr_log_customer_id_idx ON billing.mrr_log (merchant_id, customer_id, occurred_at)
    INCLUDE (subscription_id, mrr) WHERE kind = 'level';

-- Append-only. A restate replaces its subscription's imported level rows: the
-- transaction names the subscription in openrails.restated_subscription_id.
CREATE FUNCTION billing.guard_mrr_log() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' AND OLD.kind = 'level' AND OLD.imported
        AND current_setting('openrails.restated_subscription_id', true) = OLD.subscription_id::text THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION '% is not permitted on immutable billing facts in %', TG_OP, TG_TABLE_NAME USING ERRCODE='23514';
END;
$$;
COMMENT ON FUNCTION billing.guard_mrr_log() IS 'Refuses every UPDATE and DELETE on mrr_log except a restate''s delete of the imported level rows of the subscription openrails.restated_subscription_id names.';
REVOKE ALL ON FUNCTION billing.guard_mrr_log() FROM PUBLIC;

CREATE TRIGGER immutable_mrr_log BEFORE UPDATE OR DELETE ON billing.mrr_log
    FOR EACH ROW EXECUTE FUNCTION billing.guard_mrr_log();
CREATE TRIGGER immutable_mrr_log_truncate BEFORE TRUNCATE ON billing.mrr_log
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
