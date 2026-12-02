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
-- column the period counts from, TG_ARGV[1] the period.
CREATE FUNCTION billing.guard_retention_delete() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF current_setting('openrails.retention_table', true) IS NOT DISTINCT FROM TG_TABLE_NAME::text
       AND (to_jsonb(OLD)->>TG_ARGV[0])::timestamptz < now() - TG_ARGV[1]::interval THEN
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
    retired_at timestamptz,
    group_release_completed_at timestamptz,
    catalog_revision bigint NOT NULL DEFAULT 0 CHECK (catalog_revision >= 0),
    slug_changed_at timestamptz,
    tenant_id uuid,
    PRIMARY KEY (id),
    CONSTRAINT merchants_tenant_group_check CHECK (tenant_id IS NULL OR (permission_group_id IS NOT NULL AND permission_group_id = id::text))
);
COMMENT ON TABLE billing.merchants IS 'The businesses OpenRails bills for, one row per merchant: its public name (slug), status and the AuthKit group that holds its staff permissions.';
COMMENT ON COLUMN billing.merchants.slug IS 'Public name, unique among live merchants and unexpired former names (merchant_slug_aliases).';
COMMENT ON COLUMN billing.merchants.permission_group_id IS 'The merchant''s AuthKit permission group, with no foreign key into the auth schema; NULL for a host-owned merchant without a control plane.';
COMMENT ON COLUMN billing.merchants.slug_changed_at IS 'Last rename; the rename interval counts from it.';
COMMENT ON COLUMN billing.merchants.tenant_id IS 'The business tenant bound one-to-one to this merchant: immutable, never inferred; NULL when unbound.';

CREATE UNIQUE INDEX merchants_permission_group_id_key ON billing.merchants (permission_group_id)
    WHERE permission_group_id IS NOT NULL;
CREATE INDEX merchants_retired_at_id_idx ON billing.merchants (retired_at, id)
    WHERE retired_at IS NOT NULL AND group_release_completed_at IS NULL;
CREATE UNIQUE INDEX merchants_slug_key ON billing.merchants (slug) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX merchants_tenant_id_key ON billing.merchants (tenant_id) WHERE tenant_id IS NOT NULL;

CREATE FUNCTION billing.guard_merchant_group_binding() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing' AS $$
BEGIN
    IF OLD.permission_group_id IS NOT NULL AND OLD.permission_group_id IS DISTINCT FROM NEW.permission_group_id THEN
        RAISE EXCEPTION 'merchant group binding is immutable' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- One name namespace across live names and aliases. Claims serialize per name
-- on a transaction lock, so a rename's alias and a concurrent claim of the same
-- name cannot both win.
CREATE FUNCTION billing.guard_merchant_name() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing' AS $$
BEGIN
    IF NEW.deleted_at IS NOT NULL THEN
        IF TG_OP = 'UPDATE' AND OLD.deleted_at IS NULL THEN
            DELETE FROM billing.merchant_slug_aliases WHERE merchant_id = NEW.id;
        END IF;
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.deleted_at IS NULL THEN
        IF OLD.slug = NEW.slug THEN
            RETURN NEW;
        END IF;
        PERFORM pg_advisory_xact_lock(1106, hashtext(least(OLD.slug, NEW.slug)));
        PERFORM pg_advisory_xact_lock(1106, hashtext(greatest(OLD.slug, NEW.slug)));
    ELSE
        PERFORM pg_advisory_xact_lock(1106, hashtext(NEW.slug));
    END IF;
    DELETE FROM billing.merchant_slug_aliases
     WHERE slug = NEW.slug AND (merchant_id = NEW.id OR expires_at <= now());
    IF EXISTS (SELECT 1 FROM billing.merchant_slug_aliases WHERE slug = NEW.slug) THEN
        RAISE EXCEPTION 'merchant name % is another merchant''s former name', NEW.slug
            USING ERRCODE = '23505', CONSTRAINT = 'merchant_slug_aliases_pkey';
    END IF;
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.guard_merchant_name() IS 'A live merchant name is never another merchant''s unexpired former name; leaving the directory releases a merchant''s former names. Raises 23505 on merchant_slug_aliases_pkey.';
REVOKE ALL ON FUNCTION billing.guard_merchant_name() FROM PUBLIC;

CREATE FUNCTION billing.guard_merchant_retirement() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing' AS $$
BEGIN
    IF OLD.retired_at IS NOT NULL AND NEW.retired_at IS DISTINCT FROM OLD.retired_at THEN
        RAISE EXCEPTION 'merchant retirement is irreversible' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END;
$$;
REVOKE ALL ON FUNCTION billing.guard_merchant_retirement() FROM PUBLIC;

CREATE FUNCTION billing.guard_merchant_tenant_binding() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.tenant_id IS NOT NULL AND (
        NEW.tenant_id IS DISTINCT FROM OLD.tenant_id OR
        NEW.permission_group_id IS DISTINCT FROM OLD.permission_group_id
    ) THEN
        RAISE EXCEPTION 'merchant tenant binding is immutable';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_merchant_name BEFORE INSERT OR UPDATE OF slug, deleted_at ON billing.merchants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_merchant_name();
CREATE TRIGGER guard_merchant_retirement BEFORE UPDATE OF retired_at ON billing.merchants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_merchant_retirement();
CREATE TRIGGER immutable_merchant_group_binding BEFORE UPDATE OF permission_group_id ON billing.merchants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_merchant_group_binding();
CREATE TRIGGER merchants_tenant_binding_immutable BEFORE UPDATE OF tenant_id, permission_group_id ON billing.merchants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_merchant_tenant_binding();

CREATE TABLE billing.merchant_slug_aliases (
    slug text NOT NULL,
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    expires_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (slug)
);
COMMENT ON TABLE billing.merchant_slug_aliases IS 'A merchant''s former public names (slugs) after a rename: each still leads to the merchant and stays reserved until it expires.';

CREATE INDEX merchant_slug_aliases_merchant_id_idx ON billing.merchant_slug_aliases (merchant_id);

-- One row of operator controls per merchant replaces its write posture, its
-- destructive-action policy, the deployment's destructive switch and the
-- boot-time engine admission hold: how much OpenRails writes to the
-- merchant's providers, whether the charges OpenRails initiates for it wait,
-- and whether its destructive convergence runs. No row is writes readonly,
-- rebills held and destructive actions disarmed: a new merchant writes nothing
-- to a provider until an operator turns its writes on.
CREATE TABLE billing.merchant_controls (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    writes text NOT NULL CHECK (writes IN ('full', 'limited', 'readonly')),
    rebills_held boolean NOT NULL,
    destructive_armed boolean NOT NULL,
    first_pull_completed_at timestamptz,
    inbox_restore_required boolean NOT NULL DEFAULT false,
    changed_by text CHECK (changed_by <> ''),
    reason text CHECK (reason <> ''),
    changed_at timestamptz,
    PRIMARY KEY (merchant_id),
    CONSTRAINT merchant_controls_change_check CHECK ((changed_by IS NULL) = (reason IS NULL) AND (reason IS NULL) = (changed_at IS NULL))
);
COMMENT ON TABLE billing.merchant_controls IS 'A merchant''s three operator safety switches: how much OpenRails may write to its PSPs, whether its automatic charges are held, and whether destructive actions run. No row means all off: readonly, rebills held, destructive disarmed.';
COMMENT ON COLUMN billing.merchant_controls.writes IS 'Provider writes: limited holds what the system initiates; readonly sends nothing.';
COMMENT ON COLUMN billing.merchant_controls.rebills_held IS 'While set, merchant-initiated charges (renewals, rebills, dunning retries, usage collection) wait; customer-initiated ones never do.';
COMMENT ON COLUMN billing.merchant_controls.destructive_armed IS 'Destructive convergence (cancellation, revocation, provider deletes, pull overwrites) runs only while set.';
COMMENT ON COLUMN billing.merchant_controls.first_pull_completed_at IS 'When a completed pull first surveyed the merchant; no destructive decision rests on older evidence.';
COMMENT ON COLUMN billing.merchant_controls.inbox_restore_required IS 'Set by a billing restore: no account-notification inbox publication until RestoreNotificationOrdering restores the ordering.';

CREATE TABLE billing.change_log (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    occurred_at timestamptz NOT NULL DEFAULT now(),
    actor text NOT NULL CHECK (octet_length(actor) <= 4200 AND (actor ~ '^(staff|customer):.' OR actor ~ '^provider:[a-z][a-z0-9_]{0,31}$' OR actor IN ('system', 'file', 'vault'))),
    source text NOT NULL CHECK (source IN ('api', 'customer', 'console', 'catalog_apply', 'cli', 'reload', 'job', 'intent', 'webhook', 'provider_read')),
    object_type text NOT NULL CHECK (object_type IN ('product', 'price', 'meter', 'limit', 'merchant', 'messages', 'psp', 'custodian', 'controls')),
    object_id text NOT NULL CHECK (octet_length(object_id) BETWEEN 1 AND 512),
    action text NOT NULL CHECK (action IN ('create', 'update', 'archive', 'unarchive', 'delete', 'key_add', 'key_remove', 'key_rename', 'move')),
    changes jsonb NOT NULL CHECK (jsonb_typeof(changes) = 'object' AND jsonb_typeof(changes->'version') = 'number' AND octet_length(changes::text) <= 262144),
    reason text CHECK (octet_length(reason) BETWEEN 1 AND 1024),
    request_id text CHECK (octet_length(request_id) BETWEEN 1 AND 128),
    operation_id uuid,
    PRIMARY KEY (merchant_id, id)
);
COMMENT ON TABLE billing.change_log IS 'History of each configuration change to a merchant (catalog objects, PSPs, card vaults, controls, messages, settings): before and after, by whom and how. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.change_log.actor IS 'staff:<invoker>, customer:<invoker>, provider:<rail>, or system, file or vault.';
COMMENT ON COLUMN billing.change_log.object_id IS 'The object''s key: product:price for a price, the merchant id for the merchant and messages.';
COMMENT ON COLUMN billing.change_log.changes IS 'The changed fields before and after, versioned; a credential reads "changed".';

CREATE INDEX change_log_object_idx ON billing.change_log (merchant_id, object_type, object_id, occurred_at);
CREATE INDEX change_log_occurred_at_idx ON billing.change_log (merchant_id, occurred_at);

-- Append-only. A merchant purge keeps it, like the ledger.
-- It is not in the billing restore guard: a destination records its own
-- configuration's history as soon as that configuration loads, and could
-- never delete it, so an archive's entries join it.
CREATE TRIGGER immutable_change_log BEFORE DELETE OR UPDATE ON billing.change_log
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_change_log_truncate BEFORE TRUNCATE ON billing.change_log
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.provisioning_tokens (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    name text NOT NULL CHECK (name = btrim(name) AND name <> '' AND octet_length(name) <= 128),
    declared boolean NOT NULL,
    token_sha256 bytea NOT NULL CHECK (octet_length(token_sha256) = 32),
    last_used_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id)
);
COMMENT ON TABLE billing.provisioning_tokens IS 'Tokens a merchant''s user directory uses to push customer contacts to /scim/v2; only each token''s SHA-256 is stored, and revoking deletes the row.';
COMMENT ON COLUMN billing.provisioning_tokens.declared IS 'Declared as the merchant''s secrets.scim_token; at most one per merchant.';

CREATE UNIQUE INDEX provisioning_tokens_declared_key ON billing.provisioning_tokens (merchant_id)
    WHERE declared;
CREATE UNIQUE INDEX provisioning_tokens_token_sha256_key ON billing.provisioning_tokens (token_sha256);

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

-- Exclusive work holds a lease row its holder renews while it runs, not a
-- session's advisory lock: no connection is held for it, and a holder that
-- dies stops renewing, so its lease lapses.
CREATE TABLE billing.run_leases (
    key text NOT NULL CHECK (key <> ''),
    holder text NOT NULL CHECK (holder <> ''),
    expires_at timestamptz NOT NULL,
    claimed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (key)
);
COMMENT ON TABLE billing.run_leases IS 'Exclusive running work across the deployment: which fleet runs each periodic kind, which run of a pass is running, and each merchant''s running pull.';
COMMENT ON COLUMN billing.run_leases.key IS 'The job kind or schedule name; a running pass''s adds .run; a merchant''s pull is pull:<merchant_id>.';
COMMENT ON COLUMN billing.run_leases.holder IS 'The holding fleet''s River schema, or a running pass''s or pull''s token.';

CREATE TABLE billing.solana_crankers (
    name text NOT NULL CHECK (btrim(name) <> ''),
    public_key text NOT NULL CHECK (btrim(public_key) <> ''),
    pinned_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (name)
);
COMMENT ON TABLE billing.solana_crankers IS 'The deployment''s Solana cranker keys, which publish Solana plans and pull each renewal; one row per cranker, pinned to the public key it first had.';
COMMENT ON COLUMN billing.solana_crankers.name IS 'vault_transit:<key> or local_keypair:<public key>.';
COMMENT ON COLUMN billing.solana_crankers.public_key IS 'The cranker''s public key at its first use.';

-- ---------------------------------------------------------------------------
-- PSPs and custodians
-- ---------------------------------------------------------------------------

CREATE TABLE billing.custodians (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    key text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('basis_theory', 'hyperswitch', 'platform')),
    environment text NOT NULL CHECK (environment IN ('live', 'test')),
    account_id text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT custodians_id_kind_key UNIQUE (merchant_id, id, kind),
    CONSTRAINT custodians_nonempty_check CHECK (btrim(key) <> '' AND btrim(account_id) <> '')
);
COMMENT ON TABLE billing.custodians IS 'Card vaults a merchant has connected (Basis Theory, Hyperswitch, or its partition of the platform vault), one row per vault account; cards stored there point here. A PSP''s settings name one by its key; a card its PSP keeps itself has no row. A vault account belongs to one merchant only, so no merchant can name another''s vault and charge its cards; settings and credentials stay in the merchant''s configuration.';
COMMENT ON COLUMN billing.custodians.key IS 'Manifest key (merchants.<slug>.custodians.<key>) that PSP entries reference.';
COMMENT ON COLUMN billing.custodians.kind IS 'platform is the deployment''s own vault; the others are the merchant''s vendor accounts.';
COMMENT ON COLUMN billing.custodians.account_id IS 'The vendor''s declared tenant id; <tenant id>/<merchant id> for platform.';

CREATE UNIQUE INDEX custodians_key_key ON billing.custodians (merchant_id, lower(key));
CREATE UNIQUE INDEX custodians_kind_environment_account_id_key ON billing.custodians (kind, environment, account_id);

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
COMMENT ON TABLE billing.psps IS 'A merchant''s accounts at payment providers (PSPs), one per account on a rail (NMI, Stripe, CCBill, Solana); payments, subscriptions and PSP-held cards name theirs. Settings and credentials stay in the merchant''s configuration.';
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

CREATE TABLE billing.psp_refresh_watermarks (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id uuid NOT NULL,
    event_domain text NOT NULL CHECK (event_domain IN ('events', 'applied_events', 'completed_events', 'history', 'history_rows', 'transactions', 'bulk_verify', 'roster')),
    watermark_at timestamptz NOT NULL,
    rows_read integer CHECK (rows_read >= 0),
    page integer CHECK (page >= 1),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, psp_id, event_domain),
    CONSTRAINT psp_refresh_watermarks_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT psp_refresh_watermarks_cursor_check CHECK ((page IS NOT NULL) = (event_domain = 'bulk_verify'))
);
COMMENT ON TABLE billing.psp_refresh_watermarks IS 'How far OpenRails has read each PSP''s records, one cursor per kind of read (events, history, daily transactions...); a failed or partial read never moves one.';
COMMENT ON COLUMN billing.psp_refresh_watermarks.event_domain IS 'What watermark_at marks: provider-window progress (events, applied_events, completed_events), history read depth (history, history_rows), the daily transaction read, an interrupted bulk verification, or the last walk of the live roster.';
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

CREATE TABLE billing.provider_catalog_objects (
    merchant_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    kind text NOT NULL CHECK (kind IN ('product', 'price')),
    ref text NOT NULL CHECK (ref <> '' AND octet_length(ref) <= 256),
    product_ref text,
    name text,
    active boolean NOT NULL,
    deleted_at timestamptz,
    amount text CHECK (amount ~ '^[0-9]+(\.[0-9]+)?$'),
    currency text CHECK (currency ~ '^[A-Z][A-Z0-9]{2,9}$'),
    billing_interval_hours integer,
    billing_interval_months integer,
    observed_at timestamptz NOT NULL,
    observed_via text NOT NULL CHECK (observed_via IN ('pull', 'webhook', 'read')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, psp_id, kind, ref),
    CONSTRAINT provider_catalog_objects_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT provider_catalog_objects_terms_check CHECK (
        kind = 'price'
        OR (product_ref IS NULL AND amount IS NULL AND currency IS NULL AND billing_interval_hours IS NULL AND billing_interval_months IS NULL)
    ),
    CONSTRAINT provider_catalog_objects_text_check CHECK (product_ref <> '' AND name <> ''),
    CONSTRAINT provider_catalog_objects_interval_check CHECK (billing_interval_hours IS NULL OR billing_interval_months IS NULL),
    CONSTRAINT provider_catalog_objects_interval_positive_check CHECK (
        (billing_interval_hours IS NULL OR billing_interval_hours > 0)
        AND (billing_interval_months IS NULL OR billing_interval_months > 0)
    )
);
COMMENT ON TABLE billing.provider_catalog_objects IS 'Products and prices as they exist at a PSP (Stripe products and prices, NMI plans), as OpenRails last saw them.';

CREATE TABLE billing.operation_log (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    occurred_at timestamptz NOT NULL DEFAULT now(),
    actor text NOT NULL CHECK (octet_length(actor) <= 4200 AND (actor ~ '^(staff|customer):.' OR actor ~ '^provider:[a-z][a-z0-9_]{0,31}$' OR actor IN ('system', 'file', 'vault'))),
    source text NOT NULL CHECK (source IN ('api', 'customer', 'console', 'catalog_apply', 'cli', 'reload', 'job', 'intent', 'webhook', 'provider_read')),
    object_type text NOT NULL CHECK (object_type IN ('provider_intent')),
    object_id text NOT NULL CHECK (octet_length(object_id) BETWEEN 1 AND 512),
    action text NOT NULL CHECK (action IN ('attempting', 'succeeded', 'failed', 'unknown', 'parked', 'canceled', 'approved')),
    changes jsonb NOT NULL CHECK (jsonb_typeof(changes) = 'object' AND jsonb_typeof(changes->'version') = 'number' AND octet_length(changes::text) <= 262144),
    reason text CHECK (octet_length(reason) BETWEEN 1 AND 1024),
    request_id text CHECK (octet_length(request_id) BETWEEN 1 AND 128),
    operation_id uuid,
    rail text NOT NULL,
    psp_id uuid,
    custodian_id uuid,
    subscription_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT operation_log_custodian_id_fkey FOREIGN KEY (merchant_id, custodian_id) REFERENCES billing.custodians (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT operation_log_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT operation_log_addressed_check CHECK (psp_id IS NOT NULL OR custodian_id IS NOT NULL)
);
COMMENT ON TABLE billing.operation_log IS 'History of every write OpenRails sends to a PSP or card vault: one row per phase (attempting, succeeded, failed...), the first written before the call. Retention: rows are deleted 25 months (761 days) after occurred_at.';
COMMENT ON COLUMN billing.operation_log.actor IS 'Who wanted the operation: staff:<invoker>, customer:<invoker>, provider:<rail> or system.';
COMMENT ON COLUMN billing.operation_log.object_id IS 'The provider intent''s id; an entry whose intent was never recorded names itself.';
COMMENT ON COLUMN billing.operation_log.changes IS 'The intent''s kind, attempt, origin, executor, idempotency key and scrubbed outcome; never credentials, card data or provider bodies.';
COMMENT ON COLUMN billing.operation_log.operation_id IS 'The provider intent the entry belongs to; kept after retention deletes the intent.';

CREATE INDEX operation_log_occurred_at_idx ON billing.operation_log (merchant_id, occurred_at);
CREATE INDEX operation_log_operation_id_idx ON billing.operation_log (merchant_id, operation_id, occurred_at DESC, id DESC);
CREATE INDEX operation_log_subscription_id_idx ON billing.operation_log (merchant_id, subscription_id, occurred_at DESC, id DESC)
    WHERE subscription_id IS NOT NULL;
CREATE INDEX operation_log_psp_id_idx ON billing.operation_log (merchant_id, psp_id)
    WHERE psp_id IS NOT NULL;
CREATE INDEX operation_log_custodian_id_idx ON billing.operation_log (merchant_id, custodian_id)
    WHERE custodian_id IS NOT NULL;

CREATE TRIGGER immutable_operation_log BEFORE UPDATE ON billing.operation_log
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_operation_log_truncate BEFORE TRUNCATE ON billing.operation_log
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- A delete is retention's, past its period, or a merchant purge's, in the
-- transaction that opened the purge's run.
CREATE FUNCTION billing.guard_operation_log_delete() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF current_setting('openrails.retention_table', true) IS NOT DISTINCT FROM 'operation_log'
       AND OLD.occurred_at < now() - interval '761 days' THEN
        RETURN OLD;
    END IF;
    IF EXISTS (
        SELECT 1 FROM billing.maintenance_runs r
         WHERE r.merchant_id = OLD.merchant_id AND r.kind = 'merchant_purge' AND r.status = 'running'
           AND r.xmin = pg_current_xact_id_if_assigned()::xid
    ) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'operation_log rows are deleted only by retention, 761 days after occurred_at, or by a merchant purge' USING ERRCODE='23514';
END;
$$;
COMMENT ON FUNCTION billing.guard_operation_log_delete() IS 'Refuses every DELETE on operation_log except the retention sweep''s (openrails.retention_table names it and the row is 761 days past occurred_at) and a merchant purge''s (the transaction opened its running merchant_purge run).';
REVOKE ALL ON FUNCTION billing.guard_operation_log_delete() FROM PUBLIC;
CREATE TRIGGER retained_operation_log BEFORE DELETE ON billing.operation_log
    FOR EACH ROW EXECUTE FUNCTION billing.guard_operation_log_delete();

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
    status text NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'completed', 'failed', 'reversed')),
    coverage jsonb,
    expected_rows bigint CHECK (expected_rows >= 0),
    affected jsonb,
    reversed_at timestamptz,
    reversed_by text,
    note text,
    summary jsonb,
    inventory_manifest jsonb,
    inventory_total_rows bigint,
    run_class text NOT NULL GENERATED ALWAYS AS (CASE WHEN kind = 'purge_inventory' THEN 'inventory' WHEN kind = 'billing_restore' THEN 'restore' ELSE 'destructive' END) STORED,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT maintenance_runs_id_run_class_key UNIQUE (merchant_id, id, run_class),
    CONSTRAINT maintenance_runs_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT maintenance_runs_kind_check CHECK ((
        (kind IN ('prune', 'approval', 'merchant_purge') AND btrim(actor) <> ''
         AND summary IS NULL AND inventory_manifest IS NULL AND inventory_total_rows IS NULL)
        OR (kind = 'billing_restore' AND actor = 'merchantarchive' AND status IN ('running', 'completed')
         AND psp_id IS NULL AND coverage IS NULL AND expected_rows IS NULL AND affected IS NULL
         AND reversed_at IS NULL AND reversed_by IS NULL AND note IS NULL
         AND inventory_manifest IS NULL AND inventory_total_rows IS NULL
         AND ((status = 'running' AND finished_at IS NULL AND summary IS NULL)
              OR (status = 'completed' AND finished_at IS NOT NULL AND jsonb_typeof(summary) = 'object'
                  AND summary ?& ARRAY['digest', 'rows'] AND jsonb_typeof(summary -> 'digest') = 'string'
                  AND jsonb_typeof(summary -> 'rows') = 'number' AND (summary ->> 'digest') ~ '^[0-9a-f]{64}$' AND (summary ->> 'rows')::bigint >= 0)))
        OR (kind = 'purge_inventory' AND status = 'completed' AND finished_at IS NOT NULL AND psp_id IS NULL
         AND coverage IS NULL AND expected_rows IS NULL AND affected IS NULL
         AND reversed_at IS NULL AND reversed_by IS NULL AND summary IS NULL
         AND inventory_manifest IS NOT NULL AND jsonb_typeof(inventory_manifest) = 'object'
         AND jsonb_typeof(inventory_manifest -> 'total_rows') = 'number'
         AND inventory_total_rows IS NOT NULL AND inventory_total_rows >= 0
         AND inventory_total_rows = (inventory_manifest ->> 'total_rows')::bigint)
    ) IS TRUE)
);
COMMENT ON TABLE billing.maintenance_runs IS 'Bulk maintenance runs on a merchant''s data (prune, approval, merchant purge, usage discard, billing restore, purge inventory): who ran each, when and what it touched. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.maintenance_runs.coverage IS 'The coverage proof that authorized a destructive run.';
COMMENT ON COLUMN billing.maintenance_runs.inventory_manifest IS 'A purge''s row counts, secret names and omitted resources; not a backup.';
COMMENT ON COLUMN billing.maintenance_runs.run_class IS 'Child foreign keys include it so they reference only destructive runs.';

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
        PERFORM billing.check_billing_restore_ledger(NEW.merchant_id);
        PERFORM billing.check_billing_restore_credit_grants(NEW.merchant_id);
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER immutable_maintenance_run_facts BEFORE UPDATE ON billing.maintenance_runs
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('finished_at', 'status', 'summary', 'affected', 'reversed_at', 'reversed_by', 'note', 'run_class');
CREATE TRIGGER immutable_maintenance_runs_delete BEFORE DELETE ON billing.maintenance_runs
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_maintenance_runs_truncate BEFORE TRUNCATE ON billing.maintenance_runs
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE CONSTRAINT TRIGGER require_finished_billing_restore AFTER INSERT OR UPDATE ON billing.maintenance_runs DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION billing.require_finished_billing_restore();

CREATE TABLE billing.destructive_run_before_images (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    destructive_run_id uuid NOT NULL,
    table_name text NOT NULL,
    row_id uuid NOT NULL,
    before jsonb NOT NULL,
    captured_at timestamptz NOT NULL DEFAULT now(),
    restored_at timestamptz,
    destructive_run_class text NOT NULL GENERATED ALWAYS AS ('destructive') STORED,
    after_lifecycle_rev bigint,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT destructive_run_before_images_run_fkey FOREIGN KEY (merchant_id, destructive_run_id, destructive_run_class) REFERENCES billing.maintenance_runs (merchant_id, id, run_class) ON DELETE RESTRICT,
    CONSTRAINT destructive_run_before_images_table_check CHECK (table_name IN ('subscriptions', 'product_access'))
);
COMMENT ON TABLE billing.destructive_run_before_images IS 'Copies of each row a destructive run changed, as it was before, so `openrails undo-run` can put it back. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.destructive_run_before_images.before IS 'to_jsonb(row) captured inside the run; the restore reads typed columns from it.';
COMMENT ON COLUMN billing.destructive_run_before_images.restored_at IS 'When the reverse replayed the image; an access image gives back only the end of a window the run bounded.';
COMMENT ON COLUMN billing.destructive_run_before_images.after_lifecycle_rev IS 'The subscription''s lifecycle_rev after the run''s write; the reverse restores the row only while it still matches, never when NULL.';

CREATE UNIQUE INDEX destructive_run_before_images_identity_key ON billing.destructive_run_before_images (merchant_id, destructive_run_id, table_name, row_id);
COMMENT ON INDEX billing.destructive_run_before_images_identity_key IS 'One image per run, table and row: the first capture wins.';

CREATE FUNCTION billing.guard_before_image() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR (OLD.after_lifecycle_rev IS NOT NULL AND NEW.after_lifecycle_rev IS DISTINCT FROM OLD.after_lifecycle_rev)
       OR (to_jsonb(NEW) - ARRAY['restored_at','destructive_run_class','after_lifecycle_rev'])
          IS DISTINCT FROM (to_jsonb(OLD) - ARRAY['restored_at','destructive_run_class','after_lifecycle_rev']) THEN
        RAISE EXCEPTION 'immutable billing facts in % cannot be rewritten', TG_TABLE_NAME USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER immutable_destructive_before_images BEFORE DELETE OR UPDATE ON billing.destructive_run_before_images
    FOR EACH ROW EXECUTE FUNCTION billing.guard_before_image();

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
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT destructive_actions_admission_sequence_key UNIQUE (admission_sequence),
    CONSTRAINT destructive_actions_lifecycle_check CHECK (
        (state = 'reserved' AND started_at IS NULL AND finished_at IS NULL)
        OR (state IN ('started', 'uncertain') AND started_at IS NOT NULL AND finished_at IS NULL)
        OR (state = 'succeeded' AND started_at IS NOT NULL AND finished_at IS NOT NULL AND completion_sequence IS NOT NULL)
        OR (state = 'no_effect' AND finished_at IS NOT NULL)
    )
);
COMMENT ON TABLE billing.destructive_actions IS 'The record of each destructive command admitted (refund, cancellation, card removal, revocation, write-off, catalog change...): who asked, on what, and how it ended. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.destructive_actions.origin IS 'Who asked: staff, the in-process host, or named automation.';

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

CREATE TABLE billing.destructive_holds (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    scope text NOT NULL CHECK (scope IN ('merchant', 'deployment', 'erasure')),
    scope_key text NOT NULL CHECK (btrim(scope_key) <> ''),
    actor_issuer text NOT NULL CHECK (btrim(actor_issuer) <> ''),
    actor_id text NOT NULL CHECK (btrim(actor_id) <> ''),
    credential text CHECK (credential <> ''),
    action_kind text NOT NULL,
    target text NOT NULL CHECK (btrim(target) <> ''),
    window_name text NOT NULL CHECK (window_name IN ('hour', 'day')),
    observed bigint NOT NULL CHECK (observed >= 0),
    requested bigint NOT NULL CHECK (requested > 0),
    ceiling bigint NOT NULL CHECK (ceiling > 0),
    opened_at timestamptz NOT NULL,
    cleared_at timestamptz,
    clear_through_sequence bigint,
    cleared_by_issuer text,
    cleared_by_id text,
    clear_reason text,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT destructive_holds_clear_check CHECK (
        (clear_through_sequence IS NULL AND cleared_by_issuer IS NULL AND cleared_by_id IS NULL AND clear_reason IS NULL AND (cleared_at IS NULL OR scope <> 'erasure'))
        OR (cleared_at IS NOT NULL AND clear_through_sequence IS NOT NULL AND clear_through_sequence >= 0 AND cleared_by_issuer IS NOT NULL AND btrim(cleared_by_issuer) <> '' AND cleared_by_id IS NOT NULL AND btrim(cleared_by_id) <> '' AND clear_reason IS NOT NULL AND btrim(clear_reason) <> '' AND (cleared_by_id IS DISTINCT FROM actor_id OR (actor_issuer <> 'openrails:unqualified' AND cleared_by_issuer IS DISTINCT FROM actor_issuer)))
    )
);
COMMENT ON TABLE billing.destructive_holds IS 'Trips of the destructive-action breaker (merchant and deployment quotas) and erasure holds, with how each ended. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.destructive_holds.cleared_at IS 'When it ended: a person''s reset (cleared_by_*), or a breaker trip whose windows rolled back under quota (no cleared_by).';

CREATE INDEX destructive_holds_epoch_idx ON billing.destructive_holds (scope_key, cleared_at DESC)
    WHERE cleared_at IS NOT NULL;
CREATE UNIQUE INDEX destructive_holds_open_scope_key ON billing.destructive_holds (scope_key)
    WHERE cleared_at IS NULL;

CREATE FUNCTION billing.guard_destructive_hold_clear() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.cleared_at IS NOT NULL AND NEW IS DISTINCT FROM OLD THEN
   RAISE EXCEPTION 'destructive hold clear is final' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END; $$;

CREATE TRIGGER destructive_holds_clear BEFORE UPDATE ON billing.destructive_holds
    FOR EACH ROW EXECUTE FUNCTION billing.guard_destructive_hold_clear();
CREATE TRIGGER destructive_holds_immutable BEFORE UPDATE ON billing.destructive_holds
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('cleared_at', 'clear_through_sequence', 'cleared_by_issuer', 'cleared_by_id', 'clear_reason');
CREATE TRIGGER destructive_holds_no_delete BEFORE DELETE ON billing.destructive_holds
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.external_write_admissions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    class text NOT NULL CHECK (class IN ('actions', 'decline_cleanup', 'charge', 'email')),
    operation_key text NOT NULL CHECK (operation_key ~ '^[0-9a-f]{64}$'),
    kind text NOT NULL CHECK (btrim(kind) <> '' AND octet_length(kind) <= 128),
    target text NOT NULL CHECK (btrim(target) <> '' AND octet_length(target) <= 2048),
    admitted_at timestamptz NOT NULL,
    admission_sequence bigint NOT NULL GENERATED ALWAYS AS IDENTITY UNIQUE,
    PRIMARY KEY (merchant_id, class, operation_key)
);
COMMENT ON TABLE billing.external_write_admissions IS 'First breaker admission for each logical external write, shared across replicas. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.external_write_admissions.operation_key IS 'SHA-256 of the caller-generated identity of the external operation.';

CREATE INDEX external_write_admissions_merchant_recent_idx ON billing.external_write_admissions (merchant_id, class, admitted_at);
CREATE INDEX external_write_admissions_deployment_recent_idx ON billing.external_write_admissions (class, admitted_at);

CREATE TRIGGER immutable_external_write_admissions BEFORE UPDATE OR DELETE ON billing.external_write_admissions
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- The NOT NULL constraints keep the names of the table's first spelling.
-- ---------------------------------------------------------------------------
-- Customers
-- ---------------------------------------------------------------------------

CREATE TABLE billing.customers (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    issuer text CHECK (issuer = btrim(issuer) AND issuer <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    billing_policy text CHECK (billing_policy <> ''),
    signed_in_at timestamptz,
    invoice_net_terms_days integer CHECK (invoice_net_terms_days >= 0),
    invoice_collection_method text CHECK (invoice_collection_method IN ('charge_automatically', 'send_invoice')),
    invoice_po_number text CHECK (invoice_po_number <> ''),
    invoice_tax jsonb,
    invoice_billing_contacts jsonb,
    invoice_memo text CHECK (invoice_memo <> ''),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT customers_invoice_profile_check CHECK (
        (invoice_collection_method IS NULL) = (invoice_net_terms_days IS NULL)
        AND (invoice_collection_method IS NOT NULL
             OR (invoice_po_number IS NULL AND invoice_tax IS NULL AND invoice_billing_contacts IS NULL AND invoice_memo IS NULL))
    )
);
COMMENT ON TABLE billing.customers IS 'A merchant''s customers, one row each: its id is the subject id its sign-in issuer gives it (issuer NULL for the host''s own users).';
COMMENT ON COLUMN billing.customers.issuer IS 'The trusted issuer of the subject id, fixed at creation; NULL for the host''s own users.';
COMMENT ON COLUMN billing.customers.billing_policy IS 'The staff-assigned billing policy by name; NULL follows the tier, then the default.';
COMMENT ON COLUMN billing.customers.signed_in_at IS 'When the customer first signed in with a credential from its issuer, never an assertion or mapping; archives omit it.';
COMMENT ON COLUMN billing.customers.invoice_collection_method IS 'The customer''s invoice profile, copied onto its usage invoices with the other invoice_ columns; NULL has none (net 0, charged automatically).';

CREATE INDEX customers_billing_policy_idx ON billing.customers (merchant_id, billing_policy)
    WHERE billing_policy IS NOT NULL;
CREATE INDEX customers_id_idx ON billing.customers (id, merchant_id);

CREATE TABLE billing.customer_contacts (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    email text CHECK (email = btrim(email) AND email <> '' AND octet_length(email) <= 320),
    display_name text CHECK (display_name = btrim(display_name) AND display_name <> '' AND octet_length(display_name) <= 256),
    user_name text CHECK (user_name = btrim(user_name) AND user_name <> '' AND octet_length(user_name) <= 256),
    active boolean,
    provisioned_at timestamptz,
    directory_updated_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id),
    CONSTRAINT customer_contacts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.customer_contacts IS 'A customer''s email, name and username as the merchant''s directory last reported them (SCIM, its import or the customer''s sign-in), used to address and show it.';
COMMENT ON COLUMN billing.customer_contacts.active IS 'SCIM active, shown but never enforced.';
COMMENT ON COLUMN billing.customer_contacts.provisioned_at IS 'The User''s SCIM meta.created; NULL when no SCIM client holds it.';
COMMENT ON COLUMN billing.customer_contacts.directory_updated_at IS 'When the directory last changed these values: a SCIM write or erasure by OpenRails'' clock, an import by its as_of; NULL from a sign-in''s undated claims. An older write is ignored.';
COMMENT ON COLUMN billing.customer_contacts.updated_at IS 'Last write here, served as SCIM meta.lastModified.';

CREATE INDEX customer_contacts_email_idx ON billing.customer_contacts (merchant_id, lower(email))
    WHERE email IS NOT NULL;
CREATE INDEX customer_contacts_provisioned_idx ON billing.customer_contacts (merchant_id, provisioned_at, customer_id)
    WHERE provisioned_at IS NOT NULL;
CREATE UNIQUE INDEX customer_contacts_user_name_key ON billing.customer_contacts (merchant_id, lower(user_name))
    WHERE provisioned_at IS NOT NULL;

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
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT products_key_key UNIQUE (merchant_id, key),
    CONSTRAINT products_deleted_archived_check CHECK (deleted_at IS NULL OR archived)
);
COMMENT ON TABLE billing.products IS 'The things a merchant sells (catalog products): name, tier group, ownership rule, entitlements and the credit a purchase grants; prices belong to a product. A product is archived or soft-deleted, never removed. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.products.tier_group IS 'Products in one group are mutually exclusive: moving between them is an upgrade or downgrade.';
COMMENT ON COLUMN billing.products.tier_rank IS 'Higher is more premium; orders upgrades and downgrades within tier_group.';
COMMENT ON COLUMN billing.products.revision IS 'Advances when the product or its entitlement keys change.';
COMMENT ON COLUMN billing.products.credit_grant IS 'The credit a purchase grants; accepted purchases freeze its amount and expiry.';
COMMENT ON COLUMN billing.products.ownership IS 'How holdings combine: unique (one live, per tier group), consumable (units stack) or extend (windows queue); NULL derives it.';
COMMENT ON COLUMN billing.products.deleted_at IS 'Declaring the key again revives a deleted product.';
COMMENT ON COLUMN billing.products.required_entitlements IS 'Keys a customer must hold to order the product, in byte order.';

CREATE INDEX products_archived_idx ON billing.products (archived);
CREATE INDEX products_created_at_id_idx ON billing.products (merchant_id, created_at DESC, id DESC);
CREATE INDEX products_key_idx ON billing.products (key);
CREATE INDEX products_tier_group_idx ON billing.products (tier_group) WHERE tier_group IS NOT NULL;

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

CREATE TABLE billing.product_entitlements (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    product_id uuid NOT NULL,
    entitlement text COLLATE "C" NOT NULL CHECK (octet_length(entitlement) BETWEEN 1 AND 256 AND btrim(entitlement) <> ''),
    added_at timestamptz NOT NULL,
    removed_at timestamptz,
    added_by text NOT NULL CHECK (octet_length(added_by) BETWEEN 1 AND 255),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT product_entitlements_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT product_entitlements_window_check CHECK (removed_at IS NULL OR removed_at >= added_at)
);
COMMENT ON TABLE billing.product_entitlements IS 'History of the entitlement keys each product grants, one row per key and the period it was granted [added_at, removed_at). Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.product_entitlements.added_by IS 'A catalog application id (sha256:...), an operator, or migration.';

CREATE INDEX product_entitlements_entitlement_idx ON billing.product_entitlements (merchant_id, entitlement) INCLUDE (product_id, added_at, removed_at);
CREATE UNIQUE INDEX product_entitlements_live_key ON billing.product_entitlements (merchant_id, product_id, entitlement)
    WHERE removed_at IS NULL;
CREATE INDEX product_entitlements_product_idx ON billing.product_entitlements (merchant_id, product_id, entitlement, added_at) INCLUDE (removed_at);

CREATE FUNCTION billing.guard_product_entitlement_history() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP='DELETE' THEN
        RAISE EXCEPTION 'product entitlement history is immutable' USING ERRCODE='23514';
    END IF;
    IF OLD.removed_at IS NOT NULL OR NEW.removed_at IS NULL
       OR (to_jsonb(NEW)-ARRAY['removed_at']) IS DISTINCT FROM (to_jsonb(OLD)-ARRAY['removed_at']) THEN
        RAISE EXCEPTION 'a product entitlement row only closes, once' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER immutable_product_entitlement_history BEFORE DELETE OR UPDATE ON billing.product_entitlements
    FOR EACH ROW EXECUTE FUNCTION billing.guard_product_entitlement_history();
CREATE TRIGGER immutable_product_entitlement_history_truncate BEFORE TRUNCATE ON billing.product_entitlements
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
    group_by jsonb NOT NULL,
    revision bigint NOT NULL DEFAULT 1 CHECK (revision >= 1),
    PRIMARY KEY (merchant_id, key)
);
COMMENT ON TABLE billing.catalog_meters IS 'Usage meters a merchant bills on: which usage event type each counts and how it adds them up (sum, count, max...), for metered pricing.';
COMMENT ON COLUMN billing.catalog_meters.event_type IS 'The usage event type; defaults to key.';
COMMENT ON COLUMN billing.catalog_meters.value_property IS 'The event property holding the quantity to aggregate.';
COMMENT ON COLUMN billing.catalog_meters.group_by IS 'Dimension name to event property, for matrix pricing.';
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
    trial_unit_amount bigint CHECK (trial_unit_amount >= 0),
    trial_duration_hours integer CHECK (trial_duration_hours > 0),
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
            AND trial_unit_amount IS NULL AND trial_duration_hours IS NULL AND customer_amount IS NULL AND quantity IS NULL
            AND NOT provider_owned AND NOT provider_access_default AND sell_via IS NULL)
    ),
    CONSTRAINT prices_customer_amount_terms_check CHECK (customer_amount IS NULL OR (
        jsonb_typeof(customer_amount) = 'object' AND amount = 0
        AND billing_interval_hours IS NULL AND access_duration_hours IS NULL AND trial_unit_amount IS NULL AND trial_duration_hours IS NULL
        AND customer_amount ? 'min_amount' AND customer_amount ? 'max_amount'
        AND COALESCE((customer_amount ->> 'min_amount')::bigint > 0, false)
        AND COALESCE((customer_amount ->> 'max_amount')::bigint >= (customer_amount ->> 'min_amount')::bigint, false)
    )),
    CONSTRAINT prices_deleted_archived_check CHECK (deleted_at IS NULL OR archived),
    CONSTRAINT prices_provider_access_default_check CHECK (NOT provider_access_default OR (provider_owned AND access_duration_hours IS NULL)),
    CONSTRAINT prices_trial_both_or_neither_check CHECK ((trial_unit_amount IS NULL) = (trial_duration_hours IS NULL)),
    CONSTRAINT prices_trial_needs_billing_interval_check CHECK (trial_unit_amount IS NULL OR billing_interval_hours IS NOT NULL),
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
COMMENT ON COLUMN billing.prices.trial_unit_amount IS 'The trial price; 0 is a free trial.';
COMMENT ON COLUMN billing.prices.key IS 'Product-local handle of the price''s version chain; one live version per key.';
COMMENT ON COLUMN billing.prices.customer_amount IS 'Inclusive bounds of a customer-chosen amount; NULL: a fixed amount.';
COMMENT ON COLUMN billing.prices.billing_interval_hours IS 'Fixed-hour billing cadence; one-time when this and billing_interval_months are NULL.';
COMMENT ON COLUMN billing.prices.quantity IS 'Seat bounds {min, max} of a per-seat price; amount is per seat.';
COMMENT ON COLUMN billing.prices.deleted_at IS 'Declaring the same terms again revives a deleted price.';
COMMENT ON COLUMN billing.prices.public_id IS 'Immutable public id, product-key:price-key:v1 with percent-encoded keys.';
COMMENT ON COLUMN billing.prices.provider_owned IS 'A provider runs the price; its price_psp_bindings row names the provider object whose terms this row caches.';
COMMENT ON COLUMN billing.prices.provider_snapshot IS 'The provider object and cadence accepted for this version, kept when the binding moves to a newer one.';
COMMENT ON COLUMN billing.prices.provider_access_default IS 'Access ends at the verified provider service-period end, not after access_duration_hours.';
COMMENT ON COLUMN billing.prices.sell_via IS 'Methods our price sells through; NULL: every method the merchant has. Not a term.';

COMMENT ON COLUMN billing.prices.currency IS 'Fixed billing currency. A metered price without a currency prices reported cash usage in that usage currency.';
COMMENT ON COLUMN billing.prices.metered_terms IS 'Metered pricing, allowance and filter, as accepted in this price version.';

CREATE UNIQUE INDEX prices_product_amount_window_key ON billing.prices
    (merchant_id, product_id, key, amount, currency, access_duration_hours, billing_interval_hours, trial_unit_amount, trial_duration_hours, customer_amount, billing_interval_months, provider_access_default, quantity) NULLS NOT DISTINCT
    WHERE kind = 'fixed';
CREATE UNIQUE INDEX prices_active_meter_idx ON billing.prices (merchant_id, meter_key)
    WHERE kind = 'metered' AND NOT archived;
CREATE INDEX prices_archived_created_at_id_idx ON billing.prices (merchant_id, archived, created_at DESC, id DESC);
CREATE INDEX prices_created_at_id_idx ON billing.prices (merchant_id, created_at DESC, id DESC);
CREATE UNIQUE INDEX prices_key_key ON billing.prices (merchant_id, product_id, key) WHERE NOT archived;
CREATE INDEX prices_public_id_idx ON billing.prices (merchant_id, sha256(public_id::bytea));

CREATE TRIGGER immutable_price_terms BEFORE DELETE OR UPDATE ON billing.prices
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('archived', 'updated_at', 'deleted_at', 'sell_via');
CREATE TRIGGER no_price_truncate BEFORE TRUNCATE ON billing.prices
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.price_keys (
    merchant_id uuid NOT NULL,
    product_id uuid NOT NULL,
    key text NOT NULL,
    revision bigint NOT NULL CHECK (revision >= 1),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, product_id, key),
    CONSTRAINT price_keys_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.price_keys IS 'A revision counter per price key of a product, advanced by each new version or PSP link; an edit names the revision it expects, so concurrent edits conflict.';

-- Account identity owns provider price objects. Labels live only on psps.
CREATE TABLE billing.price_psp_bindings (
    merchant_id uuid NOT NULL,
    price_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    plan_id text CHECK (btrim(plan_id) <> ''),
    price_ref text CHECK (btrim(price_ref) <> ''),
    recurring_billing_option_id text,
    plan_pda text,
    flex_id text,
    configuration jsonb NOT NULL,
    PRIMARY KEY (merchant_id, price_id, psp_id),
    CONSTRAINT price_psp_bindings_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT price_psp_bindings_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT price_psp_bindings_configuration_identity_check CHECK (NOT (configuration ?| ARRAY['psp_id', 'rail', 'plan_id', 'price_id', 'recurring_billing_option_id', 'plan_pda', 'flex_id'])),
    CONSTRAINT price_psp_bindings_configuration_object_check CHECK (jsonb_typeof(configuration) = 'object')
);
COMMENT ON TABLE billing.price_psp_bindings IS 'Links a price to its objects at each PSP: the provider object it mirrors (NMI plan, Stripe price, CCBill FlexForm) or the Solana plan published for it.';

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
    effective_at timestamptz NOT NULL,
    fallback_policy text NOT NULL CHECK (fallback_policy IN ('keep_grandfathered', 'cancel_at_period_end')),
    subscriptions_matched integer NOT NULL,
    subscriptions_skipped integer NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    canceled_at timestamptz,
    destructive_action_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT price_migrations_destructive_action_fkey FOREIGN KEY (merchant_id, destructive_action_id) REFERENCES billing.destructive_actions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT price_migrations_from_price_id_fkey FOREIGN KEY (merchant_id, from_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT price_migrations_from_product_id_fkey FOREIGN KEY (merchant_id, from_product_id) REFERENCES billing.products (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT price_migrations_to_price_id_fkey FOREIGN KEY (merchant_id, to_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT price_migrations_source_check CHECK (
        (from_price_id IS NULL) = (from_price_key IS NOT NULL)
        AND (from_product_id IS NULL) = (from_price_key IS NULL)
    ),
    CONSTRAINT price_migrations_counts_check CHECK (subscriptions_matched >= 0 AND subscriptions_skipped BETWEEN 0 AND subscriptions_matched)
);
COMMENT ON TABLE billing.price_migrations IS 'A bulk move of subscribers from one price to another, applied to each subscription at its first renewal on or after effective_at. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.price_migrations.fallback_policy IS 'For subscriptions OpenRails cannot move (CCBill, Solana, an unreachable NMI schedule): keep them on the old price, or record that they should end, which OpenRails does not do.';
COMMENT ON COLUMN billing.price_migrations.canceled_at IS 'When its still-scheduled changes were canceled; a canceled migration is never re-driven.';
COMMENT ON COLUMN billing.price_migrations.destructive_action_id IS 'The admitted action; unresolved changes keep its reservation.';

CREATE INDEX price_migrations_created_at_id_idx ON billing.price_migrations (merchant_id, created_at DESC, id DESC);
CREATE UNIQUE INDEX price_migrations_destructive_action_key ON billing.price_migrations (merchant_id, destructive_action_id)
    WHERE destructive_action_id IS NOT NULL;
CREATE INDEX price_migrations_from_key_created_at_id_idx ON billing.price_migrations (merchant_id, from_product_id, from_price_key, created_at DESC, id DESC)
    WHERE from_price_key IS NOT NULL;
CREATE INDEX price_migrations_from_price_id_idx ON billing.price_migrations (merchant_id, from_price_id)
    WHERE from_price_id IS NOT NULL;
CREATE INDEX price_migrations_to_price_id_idx ON billing.price_migrations (merchant_id, to_price_id);

CREATE TABLE billing.catalog_product_limits (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    key text NOT NULL CHECK (key ~ '^[a-z][a-z0-9_-]{0,63}$' AND key <> 'balance'),
    product_id uuid NOT NULL,
    meter_key text,
    unit text NOT NULL CHECK (unit ~ '^[a-z][a-z0-9_]{0,63}$' OR unit ~ '^[A-Z0-9]{3,12}$'),
    capacity bigint NOT NULL CHECK (capacity >= 0),
    reset_kind text NOT NULL CHECK (reset_kind IN ('week', 'month', 'fixed', 'billing_period', 'session', 'rolling', 'rate', 'lifetime')),
    window_seconds integer CHECK (window_seconds BETWEEN 1 AND 31622400),
    reset_anchor text CHECK (reset_anchor IN ('subscription', 'first_use')),
    overrun text NOT NULL CHECK (overrun IN ('require_estimate', 'admit_while_positive')),
    revision bigint NOT NULL DEFAULT 1 CHECK (revision >= 1),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, key),
    CONSTRAINT catalog_product_limits_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT catalog_product_limits_meter_key_fkey FOREIGN KEY (merchant_id, meter_key) REFERENCES billing.catalog_meters (merchant_id, key) ON DELETE RESTRICT,
    CONSTRAINT catalog_product_limits_window_check CHECK ((window_seconds IS NOT NULL) = (reset_kind IN ('fixed', 'session', 'rolling', 'rate'))),
    CONSTRAINT catalog_product_limits_anchor_check CHECK ((reset_anchor IS NOT NULL) = (reset_kind = 'fixed')),
    CONSTRAINT catalog_product_limits_meter_check CHECK ((meter_key IS NOT NULL) = (unit ~ '^[a-z]'))
);
COMMENT ON TABLE billing.catalog_product_limits IS 'Usage allowance and window for one product, measured by a meter or rated currency.';

CREATE INDEX catalog_product_limits_product_id_idx ON billing.catalog_product_limits (merchant_id, product_id);
CREATE INDEX catalog_product_limits_meter_key_idx ON billing.catalog_product_limits (merchant_id, meter_key) WHERE meter_key IS NOT NULL;

CREATE TABLE billing.catalog_applications (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    application_id text NOT NULL CHECK (length(application_id) BETWEEN 1 AND 128),
    schema_version bigint NOT NULL,
    request_sha256 bytea NOT NULL CHECK (octet_length(request_sha256) = 32),
    base_revision bigint NOT NULL CHECK (base_revision >= 0),
    applied_revision bigint NOT NULL,
    result jsonb NOT NULL CHECK (octet_length(result::text) <= 16384),
    applied_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, application_id),
    CONSTRAINT catalog_applications_applied_revision_check CHECK (applied_revision = (base_revision + 1))
);
COMMENT ON TABLE billing.catalog_applications IS 'Receipts of catalog documents applied to a merchant, one per application id, so a resent apply replays its result. Retention: permanent, never pruned.';

CREATE INDEX catalog_applications_merchant_hash_idx ON billing.catalog_applications (merchant_id, request_sha256, applied_revision DESC);

CREATE FUNCTION billing.guard_catalog_application_receipt() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
 RAISE EXCEPTION 'catalog application receipts are immutable' USING ERRCODE='23514';
END $$;

CREATE TRIGGER immutable_catalog_application_receipt BEFORE DELETE OR UPDATE ON billing.catalog_applications
    FOR EACH ROW EXECUTE FUNCTION billing.guard_catalog_application_receipt();

-- ---------------------------------------------------------------------------
-- Payment methods
-- ---------------------------------------------------------------------------

CREATE TABLE billing.payment_methods (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    rail text NOT NULL,
    psp_id uuid,
    custodian text NOT NULL CHECK (custodian IN ('psp', 'basis_theory', 'hyperswitch', 'platform')),
    custodian_id uuid,
    rail_customer_ref text CHECK (rail_customer_ref <> ''),
    rail_method_ref text CHECK (rail_method_ref <> ''),
    card_brand text,
    card_last4 text CHECK (card_last4 ~ '^[0-9]{4}$'),
    card_exp_month smallint CHECK (card_exp_month BETWEEN 1 AND 12),
    card_exp_year smallint CHECK (card_exp_year BETWEEN 2000 AND 2199),
    metadata jsonb,
    fingerprint text CHECK (fingerprint <> ''),
    network_token_id text CHECK (network_token_id <> ''),
    network_token_status text CHECK (network_token_status IN ('active', 'inactive', 'suspended', 'deleted')),
    network_token_par text CHECK (network_token_par <> ''),
    charge_via text NOT NULL CHECK (charge_via IN ('pan_proxy', 'network_token')),
    park_reason text CHECK (park_reason <> ''),
    parked_at timestamptz,
    account_updater_checked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    status text NOT NULL CHECK (status IN ('requires_action', 'active', 'closed', 'replaced', 'removed', 'disputed')),
    replaced_by_id uuid,
    contact_cardholder_at timestamptz,
    setup_ref text,
    capture jsonb,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT payment_methods_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    CONSTRAINT payment_methods_custodian_id_custodian_fkey FOREIGN KEY (merchant_id, custodian_id, custodian) REFERENCES billing.custodians (merchant_id, id, kind) ON DELETE RESTRICT,
    CONSTRAINT payment_methods_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT payment_methods_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT payment_methods_replaced_by_id_fkey FOREIGN KEY (merchant_id, customer_id, replaced_by_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id),
    CONSTRAINT payment_methods_replaced_by_check CHECK ((status = 'replaced') = (replaced_by_id IS NOT NULL) AND replaced_by_id <> id),
    CONSTRAINT payment_methods_psp_custody_check CHECK ((custodian = 'psp') = (psp_id IS NOT NULL)),
    CONSTRAINT payment_methods_capture_check CHECK (
        capture IS NULL
        OR (custodian = 'hyperswitch' AND jsonb_typeof(capture) = 'object' AND octet_length(capture::text) <= 16384)
    ),
    CONSTRAINT payment_methods_custodian_identity_check CHECK ((custodian = 'psp') = (custodian_id IS NULL)),
    CONSTRAINT payment_methods_card_expiry_pair_check CHECK ((card_exp_month IS NULL) = (card_exp_year IS NULL)),
    CONSTRAINT payment_methods_setup_ref_check CHECK ((status = 'requires_action') = (setup_ref IS NOT NULL) AND setup_ref <> '')
);
COMMENT ON TABLE billing.payment_methods IS 'Customers'' saved cards, one row per card, held by the PSP that charges it or by a card vault (custodian), with brand, last four, expiry and status.';
COMMENT ON COLUMN billing.payment_methods.rail IS 'nmi or stripe.';
COMMENT ON COLUMN billing.payment_methods.psp_id IS 'NULL for a custodian-held card: each charge picks its PSP.';
COMMENT ON COLUMN billing.payment_methods.custodian IS 'A vault custodian proxies the card to the processor at charge time; psp is the processor itself.';
COMMENT ON COLUMN billing.payment_methods.rail_customer_ref IS 'NMI customer_vault_id (one per card); NULL where psp_customers holds the customer (Stripe).';
COMMENT ON COLUMN billing.payment_methods.rail_method_ref IS 'NMI billing_id, Stripe pm_, or the custodian token.';
COMMENT ON COLUMN billing.payment_methods.metadata IS 'Billing details the customer entered with the card.';
COMMENT ON COLUMN billing.payment_methods.fingerprint IS 'The holder''s fingerprint of the current card number.';
COMMENT ON COLUMN billing.payment_methods.network_token_par IS 'Payment account reference (PAR).';
COMMENT ON COLUMN billing.payment_methods.charge_via IS 'How a custodian card reaches the processor.';
COMMENT ON COLUMN billing.payment_methods.park_reason IS 'Why a holder-side problem stops charges; they fail loudly and nothing is canceled for it.';
COMMENT ON COLUMN billing.payment_methods.account_updater_checked_at IS 'When the vault last answered an account-updater request.';
COMMENT ON COLUMN billing.payment_methods.status IS 'requires_action awaits the bank''s authentication; closed, replaced, removed and disputed (charged back) are final.';
COMMENT ON COLUMN billing.payment_methods.contact_cardholder_at IS 'When the issuer last asked for the cardholder to be contacted; cleared by the next change to the card.';
COMMENT ON COLUMN billing.payment_methods.setup_ref IS 'The provider setup awaiting the customer (a Stripe SetupIntent).';
COMMENT ON COLUMN billing.payment_methods.capture IS 'Custodian card-save binding: the encrypted SDK authorization until completion, then the token hash and method identity; never payment authority.';

CREATE INDEX payment_methods_custodian_id_network_token_id_idx ON billing.payment_methods (merchant_id, custodian_id, network_token_id)
    WHERE custodian <> 'psp' AND network_token_id IS NOT NULL;
CREATE INDEX payment_methods_custodian_id_rail_method_ref_idx ON billing.payment_methods (merchant_id, custodian_id, rail_method_ref)
    WHERE custodian <> 'psp';
CREATE INDEX payment_methods_customer_id_created_at_id_idx ON billing.payment_methods (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX payment_methods_fingerprint_idx ON billing.payment_methods (merchant_id, fingerprint)
    WHERE fingerprint IS NOT NULL;
CREATE INDEX payment_methods_psp_id_idx ON billing.payment_methods (psp_id);
CREATE UNIQUE INDEX payment_methods_psp_instrument_key ON billing.payment_methods (merchant_id, psp_id, custodian_id, rail_customer_ref, rail_method_ref) NULLS NOT DISTINCT
    WHERE rail_customer_ref IS NOT NULL OR rail_method_ref IS NOT NULL;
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

CREATE TABLE billing.payment_method_versions (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    payment_method_id uuid NOT NULL,
    source text NOT NULL CHECK (source IN ('customer_save', 'customer_edit', 'stripe_updater', 'nmi_acu', 'basis_theory_updater', 'hyperswitch_updater', 'network_token', 'provider_read')),
    kind text NOT NULL CHECK (kind IN ('saved', 'updated', 'brand_changed', 'closed', 'contact_cardholder')),
    event_ref text NOT NULL CHECK (event_ref <> ''),
    psp_id uuid,
    custodian_id uuid,
    rail_customer_ref text CHECK (rail_customer_ref <> ''),
    rail_method_ref text CHECK (rail_method_ref <> ''),
    card_brand text CHECK (card_brand <> ''),
    card_last4 text CHECK (card_last4 ~ '^[0-9]{4}$'),
    card_exp_month smallint CHECK (card_exp_month BETWEEN 1 AND 12),
    card_exp_year smallint CHECK (card_exp_year BETWEEN 2000 AND 2199),
    fingerprint text CHECK (fingerprint <> ''),
    network_token_id text CHECK (network_token_id <> ''),
    network_token_status text CHECK (network_token_status IN ('active', 'inactive', 'suspended', 'deleted')),
    network_token_par text CHECK (network_token_par <> ''),
    effective_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT payment_method_versions_event_key UNIQUE (merchant_id, payment_method_id, source, event_ref),
    CONSTRAINT payment_method_versions_custodian_id_fkey FOREIGN KEY (merchant_id, custodian_id) REFERENCES billing.custodians (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT payment_method_versions_payment_method_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT payment_method_versions_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT payment_method_versions_holder_check CHECK ((psp_id IS NULL) <> (custodian_id IS NULL)),
    CONSTRAINT payment_method_versions_card_expiry_pair_check CHECK ((card_exp_month IS NULL) = (card_exp_year IS NULL))
);
COMMENT ON TABLE billing.payment_method_versions IS 'History of the card behind each saved card: one row per change learned (new number, expiry, network token or holder handle) and who reported it. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.payment_method_versions.source IS 'Who reported the change; provider_read is OpenRails reading the holder.';
COMMENT ON COLUMN billing.payment_method_versions.kind IS 'updated: a new number, expiry, holder handle or network token under the same brand.';
COMMENT ON COLUMN billing.payment_method_versions.event_ref IS 'The source''s event, notice or operation.';
COMMENT ON COLUMN billing.payment_method_versions.psp_id IS 'With custodian_id, the holder at this version and the scope of its fingerprint.';
COMMENT ON COLUMN billing.payment_method_versions.fingerprint IS 'The holder''s fingerprint of the number at this version.';
COMMENT ON COLUMN billing.payment_method_versions.effective_at IS 'When the change was learned.';

CREATE INDEX payment_method_versions_custodian_id_idx ON billing.payment_method_versions (merchant_id, custodian_id)
    WHERE custodian_id IS NOT NULL;
CREATE INDEX payment_method_versions_customer_id_fingerprint_idx ON billing.payment_method_versions (merchant_id, customer_id, fingerprint)
    WHERE fingerprint IS NOT NULL;
CREATE INDEX payment_method_versions_payment_method_id_effective_at_idx ON billing.payment_method_versions (merchant_id, payment_method_id, effective_at, id);
CREATE INDEX payment_method_versions_psp_id_idx ON billing.payment_method_versions (merchant_id, psp_id)
    WHERE psp_id IS NOT NULL;

CREATE FUNCTION billing.guard_payment_method_version_update() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    RAISE EXCEPTION 'card version % is append-only', OLD.id USING ERRCODE = '23514';
END;
$$;

CREATE TRIGGER guard_payment_method_version_update BEFORE UPDATE ON billing.payment_method_versions
    FOR EACH ROW EXECUTE FUNCTION billing.guard_payment_method_version_update();

CREATE TABLE billing.stored_card_checks (
    merchant_id uuid NOT NULL,
    payment_method_id uuid NOT NULL,
    due_at timestamptz NOT NULL,
    PRIMARY KEY (merchant_id, payment_method_id),
    CONSTRAINT stored_card_checks_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.stored_card_checks IS 'Vault-held cards (Basis Theory or the platform vault) to check for updates before their next renewal, and when each check is due; a row goes when none is due.';

CREATE INDEX stored_card_checks_due_at_idx ON billing.stored_card_checks (due_at);

CREATE TABLE billing.money_settings (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    billing_mode text NOT NULL CHECK (billing_mode IN ('prepaid', 'arrears')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    tier text,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    credit_limit_amount bigint NOT NULL DEFAULT 0 CHECK (credit_limit_amount >= 0),
    default_payment_method_id uuid,
    collection_revoked_at timestamptz,
    credit_limit_override boolean NOT NULL DEFAULT false,
    usage_billing_anchor timestamptz,
    usage_next_bill_at timestamptz,
    usage_minimum_invoice_amount bigint CHECK (usage_minimum_invoice_amount >= 0),
    usage_collection_due boolean NOT NULL DEFAULT false,
    usage_due_at timestamptz,
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT money_settings_customer_id_default_payment_method_id_fkey FOREIGN KEY (merchant_id, customer_id, default_payment_method_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id) ON DELETE SET NULL (default_payment_method_id),
    CONSTRAINT money_settings_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id)
);
COMMENT ON TABLE billing.money_settings IS 'A customer''s billing settings per currency: prepaid or billed in arrears, credit limit, default card, trust tier, and when its usage is next billed.';
COMMENT ON COLUMN billing.money_settings.credit_limit_amount IS 'The arrears credit line; 0 allows no arrears.';
COMMENT ON COLUMN billing.money_settings.default_payment_method_id IS 'Collects the customer''s invoices and pays its card subscriptions in this currency that have no card of their own.';
COMMENT ON COLUMN billing.money_settings.collection_revoked_at IS 'When the customer revoked collection in this currency; admission then spends only the balance until a new default card.';
COMMENT ON COLUMN billing.money_settings.credit_limit_override IS 'False inherits the merchant''s usage-billing limit; true uses credit_limit_amount, even zero.';
COMMENT ON COLUMN billing.money_settings.usage_billing_anchor IS 'Monthly UTC anchor of usage pricing and invoicing; threshold payments never move it.';
COMMENT ON COLUMN billing.money_settings.usage_next_bill_at IS 'The next monthly usage bill; NULL while nothing is pending.';
COMMENT ON COLUMN billing.money_settings.usage_due_at IS 'When the usage account is next checked; NULL while nothing is pending.';

CREATE INDEX money_settings_usage_due_at_idx ON billing.money_settings (usage_due_at, merchant_id, customer_id, currency)
    WHERE usage_due_at IS NOT NULL;

CREATE FUNCTION billing.subscription_payment_method_id(p_merchant uuid, p_customer uuid, p_own uuid, p_price uuid, p_rail text, p_policy text) RETURNS uuid
LANGUAGE sql STABLE PARALLEL SAFE AS $$
SELECT COALESCE(p_own, (
    SELECT ms.default_payment_method_id
    FROM billing.prices p
    JOIN billing.money_settings ms ON ms.merchant_id = p.merchant_id AND ms.customer_id = p_customer AND ms.currency = p.currency
    WHERE p.merchant_id = p_merchant AND p.id = p_price
      AND p_rail IN ('nmi', 'stripe') AND p_policy IN ('engine', 'nmi_schedule')))
$$;
COMMENT ON FUNCTION billing.subscription_payment_method_id(p_merchant uuid, p_customer uuid, p_own uuid, p_price uuid, p_rail text, p_policy text) IS 'The card a subscription charges: its own (payment_method_id), else on a card subscription its customer''s default for its price''s currency.';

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
    rail_subscription_id text CHECK (rail_subscription_id <> ''),
    payment_method_id uuid,
    current_period_starts_at timestamptz,
    current_period_ends_at timestamptz,
    started_at timestamptz,
    ended_at timestamptz,
    grace_ends_at timestamptz,
    last_retry_at timestamptz,
    retry_attempts integer DEFAULT 0,
    next_retry_at timestamptz,
    canceled_at timestamptz,
    cancel_type text,
    cancel_feedback text,
    gateway_response jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    tier_group text,
    deletion_scheduled_at timestamptz,
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    deleted_at timestamptz,
    destructive_run_id uuid,
    destructive_run_class text GENERATED ALWAYS AS (CASE WHEN destructive_run_id IS NOT NULL THEN 'destructive' ELSE NULL END) STORED,
    transient_retries integer NOT NULL DEFAULT 0 CHECK (transient_retries >= 0),
    lifecycle_rev bigint NOT NULL DEFAULT 0,
    row_version bigint NOT NULL DEFAULT 0,
    dunning_policy jsonb,
    access_duration_hours_snapshot integer,
    quantity integer,
    provider_access_default_snapshot boolean NOT NULL DEFAULT false,
    rail_subscription_key text GENERATED ALWAYS AS (billing.rail_subscription_key(rail, rail_subscription_id)) STORED,
    retry_advised_at timestamptz,
    checkout_invoice_id uuid,
    unverified_reason text,
    provider_ended_at timestamptz,
    resumed_at timestamptz,
    provider_read_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscriptions_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    CONSTRAINT subscriptions_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id),
    CONSTRAINT subscriptions_price_id_product_id_fkey FOREIGN KEY (merchant_id, price_id, product_id) REFERENCES billing.prices (merchant_id, id, product_id),
    CONSTRAINT subscriptions_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT subscriptions_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT subscriptions_customer_id_payment_method_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id) ON DELETE SET NULL (payment_method_id),
    CONSTRAINT subscriptions_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT subscriptions_destructive_run_id_destructive_run_class_fkey FOREIGN KEY (merchant_id, destructive_run_id, destructive_run_class) REFERENCES billing.maintenance_runs (merchant_id, id, run_class) ON DELETE RESTRICT,
    CONSTRAINT subscriptions_canceled_has_type_check CHECK (status <> 'canceled' OR cancel_type IS NOT NULL),
    CONSTRAINT subscriptions_canceled_no_retry_schedule_check CHECK (status <> 'canceled' OR (next_retry_at IS NULL AND grace_ends_at IS NULL)),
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
    CONSTRAINT subscriptions_started_check CHECK (started_at IS NOT NULL OR provider_read_at IS NULL),
    CONSTRAINT subscriptions_resumed_case_check CHECK (resumed_at IS NULL OR status IN ('past_due', 'awaiting_method'))
);
COMMENT ON TABLE billing.subscriptions IS 'Customers'' subscriptions to recurring prices, whether OpenRails or the PSP runs the billing: status, current period, card, retry state and how it ended.';
COMMENT ON COLUMN billing.subscriptions.price_id IS 'What the subscription bills. NULL on a provider-run subscription its source did not know the price of: it adds no MRR until its provider''s record or a later book states the price.';
COMMENT ON COLUMN billing.subscriptions.product_id IS 'Denormalized product ID for efficient user+product lookups without joining prices';
COMMENT ON COLUMN billing.subscriptions.status IS 'Local lifecycle, answering one question: will we attempt to rebill? pending = not started; active/past_due/awaiting_method = yes; unverified = the provider must tell us; canceled = never again, with cancel_type saying why. Provider vocabulary is mapped onto this set at the boundary.';
COMMENT ON COLUMN billing.subscriptions.payment_method_id IS 'The subscription''s own card. NULL on a card subscription (NMI, or Stripe collected by OpenRails) follows its customer''s default card for the currency of its price.';
COMMENT ON COLUMN billing.subscriptions.canceled_at IS 'When the cancel was decided; NULL on a canceled subscription whose source did not record when (an import). ended_at is when its access ends or ended.';
COMMENT ON COLUMN billing.subscriptions.cancel_type IS 'Why a canceled subscription ended: user or merchant (a decided cancel), chargeback, expired (a failed payment: dunning spent, a non-recoverable decline, or a lapse), provider (its provider ended it, saying no more), abandoned (its first payment never completed), upgrade, or unknown (its source recorded the end, not why; a provider read refines it).';
COMMENT ON COLUMN billing.subscriptions.tier_group IS 'Its product''s tier group, written with it by every write that moves its product, status or deletion (and by a product''s regrouping). Backs subscriptions_customer_id_tier_group_key: one live engine-owned subscription per (customer, tier group). Regrouping is refused while the product has a live plan change.';
COMMENT ON COLUMN billing.subscriptions.deletion_scheduled_at IS 'Set while the provider schedule of a canceled subscription may still bill: from the local cancel until its stop intent verifies the schedule gone. Holds the customer''s product and tier-group slot. On NMI it is also when the deferred delete runs.';
COMMENT ON COLUMN billing.subscriptions.psp_id IS 'PSP that produced this remote subscription mirror row. Required.';
COMMENT ON COLUMN billing.subscriptions.deleted_at IS 'Soft delete: set, the row is invisible to every live read. Only `openrails prune` sets it, and `openrails undo-run` clears it.';
COMMENT ON COLUMN billing.subscriptions.access_duration_hours_snapshot IS 'Access duration accepted for the current paid phase in hours; NULL means no scheduled expiry. Retained independently of repricing.';
COMMENT ON COLUMN billing.subscriptions.quantity IS 'Seats of a per-seat price: renewals bill the unit price times this. NULL unless the price is sold per seat; only an engine-owned NMI or Stripe subscription has seats.';
COMMENT ON COLUMN billing.subscriptions.provider_access_default_snapshot IS 'The accepted access choice for this phase: verified provider service-period end, otherwise the explicit access_duration_hours_snapshot. Existing accepted windows are never inferred to be defaults.';
COMMENT ON COLUMN billing.subscriptions.rail_subscription_key IS 'rail_subscription_id as an identity (billing.rail_subscription_key): every lookup by provider id matches it. A provider contact matching it spelled otherwise rewrites rail_subscription_id to the provider''s spelling.';
COMMENT ON COLUMN billing.subscriptions.retry_advised_at IS 'The earliest retry the network''s advice allowed, when that advice set the scheduled retry: at or past the next renewal it deferred every retry, and the case ends at grace_ends_at. NULL when the dunning policy set it.';
COMMENT ON COLUMN billing.subscriptions.checkout_invoice_id IS 'The checkout whose payment created the subscription; NULL for one bought before checkouts were recorded, imported or started at its provider.';
COMMENT ON COLUMN billing.subscriptions.unverified_reason IS 'Why an unverified subscription is: awaiting_provider (no read of its provider since it became unverified: our record is stale) or unconfirmed (its provider was read and could not tell). NULL unless unverified.';
COMMENT ON COLUMN billing.subscriptions.provider_ended_at IS 'When OpenRails ended the subscription at its provider ahead of its paid period''s end: a Stripe subscription canceled while not paid up, or found delinquent when its cancel is sent, is ended at once, which stops the retries of its open invoice. Set, the cancel is final; access still runs to ended_at. NULL otherwise.';
COMMENT ON COLUMN billing.subscriptions.started_at IS 'When it began: as its provider states it, else the earliest evidence OpenRails holds (its period, a charge, its cancel decision, its end, its record). NULL only while no read of its provider has settled it (an import awaiting its first read).';
COMMENT ON COLUMN billing.subscriptions.current_period_starts_at IS 'When the current period began; NULL with current_period_ends_at set when no source recorded it (an import knows the paid-through, not the paid cycle''s start). Its cycle is its price''s.';
COMMENT ON COLUMN billing.subscriptions.ended_at IS 'When it ended or ends: as its provider or book states it, else the last evidence that it was live (a charge of it, its cancel decision, its start). NULL on a canceled row only while no read of its provider has settled it.';
COMMENT ON COLUMN billing.subscriptions.resumed_at IS 'A resumed dunning case: a renewal missed while OpenRails was not collecting, which a provider read newer than the pause found unpaid on a live schedule. The case''s window runs from this instant: when the case opened, then its first own attempt once that is admitted. NULL for a case opened on time, whose window runs from its renewal''s due date, and outside dunning.';
COMMENT ON COLUMN billing.subscriptions.provider_read_at IS 'When a read of its provider last settled the subscription: a webhook''s or verification''s converge, a pull''s decision or an approved proposal. Set, an import no longer changes its end; NULL, none has (an imported row awaiting its first read).';

CREATE INDEX subscriptions_canceled_at_id_idx ON billing.subscriptions (merchant_id, canceled_at DESC, id DESC)
    WHERE deleted_at IS NULL AND canceled_at IS NOT NULL;
CREATE INDEX subscriptions_canceled_at_idx ON billing.subscriptions (merchant_id, canceled_at)
    WHERE canceled_at IS NOT NULL;
CREATE INDEX subscriptions_checkout_invoice_id_idx ON billing.subscriptions (merchant_id, checkout_invoice_id)
    WHERE checkout_invoice_id IS NOT NULL;
CREATE INDEX subscriptions_created_at_id_idx ON billing.subscriptions (merchant_id, created_at DESC, id DESC)
    WHERE deleted_at IS NULL;
CREATE INDEX subscriptions_current_period_ends_at_engine_due_global_idx ON billing.subscriptions (current_period_ends_at, merchant_id)
    WHERE collection_policy = 'engine' AND status IN ('active', 'past_due') AND deleted_at IS NULL;
CREATE INDEX subscriptions_current_period_ends_at_id_idx ON billing.subscriptions (merchant_id, current_period_ends_at, id)
    WHERE deleted_at IS NULL AND current_period_ends_at IS NOT NULL;
CREATE INDEX subscriptions_current_period_ends_at_next_retry_at_idx ON billing.subscriptions (merchant_id, current_period_ends_at, next_retry_at)
    WHERE collection_policy = 'engine' AND status IN ('active', 'past_due') AND deleted_at IS NULL;
CREATE INDEX subscriptions_current_period_ends_at_period_overdue_idx ON billing.subscriptions (current_period_ends_at)
    WHERE status = 'active';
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
CREATE INDEX subscriptions_destructive_run_id_idx ON billing.subscriptions (merchant_id, destructive_run_id)
    WHERE destructive_run_id IS NOT NULL;
CREATE INDEX subscriptions_ended_at_idx ON billing.subscriptions (merchant_id, ended_at)
    WHERE ended_at IS NOT NULL;
CREATE INDEX subscriptions_gateway_order_id_idx ON billing.subscriptions (merchant_id, rail, (gateway_response ->> 'order_id'::text))
    WHERE (gateway_response ->> 'order_id') IS NOT NULL;
CREATE INDEX subscriptions_grace_ends_at_idx ON billing.subscriptions (grace_ends_at)
    WHERE grace_ends_at IS NOT NULL;
CREATE INDEX subscriptions_next_retry_at_rail_idx ON billing.subscriptions (next_retry_at, rail)
    WHERE status = 'past_due' AND next_retry_at IS NOT NULL;
CREATE INDEX subscriptions_payment_method_id_current_period_ends_at_idx ON billing.subscriptions (merchant_id, payment_method_id, current_period_ends_at)
    WHERE deleted_at IS NULL AND payment_method_id IS NOT NULL AND status IN ('active', 'past_due', 'awaiting_method');
CREATE INDEX subscriptions_payment_method_id_idx ON billing.subscriptions (merchant_id, payment_method_id)
    WHERE payment_method_id IS NOT NULL;
CREATE INDEX subscriptions_price_id_idx ON billing.subscriptions (merchant_id, price_id, id);
CREATE INDEX subscriptions_product_id_idx ON billing.subscriptions (merchant_id, product_id);
CREATE INDEX subscriptions_psp_id_idx ON billing.subscriptions (merchant_id, psp_id);
CREATE UNIQUE INDEX subscriptions_psp_id_rail_subscription_key_key ON billing.subscriptions (merchant_id, psp_id, rail_subscription_key)
    WHERE rail_subscription_key IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX subscriptions_resumed_due_idx ON billing.subscriptions (merchant_id, next_retry_at)
    WHERE resumed_at IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX subscriptions_started_at_idx ON billing.subscriptions (merchant_id, started_at);
CREATE INDEX subscriptions_status_idx ON billing.subscriptions (status);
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
    method_version_id uuid,
    from_next_retry_at timestamptz,
    to_next_retry_at timestamptz,
    from_last_retry_at timestamptz,
    to_last_retry_at timestamptz,
    from_retry_attempts integer,
    to_retry_attempts integer,
    from_transient_retries integer,
    to_transient_retries integer,
    from_grace_ends_at timestamptz,
    to_grace_ends_at timestamptz,
    origin text,
    actor text,
    executor text,
    operation_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_changes_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT,
    CHECK (kind IN ('status', 'card_selection', 'default_card', 'card_version', 'retry_schedule', 'access')),
    CONSTRAINT subscription_changes_status_check CHECK ((kind = 'status') = (to_status IS NOT NULL)),
    CONSTRAINT subscription_changes_real_transition_check CHECK (
        kind <> 'status'
        OR from_status IS DISTINCT FROM to_status
        OR from_current_period_ends_at IS DISTINCT FROM to_current_period_ends_at
    ),
    CHECK (from_status IN ('pending', 'active', 'past_due', 'awaiting_method', 'canceled', 'unverified')),
    CHECK (to_status IN ('pending', 'active', 'past_due', 'awaiting_method', 'canceled', 'unverified')),
    CHECK (cancel_type IN ('user', 'merchant', 'expired', 'chargeback', 'upgrade', 'provider', 'abandoned', 'unknown'))
);
COMMENT ON TABLE billing.subscription_changes IS 'Append-only subscription change log, written by internal/subscriptionlog in the writer''s transaction: status and paid-period transitions (kind status; from_status NULL = row creation), card selection, default-card and card-version changes, retry-schedule changes, and a provider read''s shortening of access a book supplied (kind access: from_grace_ends_at the book''s end, NULL when open-ended; to_grace_ends_at the read''s). Before/after values are snapshots, not charging instructions. Retention: rows are deleted 25 months (761 days) after occurred_at, by the cleanup job only.';
COMMENT ON COLUMN billing.subscription_changes.cancel_type IS 'The subscription''s cancel_type at transition time (meaningful for to_status=canceled).';
COMMENT ON COLUMN billing.subscription_changes.occurred_at IS 'When the change was made: a subscription write''s by its writer''s clock (the subscription''s updated_at), an import''s at the instant it records; a default-card or card-version change when recorded.';

CREATE INDEX subscription_changes_occurred_at_idx ON billing.subscription_changes (merchant_id, occurred_at);
CREATE INDEX subscription_changes_subscription_id_occurred_at_idx ON billing.subscription_changes (merchant_id, subscription_id, occurred_at, id);
-- The destructive-action breaker counts customers' own cancels.
CREATE INDEX subscription_changes_customer_cancel_idx ON billing.subscription_changes (occurred_at, merchant_id)
    WHERE kind = 'status' AND to_status = 'canceled' AND origin = 'user';

CREATE TRIGGER immutable_subscription_changes BEFORE UPDATE ON billing.subscription_changes
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER retained_subscription_changes BEFORE DELETE ON billing.subscription_changes
    FOR EACH ROW EXECUTE FUNCTION billing.guard_retention_delete('occurred_at', '761 days');

CREATE TABLE billing.subscription_verifications (
    merchant_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    unverified_at timestamptz NOT NULL,
    reads integer NOT NULL DEFAULT 0,
    last_read_at timestamptz,
    last_error text,
    PRIMARY KEY (merchant_id, subscription_id),
    CONSTRAINT subscription_verifications_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.subscription_verifications IS 'Subscriptions now unverified (waiting for their PSP to confirm their state), with when that began and the PSP reads made since; a row goes once verified.';

CREATE INDEX subscription_verifications_unverified_at_idx ON billing.subscription_verifications (merchant_id, unverified_at);

-- What OpenRails must read of a subscription at its PSP waits here, never
-- inline: one job per PSP reads the due rows oldest first, in the provider's
-- batches (NMI: 50 schedules a request), paced per account.
CREATE TABLE billing.psp_reads (
    merchant_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    reason text NOT NULL CHECK (reason IN ('import', 'resolve_schedule', 'requested', 'roster')),
    due_at timestamptz NOT NULL,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error text CHECK (last_error <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, subscription_id, reason),
    CONSTRAINT psp_reads_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT psp_reads_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.psp_reads IS 'Subscriptions queued for a read of their PSP (after an import or roster pull, to resolve a schedule, or on request); one job per PSP reads and deletes them.';
COMMENT ON COLUMN billing.psp_reads.due_at IS 'When the row is next read: at once, or after a failed read''s backoff.';
COMMENT ON COLUMN billing.psp_reads.attempts IS 'Failed reads; the backoff grows with it.';
CREATE INDEX psp_reads_due_idx ON billing.psp_reads (merchant_id, psp_id, due_at, subscription_id);

CREATE TABLE billing.scheduled_changes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    from_price_id uuid NOT NULL,
    price_id uuid NOT NULL,
    quantity integer CHECK (quantity >= 1),
    unit_mrr bigint NOT NULL CHECK (unit_mrr >= 0),
    effective_at timestamptz NOT NULL,
    source text NOT NULL,
    price_migration_id uuid,
    status text NOT NULL CHECK (status IN ('scheduled', 'applied', 'canceled', 'blocked', 'skipped')),
    blocked_reason text,
    acknowledged_short_notice boolean NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    applied_at timestamptz,
    canceled_at timestamptz,
    invoker text CHECK (invoker <> ''),
    reason text CHECK (reason <> ''),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT scheduled_changes_from_price_id_fkey FOREIGN KEY (merchant_id, from_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT scheduled_changes_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT scheduled_changes_price_migration_id_fkey FOREIGN KEY (merchant_id, price_migration_id) REFERENCES billing.price_migrations (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT scheduled_changes_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT scheduled_changes_blocked_check CHECK (
        (status IN ('blocked', 'skipped')) = (blocked_reason IS NOT NULL)
        AND (status NOT IN ('blocked', 'skipped') OR source = 'migration')
        AND blocked_reason <> ''
    ),
    CONSTRAINT scheduled_changes_source_check CHECK (source IN ('change', 'migration') AND (source = 'migration') = (price_migration_id IS NOT NULL)),
    CONSTRAINT scheduled_changes_staff_check CHECK ((invoker IS NULL) = (reason IS NULL) AND (invoker IS NULL OR source = 'change')),
    CONSTRAINT scheduled_changes_applied_check CHECK ((status = 'applied') = (applied_at IS NOT NULL)),
    CONSTRAINT scheduled_changes_canceled_check CHECK ((status = 'canceled') = (canceled_at IS NOT NULL)),
    CONSTRAINT scheduled_changes_quantity_max_check CHECK (quantity <= 10000)
);
COMMENT ON TABLE billing.scheduled_changes IS 'A price or seat-count change to a subscription that waits for its next renewal (from the customer, staff or a price migration), and its outcome. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.scheduled_changes.from_price_id IS 'The price billed when scheduled; the change applies only while it still is.';
COMMENT ON COLUMN billing.scheduled_changes.acknowledged_short_notice IS 'A price increase inside the merchant''s notice window, acknowledged by the request.';
COMMENT ON COLUMN billing.scheduled_changes.invoker IS 'Staff who scheduled it for the customer; NULL for the customer''s own change and a migration.';
COMMENT ON COLUMN billing.scheduled_changes.unit_mrr IS 'What one seat of price_id adds to MRR.';

CREATE INDEX scheduled_changes_from_price_id_idx ON billing.scheduled_changes (merchant_id, from_price_id);
CREATE INDEX scheduled_changes_price_id_idx ON billing.scheduled_changes (merchant_id, price_id);
CREATE INDEX scheduled_changes_price_migration_id_idx ON billing.scheduled_changes (merchant_id, price_migration_id)
    WHERE price_migration_id IS NOT NULL;
CREATE INDEX scheduled_changes_subscription_id_idx ON billing.scheduled_changes (merchant_id, subscription_id);
CREATE UNIQUE INDEX scheduled_changes_subscription_id_key ON billing.scheduled_changes (merchant_id, subscription_id)
    WHERE status = 'scheduled';

CREATE TABLE billing.solana_subscriptions (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    subscription_id uuid NOT NULL,
    subscriber_wallet text NOT NULL,
    authority_pda text NOT NULL,
    subscription_pda text NOT NULL,
    plan_pda text NOT NULL,
    merchant_address text NOT NULL,
    mint text NOT NULL,
    plan_created_at_fingerprint bigint NOT NULL,
    last_pulled_period_starts_at timestamptz,
    last_signature text,
    next_pull_at timestamptz NOT NULL,
    status text NOT NULL CHECK (status IN ('active', 'canceled', 'expired')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    treasury text NOT NULL,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT solana_subscriptions_subscription_pda_key UNIQUE (subscription_pda),
    CONSTRAINT solana_subscriptions_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.solana_subscriptions IS 'On-chain state of each Solana subscription: its program accounts, subscriber wallet, token mint, treasury and when its next renewal pull is due.';
COMMENT ON COLUMN billing.solana_subscriptions.merchant_address IS 'The plan''s owner: the deployment cranker that publishes it and pulls each renewal.';
COMMENT ON COLUMN billing.solana_subscriptions.treasury IS 'Where every pull lands.';

CREATE INDEX solana_subscriptions_next_pull_at_idx ON billing.solana_subscriptions (merchant_id, next_pull_at)
    WHERE status = 'active';
CREATE INDEX solana_subscriptions_subscription_id_idx ON billing.solana_subscriptions (merchant_id, subscription_id);

CREATE TABLE billing.rebill_cycles (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    subscription_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    rail text NOT NULL,
    owner text NOT NULL CHECK (owner IN ('engine', 'nmi_schedule', 'provider')),
    due_at timestamptz NOT NULL,
    amount bigint NOT NULL CHECK (amount >= 0),
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    missed_at timestamptz,
    miss_reason text,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT rebill_cycles_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT rebill_cycles_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT rebill_cycles_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT rebill_cycles_missed_check CHECK ((missed_at IS NULL) = (miss_reason IS NULL)),
    CHECK (miss_reason IN ('held', 'refused', 'method_unusable', 'not_attempted', 'provider_skipped', 'provider_stalled', 'provider_reversed', 'provider_unrecorded', 'schedule_gone'))
);
COMMENT ON TABLE billing.rebill_cycles IS 'Each renewal charge a subscription is expected to make, one per due date, whoever collects it; its charge attempts point at it, so a missed renewal shows. Retention: rows are deleted 25 months (761 days) after due_at, once their attempts are gone.';
COMMENT ON COLUMN billing.rebill_cycles.amount IS 'What the cycle bills: the provider''s stated charge, else the subscription''s price for its seats.';
COMMENT ON COLUMN billing.rebill_cycles.missed_at IS 'When the cycle passed its owner''s deadline with no attempt; a later attempt still attaches to the cycle.';

CREATE INDEX rebill_cycles_customer_id_idx ON billing.rebill_cycles (merchant_id, customer_id);
CREATE INDEX rebill_cycles_due_at_idx ON billing.rebill_cycles (merchant_id, due_at);
CREATE INDEX rebill_cycles_psp_id_due_at_idx ON billing.rebill_cycles (merchant_id, psp_id, due_at);
CREATE UNIQUE INDEX rebill_cycles_subscription_id_due_at_key ON billing.rebill_cycles (merchant_id, subscription_id, due_at);

-- ---------------------------------------------------------------------------
-- Ledger
-- ---------------------------------------------------------------------------

CREATE TABLE billing.ledger_accounts (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid,
    account_type text NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    debits_must_not_exceed_credits boolean NOT NULL,
    credits_must_not_exceed_debits boolean NOT NULL,
    credits_posted bigint NOT NULL DEFAULT 0,
    debits_posted bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    book text NOT NULL,
    class text NOT NULL,
    psp_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT ledger_accounts_customer_id_currency_id_key UNIQUE (merchant_id, customer_id, currency, id),
    CONSTRAINT ledger_accounts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT ledger_accounts_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id),
    CONSTRAINT ledger_accounts_type_check CHECK (
        book = 'units' AND class = 'held' AND account_type = 'customer_units'
        OR book = 'units' AND class = 'owed' AND account_type = 'customer_owed'
        OR book = 'units' AND class = 'issued' AND account_type IN ('units_sold', 'units_granted')
        OR book = 'units' AND class = 'retired' AND account_type IN ('units_redeemed', 'units_expired', 'units_refunded')
        OR book = 'general' AND class = 'asset' AND account_type IN ('cash_clearing', 'external_receipts', 'usage_receivable')
        OR book = 'general' AND class = 'contra_asset' AND account_type = 'allowance_doubtful'
        OR book = 'general' AND class = 'liability' AND account_type IN ('unapplied_cash', 'deferred_revenue', 'deferred_revenue_credit', 'tax_payable')
        OR book = 'general' AND class = 'revenue' AND account_type IN ('subscription_revenue', 'one_time_revenue', 'usage_revenue', 'breakage_revenue')
        OR book = 'general' AND class = 'contra_revenue' AND account_type IN ('refunds', 'chargebacks', 'revenue_adjustments', 'promotional_credit')
        OR book = 'general' AND class = 'expense' AND account_type IN ('processor_fees', 'chargeback_fees', 'bad_debt')
        OR book = 'general' AND class = 'equity' AND account_type = 'opening_balance_equity'),
    CONSTRAINT ledger_accounts_scope_check CHECK (CASE
        WHEN account_type IN ('customer_units', 'customer_owed', 'usage_receivable', 'deferred_revenue_credit') THEN customer_id IS NOT NULL AND psp_id IS NULL
        WHEN account_type = 'cash_clearing' THEN customer_id IS NULL AND psp_id IS NOT NULL
        ELSE customer_id IS NULL AND psp_id IS NULL
    END),
    -- The general ledger's sign rules are the chart's, and it holds only the
    -- registry's currencies (internal/currency), never a merchant's own unit.
    CONSTRAINT ledger_accounts_general_sign_check CHECK (book = 'units'
        OR debits_must_not_exceed_credits = (account_type IN ('allowance_doubtful', 'unapplied_cash', 'deferred_revenue', 'deferred_revenue_credit'))
        AND credits_must_not_exceed_debits = (account_type = 'usage_receivable')),
    CONSTRAINT ledger_accounts_general_currency_check CHECK (book = 'units'
        OR currency IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR')),
    CONSTRAINT ledger_accounts_owed_currency_check CHECK (account_type <> 'customer_owed'
        OR currency IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR'))
);
COMMENT ON TABLE billing.ledger_accounts IS 'Accounts of the double-entry ledger: customers'' balances and what they owe (units book) and the merchant''s money accounts (general ledger), each in one currency. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.ledger_accounts.customer_id IS 'Set for customer-scoped accounts (customer_units, customer_owed, usage_receivable, deferred_revenue_credit); NULL for system accounts, one per merchant, currency and PSP.';
COMMENT ON COLUMN billing.ledger_accounts.account_type IS 'The account''s role in its book (books.Chart). customer_owed is per customer: its negated balance is what the customer owes, read O(1) on the admission path.';
COMMENT ON COLUMN billing.ledger_accounts.debits_must_not_exceed_credits IS 'Sign rule: the balance (credits - debits) may not go below zero. Set by the chart. books.Write refuses a units-book breach; the general ledger never refuses one: it raises books.sign_breach, a merchant-wide account''s on its type total at commit.';
COMMENT ON COLUMN billing.ledger_accounts.credits_posted IS 'Maintained counter: posted credits, for O(1) balance reads.';
COMMENT ON COLUMN billing.ledger_accounts.debits_posted IS 'Maintained counter: posted debits, for O(1) balance reads.';
COMMENT ON COLUMN billing.ledger_accounts.book IS 'units or general. A transfer never crosses books.';
COMMENT ON COLUMN billing.ledger_accounts.class IS 'The account type''s class, which sets its normal side: units book held, owed, issued, retired or clearing; general ledger asset, contra_asset, liability, revenue, contra_revenue, expense or equity.';
COMMENT ON COLUMN billing.ledger_accounts.psp_id IS 'The PSP of a cash_clearing account, one per PSP and currency; NULL for every other account.';
COMMENT ON CONSTRAINT ledger_accounts_owed_currency_check ON billing.ledger_accounts IS 'Nothing is owed in a merchant''s unit: an arrears account holds a registry currency.';

CREATE UNIQUE INDEX ledger_accounts_account_type_currency_psp_id_key ON billing.ledger_accounts (merchant_id, account_type, currency, psp_id) NULLS NOT DISTINCT
    WHERE customer_id IS NULL;
CREATE UNIQUE INDEX ledger_accounts_customer_id_account_type_currency_key ON billing.ledger_accounts (merchant_id, customer_id, account_type, currency)
    WHERE customer_id IS NOT NULL;

-- An account's facts never change and its counters only grow: books.Write
-- moves them with each transfer it posts.
CREATE FUNCTION billing.guard_ledger_account_facts() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR (to_jsonb(NEW) - ARRAY['debits_posted', 'credits_posted']) IS DISTINCT FROM (to_jsonb(OLD) - ARRAY['debits_posted', 'credits_posted'])
       OR NEW.credits_posted < OLD.credits_posted OR NEW.debits_posted < OLD.debits_posted THEN
        RAISE EXCEPTION 'ledger account facts are immutable and its counters only grow' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_ledger_account_facts BEFORE DELETE OR UPDATE ON billing.ledger_accounts
    FOR EACH ROW EXECUTE FUNCTION billing.guard_ledger_account_facts();
CREATE TRIGGER immutable_ledger_accounts_truncate BEFORE TRUNCATE ON billing.ledger_accounts
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.ledger_transfers (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    debit_account_id uuid NOT NULL,
    credit_account_id uuid NOT NULL,
    amount bigint NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    transfer_type text NOT NULL,
    source text NOT NULL CHECK (octet_length(source) BETWEEN 1 AND 512),
    source_id text NOT NULL CHECK (octet_length(source_id) BETWEEN 1 AND 512),
    credit_grant_id uuid,
    customer_id uuid,
    invoker_id text,
    resource text,
    invoice_id uuid,
    created_at timestamptz NOT NULL DEFAULT now(),
    operation text NOT NULL CHECK (octet_length(operation) BETWEEN 1 AND 512),
    book text NOT NULL,
    effective_at timestamptz NOT NULL,
    invoice_line_id uuid,
    product_id uuid,
    revenue_schedule_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT ledger_transfers_customer_id_currency_id_key UNIQUE (merchant_id, customer_id, currency, id),
    CONSTRAINT ledger_transfers_credit_account_id_fkey FOREIGN KEY (merchant_id, credit_account_id) REFERENCES billing.ledger_accounts (merchant_id, id),
    CONSTRAINT ledger_transfers_debit_account_id_fkey FOREIGN KEY (merchant_id, debit_account_id) REFERENCES billing.ledger_accounts (merchant_id, id),
    CONSTRAINT ledger_transfers_distinct_accounts_check CHECK (debit_account_id <> credit_account_id),
    CONSTRAINT ledger_transfers_amount_positive_check CHECK (amount > 0),
    CONSTRAINT ledger_transfers_type_check CHECK (
        book = 'units' AND transfer_type IN ('deposit', 'credit_spend', 'credit_expire', 'owed_accrual', 'owed_payment', 'owed_writeoff', 'owed_repayment', 'owed_reopened', 'credit_refund', 'credit_refund_restore', 'credit_refund_funding', 'usage_reversed')
        OR book = 'general' AND transfer_type IN ('cash_received', 'cash_applied', 'cash_returned', 'revenue_adjusted', 'revenue_recognized', 'refund_deferred', 'refund_recognized', 'chargeback_deferred', 'chargeback_recognized', 'dispute_won', 'credit_released', 'credit_breakage', 'promotional_credit_applied', 'usage_accrued', 'usage_collected', 'usage_repaid', 'usage_waived', 'usage_reopened', 'bad_debt', 'bad_debt_recovery', 'processor_fee', 'chargeback_fee', 'opening_balance', 'usage_reversed')),
    CONSTRAINT ledger_transfers_coordinate_not_blank_check CHECK (operation <> '' AND source <> '' AND source_id <> ''),
    CONSTRAINT ledger_transfers_revenue_schedule_check CHECK (book = 'general' OR revenue_schedule_id IS NULL)
);
COMMENT ON TABLE billing.ledger_transfers IS 'Ledger entries, the source of truth for money: each moves an amount between two accounts of one merchant, book and currency. Never updated: a refund or reversal is a new row. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.ledger_transfers.source IS 'Opaque origin key (e.g. ''grant''/grant_id, ''payment''/transaction_id). Ledger purity: business joins live in control-plane tables.';
COMMENT ON COLUMN billing.ledger_transfers.credit_grant_id IS 'The credit lot the leg moves units of, or attributes money to. invoice_id and customer_id carry no foreign keys: the append-only ledger never blocks or cascades on business rows.';
COMMENT ON COLUMN billing.ledger_transfers.operation IS 'Engine-composed money-operation kind (capture / spend / withdraw / usage:<event_type> / deposit / ...). Part of the idempotency coordinate together with (source, source_id): two different operations sharing a caller key must not alias.';
COMMENT ON COLUMN billing.ledger_transfers.book IS 'The book of both accounts: units or general. transfer_type belongs to it; usage_reversed alone is in both.';
COMMENT ON COLUMN billing.ledger_transfers.effective_at IS 'When the transfer takes effect, its business date: when it posted, for the units book; the event''s own instant, for the general ledger. ledger_daily counts it in its 15-minute UTC bucket.';
COMMENT ON COLUMN billing.ledger_transfers.invoice_line_id IS 'The invoice line a general-ledger transfer belongs to. No foreign key (ledger purity).';
COMMENT ON COLUMN billing.ledger_transfers.product_id IS 'The product a general-ledger transfer belongs to. No foreign key (ledger purity).';
COMMENT ON COLUMN billing.ledger_transfers.revenue_schedule_id IS 'The revenue schedule whose deferred revenue a general-ledger transfer funds, recognises or reduces. No foreign key (ledger purity).';

CREATE INDEX ledger_transfers_created_at_idx ON billing.ledger_transfers (merchant_id, created_at);
CREATE INDEX ledger_transfers_credit_account_id_idx ON billing.ledger_transfers (merchant_id, credit_account_id);
CREATE INDEX ledger_transfers_credit_grant_id_idx ON billing.ledger_transfers (merchant_id, credit_grant_id)
    WHERE credit_grant_id IS NOT NULL;
CREATE INDEX ledger_transfers_customer_id_currency_created_at_idx ON billing.ledger_transfers (merchant_id, customer_id, currency, created_at DESC)
    WHERE customer_id IS NOT NULL;
CREATE INDEX ledger_transfers_debit_account_id_idx ON billing.ledger_transfers (merchant_id, debit_account_id);
CREATE UNIQUE INDEX ledger_transfers_credit_grant_id_transfer_type_key ON billing.ledger_transfers (merchant_id, credit_grant_id, transfer_type)
    WHERE credit_grant_id IS NOT NULL AND transfer_type IN ('deposit', 'credit_expire');
CREATE UNIQUE INDEX ledger_transfers_operation_once_key ON billing.ledger_transfers (merchant_id, customer_id, currency, transfer_type, operation, source, source_id, credit_grant_id, invoice_line_id, book) NULLS NOT DISTINCT;
COMMENT ON INDEX billing.ledger_transfers_operation_once_key IS 'The structural once-only key for EVERY transfer type. books.Write inserts ON CONFLICT DO NOTHING against this index, so a replay is refused by the database rather than by a check-then-insert in Go. credit_grant_id, invoice_line_id and book are part of the identity (one debit per operation per FIFO lot; one posting per invoice line; usage_reversed''s leg in each book); NULLS NOT DISTINCT because the owed/payment legs carry no lot and system transfers carry no customer.';
CREATE INDEX ledger_transfers_source_source_id_idx ON billing.ledger_transfers (merchant_id, source, source_id);

CREATE TRIGGER immutable_ledger_transfers BEFORE DELETE OR UPDATE ON billing.ledger_transfers
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_ledger_transfers_truncate BEFORE TRUNCATE ON billing.ledger_transfers
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- The ledger's balance invariant, whichever writer inserts: a transfer stays
-- in one book and currency, and a customer's account moves only in that
-- customer's transfers.
CREATE FUNCTION billing.ledger_transfers_book_rules() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    debit billing.ledger_accounts%ROWTYPE;
    credit billing.ledger_accounts%ROWTYPE;
BEGIN
    SELECT * INTO debit FROM billing.ledger_accounts WHERE merchant_id = NEW.merchant_id AND id = NEW.debit_account_id;
    SELECT * INTO credit FROM billing.ledger_accounts WHERE merchant_id = NEW.merchant_id AND id = NEW.credit_account_id;
    IF debit.id IS NULL OR credit.id IS NULL THEN
        RAISE EXCEPTION 'ledger_transfers: debit/credit account not found' USING ERRCODE = '23503';
    END IF;
    IF debit.book <> NEW.book OR credit.book <> NEW.book THEN
        RAISE EXCEPTION 'ledger_cross_book: debit %, credit %, transfer %', debit.book, credit.book, NEW.book USING ERRCODE = '23514';
    END IF;
    IF debit.currency <> NEW.currency OR credit.currency <> NEW.currency THEN
        RAISE EXCEPTION 'ledger_cross_currency: debit %, credit %, transfer %', debit.currency, credit.currency, NEW.currency USING ERRCODE = '23514';
    END IF;
    IF debit.customer_id IS NOT NULL AND debit.customer_id IS DISTINCT FROM NEW.customer_id
       OR credit.customer_id IS NOT NULL AND credit.customer_id IS DISTINCT FROM NEW.customer_id THEN
        RAISE EXCEPTION 'ledger_customer_mismatch: transfer customer % moves another customer''s account', NEW.customer_id USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_ledger_transfers_book_rules BEFORE INSERT ON billing.ledger_transfers
    FOR EACH ROW EXECUTE FUNCTION billing.ledger_transfers_book_rules();

-- Rollups: what every account type holds, and what moved through it in each
-- 15-minute UTC bucket, so a book is read by types and buckets, never by
-- transfers. Every zone's offset is a whole number of quarter hours: a reader
-- groups buckets into the accounting timezone's days, the zone a parameter.
CREATE TABLE billing.ledger_type_totals (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    book text NOT NULL,
    currency text NOT NULL,
    account_type text NOT NULL,
    psp_id uuid,
    credits_posted bigint NOT NULL,
    debits_posted bigint NOT NULL,
    CONSTRAINT ledger_type_totals_account_type_key UNIQUE NULLS NOT DISTINCT (merchant_id, book, currency, account_type, psp_id),
    CONSTRAINT ledger_type_totals_posted_check CHECK (credits_posted >= 0 AND debits_posted >= 0)
);
COMMENT ON TABLE billing.ledger_type_totals IS 'What every account of one type was credited and debited, summed: one row per merchant, book, currency, account type and its PSP for cash clearing. It is a merchant-wide general-ledger account''s balance, since that account keeps no counters; settling it raises books.sign_breach when it crosses that account''s sign rule, and never refuses the commit. books.Write keeps it at commit for the transfers a transaction posted, and a restore rebuilds it; ledger-audit and the restore check recompute it from ledger_transfers.';

CREATE TABLE billing.ledger_daily (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    book text NOT NULL,
    currency text NOT NULL,
    account_type text NOT NULL,
    bucket_at timestamptz NOT NULL,
    transfer_type text NOT NULL,
    psp_id uuid,
    product_id uuid,
    credits bigint NOT NULL,
    debits bigint NOT NULL,
    CONSTRAINT ledger_daily_bucket_key UNIQUE NULLS NOT DISTINCT (merchant_id, book, currency, account_type, bucket_at, transfer_type, psp_id, product_id),
    CONSTRAINT ledger_daily_amounts_check CHECK (credits >= 0 AND debits >= 0)
);
COMMENT ON TABLE billing.ledger_daily IS 'What the transfers of one type credited and debited the accounts of one type in one 15-minute UTC bucket of effective_at: per merchant, book, currency, account type, bucket, transfer type, the account''s PSP, and product. A reader groups buckets into days in the accounting timezone; a value at a past instant is the total less the flows after it. books.Write keeps it at commit for the transfers a transaction posted, and a restore rebuilds it; ledger-audit and the restore check recompute it from ledger_transfers. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.ledger_daily.bucket_at IS 'The start of the 15-minute UTC bucket: date_bin(''15 minutes'', effective_at, ''2000-01-01 00:00:00+00'').';

-- A rollup row is never deleted and its sums only grow.
CREATE FUNCTION billing.guard_ledger_rollups() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    sums text[] := CASE TG_TABLE_NAME WHEN 'ledger_daily' THEN ARRAY['credits', 'debits'] ELSE ARRAY['credits_posted', 'debits_posted'] END;
BEGIN
    IF TG_OP = 'DELETE' OR (to_jsonb(NEW) - sums) IS DISTINCT FROM (to_jsonb(OLD) - sums)
       OR (to_jsonb(NEW) ->> sums[1])::bigint < (to_jsonb(OLD) ->> sums[1])::bigint
       OR (to_jsonb(NEW) ->> sums[2])::bigint < (to_jsonb(OLD) ->> sums[2])::bigint THEN
        RAISE EXCEPTION '% rows are never deleted and their sums only grow', TG_TABLE_NAME USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_ledger_type_totals BEFORE DELETE OR UPDATE ON billing.ledger_type_totals
    FOR EACH ROW EXECUTE FUNCTION billing.guard_ledger_rollups();
CREATE TRIGGER immutable_ledger_type_totals_truncate BEFORE TRUNCATE ON billing.ledger_type_totals
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER guard_ledger_daily BEFORE DELETE OR UPDATE ON billing.ledger_daily
    FOR EACH ROW EXECUTE FUNCTION billing.guard_ledger_rollups();
CREATE TRIGGER immutable_ledger_daily_truncate BEFORE TRUNCATE ON billing.ledger_daily
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- Which of a merchant's own units the units book counts, at the scale every
-- amount in it was written at: a configuration that later rescales or
-- removes one is caught at load, after a restart too.
CREATE TABLE billing.ledger_units (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    unit text NOT NULL CHECK (unit ~ '^[A-Z][A-Z0-9]{3,11}$' AND unit NOT IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR')),
    scale integer NOT NULL CHECK (scale >= 0 AND scale <= 6),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, unit)
);
COMMENT ON TABLE billing.ledger_units IS 'Each merchant-defined unit (credits, tokens...) the units book counts, with the decimal scale it was first counted at. A configuration that later rescales or drops it is caught at load. Retention: permanent, never pruned.';

CREATE TRIGGER immutable_ledger_units BEFORE DELETE OR UPDATE ON billing.ledger_units FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_ledger_units_truncate BEFORE TRUNCATE ON billing.ledger_units FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE FUNCTION billing.check_billing_restore_ledger(p_merchant uuid) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF p_merchant IS DISTINCT FROM billing.current_merchant_id() THEN
        RAISE EXCEPTION 'billing restore merchant mismatch' USING ERRCODE='42501';
    END IF;
    IF EXISTS (SELECT 1 FROM billing.ledger_accounts a
        LEFT JOIN (SELECT credit_account_id id,sum(amount) amount FROM billing.ledger_transfers WHERE merchant_id=p_merchant GROUP BY credit_account_id) c ON c.id=a.id AND (a.book='units' OR a.customer_id IS NOT NULL)
        LEFT JOIN (SELECT debit_account_id id,sum(amount) amount FROM billing.ledger_transfers WHERE merchant_id=p_merchant GROUP BY debit_account_id) d ON d.id=a.id AND (a.book='units' OR a.customer_id IS NOT NULL)
        WHERE a.merchant_id=p_merchant AND (a.credits_posted<>coalesce(c.amount,0) OR a.debits_posted<>coalesce(d.amount,0)))
       OR EXISTS (SELECT a.book, a.currency FROM billing.ledger_accounts a
           LEFT JOIN billing.ledger_type_totals t ON a.book='general' AND a.customer_id IS NULL AND t.merchant_id=a.merchant_id AND t.book=a.book
                AND t.currency=a.currency AND t.account_type=a.account_type AND t.psp_id IS NOT DISTINCT FROM a.psp_id
           WHERE a.merchant_id=p_merchant GROUP BY a.book, a.currency
           HAVING sum(CASE WHEN a.book='general' AND a.customer_id IS NULL THEN coalesce(t.credits_posted::numeric-t.debits_posted::numeric,0)
                           ELSE a.credits_posted::numeric-a.debits_posted::numeric END)<>0)
       OR EXISTS (SELECT 1 FROM billing.ledger_transfers t
           JOIN billing.ledger_accounts d ON d.merchant_id=t.merchant_id AND d.id=t.debit_account_id
           JOIN billing.ledger_accounts c ON c.merchant_id=t.merchant_id AND c.id=t.credit_account_id WHERE t.merchant_id=p_merchant
           AND (d.currency<>t.currency OR c.currency<>t.currency OR d.book<>t.book OR c.book<>t.book
                OR (d.customer_id IS NOT NULL AND d.customer_id IS DISTINCT FROM t.customer_id)
                OR (c.customer_id IS NOT NULL AND c.customer_id IS DISTINCT FROM t.customer_id)))
       OR EXISTS (WITH legs AS (SELECT t.book, t.currency, a.account_type, a.psp_id,
                CASE WHEN a.id=t.credit_account_id THEN t.amount ELSE 0 END AS credit,
                CASE WHEN a.id=t.debit_account_id THEN t.amount ELSE 0 END AS debit
                FROM billing.ledger_transfers t JOIN billing.ledger_accounts a ON a.merchant_id=t.merchant_id AND a.id IN (t.debit_account_id, t.credit_account_id)
                WHERE t.merchant_id=p_merchant),
            logged AS (SELECT book, currency, account_type, psp_id, sum(credit)::bigint AS credits, sum(debit)::bigint AS debits FROM legs GROUP BY 1, 2, 3, 4),
            kept AS (SELECT book, currency, account_type, psp_id, credits_posted, debits_posted FROM billing.ledger_type_totals WHERE merchant_id=p_merchant)
           (SELECT * FROM logged EXCEPT SELECT * FROM kept) UNION ALL (SELECT * FROM kept EXCEPT SELECT * FROM logged))
       OR EXISTS (WITH legs AS (SELECT t.book, t.currency, a.account_type,
                date_bin('15 minutes', t.effective_at, TIMESTAMPTZ '2000-01-01 00:00:00+00') AS bucket_at, t.transfer_type, a.psp_id, t.product_id,
                CASE WHEN a.id=t.credit_account_id THEN t.amount ELSE 0 END AS credit,
                CASE WHEN a.id=t.debit_account_id THEN t.amount ELSE 0 END AS debit
                FROM billing.ledger_transfers t JOIN billing.ledger_accounts a ON a.merchant_id=t.merchant_id AND a.id IN (t.debit_account_id, t.credit_account_id)
                WHERE t.merchant_id=p_merchant),
            logged AS (SELECT book, currency, account_type, bucket_at, transfer_type, psp_id, product_id, sum(credit)::bigint AS credits, sum(debit)::bigint AS debits FROM legs GROUP BY 1, 2, 3, 4, 5, 6, 7),
            kept AS (SELECT book, currency, account_type, bucket_at, transfer_type, psp_id, product_id, credits, debits FROM billing.ledger_daily WHERE merchant_id=p_merchant)
           (SELECT * FROM logged EXCEPT SELECT * FROM kept) UNION ALL (SELECT * FROM kept EXCEPT SELECT * FROM logged)) THEN
        RAISE EXCEPTION 'billing restore ledger integrity mismatch' USING ERRCODE='23514';
    END IF;
END;
$$;
REVOKE ALL ON FUNCTION billing.check_billing_restore_ledger(p_merchant uuid) FROM PUBLIC;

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
    status text NOT NULL CHECK (status IN ('open', 'complete', 'expired')),
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    total bigint NOT NULL CHECK (total >= 0),
    idempotency_key text CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    request_digest bytea,
    lines_digest bytea CHECK (octet_length(lines_digest) = 32),
    invoice_id uuid,
    attempt_id uuid,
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
    card_country text CHECK (card_country ~ '^[A-Z]{2}$'),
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
    CONSTRAINT checkout_sessions_complete_check CHECK ((status = 'complete') = (invoice_id IS NOT NULL) AND (status = 'complete') = (completed_at IS NOT NULL)),
    CONSTRAINT checkout_sessions_expired_check CHECK (status <> 'expired' OR expired_at IS NOT NULL),
    CONSTRAINT checkout_sessions_facts_check CHECK ((customer_type IS NULL) = (purchase_number IS NULL)),
    CONSTRAINT checkout_sessions_payment_check CHECK (
        CASE status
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
COMMENT ON TABLE billing.checkout_sessions IS 'Frozen terms for a purchase in progress. Settlement makes a paid invoice. Retention: an expired session with no collection attempt or payment is deleted 397 days after expiry; all other sessions are permanent.';

CREATE UNIQUE INDEX checkout_sessions_invoice_key ON billing.checkout_sessions (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL;
CREATE UNIQUE INDEX checkout_sessions_idempotency_key ON billing.checkout_sessions (merchant_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;
CREATE UNIQUE INDEX checkout_sessions_open_lines_key ON billing.checkout_sessions (merchant_id, customer_id, lines_digest)
    WHERE status = 'open' AND payment_status <> 'processing' AND lines_digest IS NOT NULL;
CREATE UNIQUE INDEX checkout_sessions_pay_url_key ON billing.checkout_sessions (pay_url_secret_hash)
    WHERE pay_url_secret_hash IS NOT NULL;
CREATE INDEX checkout_sessions_id_idx ON billing.checkout_sessions (id);
CREATE INDEX checkout_sessions_customer_created_idx ON billing.checkout_sessions (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX checkout_sessions_created_idx ON billing.checkout_sessions (merchant_id, created_at DESC, id DESC);
CREATE INDEX checkout_sessions_due_idx ON billing.checkout_sessions (merchant_id, expires_at)
    WHERE status = 'open' AND payment_status <> 'processing';
CREATE INDEX checkout_sessions_expired_idx ON billing.checkout_sessions (merchant_id, expired_at)
    WHERE status = 'expired' AND payment_id IS NULL AND attempt_id IS NULL;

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
    billing_interval_months integer CHECK (billing_interval_hours IS NULL AND billing_interval_months BETWEEN 1 AND 1200),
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

-- invoices_attempt_id_fkey references collection_attempts and is added after it.
-- invoices_payment_id_fkey references payments and is added after it.
CREATE TABLE billing.invoices (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    origin text NOT NULL CHECK (origin IN ('customer', 'checkout', 'merchant', 'subscription', 'usage')),
    status text NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    total bigint NOT NULL CHECK (total >= 0),
    number bigint CHECK (number >= 1),
    idempotency_key text CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    request_digest bytea,
    payment_method_id uuid,
    psp_id uuid,
    attempt_id uuid,
    payment_id uuid,
    last_payment_error jsonb,
    expires_at timestamptz,
    completed_at timestamptz,
    canceled_at timestamptz,
    expired_at timestamptz,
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
    collection_method text,
    po_number text CHECK (po_number <> ''),
    memo text CHECK (memo <> ''),
    tax jsonb CHECK (jsonb_typeof(tax) = 'object'),
    billing_contacts jsonb CHECK (jsonb_typeof(billing_contacts) = 'array'),
    collection_failure_count integer,
    collection_failed_at timestamptz,
    next_collection_attempt_at timestamptz,
    collection_owner text NOT NULL DEFAULT 'engine' CHECK (collection_owner IN ('engine', 'nmi_schedule', 'provider')),
    subscription_bill_kind text,
    lines_digest bytea,
    embedded boolean,
    customer_type text,
    purchase_number integer,
    opened_at timestamptz,
    submitted_at timestamptz,
    billing_country text,
    card_country text,
    ip_country text,
    language text,
    attribution_source text,
    attribution_medium text,
    attribution_campaign text,
    attribution_term text,
    attribution_content text,
    attribution_referrer text,
    attribution_affiliate text,
    checkout_invoice_id uuid,
    checkout_session_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT invoices_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    CONSTRAINT invoices_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT invoices_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id),
    CONSTRAINT invoices_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id),
    CONSTRAINT invoices_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id),
    CONSTRAINT invoices_checkout_session_id_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT invoices_checkout_invoice_id_fkey FOREIGN KEY (merchant_id, checkout_invoice_id) REFERENCES billing.invoices (merchant_id, id) ON DELETE SET NULL (checkout_invoice_id) DEFERRABLE INITIALLY DEFERRED,
    -- The registry's currencies (internal/currency); every other code is a merchant's unit.
    CONSTRAINT invoices_paid_payment_check CHECK (status <> 'paid' OR total = 0 OR payment_id IS NOT NULL OR origin = 'usage' OR collection_owner <> 'engine'
        OR currency NOT IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR')),
    CONSTRAINT invoices_lines_digest_check CHECK (lines_digest IS NULL OR (origin = 'customer' AND octet_length(lines_digest) = 32)),
    CONSTRAINT invoices_pay_url_check CHECK (
        (pay_url_secret_hash IS NULL) = (pay_url_expires_at IS NULL)
        AND (pay_url_secret_hash IS NULL) = (saved_payment_methods IS NULL)
        AND (pay_url_secret_hash IS NULL) = (embedded IS NULL)
        AND (success_url IS NULL OR pay_url_secret_hash IS NOT NULL)
        AND (cancel_url IS NULL OR pay_url_secret_hash IS NOT NULL)
        AND (pay_url_secret_hash IS NULL OR (octet_length(pay_url_secret_hash) = 32 AND (
            (origin = 'merchant' AND success_url IS NOT NULL)
            OR (origin = 'customer' AND pay_url_expires_at <= expires_at AND success_url IS NULL AND cancel_url IS NULL AND embedded))))
    ),
    CONSTRAINT invoices_period_check CHECK (
        (origin IN ('subscription', 'usage')) = (period_starts_at IS NOT NULL AND period_ends_at IS NOT NULL AND due_at IS NOT NULL)
        AND (origin = 'subscription') = (subscription_id IS NOT NULL)
        AND (collection_owner <> 'engine' OR (origin = 'customer') = (expires_at IS NOT NULL))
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
    CONSTRAINT invoices_usage_check CHECK (
        (origin = 'usage') = (amount_paid IS NOT NULL AND collection_method IS NOT NULL AND tax IS NOT NULL AND billing_contacts IS NOT NULL AND collection_failure_count IS NOT NULL)
        AND (amount_paid IS NULL OR amount_paid BETWEEN 0 AND total)
        AND (status <> 'paid' OR amount_paid IS NULL OR amount_paid = total)
        AND collection_failure_count >= 0
        AND (next_collection_attempt_at IS NULL OR origin = 'usage')
        AND (collection_failed_at IS NULL OR origin = 'usage')
    ),
    CONSTRAINT invoices_canceled_check CHECK (status <> 'canceled' OR canceled_at IS NOT NULL),
    CONSTRAINT invoices_paid_check CHECK ((status = 'paid') = (number IS NOT NULL AND completed_at IS NOT NULL)),
    CONSTRAINT invoices_expired_check CHECK (status <> 'expired' OR expired_at IS NOT NULL),
    CONSTRAINT invoices_payment_status_check CHECK (CASE status WHEN 'open' THEN (payment_status IN ('requires_payment_method', 'requires_action', 'processing')) WHEN 'paid' THEN (payment_status = 'succeeded') ELSE (payment_status IN ('requires_payment_method', 'succeeded')) END),
    CHECK (status IN ('open', 'paid', 'canceled', 'expired', 'void', 'uncollectible')),
    CONSTRAINT invoices_succeeded_check CHECK ((payment_status = 'succeeded') = (status = 'paid' OR payment_id IS NOT NULL)),
    CONSTRAINT invoices_void_check CHECK ((status = 'void') = (voided_at IS NOT NULL)),
    CONSTRAINT invoices_request_digest_check CHECK (
        (idempotency_key IS NULL) = (request_digest IS NULL)
        AND (request_digest IS NULL OR octet_length(request_digest) = 32)
    ),
    CHECK (collection_method IN ('charge_automatically', 'send_invoice')),
    CONSTRAINT invoices_purchase_number_check CHECK (purchase_number IS NULL OR (purchase_number >= 1 AND origin IN ('customer', 'merchant'))),
    CONSTRAINT invoices_customer_type_check CHECK (customer_type IN ('new', 'returning', 'reactivated') AND (customer_type IS NULL) = (purchase_number IS NULL)),
    CONSTRAINT invoices_checkout_facts_check CHECK (
        purchase_number IS NOT NULL
        OR (opened_at IS NULL AND submitted_at IS NULL AND billing_country IS NULL AND card_country IS NULL AND ip_country IS NULL
            AND language IS NULL AND attribution_source IS NULL AND attribution_medium IS NULL AND attribution_campaign IS NULL
            AND attribution_term IS NULL AND attribution_content IS NULL AND attribution_referrer IS NULL AND attribution_affiliate IS NULL)
    ),
    CONSTRAINT invoices_submitted_check CHECK (submitted_at IS NULL OR opened_at IS NOT NULL),
    CONSTRAINT invoices_country_check CHECK (
        billing_country ~ '^[A-Z]{2}$' AND card_country ~ '^[A-Z]{2}$' AND ip_country ~ '^[A-Z]{2}$'
    ),
    CONSTRAINT invoices_language_check CHECK (language ~ '^[a-z]{2,3}(-([A-Z]{2}|[0-9]{3}))?$'),
    CONSTRAINT invoices_attribution_check CHECK (
        octet_length(attribution_source) >= 1 AND octet_length(attribution_source) <= 100
        AND octet_length(attribution_medium) >= 1 AND octet_length(attribution_medium) <= 100
        AND octet_length(attribution_campaign) >= 1 AND octet_length(attribution_campaign) <= 100
        AND octet_length(attribution_term) >= 1 AND octet_length(attribution_term) <= 100
        AND octet_length(attribution_content) >= 1 AND octet_length(attribution_content) <= 100
        AND attribution_referrer ~ '^[a-z0-9_]([a-z0-9_.-]{0,251}[a-z0-9_])?$'
        AND octet_length(attribution_affiliate) >= 1 AND octet_length(attribution_affiliate) <= 100
    ),
    CONSTRAINT invoices_checkout_invoice_check CHECK (checkout_invoice_id IS NULL OR origin = 'subscription')
);
COMMENT ON TABLE billing.invoices IS 'Every bill a customer pays or owes (purchase, merchant invoice, renewal whoever collects it, usage bill): its frozen total in one currency and its payment state. Retention: unpaid canceled and expired invoices that never started a payment attempt are deleted 397 days after they closed; every other invoice is permanent.';
COMMENT ON COLUMN billing.invoices.origin IS 'checkout (issued on settlement), customer (the customer''s own purchase), merchant (an unpaid invoice the merchant created for them), subscription (a renewal of an engine-owned subscription) or usage (owed charges billed in arrears for a period).';
COMMENT ON COLUMN billing.invoices.status IS 'open (the bill awaits payment or its payment is in progress), paid (paid and fulfilled), canceled or expired (a purchase closed unpaid), void (a renewal its subscription''s end left unowed, or a usage invoice the merchant voided), uncollectible (a usage invoice the merchant wrote off; collecting it reopens it).';
COMMENT ON COLUMN billing.invoices.number IS 'The invoice number, taken from invoice_number_seq when the invoice completes; unique per merchant, not consecutive.';
COMMENT ON COLUMN billing.invoices.payment_method_id IS 'The card the latest attempt charged; a card the attempt saved from the customer''s token stays as evidence after it is removed.';
COMMENT ON COLUMN billing.invoices.attempt_id IS 'The collection attempt last started for the invoice.';
COMMENT ON COLUMN billing.invoices.expires_at IS 'When a customer''s unpaid purchase (origin customer) expires; no other invoice expires.';
COMMENT ON COLUMN billing.invoices.payment_status IS 'The payment''s own status: requires_payment_method (none yet, or the last declined: last_payment_error), requires_action, processing or succeeded. A closed invoice paid late is succeeded with its payment refunded.';
COMMENT ON COLUMN billing.invoices.pay_url_secret_hash IS 'sha256 of the pay URL''s secret; the secret is never stored. Set once on a merchant invoice; on a customer''s own invoice, again each time the customer asks for its pay URL, which ends the last.';
COMMENT ON COLUMN billing.invoices.pay_url_expires_at IS 'When the pay URL stops working: a customer purchase''s with the purchase, a merchant invoice''s on its own while the invoice stays open.';
COMMENT ON COLUMN billing.invoices.success_url IS 'Where a merchant invoice''s pay URL returns once paid. NULL on a customer''s own embedded pay URL, which returns nowhere: the frame tells its page.';
COMMENT ON COLUMN billing.invoices.due_at IS 'When a renewal is owed: its period''s start. An open invoice past it is overdue.';
COMMENT ON COLUMN billing.invoices.amount_paid IS 'A usage invoice''s paid part: its payments, remittances and the funded balance that repaid it. Complete once it is the total.';
COMMENT ON COLUMN billing.invoices.collection_method IS 'A usage invoice''s collection: charge_automatically (charged to the currency''s collection card) or send_invoice (the customer remits).';
COMMENT ON COLUMN billing.invoices.collection_failed_at IS 'A usage invoice''s first declined collection, which its retry schedule counts from.';
COMMENT ON COLUMN billing.invoices.next_collection_attempt_at IS 'When a usage invoice''s next scheduled charge runs: its due date when it opens, then the retry schedule''s; NULL while none is scheduled (stopped until the customer designates a card).';
COMMENT ON COLUMN billing.invoices.collection_owner IS 'Frozen collection authority: engine, NMI schedule with existing OpenRails dunning, or provider billing. A provider bill is never a generic local charge command.';
COMMENT ON COLUMN billing.invoices.subscription_bill_kind IS 'Initial observed enrollment, renewal, or a separate adjustment bill; NULL on a provider receipt of a subscription no read has dated, or one before its start (it may be the initial). Provider bills use scoped provider identity rather than period timestamps as document identity.';
COMMENT ON COLUMN billing.invoices.lines_digest IS 'sha256 of a customer invoice''s lines (prices, quantities, amounts), which POST /v1/me/invoices finds its open invoice by. NULL on a cart''s invoice and every other origin.';
COMMENT ON COLUMN billing.invoices.embedded IS 'The merchant''s page frames the pay URL, only on its registered origins (settings payment_page.embed_origins); otherwise the customer is sent to it.';
COMMENT ON COLUMN billing.invoices.customer_type IS 'Set on a checkout when it was created: reactivated when the customer had MRR with the merchant and has none now, new on a first purchase without MRR history, returning otherwise.';
COMMENT ON COLUMN billing.invoices.purchase_number IS 'Set on a checkout (an invoice OpenRails started for its customer to pay): 1 + the customer''s paid purchases when it was created. Two checkouts open at once can share one. NULL on every other invoice and on checkouts created before it was recorded.';
COMMENT ON COLUMN billing.invoices.opened_at IS 'When the customer first read the open checkout in person (the payment form loaded), or created it with its payment.';
COMMENT ON COLUMN billing.invoices.submitted_at IS 'When the customer first asked to pay the checkout, whatever the answer.';
COMMENT ON COLUMN billing.invoices.billing_country IS 'ISO 3166-1 alpha-2 country of the billing address the latest pay request gave, or of the saved card it charged.';
COMMENT ON COLUMN billing.invoices.card_country IS 'ISO 3166-1 alpha-2 issuing country of the card; not recorded yet.';
COMMENT ON COLUMN billing.invoices.ip_country IS 'ISO 3166-1 alpha-2 country a Cloudflare proxy reported for the customer''s first request in person. The address itself is never stored.';
COMMENT ON COLUMN billing.invoices.language IS 'The language the customer''s first request in person preferred (Accept-Language), as language[-region].';
COMMENT ON COLUMN billing.invoices.attribution_referrer IS 'The host of the referrer the merchant reported; never its path or query.';
COMMENT ON COLUMN billing.invoices.checkout_invoice_id IS 'On a subscription''s bill: the checkout that bought the subscription, whose facts its money is reported under.';
COMMENT ON CONSTRAINT invoices_paid_payment_check ON billing.invoices IS 'A paid invoice was paid by its payment, unless it was free, is a usage invoice, is collected by a provider, or is in a merchant''s unit: the customer''s balance paid it, in credit_spend legs naming the invoice.';

-- Checkout measures read checkouts by creation and sales by payment.
CREATE INDEX invoices_checkout_created_at_idx ON billing.invoices (merchant_id, created_at)
    WHERE purchase_number IS NOT NULL;
CREATE UNIQUE INDEX invoices_checkout_session_purchase_key ON billing.invoices (merchant_id, checkout_session_id)
    WHERE origin = 'checkout' AND checkout_session_id IS NOT NULL;
CREATE INDEX invoices_checkout_invoice_id_idx ON billing.invoices (merchant_id, checkout_invoice_id)
    WHERE checkout_invoice_id IS NOT NULL;
CREATE INDEX invoices_closed_at_unpaid_idx ON billing.invoices (merchant_id, COALESCE(canceled_at, expired_at))
    WHERE status IN ('canceled', 'expired') AND payment_id IS NULL AND attempt_id IS NULL;
CREATE INDEX invoices_created_at_id_idx ON billing.invoices (merchant_id, created_at DESC, id DESC);
CREATE INDEX invoices_customer_id_created_at_id_idx ON billing.invoices (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX invoices_customer_purchases_idx ON billing.invoices (merchant_id, customer_id)
    WHERE status = 'paid' AND (origin IN ('customer', 'merchant') OR subscription_bill_kind = 'initial');
CREATE INDEX invoices_due_at_open_idx ON billing.invoices (merchant_id, due_at)
    WHERE status = 'open' AND payment_status <> 'processing' AND due_at IS NOT NULL;
CREATE INDEX invoices_expires_at_live_idx ON billing.invoices (merchant_id, expires_at) WHERE status = 'open' AND payment_status <> 'processing';
CREATE INDEX invoices_id_idx ON billing.invoices (id);
CREATE UNIQUE INDEX invoices_idempotency_key_key ON billing.invoices (merchant_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;
CREATE UNIQUE INDEX invoices_number_key ON billing.invoices (merchant_id, number) WHERE number IS NOT NULL;
CREATE UNIQUE INDEX invoices_open_lines_key ON billing.invoices (merchant_id, customer_id, lines_digest)
    WHERE status = 'open' AND payment_status <> 'processing' AND lines_digest IS NOT NULL;
CREATE UNIQUE INDEX invoices_pay_url_secret_hash_key ON billing.invoices (pay_url_secret_hash)
    WHERE pay_url_secret_hash IS NOT NULL;
CREATE INDEX invoices_payment_method_id_idx ON billing.invoices (merchant_id, payment_method_id)
    WHERE payment_method_id IS NOT NULL;
CREATE UNIQUE INDEX invoices_renewal_key ON billing.invoices (merchant_id, subscription_id, period_starts_at)
    WHERE origin = 'subscription' AND collection_owner = 'engine' AND subscription_bill_kind = 'renewal';
CREATE INDEX invoices_sale_completed_at_idx ON billing.invoices (merchant_id, completed_at)
    WHERE purchase_number IS NOT NULL AND status = 'paid';
CREATE INDEX invoices_subscription_period_idx ON billing.invoices (merchant_id, subscription_id, period_starts_at)
    WHERE origin = 'subscription';
CREATE INDEX invoices_usage_collection_due_idx ON billing.invoices (next_collection_attempt_at, merchant_id, id)
    WHERE origin = 'usage' AND status = 'open' AND payment_status <> 'processing' AND collection_method = 'charge_automatically' AND next_collection_attempt_at IS NOT NULL;
CREATE INDEX invoices_usage_open_idx ON billing.invoices (merchant_id, customer_id, currency, due_at)
    WHERE origin = 'usage' AND status IN ('open', 'uncollectible');
CREATE UNIQUE INDEX invoices_usage_period_key ON billing.invoices (merchant_id, customer_id, currency, period_starts_at, period_ends_at)
    WHERE origin = 'usage';

ALTER TABLE billing.checkout_sessions ADD CONSTRAINT checkout_sessions_invoice_id_fkey
    FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE billing.subscriptions ADD CONSTRAINT subscriptions_checkout_invoice_id_fkey
    FOREIGN KEY (merchant_id, checkout_invoice_id) REFERENCES billing.invoices (merchant_id, id) ON DELETE SET NULL (checkout_invoice_id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE billing.payments (
    id uuid NOT NULL DEFAULT uuidv7(),
    channel text NOT NULL CHECK (channel IN ('rail', 'manual')),
    rail text,
    transaction_id text NOT NULL,
    amount bigint NOT NULL,
    list_amount bigint NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    status text NOT NULL CHECK (status IN ('pending', 'succeeded', 'failed', 'refunded')),
    subscription_id uuid,
    refunded_payment_id uuid,
    discount_code text,
    discount_reason text,
    discount_metadata jsonb,
    metadata jsonb,
    purchased_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    card_brand text,
    card_last4 text,
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    psp_id uuid,
    attempt_kind text,
    failure_code text,
    failure_reason text,
    reversal_kind text,
    token_type text,
    deleted_at timestamptz,
    destructive_run_id uuid,
    destructive_run_class text GENERATED ALWAYS AS (CASE WHEN destructive_run_id IS NOT NULL THEN 'destructive' ELSE NULL END) STORED,
    money_movement text NOT NULL DEFAULT 'none' CHECK (money_movement IN ('rail', 'none')),
    invoice_id uuid,
    checkout_session_id uuid,
    ledger_transfer_id uuid,
    quantity integer,
    refund_reason text,
    payment_method_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT payments_customer_id_currency_id_key UNIQUE (merchant_id, customer_id, currency, id),
    CONSTRAINT payments_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    CONSTRAINT payments_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT payments_customer_id_currency_refunded_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, currency, refunded_payment_id) REFERENCES billing.payments (merchant_id, customer_id, currency, id),
    CONSTRAINT payments_ledger_transfer_id_fkey FOREIGN KEY (merchant_id, customer_id, currency, ledger_transfer_id) REFERENCES billing.ledger_transfers (merchant_id, customer_id, currency, id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT payments_customer_id_subscription_id_fkey FOREIGN KEY (merchant_id, customer_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, customer_id, id) ON DELETE SET NULL (subscription_id),
    CONSTRAINT payments_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT payments_destructive_run_id_destructive_run_class_fkey FOREIGN KEY (merchant_id, destructive_run_id, destructive_run_class) REFERENCES billing.maintenance_runs (merchant_id, id, run_class) ON DELETE RESTRICT,
    CONSTRAINT payments_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id),
    CONSTRAINT payments_checkout_session_id_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id),
    CONSTRAINT payments_payable_check CHECK (num_nonnulls(invoice_id, checkout_session_id) = 1),
    CONSTRAINT payments_customer_id_payment_method_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id) ON DELETE SET NULL (payment_method_id),
    CONSTRAINT payments_channel_psp_check CHECK (CASE WHEN (channel = 'rail') THEN (rail IS NOT NULL AND psp_id IS NOT NULL) ELSE (rail IS NULL AND psp_id IS NULL) END),
    CONSTRAINT payments_sign_check CHECK (CASE WHEN (reversal_kind IS NULL OR reversal_kind = 'dispute_reversal') THEN (amount >= 0) ELSE (amount <= 0) END),
    CONSTRAINT payments_quantity_check CHECK (quantity IS NULL OR (quantity >= 1 AND subscription_id IS NOT NULL)),
    CONSTRAINT payments_ledger_transfer_check CHECK (ledger_transfer_id IS NULL OR (invoice_id IS NOT NULL AND refunded_payment_id IS NULL)),
    CONSTRAINT payments_reversal_check CHECK ((reversal_kind IS NULL) = (refunded_payment_id IS NULL)),
    CONSTRAINT payments_not_future_check CHECK (purchased_at <= (now() + '00:05:00'::interval)),
    CHECK (attempt_kind IS NULL OR attempt_kind IN ('initial', 'renewal')),
    CHECK (reversal_kind IS NULL OR reversal_kind IN ('refund', 'chargeback', 'dispute_reversal')),
    CHECK (token_type IS NULL OR token_type IN ('network_token', 'pan_via_proxy', 'psp_token')),
    CONSTRAINT payments_refund_reason_check CHECK ((refund_reason IS NULL) OR (refund_reason IN ('requested_by_customer', 'duplicate', 'fraudulent', 'fraud_warning', 'dispute_prevention', 'charged_after_cancel', 'other', 'unknown'))),
    CONSTRAINT payments_refund_reason_kind_check CHECK ((refund_reason IS NOT NULL) = ((reversal_kind IS NOT NULL) AND (reversal_kind = 'refund')))
);
COMMENT ON TABLE billing.payments IS 'Money that moved: one row per charge, refund, chargeback or dispute reversal at a PSP, or a payment the merchant recorded by hand, each tied to its invoice. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.payments.channel IS 'How the money arrived: rail (through a PSP) or manual (recorded by the merchant). Manual rows have no rail and no PSP.';
COMMENT ON COLUMN billing.payments.status IS 'pending (a refund awaiting its PSP), succeeded, refunded (an NMI same-id refund marks its sale), or failed: a refund the PSP refused, or a decline recorded before declines were payment attempts. No writer records a failed charge.';
COMMENT ON COLUMN billing.payments.subscription_id IS 'Links a payment to the subscription that generated it (nullable for one-off payments)';
COMMENT ON COLUMN billing.payments.psp_id IS 'PSP that took this charge. Set exactly when channel = rail (payments_channel_psp_check).';
COMMENT ON COLUMN billing.payments.attempt_kind IS 'initial|renewal, stamped at write time by the purchase vs rebill paths; NULL = unknown (imported/pre-instrumentation rows).';
COMMENT ON COLUMN billing.payments.failure_code IS 'Raw rail decline code, recorded verbatim (no fabrication).';
COMMENT ON COLUMN billing.payments.failure_reason IS 'Normalized decline category, derived deterministically from failure_code per rail.';
COMMENT ON COLUMN billing.payments.reversal_kind IS 'Discriminates mirror rows: refund | chargeback | dispute_reversal (dispute won). NULL on sale rows.';
COMMENT ON COLUMN billing.payments.token_type IS 'Credential form presented to the network: network_token | pan_via_proxy | psp_token. NULL = unknown/legacy; excluded from token_type-dimensioned metrics.';
COMMENT ON COLUMN billing.payments.deleted_at IS 'Soft delete: set, the row is invisible to every live read. Only `openrails prune` sets it, and `openrails undo-run` clears it.';
COMMENT ON COLUMN billing.payments.money_movement IS 'rail|none — positive marker for real money movement at the payment rail. ''rail'' rows carry a rail-issued transaction_id and are the ONLY rows the host settlement feed publishes; ''none'' rows are bookkeeping (attempt anchors, declines, placeholders). Fail-closed default: undeclared = ''none''.';
COMMENT ON COLUMN billing.payments.invoice_id IS 'Required immutable bill identity for every payment and reversal. Prices and products belong to the invoice lines.';
COMMENT ON COLUMN billing.payments.ledger_transfer_id IS 'The owed payment that settled a usage invoice''s charge or remittance. A balance repayment moves no money and is only its ledger transfer.';
COMMENT ON COLUMN billing.payments.quantity IS 'Seats a per-seat subscription payment billed: a period at that many seats, or the seats a mid-period increase added. NULL otherwise.';
COMMENT ON COLUMN billing.payments.refund_reason IS 'Why a refund was made: requested_by_customer, duplicate, fraudulent, fraud_warning (an issuer''s fraud report), dispute_prevention (resolved before a dispute was filed), charged_after_cancel, other or unknown (a provider dashboard refund that names none). Set exactly on refund rows.';
COMMENT ON COLUMN billing.payments.payment_method_id IS 'The saved card a charge was taken from, when its writer knows it; NULL on reversals, off-rail payments and charges no saved card names.';

CREATE UNIQUE INDEX payments_channel_transaction_id_key ON billing.payments (merchant_id, channel, transaction_id)
    WHERE channel <> 'rail' AND deleted_at IS NULL;
CREATE INDEX payments_created_at_id_idx ON billing.payments (merchant_id, created_at DESC, id DESC);
CREATE INDEX payments_customer_id_created_at_id_idx ON billing.payments (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX payments_destructive_run_id_idx ON billing.payments (merchant_id, destructive_run_id)
    WHERE destructive_run_id IS NOT NULL;
CREATE UNIQUE INDEX payments_ledger_transfer_id_key ON billing.payments (merchant_id, ledger_transfer_id)
    WHERE ledger_transfer_id IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX payments_metadata_nmi_order_idx ON billing.payments (merchant_id, (metadata ->> 'nmi_subscription_order_id'::text))
    WHERE (metadata ->> 'nmi_subscription_order_id') IS NOT NULL;
CREATE INDEX payments_metadata_stripe_invoice_idx ON billing.payments (merchant_id, (metadata ->> 'stripe_invoice_id'::text))
    WHERE (metadata ->> 'stripe_invoice_id') IS NOT NULL;
CREATE INDEX payments_invoice_id_idx ON billing.payments (merchant_id, invoice_id) WHERE invoice_id IS NOT NULL;
CREATE INDEX payments_payment_method_id_idx ON billing.payments (merchant_id, payment_method_id) WHERE payment_method_id IS NOT NULL;
CREATE INDEX payments_pending_credit_refunds_idx ON billing.payments (merchant_id, customer_id, currency, refunded_payment_id)
    WHERE status = 'pending' AND amount < 0 AND deleted_at IS NULL;
CREATE INDEX payments_psp_id_idx ON billing.payments (merchant_id, psp_id) WHERE psp_id IS NOT NULL;
CREATE UNIQUE INDEX payments_psp_id_transaction_id_key ON billing.payments (merchant_id, psp_id, transaction_id)
    WHERE psp_id IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX payments_purchased_at_merchant_purchased_idx ON billing.payments (merchant_id, purchased_at);
CREATE INDEX payments_purchased_at_purchased_at_idx ON billing.payments (purchased_at);
CREATE INDEX payments_rail_transaction_id_idx ON billing.payments (merchant_id, rail, transaction_id);
CREATE INDEX payments_refunded_payment_id_idx ON billing.payments (merchant_id, refunded_payment_id)
    WHERE refunded_payment_id IS NOT NULL;
CREATE INDEX payments_subscription_id_idx ON billing.payments (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;

-- Trust tiers graduate by what a customer paid. customer_paid_totals keeps,
-- per customer and currency, what it paid net of refunds and chargebacks and
-- when it first paid; paymentlog.Changed writes it in the transaction that
-- settles, refunds or charges back a payment, and merchantconfig.Settings.TrustTier
-- reads it with the merchant's rules.

CREATE TABLE billing.customer_paid_totals (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    net_paid_amount bigint NOT NULL,
    first_paid_at timestamptz,
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT customer_paid_totals_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id)
);
COMMENT ON TABLE billing.customer_paid_totals IS 'What each customer has paid per currency, net of refunds and chargebacks, and when it first paid; the merchant''s trust-tier rules read it.';
COMMENT ON COLUMN billing.customer_paid_totals.net_paid_amount IS 'Settled receipts (books.ReceiptOf: taken at a rail on a PSP, or recorded by the merchant) plus the signed amounts of their settled refunds, chargebacks and won disputes, in native units.';
COMMENT ON COLUMN billing.customer_paid_totals.first_paid_at IS 'The earliest settled receipt''s purchased_at; NULL when none counts.';

ALTER TABLE billing.invoices ADD CONSTRAINT invoices_payment_id_fkey
    FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE billing.collection_attempts (
    id uuid NOT NULL DEFAULT uuidv7(),
    rail text NOT NULL,
    status text NOT NULL CHECK (status IN ('created', 'requires_action', 'processing', 'succeeded', 'failed', 'expired', 'canceled')),
    amount bigint,
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    expires_at timestamptz,
    reference text,
    transaction_id text,
    payment_id uuid,
    subscription_id uuid,
    rail_fields jsonb,
    rail_state jsonb,
    metadata jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    deleted_at timestamptz,
    destructive_run_id uuid,
    destructive_run_class text GENERATED ALWAYS AS (CASE WHEN destructive_run_id IS NOT NULL THEN 'destructive' ELSE NULL END) STORED,
    invoice_id uuid,
    checkout_session_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT collection_attempts_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT collection_attempts_customer_id_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT collection_attempts_customer_id_subscription_id_fkey FOREIGN KEY (merchant_id, customer_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, customer_id, id),
    CONSTRAINT collection_attempts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT collection_attempts_destructive_run_id_destructive_run_class_fkey FOREIGN KEY (merchant_id, destructive_run_id, destructive_run_class) REFERENCES billing.maintenance_runs (merchant_id, id, run_class) ON DELETE RESTRICT,
    CONSTRAINT collection_attempts_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id),
    CONSTRAINT collection_attempts_checkout_session_id_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id),
    CONSTRAINT collection_attempts_payable_check CHECK (num_nonnulls(invoice_id, checkout_session_id) = 1),
    CONSTRAINT collection_attempts_terms_check CHECK (amount IS NOT NULL AND currency IS NOT NULL)
);
COMMENT ON TABLE billing.collection_attempts IS 'One attempt to pay an invoice or checkout session through one PSP. Each invoice or session has at most one live attempt. Retention: attempts that expired without reaching a provider are deleted 90 days after expires_at; every other attempt is permanent.';
COMMENT ON COLUMN billing.collection_attempts.deleted_at IS 'Set only by openrails prune; undo-run clears it.';

CREATE INDEX collection_attempts_customer_id_idx ON billing.collection_attempts (merchant_id, customer_id);
CREATE INDEX collection_attempts_destructive_run_id_idx ON billing.collection_attempts (merchant_id, destructive_run_id)
    WHERE destructive_run_id IS NOT NULL;
CREATE INDEX collection_attempts_expires_at_abandoned_idx ON billing.collection_attempts (merchant_id, expires_at)
    WHERE status = 'expired' AND deleted_at IS NULL AND payment_id IS NULL AND subscription_id IS NULL AND transaction_id IS NULL AND checkout_session_id IS NULL;
CREATE INDEX collection_attempts_expires_at_expirable_idx ON billing.collection_attempts (merchant_id, expires_at)
    WHERE expires_at IS NOT NULL AND deleted_at IS NULL AND status IN ('created', 'requires_action') AND checkout_session_id IS NULL;
CREATE INDEX collection_attempts_invoice_id_idx ON billing.collection_attempts (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL;
CREATE UNIQUE INDEX collection_attempts_invoice_id_live_key ON billing.collection_attempts (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL AND status IN ('created', 'requires_action', 'processing') AND deleted_at IS NULL;
CREATE INDEX collection_attempts_checkout_session_id_idx ON billing.collection_attempts (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;
CREATE UNIQUE INDEX collection_attempts_checkout_session_live_key ON billing.collection_attempts (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL AND status IN ('created', 'requires_action', 'processing') AND deleted_at IS NULL;
CREATE INDEX collection_attempts_payment_id_idx ON billing.collection_attempts (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX collection_attempts_psp_id_idx ON billing.collection_attempts (merchant_id, psp_id);
CREATE UNIQUE INDEX collection_attempts_psp_id_reference_key ON billing.collection_attempts (merchant_id, psp_id, reference)
    WHERE reference IS NOT NULL AND deleted_at IS NULL;
CREATE UNIQUE INDEX collection_attempts_psp_id_transaction_id_key ON billing.collection_attempts (merchant_id, psp_id, transaction_id)
    WHERE transaction_id IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX collection_attempts_subscription_id_idx ON billing.collection_attempts (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;
CREATE UNIQUE INDEX collection_attempts_transaction_id_key ON billing.collection_attempts (transaction_id)
    WHERE rail = 'solana' AND transaction_id IS NOT NULL AND deleted_at IS NULL;

ALTER TABLE billing.invoices ADD CONSTRAINT invoices_attempt_id_fkey
    FOREIGN KEY (merchant_id, attempt_id) REFERENCES billing.collection_attempts (merchant_id, id) ON DELETE SET NULL (attempt_id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE billing.checkout_sessions ADD CONSTRAINT checkout_sessions_attempt_id_fkey
    FOREIGN KEY (merchant_id, attempt_id) REFERENCES billing.collection_attempts (merchant_id, id) ON DELETE SET NULL (attempt_id) DEFERRABLE INITIALLY DEFERRED;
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
    revoked_at timestamptz,
    revoke_reason text,
    deleted_at timestamptz,
    destructive_run_id uuid,
    destructive_run_class text GENERATED ALWAYS AS (CASE WHEN destructive_run_id IS NOT NULL THEN 'destructive' ELSE NULL END) STORED,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    quantity integer CHECK (quantity >= 1),
    actor text CHECK (octet_length(actor) BETWEEN 1 AND 255),
    grant_reason text CHECK (grant_reason IN ('comp', 'staff', 'import', 'migration')),
    note text CHECK (note <> ''),
    provisional boolean NOT NULL,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT product_access_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT product_access_destructive_run_id_fkey FOREIGN KEY (merchant_id, destructive_run_id, destructive_run_class) REFERENCES billing.maintenance_runs (merchant_id, id, run_class) ON DELETE RESTRICT,
    CONSTRAINT product_access_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT product_access_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT product_access_valid_time_window_check CHECK (ends_at IS NULL OR starts_at < ends_at),
    CONSTRAINT product_access_granted_window_check CHECK (granted_ends_at IS NULL OR (starts_at < granted_ends_at AND ends_at IS NOT NULL AND ends_at <= granted_ends_at)),
    CONSTRAINT product_access_revoke_fields_together_check CHECK ((revoked_at IS NULL) = (revoke_reason IS NULL)),
    CONSTRAINT product_access_grant_attribution_check CHECK ((source_type = 'grant') = (grant_reason IS NOT NULL) AND (grant_reason IS NULL OR actor IS NOT NULL)),
    CONSTRAINT product_access_provisional_check CHECK (NOT provisional OR source_type = 'grace')
);
COMMENT ON TABLE billing.product_access IS 'Each access grant and its window: a customer holds the product for [starts_at, ends_at) unless revoked or removed. Ending access updates the row; who revoked is in destructive_actions.';
COMMENT ON COLUMN billing.product_access.source_id IS 'The payment of a purchase, the subscription of a period or grace, or a free grant''s idempotency key.';
COMMENT ON COLUMN billing.product_access.starts_at IS 'The grant''s start, when it is recorded where no source states one.';
COMMENT ON COLUMN billing.product_access.ends_at IS 'Where access ends now: the granted end, or earlier once a cancellation, reversal or correction bounds it.';
COMMENT ON COLUMN billing.product_access.granted_ends_at IS 'The end the grant gave; replay and accepted-period matching read it. Changed only when a paid pass moves a comp it overlaps to after its paid time. NULL: indefinite.';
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
CREATE INDEX product_access_destructive_run_id_idx ON billing.product_access (merchant_id, destructive_run_id)
    WHERE destructive_run_id IS NOT NULL;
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
    position integer NOT NULL CHECK ("position" >= 0 AND "position" < 100),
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
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT invoice_lines_invoice_id_position_key UNIQUE (merchant_id, invoice_id, "position"),
    CONSTRAINT invoice_lines_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE CASCADE,
    CONSTRAINT invoice_lines_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id),
    CONSTRAINT invoice_lines_product_access_id_fkey FOREIGN KEY (merchant_id, product_access_id) REFERENCES billing.product_access (merchant_id, id),
    CONSTRAINT invoice_lines_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT invoice_lines_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id),
    CONSTRAINT invoice_lines_source_check CHECK (
        (source IS NULL) = (product_id IS NOT NULL AND ownership IS NOT NULL)
        AND (source IS NULL OR price_id IS NULL)
        AND source <> ''
    ),
    CONSTRAINT invoice_lines_amount_check CHECK (
        (NOT provider_amount AND unit_amount >= 0 AND amount = (unit_amount * COALESCE(quantity, 1)))
        OR (provider_amount AND (amount >= 0 OR source = 'provider_adjustment'))
    ),
    CONSTRAINT invoice_lines_quantified_check CHECK (quantity IS NOT NULL OR billing_interval_hours IS NOT NULL OR billing_interval_months IS NOT NULL OR source IS NOT NULL),
    CONSTRAINT invoice_lines_seats_check CHECK (quantity IS NULL OR quantity = 1 OR ownership = 'consumable' OR billing_interval_hours IS NOT NULL),
    CONSTRAINT invoice_lines_claim_key_check CHECK ((claim_key IS NOT NULL) = (ownership = 'unique')),
    CONSTRAINT invoice_lines_provider_access_choice_check CHECK (NOT provider_access_default OR access_duration_hours IS NULL),
    CONSTRAINT invoice_lines_calendar_cadence_check CHECK (billing_interval_months IS NULL OR (billing_interval_hours IS NULL AND billing_interval_months BETWEEN 1 AND 1200))
);
COMMENT ON TABLE billing.invoice_lines IS 'The lines of an invoice (price, quantity, amount, what it grants), frozen with the invoice, and what paying each produced (access, subscription, credit). Retention: deleted with their invoice.';
COMMENT ON COLUMN billing.invoice_lines.claim_key IS 'The ownership a unique line claims while its invoice is live.';
COMMENT ON COLUMN billing.invoice_lines.source IS 'A usage line''s accrual source (e.g. metered:<meter>); NULL on a priced line.';
COMMENT ON COLUMN billing.invoice_lines.provider_amount IS 'The provider''s amount is authoritative (seat rounding, signed adjustments); quantity and unit_amount stay the accepted snapshot.';
COMMENT ON COLUMN billing.invoice_lines.provider_access_default IS 'Access ends at the provider''s verified service-period end, not after access_duration_hours.';
COMMENT ON COLUMN billing.invoice_lines.billing_interval_months IS 'Calendar-month cadence; the first completed invoice fixes the UTC anchor.';
COMMENT ON COLUMN billing.invoice_lines.price_id IS 'NULL on a source line and on an imported sale with no recorded price.';

CREATE INDEX invoice_lines_price_id_idx ON billing.invoice_lines (merchant_id, price_id);
CREATE INDEX invoice_lines_subscription_id_idx ON billing.invoice_lines (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;

CREATE TABLE billing.credit_grants (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    account_id uuid NOT NULL,
    unit text NOT NULL CHECK (unit ~ '^[A-Z0-9]{3,12}$'),
    units bigint NOT NULL CHECK (units > 0),
    funding_source text NOT NULL CHECK (funding_source IN ('purchase', 'recurring', 'grant', 'promotion', 'import')),
    paid_amount bigint CHECK (paid_amount > 0),
    paid_currency text CHECK (paid_currency ~ '^[A-Z0-9]{3,12}$'),
    source text NOT NULL CHECK (octet_length(source) BETWEEN 1 AND 512),
    source_id text CHECK (octet_length(source_id) BETWEEN 1 AND 512),
    invoker text NOT NULL CHECK (octet_length(invoker) BETWEEN 1 AND 512),
    product_id uuid,
    invoice_line_id uuid,
    payment_id uuid,
    description text CHECK (description <> ''),
    starts_at timestamptz NOT NULL,
    expires_at timestamptz,
    units_credited bigint NOT NULL DEFAULT 0,
    units_debited bigint NOT NULL DEFAULT 0 CHECK (units_debited >= 0),
    -- The NOT NULL constraint keeps the column's first name.
    units_refunding bigint CONSTRAINT credit_grants_units_reserved_not_null NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    deferred_credited bigint NOT NULL DEFAULT 0,
    deferred_debited bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT credit_grants_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT credit_grants_account_id_fkey FOREIGN KEY (merchant_id, customer_id, unit, account_id) REFERENCES billing.ledger_accounts (merchant_id, customer_id, currency, id),
    CONSTRAINT credit_grants_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT credit_grants_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT credit_grants_invoice_line_id_fkey FOREIGN KEY (merchant_id, invoice_line_id) REFERENCES billing.invoice_lines (merchant_id, id),
    CONSTRAINT credit_grants_paid_check CHECK ((paid_amount IS NULL) = (paid_currency IS NULL)),
    CONSTRAINT credit_grants_funding_check CHECK ((funding_source IN ('purchase', 'recurring')) = (paid_amount IS NOT NULL) OR funding_source = 'import'),
    CONSTRAINT credit_grants_units_posted_check CHECK (units_debited <= units_credited),
    CONSTRAINT credit_grants_units_refunding_check CHECK (units_refunding BETWEEN 0 AND units),
    CONSTRAINT credit_grants_valid_window_check CHECK (expires_at IS NULL OR starts_at < expires_at),
    CONSTRAINT credit_grants_deferred_check CHECK (deferred_debited >= 0 AND deferred_debited <= deferred_credited),
    CONSTRAINT credit_grants_paid_currency_registry_check CHECK (paid_currency IS NULL
        OR paid_currency IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR'))
);
COMMENT ON TABLE billing.credit_grants IS 'Credit lots: prepaid money or units added to a customer''s balance (bought, given or imported), each with its own expiry; spending takes the soonest-expiring first. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.credit_grants.account_id IS 'The customer''s balance account the lot''s units sit in; only legs on it move the lot''s counters.';
COMMENT ON COLUMN billing.credit_grants.unit IS 'What the lot counts: a registry currency, or a merchant-defined unit.';
COMMENT ON COLUMN billing.credit_grants.funding_source IS 'purchase and recurring were paid (a one-off invoice line, or a recurring price''s cycle); grant and promotion were given; import came from another system and may declare what was paid.';
COMMENT ON COLUMN billing.credit_grants.paid_amount IS 'What was paid for the lot, in paid_currency (a registry currency); NULL for a gift. A pack of a merchant''s unit is paid in any currency: its rate is paid_amount over units, bonus units included.';
COMMENT ON COLUMN billing.credit_grants.source IS 'The label the funding named, part of its once-only key.';
COMMENT ON COLUMN billing.credit_grants.source_id IS 'The funding''s own id: the caller''s key, or the payment that bought the lot. Unique per customer.';
COMMENT ON COLUMN billing.credit_grants.invoker IS 'Who funded the lot: the customer, or the staff or host that granted it.';
COMMENT ON COLUMN billing.credit_grants.units_credited IS 'Units the ledger credited to the lot on its balance account: deposits, bonuses and restores. Kept by books.Write.';
COMMENT ON COLUMN billing.credit_grants.units_debited IS 'Units the ledger debited from the lot on its balance account: spends, repayments, expiries and refunds. Remaining is units_credited - units_debited.';
COMMENT ON COLUMN billing.credit_grants.units_refunding IS 'Units pending refunds of the lot''s payment withdrew from its balance (credit_refund at their own ids): off the balance at once, their money still deferred until each refund settles, or back on the balance (credit_refund_restore) when one fails. Kept by credits.Lots.SyncRefunding.';
COMMENT ON COLUMN billing.credit_grants.deferred_credited IS 'Money of the lot''s price the general ledger deferred: legs crediting its customer''s deferred_revenue_credit in paid_currency (in unit for a lot given back at face, a usage reversal) that name the lot. Kept by books.Write.';
COMMENT ON COLUMN billing.credit_grants.deferred_debited IS 'Money of the lot released from deferral: spent, expired or refunded. deferred_credited - deferred_debited is what its remaining units are worth at its rate.';

CREATE INDEX credit_grants_expiry_due_idx ON billing.credit_grants (expires_at, merchant_id, id)
    WHERE expires_at IS NOT NULL AND units_credited > units_debited;
CREATE UNIQUE INDEX credit_grants_customer_id_source_id_key ON billing.credit_grants (merchant_id, customer_id, source_id)
    WHERE source_id IS NOT NULL;
COMMENT ON INDEX billing.credit_grants_customer_id_source_id_key IS 'A funding happens at most once at its key (merchant, customer, source_id), whatever its source label.';
CREATE UNIQUE INDEX credit_grants_payment_id_key ON billing.credit_grants (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX credit_grants_customer_id_created_at_idx ON billing.credit_grants (merchant_id, customer_id, created_at, id);
CREATE INDEX credit_grants_created_at_idx ON billing.credit_grants (merchant_id, created_at);
CREATE INDEX credit_grants_product_id_idx ON billing.credit_grants (merchant_id, product_id)
    WHERE product_id IS NOT NULL;
CREATE INDEX credit_grants_live_idx ON billing.credit_grants (merchant_id, customer_id, unit, expires_at)
    WHERE units_credited > units_debited;
COMMENT ON INDEX billing.credit_grants_live_idx IS 'Lots with units left for spending and expiry.';
CREATE INDEX credit_grants_refunding_idx ON billing.credit_grants (merchant_id, customer_id, unit)
    WHERE units_refunding > 0;
CREATE INDEX credit_grants_unposted_idx ON billing.credit_grants (merchant_id, created_at, id)
    WHERE units_credited = 0;

-- A lot's facts never change: books.Write moves its counters, which only
-- grow, with the transfers that name it. Pending refunds set units_refunding.
CREATE FUNCTION billing.guard_credit_grant_facts() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR (to_jsonb(NEW) - ARRAY['units_credited', 'units_debited', 'units_refunding', 'deferred_credited', 'deferred_debited']) IS DISTINCT FROM
          (to_jsonb(OLD) - ARRAY['units_credited', 'units_debited', 'units_refunding', 'deferred_credited', 'deferred_debited'])
       OR NEW.units_credited < OLD.units_credited OR NEW.units_debited < OLD.units_debited
       OR NEW.deferred_credited < OLD.deferred_credited OR NEW.deferred_debited < OLD.deferred_debited THEN
        RAISE EXCEPTION 'credit grant facts are immutable and its counters only grow' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_credit_grant_facts BEFORE DELETE OR UPDATE ON billing.credit_grants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_credit_grant_facts();
CREATE TRIGGER immutable_credit_grants_truncate BEFORE TRUNCATE ON billing.credit_grants
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

ALTER TABLE billing.ledger_transfers ADD CONSTRAINT ledger_transfers_credit_grant_id_fkey
    FOREIGN KEY (merchant_id, credit_grant_id) REFERENCES billing.credit_grants (merchant_id, id);

-- The share of a credit lot each reversal took, or each recovery restored,
-- decided once when it first settles, nothing included: the lot's record of
-- what its reversals moved, whether or not the general ledger booked the lot.
CREATE TABLE billing.credit_reversal_shares (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    reversal_id uuid NOT NULL,
    credit_grant_id uuid NOT NULL,
    origin_id uuid NOT NULL,
    cash bigint NOT NULL CHECK (cash >= 0),
    units bigint NOT NULL CHECK (units >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT credit_reversal_shares_pkey PRIMARY KEY (merchant_id, reversal_id, credit_grant_id, origin_id),
    CONSTRAINT credit_reversal_shares_reversal_id_fkey FOREIGN KEY (merchant_id, reversal_id) REFERENCES billing.payments (merchant_id, id),
    CONSTRAINT credit_reversal_shares_origin_id_fkey FOREIGN KEY (merchant_id, origin_id) REFERENCES billing.payments (merchant_id, id),
    CONSTRAINT credit_reversal_shares_credit_grant_id_fkey FOREIGN KEY (merchant_id, credit_grant_id) REFERENCES billing.credit_grants (merchant_id, id)
);
COMMENT ON TABLE billing.credit_reversal_shares IS 'How much of a credit lot each refund or chargeback took back (or a won dispute restored), in money and units, fixed when it first settles. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.credit_reversal_shares.origin_id IS 'The reversal whose share this is: the row''s own, or the chargeback a recovery restored.';
COMMENT ON COLUMN billing.credit_reversal_shares.cash IS 'The lot''s money it took, or restored of origin_id''s, in the lot''s paid_currency.';
COMMENT ON COLUMN billing.credit_reversal_shares.units IS 'The lot''s units it took, or restored of origin_id''s.';

CREATE INDEX credit_reversal_shares_credit_grant_id_idx ON billing.credit_reversal_shares (merchant_id, credit_grant_id, origin_id);

CREATE TRIGGER immutable_credit_reversal_shares BEFORE DELETE OR UPDATE ON billing.credit_reversal_shares
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_credit_reversal_shares_truncate BEFORE TRUNCATE ON billing.credit_reversal_shares
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- A restore brings lots as they were: their counters must match their ledger legs.
CREATE FUNCTION billing.check_billing_restore_credit_grants(p_merchant uuid) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF p_merchant IS DISTINCT FROM billing.current_merchant_id() THEN
        RAISE EXCEPTION 'billing restore merchant mismatch' USING ERRCODE = '42501';
    END IF;
    IF EXISTS (SELECT 1 FROM billing.credit_grants g
        CROSS JOIN LATERAL (SELECT COALESCE(sum(t.amount) FILTER (WHERE t.credit_account_id = g.account_id), 0) AS credited,
                                   COALESCE(sum(t.amount) FILTER (WHERE t.debit_account_id = g.account_id), 0) AS debited
            FROM billing.ledger_transfers t WHERE t.merchant_id = g.merchant_id AND t.credit_grant_id = g.id) l
        CROSS JOIN LATERAL (SELECT COALESCE(sum(t.amount) FILTER (WHERE t.credit_account_id = a.id), 0) AS credited,
                                   COALESCE(sum(t.amount) FILTER (WHERE t.debit_account_id = a.id), 0) AS debited
            FROM billing.ledger_transfers t
            JOIN billing.ledger_accounts a ON a.merchant_id = t.merchant_id AND a.id IN (t.debit_account_id, t.credit_account_id)
                AND a.account_type = 'deferred_revenue_credit' AND a.customer_id = g.customer_id AND a.currency = COALESCE(g.paid_currency, g.unit)
            WHERE t.merchant_id = g.merchant_id AND t.credit_grant_id = g.id AND t.book = 'general') m
        WHERE g.merchant_id = p_merchant
          AND (g.units_credited <> l.credited OR g.units_debited <> l.debited
               OR g.deferred_credited <> m.credited OR g.deferred_debited <> m.debited)) THEN
        RAISE EXCEPTION 'billing restore credit grant integrity mismatch' USING ERRCODE = '23514';
    END IF;
END;
$$;
REVOKE ALL ON FUNCTION billing.check_billing_restore_credit_grants(p_merchant uuid) FROM PUBLIC;

CREATE TABLE billing.revenue_schedules (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    invoice_id uuid NOT NULL,
    invoice_line_id uuid NOT NULL,
    subscription_id uuid,
    product_access_id uuid,
    product_id uuid,
    price_id uuid,
    method text NOT NULL CHECK (method IN ('ratable', 'point_in_time')),
    revenue_account text NOT NULL CHECK (revenue_account IN ('subscription_revenue', 'one_time_revenue')),
    funded bigint NOT NULL,
    recognized_net bigint NOT NULL,
    service_starts_at timestamptz NOT NULL,
    service_ends_at timestamptz NOT NULL,
    service_months integer CHECK (service_months BETWEEN 1 AND 1200),
    ended_at timestamptz,
    recognized_through_at timestamptz NOT NULL,
    next_recognition_at timestamptz,
    reinstatements integer NOT NULL CHECK (reinstatements >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    forfeited bigint NOT NULL,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT revenue_schedules_invoice_line_id_key UNIQUE (merchant_id, invoice_line_id, currency),
    CONSTRAINT revenue_schedules_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id),
    CONSTRAINT revenue_schedules_invoice_line_id_fkey FOREIGN KEY (merchant_id, invoice_line_id) REFERENCES billing.invoice_lines (merchant_id, id),
    CONSTRAINT revenue_schedules_subscription_id_fkey FOREIGN KEY (merchant_id, customer_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, customer_id, id),
    CONSTRAINT revenue_schedules_product_access_id_fkey FOREIGN KEY (merchant_id, product_access_id) REFERENCES billing.product_access (merchant_id, id),
    CONSTRAINT revenue_schedules_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT revenue_schedules_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id),
    CONSTRAINT revenue_schedules_funded_check CHECK (0 <= recognized_net AND recognized_net <= funded),
    CONSTRAINT revenue_schedules_service_check CHECK (
        method = 'ratable' AND service_ends_at > service_starts_at
        OR method = 'point_in_time' AND service_ends_at = service_starts_at AND service_months IS NULL),
    CONSTRAINT revenue_schedules_recognized_through_check CHECK (recognized_through_at >= service_starts_at AND recognized_through_at <= service_ends_at),
    CONSTRAINT revenue_schedules_ended_check CHECK (ended_at >= service_starts_at AND ended_at < service_ends_at),
    CONSTRAINT revenue_schedules_forfeited_check CHECK (forfeited >= 0)
);
COMMENT ON TABLE billing.revenue_schedules IS 'Revenue recognition for each paid invoice line: how much revenue was deferred, how much has been recognised so far, and over what service period. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.revenue_schedules.revenue_account IS 'The general-ledger revenue account recognition credits.';
COMMENT ON COLUMN billing.revenue_schedules.funded IS 'The net transaction price allocated to the line: cash applied and non-cash settlement, less later reductions.';
COMMENT ON COLUMN billing.revenue_schedules.recognized_net IS 'What recognition has moved from deferred_revenue to revenue_account, less refund catch-ups.';
COMMENT ON COLUMN billing.revenue_schedules.service_months IS 'For service sold in calendar months: their number. Each month recognises an equal share, linear within it; NULL recognises by elapsed time over the whole service.';
COMMENT ON COLUMN billing.revenue_schedules.ended_at IS 'When the service ended before service_ends_at (an immediate cancellation, a revocation): what remains unrecognised then is forfeited to revenue.';
COMMENT ON COLUMN billing.revenue_schedules.recognized_through_at IS 'The instant recognition has reached: the application, or the last boundary posted.';
COMMENT ON COLUMN billing.revenue_schedules.next_recognition_at IS 'When the schedule is next due to the revenue_recognition job; NULL once fully recognised. An early end makes it due then.';
COMMENT ON COLUMN billing.revenue_schedules.reinstatements IS 'How many forfeits an undone end took back: the generation of the schedule''s termination and reinstatement coordinates, so an end repeated at one instant posts again.';
COMMENT ON COLUMN billing.revenue_schedules.forfeited IS 'What of recognized_net an early end forfeited and no undone end took back: the most an undone end reinstates.';

-- The live schedules by merchant: the forward waterfall of deferred revenue
-- reads them.
CREATE INDEX revenue_schedules_live_idx ON billing.revenue_schedules (merchant_id, next_recognition_at)
    WHERE next_recognition_at IS NOT NULL;
CREATE INDEX revenue_schedules_due_idx ON billing.revenue_schedules (next_recognition_at, merchant_id, id)
    WHERE next_recognition_at IS NOT NULL;
CREATE INDEX revenue_schedules_subscription_id_idx ON billing.revenue_schedules (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;
CREATE INDEX revenue_schedules_product_access_id_idx ON billing.revenue_schedules (merchant_id, product_access_id)
    WHERE product_access_id IS NOT NULL;

CREATE TRIGGER immutable_revenue_schedules_truncate BEFORE TRUNCATE ON billing.revenue_schedules
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_revenue_schedule_facts BEFORE DELETE OR UPDATE ON billing.revenue_schedules
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('funded', 'recognized_net', 'ended_at', 'recognized_through_at', 'next_recognition_at', 'reinstatements', 'forfeited', 'updated_at');

CREATE TABLE billing.carts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    lines jsonb NOT NULL CHECK (jsonb_typeof(lines) = 'array' AND jsonb_array_length(lines) <= 100),
    last_changed_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id),
    CONSTRAINT carts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id)
);
COMMENT ON TABLE billing.carts IS 'A customer''s shopping cart (prices and quantities), one per customer, priced live like an invoice preview. Retention: carts are deleted 30 days after last_changed_at.';
COMMENT ON COLUMN billing.carts.lines IS '[{price_id, quantity, amount}]; quantity and amount are optional.';

CREATE INDEX carts_last_changed_at_idx ON billing.carts (last_changed_at);

CREATE TABLE billing.owed_items (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    invoice_id uuid,
    source_type text NOT NULL,
    source_id text NOT NULL,
    accrued_at timestamptz NOT NULL,
    amount bigint NOT NULL CHECK (amount >= 0),
    metadata jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT owed_items_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT owed_items_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.owed_items IS 'Owed charges awaiting their usage invoice; one with invoice_id is billed. Retention: permanent, never pruned.';

CREATE INDEX owed_items_billed_idx ON billing.owed_items (merchant_id, customer_id, currency, accrued_at)
    WHERE invoice_id IS NOT NULL;
CREATE INDEX owed_items_invoice_id_idx ON billing.owed_items (merchant_id, invoice_id);
CREATE INDEX owed_items_pending_idx ON billing.owed_items (merchant_id, customer_id, currency, accrued_at)
    WHERE invoice_id IS NULL;
CREATE UNIQUE INDEX owed_items_source_key ON billing.owed_items (merchant_id, customer_id, currency, source_type, source_id);

CREATE TABLE billing.ownership_claims (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    claim_key text NOT NULL CHECK (claim_key ~ '^(product|tier_group):.+$'),
    invoice_id uuid,
    checkout_session_id uuid,
    holder_type text NOT NULL CHECK (holder_type IN ('checkout_session', 'invoice', 'subscription', 'product_access')),
    holder_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, claim_key),
    CONSTRAINT ownership_claims_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT ownership_claims_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE CASCADE,
    CONSTRAINT ownership_claims_checkout_session_id_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id) ON DELETE CASCADE,
    CONSTRAINT ownership_claims_holder_check CHECK (
        num_nonnulls(invoice_id, checkout_session_id) = 1
        AND CASE holder_type
            WHEN 'checkout_session' THEN checkout_session_id IS NOT NULL AND holder_id = checkout_session_id
            WHEN 'invoice' THEN invoice_id IS NOT NULL AND holder_id = invoice_id
            ELSE invoice_id IS NOT NULL
        END
    )
);
COMMENT ON TABLE billing.ownership_claims IS 'Keeps a customer to at most one live copy of a product or tier group within a merchant. Each row names its checkout session, invoice, subscription or access window.';

CREATE INDEX ownership_claims_holder_idx ON billing.ownership_claims (merchant_id, holder_type, holder_id);
CREATE INDEX ownership_claims_invoice_id_idx ON billing.ownership_claims (merchant_id, customer_id, invoice_id);

CREATE TABLE billing.solana_pay_references (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    reference text NOT NULL,
    collection_attempt_id uuid NOT NULL,
    kind text NOT NULL CHECK (kind IN ('purchase', 'subscribe')),
    status text NOT NULL CHECK (status IN ('pending', 'confirmed', 'expired')),
    expires_at timestamptz NOT NULL,
    watch_ends_at timestamptz NOT NULL,
    next_poll_at timestamptz NOT NULL,
    signature text,
    seen_until text,
    scan_stack text[] NOT NULL DEFAULT '{}',
    scan_below text,
    built_transaction text,
    built_valid_height bigint,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, reference),
    CONSTRAINT solana_pay_references_collection_attempt_id_key UNIQUE (merchant_id, collection_attempt_id),
    CONSTRAINT solana_pay_references_collection_attempt_id_fkey FOREIGN KEY (merchant_id, collection_attempt_id) REFERENCES billing.collection_attempts (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT solana_pay_references_signature_check CHECK ((status = 'confirmed') = (signature IS NOT NULL)),
    CONSTRAINT solana_pay_references_window_check CHECK (watch_ends_at >= expires_at),
    CONSTRAINT solana_pay_references_built_check CHECK ((built_transaction IS NULL) = (built_valid_height IS NULL))
);
COMMENT ON TABLE billing.solana_pay_references IS 'One Solana Pay payment request per collection attempt: the reference a buyer''s on-chain transfer must carry, and OpenRails'' watch of the chain for it. Retention: settled references are deleted after their 7-day watch window.';

CREATE INDEX solana_pay_references_next_poll_at_idx ON billing.solana_pay_references (next_poll_at);
CREATE INDEX solana_pay_references_watch_ends_at_idx ON billing.solana_pay_references (watch_ends_at)
    WHERE status <> 'pending';

CREATE TABLE billing.solana_pay_receipts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    reference text NOT NULL,
    signature text NOT NULL,
    collection_attempt_id uuid NOT NULL,
    disposition text NOT NULL,
    review_reason text,
    recipient text NOT NULL,
    token_mint text NOT NULL,
    expected_amount bigint NOT NULL,
    received_amount bigint NOT NULL,
    payer text,
    landed_at timestamptz,
    payment_id uuid,
    resolved_at timestamptz,
    resolution text,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, reference, signature),
    CONSTRAINT solana_pay_receipts_collection_attempt_id_fkey FOREIGN KEY (merchant_id, collection_attempt_id) REFERENCES billing.collection_attempts (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT solana_pay_receipts_payment_id_fkey FOREIGN KEY (merchant_id, payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT solana_pay_receipts_disposition_check CHECK (
        (disposition = 'credited' AND payment_id IS NOT NULL AND (review_reason IS NULL OR review_reason = 'overpaid'))
        OR (disposition = 'review' AND ((payment_id IS NULL AND review_reason IN ('already_paid', 'late', 'underpaid', 'session_closed', 'wrong_asset', 'unreadable', 'settle_failed'))
            OR (payment_id IS NOT NULL AND review_reason = 'session_closed')))
        OR (disposition = 'duplicate' AND payment_id IS NULL AND review_reason = 'claimed_elsewhere')
        OR (disposition = 'ignored' AND payment_id IS NULL AND review_reason IS NULL)
    ),
    CONSTRAINT solana_pay_receipts_resolution_check CHECK ((resolved_at IS NULL) = (resolution IS NULL) AND (resolved_at IS NULL OR review_reason IS NOT NULL)),
    CONSTRAINT solana_pay_receipts_amounts_check CHECK (expected_amount >= 0 AND received_amount >= 0)
);
COMMENT ON TABLE billing.solana_pay_receipts IS 'Every Solana transaction seen carrying a Solana Pay reference and what OpenRails did with it: credited as a payment, held for review, a duplicate, or ignored. Retention: permanent for credited and review receipts; an ignored receipt goes with its settled reference.';

CREATE INDEX solana_pay_receipts_created_at_idx ON billing.solana_pay_receipts (merchant_id, created_at)
    WHERE review_reason IS NOT NULL AND resolved_at IS NULL;
CREATE INDEX solana_pay_receipts_collection_attempt_id_idx ON billing.solana_pay_receipts (merchant_id, collection_attempt_id);
CREATE UNIQUE INDEX solana_pay_receipts_signature_recipient_token_mint_key ON billing.solana_pay_receipts (signature, recipient, token_mint)
    WHERE disposition IN ('credited', 'review');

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
    status text NOT NULL CHECK (status IN ('pending', 'in_flight', 'succeeded', 'unknown_needs_verify', 'failed_retryable', 'failed_terminal', 'superseded', 'expired')),
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL,
    lease_expires_at timestamptz,
    origin text NOT NULL CHECK (origin IN ('user', 'admin', 'system', 'provider')),
    origin_reason text,
    actor text,
    originator_issuer text CHECK (btrim(originator_issuer) <> '' AND octet_length(originator_issuer) <= 2048),
    originator_id text CHECK (btrim(originator_id) <> '' AND octet_length(originator_id) <= 2048),
    last_failure_reason text,
    expires_at timestamptz,
    result_evidence jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    executed_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    psp_id uuid,
    destructive_run_id uuid,
    destructive_run_class text GENERATED ALWAYS AS (CASE WHEN destructive_run_id IS NOT NULL THEN 'destructive' ELSE NULL END) STORED,
    custodian_id uuid,
    subject text CHECK (subject <> ''),
    credential text CHECK (credential <> ''),
    destructive_action_id uuid,
    sent_attempt integer CHECK (sent_attempt >= 1),
    approved_at timestamptz,
    approved_by text CHECK (approved_by <> ''),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT provider_intents_custodian_id_fkey FOREIGN KEY (merchant_id, custodian_id) REFERENCES billing.custodians (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT provider_intents_destructive_action_fkey FOREIGN KEY (merchant_id, destructive_action_id) REFERENCES billing.destructive_actions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT provider_intents_destructive_run_id_destructive_run_class_fkey FOREIGN KEY (merchant_id, destructive_run_id, destructive_run_class) REFERENCES billing.maintenance_runs (merchant_id, id, run_class) ON DELETE RESTRICT,
    CONSTRAINT provider_intents_payment_id_fkey FOREIGN KEY (merchant_id, payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE SET NULL (payment_id),
    CONSTRAINT provider_intents_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE SET NULL (price_id),
    CONSTRAINT provider_intents_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT provider_intents_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE SET NULL (subscription_id),
    CONSTRAINT provider_intents_executed_check CHECK (status <> 'succeeded' OR executed_at IS NOT NULL),
    CONSTRAINT provider_intents_addressed_check CHECK (psp_id IS NOT NULL OR custodian_id IS NOT NULL),
    CONSTRAINT provider_intents_originator_check CHECK ((originator_issuer IS NULL) = (originator_id IS NULL)),
    -- A person's approval of a waiting system-initiated operation: it then
    -- runs as that person's request once writes allow it.
    CONSTRAINT provider_intents_approval_check CHECK ((approved_at IS NULL) = (approved_by IS NULL) AND (approved_at IS NULL OR origin = 'system'))
);
COMMENT ON TABLE billing.provider_intents IS 'Queue of writes OpenRails must make at a PSP or card vault (cancel, refund, update a card...), each run once per idempotency key and tracked to a verified result. Retention: finished intents that only instructed a provider (cancel, update, archive, vault, token, account updater) are deleted 25 months (761 days) after they last changed; an intent that moved or refused money, enrolled a membership or erased a card is permanent.';
COMMENT ON COLUMN billing.provider_intents.intent_type IS 'Registry key of the type''s executor, verifier, relevance and backoff.';
COMMENT ON COLUMN billing.provider_intents.idempotency_key IS 'The logical intent: a re-enqueue refreshes a pending one, revives a superseded or expired one, and leaves any other.';
COMMENT ON COLUMN billing.provider_intents.lease_expires_at IS 'An in_flight intent past its lease becomes unknown_needs_verify; a provider read settles it before any retry.';
COMMENT ON COLUMN billing.provider_intents.origin IS 'user and admin intents run under limited writes; system intents need full.';
COMMENT ON COLUMN billing.provider_intents.actor IS 'The invoker of a user or admin intent for business attribution.';
COMMENT ON COLUMN billing.provider_intents.originator_issuer IS 'The verified issuer of the invoker who queued or approved the operation, preserved for the external-write breaker.';
COMMENT ON COLUMN billing.provider_intents.originator_id IS 'The verified invoker ID paired with its issuer.';
COMMENT ON COLUMN billing.provider_intents.last_failure_reason IS 'Why the latest attempt did not succeed.';
COMMENT ON COLUMN billing.provider_intents.expires_at IS 'Past it the intent expires with a finding instead of firing stale; NULL leaves relevance to the type.';
COMMENT ON COLUMN billing.provider_intents.result_evidence IS 'How the terminal status was established.';
COMMENT ON COLUMN billing.provider_intents.destructive_run_id IS 'The destructive run that enqueued it; its reverse supersedes what is still pending. Never cleared.';
COMMENT ON COLUMN billing.provider_intents.custodian_id IS 'Set for a custodian-addressed intent (the batch account updater).';
COMMENT ON COLUMN billing.provider_intents.subject IS 'Whose authority produced a user or admin intent.';
COMMENT ON COLUMN billing.provider_intents.credential IS 'How the subject proved itself, as kind:id (session:…, api_key:…).';
COMMENT ON COLUMN billing.provider_intents.destructive_action_id IS 'The audited command that authorized the provider operation and its follow-ups.';
COMMENT ON COLUMN billing.provider_intents.sent_attempt IS 'The attempt the external-write breaker last authorized to send.';
COMMENT ON COLUMN billing.provider_intents.approved_at IS 'When a person approved this system operation; it then runs as that person''s request.';

CREATE INDEX provider_intents_actor_created_at_intent_type_idx ON billing.provider_intents (actor, created_at, intent_type)
    WHERE origin IN ('user', 'admin');
-- Exact handle lookup serves both pending exclusion and permanent erasure history.
CREATE INDEX provider_intents_custodian_method_delete_idx ON billing.provider_intents (merchant_id, custodian_id, ((payload -> 'instrument'::text) ->> 'rail_method_ref'::text))
    WHERE intent_type = 'hyperswitch_method_delete';
CREATE INDEX provider_intents_destructive_action_idx ON billing.provider_intents (merchant_id, destructive_action_id)
    WHERE destructive_action_id IS NOT NULL;
CREATE INDEX provider_intents_destructive_run_id_idx ON billing.provider_intents (merchant_id, destructive_run_id)
    WHERE destructive_run_id IS NOT NULL;
CREATE UNIQUE INDEX provider_intents_idempotency_key_key ON billing.provider_intents (merchant_id, idempotency_key);
-- Initial membership identity is frozen in terms, including failed attempts
-- with no subscription row. Paid agreement lookup must not scan the whole book.
CREATE INDEX provider_intents_initial_membership_history_idx ON billing.provider_intents (merchant_id, ((payload -> 'terms'::text) ->> 'subscription_id'::text))
    WHERE intent_type = 'initial_membership' AND status = 'succeeded';
CREATE INDEX provider_intents_native_vault_delete_idx ON billing.provider_intents (merchant_id, psp_id, (payload ->> 'rail_customer_ref'::text))
    WHERE intent_type = 'nmi_vault_delete';
CREATE INDEX provider_intents_next_attempt_at_idx ON billing.provider_intents (next_attempt_at)
    WHERE status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify');
CREATE UNIQUE INDEX provider_intents_obligation_unreleased_key ON billing.provider_intents (merchant_id, subscription_id, (payload ->> 'order_reference'::text))
    WHERE intent_type IN ('subscription_collection', 'manual_rebill') AND status NOT IN ('failed_terminal', 'superseded', 'expired');
CREATE UNIQUE INDEX provider_intents_open_subscription_collection_key ON billing.provider_intents (merchant_id, subscription_id)
    WHERE intent_type = 'subscription_collection' AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE INDEX provider_intents_collection_attempt_idx ON billing.provider_intents (merchant_id, (payload ->> 'order_attempt_id'::text))
    WHERE payload ? 'order_attempt_id';
-- An engine renewal finds the sale that paid an invoice's first period by the
-- invoice it paid: one index read, not every past sale of the merchant.
CREATE INDEX provider_intents_invoice_sale_idx ON billing.provider_intents (merchant_id, (payload ->> 'order_id'::text))
    WHERE intent_type = 'nmi_sale' AND status = 'succeeded' AND payload ? 'order_id';
CREATE INDEX provider_intents_origin_created_at_intent_type_idx ON billing.provider_intents (merchant_id, origin, created_at, intent_type);
CREATE INDEX provider_intents_psp_id_idx ON billing.provider_intents (merchant_id, psp_id)
    WHERE psp_id IS NOT NULL;
CREATE UNIQUE INDEX provider_intents_subscription_collection_slot_key ON billing.provider_intents (merchant_id, subscription_id, (payload ->> 'previous_period_end'::text), (payload ->> 'attempt'::text))
    WHERE intent_type = 'subscription_collection';
CREATE INDEX provider_intents_subscription_id_idx ON billing.provider_intents (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;
CREATE UNIQUE INDEX provider_intents_subscription_id_open_manual_rebill_key ON billing.provider_intents (merchant_id, subscription_id)
    WHERE intent_type = 'manual_rebill' AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE UNIQUE INDEX provider_intents_subscription_id_tier_change_subscription_key ON billing.provider_intents (merchant_id, subscription_id)
    WHERE intent_type IN ('nmi_upgrade', 'stripe_tier_change', 'initial_membership') AND subscription_id IS NOT NULL AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
-- What retention deletes: finished intents that only carried an instruction to
-- a provider. Intents that moved or refused money, enrolled a membership or
-- erased a card are the record of that and are not in this index.
CREATE INDEX provider_intents_updated_at_idx ON billing.provider_intents (merchant_id, updated_at)
    WHERE status IN ('succeeded', 'failed_terminal', 'superseded', 'expired') AND destructive_run_id IS NULL AND intent_type IN ('nmi_delete_subscription', 'stripe_cancel_subscription', 'stripe_resume_subscription', 'ccbill_cancel_subscription', 'nmi_payment_method_update', 'nmi_payment_source_update', 'nmi_schedule_pause', 'nmi_card_vault', 'network_token', 'stripe_archive_price', 'stripe_archive_product', 'solana_sunset_plan', 'account_updater');

CREATE TABLE billing.provider_bills (
    merchant_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    source_kind text NOT NULL,
    source_key text NOT NULL,
    invoice_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    snapshot jsonb NOT NULL CHECK (jsonb_typeof(snapshot) = 'object' AND octet_length(snapshot::text) <= 262144),
    provider_reference text NOT NULL,
    settlement_source text,
    non_cash_amount bigint NOT NULL DEFAULT 0,
    settled_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, psp_id, source_kind, source_key),
    CONSTRAINT provider_bills_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT provider_bills_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT provider_bills_identity_check CHECK (
        octet_length(source_kind) BETWEEN 1 AND 128
        AND octet_length(source_key) BETWEEN 1 AND 512
        AND octet_length(provider_reference) <= 512
    ),
    CONSTRAINT provider_bills_settlement_check CHECK (
        non_cash_amount >= 0
        AND (settled_at IS NULL) = (settlement_source IS NULL)
        AND settlement_source IN ('cash', 'credit', 'out_of_band', 'mixed')
    )
);
COMMENT ON TABLE billing.provider_bills IS 'Bills a PSP ran itself (e.g. a provider-run renewal) that OpenRails recorded as invoices: one row per provider bill, with the terms accepted for it. Retention: permanent with the financial invoice.';

CREATE INDEX provider_bills_invoice_id_idx ON billing.provider_bills (merchant_id, invoice_id);

CREATE TABLE billing.provider_schedules (
    merchant_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    initial_invoice_id uuid,
    accepted_version bigint NOT NULL CHECK (accepted_version > 0),
    source_reference text NOT NULL CHECK (octet_length(source_reference) BETWEEN 1 AND 512),
    provider_reference text NOT NULL CHECK (octet_length(provider_reference) BETWEEN 1 AND 512),
    first_due_at timestamptz NOT NULL,
    cadence_hours integer NOT NULL CHECK (cadence_hours >= 0),
    cadence_months integer NOT NULL CHECK (cadence_months BETWEEN 0 AND 1200),
    accepted_bill jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, subscription_id, source_reference),
    CONSTRAINT provider_schedules_merchant_id_subscription_id_accepted_ver_key UNIQUE (merchant_id, subscription_id, accepted_version),
    CONSTRAINT provider_schedules_merchant_id_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT provider_schedules_merchant_id_initial_invoice_id_fkey FOREIGN KEY (merchant_id, initial_invoice_id) REFERENCES billing.invoices (merchant_id, id),
    CONSTRAINT provider_schedules_merchant_id_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id),
    CONSTRAINT provider_schedules_merchant_id_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id),
    CONSTRAINT provider_schedules_check CHECK ((cadence_hours > 0) <> (cadence_months > 0))
);
COMMENT ON TABLE billing.provider_schedules IS 'A provider-run subscription''s recurring terms, one immutable version per change: from its first due, the cadence and the accepted bill (its total and currency for all seats) a renewal must match. Each version is in force from its first due until the next one''s (before the first, the first): the subscription''s terms then, while it bills the subscription''s price. Retention: permanent, never pruned.';

CREATE INDEX provider_schedules_due_idx ON billing.provider_schedules (merchant_id, subscription_id, first_due_at, accepted_version);

CREATE TABLE billing.provider_cycle_receipts (
    merchant_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    transaction_id text NOT NULL CHECK (transaction_id <> ''),
    subscription_id uuid NOT NULL,
    schedule_source_reference text NOT NULL,
    due_at timestamptz NOT NULL,
    amount bigint NOT NULL CHECK (amount >= 0),
    currency text NOT NULL,
    occurred_at timestamptz NOT NULL,
    approved boolean NOT NULL,
    PRIMARY KEY (merchant_id, psp_id, transaction_id),
    CONSTRAINT provider_cycle_receipts_merchant_id_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id),
    CONSTRAINT provider_cycle_receipts_merchant_id_subscription_id_schedu_fkey FOREIGN KEY (merchant_id, subscription_id, schedule_source_reference) REFERENCES billing.provider_schedules (merchant_id, subscription_id, source_reference)
);
COMMENT ON TABLE billing.provider_cycle_receipts IS 'Renewal charges a PSP made for a provider-run subscription, each matched once to one due date of its accepted schedule. Retention: permanent, never pruned.';

CREATE INDEX provider_cycle_receipts_settled_schedule_idx ON billing.provider_cycle_receipts (merchant_id, subscription_id, schedule_source_reference, due_at DESC)
    WHERE approved;

-- The CCBill rebills each DataLink read listed, per PSP: a rebill a CCBill
-- callback recorded is confirmed by a read that lists its transaction under
-- its subscription.
CREATE TABLE billing.provider_listed_rebills (
    merchant_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    transaction_key text NOT NULL CHECK (octet_length(transaction_key) BETWEEN 1 AND 128),
    subscription_key text NOT NULL CHECK (octet_length(subscription_key) BETWEEN 1 AND 128),
    amount text CHECK (octet_length(amount) BETWEEN 1 AND 64),
    listed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, psp_id, transaction_key),
    CONSTRAINT provider_listed_rebills_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.provider_listed_rebills IS 'CCBill rebills listed by a CCBill DataLink read; a rebill a CCBill callback reported is confirmed once a read lists it under its subscription. Retention: rows are deleted 90 days after listed_at.';

CREATE INDEX provider_listed_rebills_listed_at_idx ON billing.provider_listed_rebills (merchant_id, listed_at);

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

CREATE TABLE billing.webhook_health_daily (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id uuid,
    custodian_id uuid,
    day_at timestamptz NOT NULL,
    rejected bigint NOT NULL DEFAULT 0,
    drift bigint NOT NULL DEFAULT 0,
    CONSTRAINT webhook_health_daily_psp_id_custodian_id_day_at_key UNIQUE NULLS NOT DISTINCT (merchant_id, psp_id, custodian_id, day_at),
    CONSTRAINT webhook_health_daily_custodian_id_fkey FOREIGN KEY (merchant_id, custodian_id) REFERENCES billing.custodians (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT webhook_health_daily_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT webhook_health_daily_source_check CHECK ((psp_id IS NULL) <> (custodian_id IS NULL))
);
COMMENT ON TABLE billing.webhook_health_daily IS 'Daily counts per PSP or card vault of webhooks that failed verification and of drift: changes a pull found that no webhook had announced. Retention: rows are deleted 13 months (397 days) after day_at.';

CREATE INDEX webhook_health_daily_day_at_idx ON billing.webhook_health_daily (merchant_id, day_at);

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
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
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
    CONSTRAINT mandates_scope_check CHECK ((kind = 'recurring') = (subscription_id IS NOT NULL) AND (kind = 'unscheduled') = (currency IS NOT NULL)),
    CONSTRAINT mandates_end_check CHECK ((status IN ('revoked', 'ended')) = (end_reason IS NOT NULL) AND (end_reason IS NULL) = (ended_at IS NULL)),
    CONSTRAINT mandates_end_reason_check CHECK (
        end_reason IN ('replaced', 'brand_changed', 'closed', 'customer_revoked', 'subscription_ended', 'payment_method_removed', 'disputed')
        AND (status = 'revoked') = (end_reason = 'customer_revoked')
    )
);
COMMENT ON TABLE billing.mandates IS 'A customer''s consent to later charges on a saved card while absent (renewals, usage collection, one-click reuse), with the network references proving it. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.mandates.payment_method_id IS 'NULL only after an ended or revoked mandate''s card was deleted.';
COMMENT ON COLUMN billing.mandates.psp_id IS 'The gateway account its references belong to; a charge through another account never cites them.';
COMMENT ON COLUMN billing.mandates.kind IS 'recurring covers one subscription, unscheduled collection in one currency, card_on_file one-click reuse.';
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
CREATE UNIQUE INDEX mandates_unscheduled_live_key ON billing.mandates (merchant_id, customer_id, currency)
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
    cycle_id uuid,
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
    CONSTRAINT payment_attempts_cycle_id_fkey FOREIGN KEY (merchant_id, cycle_id) REFERENCES billing.rebill_cycles (merchant_id, id),
    CONSTRAINT payment_attempts_mandate_id_fkey FOREIGN KEY (merchant_id, mandate_id) REFERENCES billing.mandates (merchant_id, id) ON DELETE SET NULL (mandate_id),
    CONSTRAINT payment_attempts_invoice_id_fkey FOREIGN KEY (merchant_id, invoice_id) REFERENCES billing.invoices (merchant_id, id) ON DELETE SET NULL (invoice_id),
    CONSTRAINT payment_attempts_checkout_session_id_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id),
    CONSTRAINT payment_attempts_payable_check CHECK (num_nonnulls(invoice_id, checkout_session_id) <= 1),
    CONSTRAINT payment_attempts_payment_id_fkey FOREIGN KEY (merchant_id, payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE SET NULL (payment_id),
    CONSTRAINT payment_attempts_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id) ON DELETE SET NULL (payment_method_id),
    CONSTRAINT payment_attempts_provider_intent_id_fkey FOREIGN KEY (merchant_id, provider_intent_id) REFERENCES billing.provider_intents (merchant_id, id) ON DELETE SET NULL (provider_intent_id),
    CONSTRAINT payment_attempts_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT payment_attempts_cycle_check CHECK ((kind IN ('rebill', 'dunning_retry', 'customer_retry')) = (cycle_id IS NOT NULL)),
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
CREATE INDEX payment_attempts_cycle_id_idx ON billing.payment_attempts (merchant_id, cycle_id)
    WHERE cycle_id IS NOT NULL;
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
-- Disputes and network activity
-- ---------------------------------------------------------------------------

CREATE TABLE billing.disputes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    psp_id uuid NOT NULL,
    rail text NOT NULL,
    provider_ref text NOT NULL CHECK (provider_ref <> ''),
    customer_id uuid,
    payment_id uuid,
    kind text NOT NULL CHECK (kind IN ('inquiry', 'chargeback', 'prevented', 'unknown')),
    network text NOT NULL CHECK (network IN ('visa', 'mastercard', 'amex', 'discover', 'jcb', 'diners', 'unionpay', 'other', 'unknown')),
    reason text NOT NULL CHECK (reason IN ('fraud', 'unrecognized', 'not_received', 'canceled_recurring', 'not_as_described', 'credit_not_processed', 'duplicate', 'processing_error', 'authorization', 'other', 'unknown')),
    reason_code text CHECK (reason_code <> ''),
    provider_reason text CHECK (provider_reason <> ''),
    amount bigint CHECK (amount > 0),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    status text NOT NULL CHECK (status IN ('open', 'won', 'lost', 'closed', 'unreported')),
    disputed_at timestamptz NOT NULL,
    chargeback_at timestamptz,
    evidence_due_at timestamptz,
    closed_at timestamptz,
    reversal_payment_id uuid,
    recovery_payment_id uuid,
    absorbed_refund_ref text CHECK (absorbed_refund_ref <> ''),
    observed_via text NOT NULL CHECK (observed_via IN ('notice', 'pull')),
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
    CONSTRAINT disputes_outcome_check CHECK (status IN ('open', 'closed') OR kind = 'chargeback'),
    CONSTRAINT disputes_closed_check CHECK ((closed_at IS NOT NULL) = (status IN ('won', 'lost', 'closed')))
);
COMMENT ON TABLE billing.disputes IS 'Disputes over a charge (inquiries, chargebacks, cases resolved before filing), one row per provider case, with their status and money outcome. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.disputes.provider_ref IS 'The rail''s case id: a Stripe dispute, an NMI chargeback (else entry: and a digest of the batch entry''s own fields, never its charge) or a CCBill transaction (else the subscription).';
COMMENT ON COLUMN billing.disputes.payment_id IS 'The disputed charge; NULL when the rail''s report matched no single charge (customer_id is then the customer the report named, or NULL when it named none).';
COMMENT ON COLUMN billing.disputes.kind IS 'prevented: resolved before filing (an RDR refund or a Compelling Evidence 3.0 block); unknown: nothing is booked. Only a chargeback counts in network ratios.';
COMMENT ON COLUMN billing.disputes.reason IS 'The reason family of reason_code or provider_reason.';
COMMENT ON COLUMN billing.disputes.reason_code IS 'The network''s reason code (Visa 10.4, Mastercard 4853), verbatim.';
COMMENT ON COLUMN billing.disputes.provider_reason IS 'The provider''s reason, verbatim.';
COMMENT ON COLUMN billing.disputes.amount IS 'NULL, with currency, when the report named no currency it could be matched in.';
COMMENT ON COLUMN billing.disputes.status IS 'closed: an inquiry or prevention that never became a chargeback; unreported: the rail never reports outcomes.';
COMMENT ON COLUMN billing.disputes.chargeback_at IS 'When the case became a chargeback; it dates the chargeback in network ratios.';
COMMENT ON COLUMN billing.disputes.reversal_payment_id IS 'The negative payments row that reversed the charge.';
COMMENT ON COLUMN billing.disputes.recovery_payment_id IS 'The positive payments row that returned a won dispute''s money.';
COMMENT ON COLUMN billing.disputes.absorbed_refund_ref IS 'The provider refund an RDR resolution absorbed (Stripe re_), so it is booked once.';
COMMENT ON COLUMN billing.disputes.observed_via IS 'A case a pull found is acted on only once the merchant is armed.';
COMMENT ON COLUMN billing.disputes.responded_at IS 'When the automatic response (card blocked, its other provider-billed subscriptions canceled at period end) finished.';

CREATE INDEX disputes_disputed_at_id_idx ON billing.disputes (merchant_id, disputed_at DESC, id DESC);
CREATE INDEX disputes_customer_id_disputed_at_idx ON billing.disputes (merchant_id, customer_id, disputed_at DESC)
    WHERE customer_id IS NOT NULL;
CREATE INDEX disputes_payment_id_idx ON billing.disputes (merchant_id, payment_id) WHERE payment_id IS NOT NULL;
CREATE INDEX disputes_chargeback_at_idx ON billing.disputes (merchant_id, chargeback_at) WHERE chargeback_at IS NOT NULL;
CREATE INDEX disputes_closed_at_idx ON billing.disputes (merchant_id, closed_at) WHERE closed_at IS NOT NULL;
CREATE INDEX disputes_waiting_idx ON billing.disputes (merchant_id, id) WHERE kind = 'chargeback' AND responded_at IS NULL;

CREATE TABLE billing.fraud_reports (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    psp_id uuid NOT NULL,
    rail text NOT NULL,
    provider_ref text NOT NULL CHECK (provider_ref <> ''),
    customer_id uuid NOT NULL,
    payment_id uuid NOT NULL,
    network text NOT NULL CHECK (network IN ('visa', 'mastercard', 'amex', 'discover', 'jcb', 'diners', 'unionpay', 'other', 'unknown')),
    fraud_type text NOT NULL CHECK (fraud_type IN ('card_never_received', 'fraudulent_card_application', 'made_with_counterfeit_card', 'made_with_lost_card', 'made_with_stolen_card', 'misc', 'unauthorized_use_of_card')),
    actionable boolean NOT NULL,
    amount bigint NOT NULL CHECK (amount > 0),
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    reported_at timestamptz NOT NULL,
    action text NOT NULL CHECK (action IN ('pending', 'recorded', 'refunded', 'nothing_to_refund', 'disputed')),
    refund_payment_id uuid,
    ended_at timestamptz,
    responded_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT fraud_reports_psp_id_provider_ref_key UNIQUE (merchant_id, psp_id, provider_ref),
    CONSTRAINT fraud_reports_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT fraud_reports_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT fraud_reports_customer_id_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT fraud_reports_customer_id_refund_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, refund_payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT fraud_reports_refund_check CHECK ((action = 'refunded') = (refund_payment_id IS NOT NULL))
);
COMMENT ON TABLE billing.fraud_reports IS 'An issuer''s fraud report on a charge (Visa TC40, Mastercard SAFE, a Stripe early fraud warning) and the response to it, such as a refund to head off a dispute. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.fraud_reports.provider_ref IS 'A Stripe early fraud warning id.';
COMMENT ON COLUMN billing.fraud_reports.actionable IS 'Whether the charge could still be refunded to head off a dispute when the report arrived.';
COMMENT ON COLUMN billing.fraud_reports.action IS 'pending: an actionable report awaiting the merchant''s refund; recorded: the report only; disputed: a dispute or chargeback decides the charge.';
COMMENT ON COLUMN billing.fraud_reports.ended_at IS 'When the charge was refunded, what it paid for ended and its card blocked.';
COMMENT ON COLUMN billing.fraud_reports.responded_at IS 'When the response, canceling the card''s other provider-billed subscriptions at period end, finished.';

CREATE INDEX fraud_reports_payment_id_idx ON billing.fraud_reports (merchant_id, payment_id);
CREATE INDEX fraud_reports_reported_at_idx ON billing.fraud_reports (merchant_id, reported_at);
CREATE INDEX fraud_reports_waiting_idx ON billing.fraud_reports (merchant_id, id)
    WHERE responded_at IS NULL AND action IN ('pending', 'refunded', 'nothing_to_refund');

CREATE TABLE billing.network_activity_daily (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id uuid NOT NULL,
    rail text NOT NULL,
    network text NOT NULL,
    currency text NOT NULL CHECK (currency = '' OR currency ~ '^[A-Z0-9]{3,12}$'),
    day_at timestamptz NOT NULL,
    sales bigint NOT NULL DEFAULT 0,
    sales_amount bigint NOT NULL DEFAULT 0,
    refunds bigint NOT NULL DEFAULT 0,
    refund_amount bigint NOT NULL DEFAULT 0,
    chargebacks bigint NOT NULL DEFAULT 0,
    chargeback_amount bigint NOT NULL DEFAULT 0,
    fraud_chargebacks bigint NOT NULL DEFAULT 0,
    fraud_chargeback_amount bigint NOT NULL DEFAULT 0,
    fraud_reports bigint NOT NULL DEFAULT 0,
    fraud_report_amount bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (merchant_id, psp_id, network, currency, day_at),
    CONSTRAINT network_activity_daily_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.network_activity_daily IS 'Daily card-network counts per PSP, network and currency: sales, refunds, chargebacks, fraud chargebacks and fraud reports, for chargeback and fraud ratios.';

CREATE INDEX network_activity_daily_day_at_idx ON billing.network_activity_daily (merchant_id, day_at);

-- Stripe charges, refunds and disputes whose processor fees the general ledger
-- has yet to read. The payment or dispute that records one queues it in its
-- own transaction; the billing pass reads its balance transactions from
-- Stripe and posts each fee once. A read that fails waits and is read again:
-- a fee never holds up the money movement it belongs to.
CREATE TABLE billing.stripe_fee_reads (
    merchant_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    ref text NOT NULL CHECK (ref <> ''),
    kind text NOT NULL CHECK (kind IN ('payment', 'refund', 'dispute')),
    due_at timestamptz NOT NULL,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error text CHECK (last_error <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, psp_id, ref),
    CONSTRAINT stripe_fee_reads_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.stripe_fee_reads IS 'Stripe charges, refunds and disputes whose processing fees have not yet been read from Stripe and booked to the general ledger; a row goes once read.';
COMMENT ON COLUMN billing.stripe_fee_reads.ref IS 'A charge, payment intent or invoice, a refund, or a dispute.';
COMMENT ON COLUMN billing.stripe_fee_reads.due_at IS 'Next read; backs off on failure and after eight waits (infinity) until books.fee.unread is fixed.';

CREATE INDEX stripe_fee_reads_due_at_idx ON billing.stripe_fee_reads (due_at, merchant_id, psp_id, ref);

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
    state text NOT NULL CHECK (state IN ('unmatched', 'linked', 'conflict', 'landed', 'awaiting_schedule', 'awaiting_read', 'read', 'unresolved', 'blocked')),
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
    CONSTRAINT import_records_pending_end_subscription_check CHECK (pending_end IS NULL OR (kind = 'subscription' AND object_id IS NOT NULL))
);
COMMENT ON TABLE billing.import_records IS 'One row per imported source record (customer, subscription, card, grant...): what it became in OpenRails and its state, kept across import runs.';
COMMENT ON COLUMN billing.import_records.object_id IS 'What the record landed as: a subscription, payment method, access window or customer.';
COMMENT ON COLUMN billing.import_records.facts IS 'A roster record''s identity facts (email, username, order id, vault ids), read by its rules.';
COMMENT ON COLUMN billing.import_records.manual_customer_id IS 'The customer the merchant linked a roster record to by hand; it wins over every rule.';
COMMENT ON COLUMN billing.import_records.pending_end IS 'A book''s end reason and feedback, held while a provider read keeps the subscription live. When its provider ends it, the reason applies where the end states none (provider, unknown) and the feedback where it has none, never to a chargeback; any other cancel that says why drops it.';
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

CREATE TABLE billing.parked_provider_subscriptions (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    psp_id uuid NOT NULL,
    rail text NOT NULL,
    subscription_ref text NOT NULL,
    reason text NOT NULL CHECK (reason IN ('price_unmapped', 'customer_unlinked')),
    price_ref text,
    customer_ref text,
    import_owned boolean NOT NULL,
    evidence jsonb NOT NULL CHECK (jsonb_typeof(evidence) = 'object'),
    parked_at timestamptz NOT NULL,
    last_seen_at timestamptz NOT NULL,
    released_at timestamptz,
    released_by text,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT parked_provider_subscriptions_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT parked_provider_subscriptions_ref_check CHECK (subscription_ref <> '' AND octet_length(subscription_ref) <= 256),
    CONSTRAINT parked_provider_subscriptions_cause_check CHECK (price_ref <> '' AND customer_ref <> '' AND (reason <> 'price_unmapped' OR price_ref IS NOT NULL)),
    CONSTRAINT parked_provider_subscriptions_released_check CHECK ((released_at IS NULL) = (released_by IS NULL) AND released_by IN ('landed', 'converged', 'gone'))
);
COMMENT ON TABLE billing.parked_provider_subscriptions IS 'Live subscriptions at a PSP that OpenRails cannot take in yet (unmapped price or unlinked customer), kept with why until they land or disappear. Retention: released parks are deleted 90 days after released_at.';
COMMENT ON COLUMN billing.parked_provider_subscriptions.price_ref IS 'The provider price or plan the subscription bills.';
COMMENT ON COLUMN billing.parked_provider_subscriptions.customer_ref IS 'The provider customer the subscription bills (a Stripe customer, an NMI vault).';
COMMENT ON COLUMN billing.parked_provider_subscriptions.import_owned IS 'The PSP''s import owns it: the park raises no finding and Apply lands it.';

CREATE INDEX parked_provider_subscriptions_customer_ref_idx ON billing.parked_provider_subscriptions (merchant_id, psp_id, reason, customer_ref)
    WHERE released_at IS NULL;
CREATE UNIQUE INDEX parked_provider_subscriptions_open_key ON billing.parked_provider_subscriptions (merchant_id, psp_id, subscription_ref)
    WHERE released_at IS NULL;
CREATE INDEX parked_provider_subscriptions_parked_at_id_idx ON billing.parked_provider_subscriptions (merchant_id, parked_at DESC, id DESC);
CREATE INDEX parked_provider_subscriptions_price_ref_idx ON billing.parked_provider_subscriptions (merchant_id, psp_id, reason, price_ref)
    WHERE released_at IS NULL;
CREATE INDEX parked_provider_subscriptions_released_at_idx ON billing.parked_provider_subscriptions (merchant_id, released_at)
    WHERE released_at IS NOT NULL;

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
COMMENT ON TABLE billing.running_charges IS 'Charges billed by the hour while something runs (a host''s resource), at rate_per_hour from start until stopped; postings move what accrued to the ledger. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.running_charges.reference IS 'The host''s name for the charge; a repeated start or stop matches on it.';
COMMENT ON COLUMN billing.running_charges.overdraft_amount IS 'How far below zero a prepaid customer''s capacity may reach; the smallest across its running charges applies.';
COMMENT ON COLUMN billing.running_charges.posted_amount IS 'What the ledger has been posted through posted_through_at.';

CREATE INDEX running_charges_active_idx ON billing.running_charges (merchant_id, id DESC)
    WHERE stopped_at IS NULL;
CREATE INDEX running_charges_customer_id_currency_idx ON billing.running_charges (merchant_id, customer_id, currency)
    WHERE stopped_at IS NULL;
CREATE INDEX running_charges_unposted_idx ON billing.running_charges (merchant_id, customer_id, currency)
    WHERE stopped_at IS DISTINCT FROM posted_through_at;

CREATE TRIGGER immutable_running_charge_facts BEFORE DELETE OR UPDATE ON billing.running_charges
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('stopped_at', 'posted_through_at', 'posted_amount', 'updated_at');

CREATE TABLE billing.customer_low_balance_lines (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    amount bigint NOT NULL CHECK (amount >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT customer_low_balance_lines_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.customer_low_balance_lines IS 'A customer''s own low-balance threshold per currency for balance notices; without a row the merchant''s default applies.';

CREATE TABLE billing.customer_limit_overrides (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    limit_key text NOT NULL,
    capacity bigint NOT NULL CHECK (capacity >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, limit_key),
    CONSTRAINT customer_limit_overrides_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT customer_limit_overrides_limit_key_fkey FOREIGN KEY (merchant_id, limit_key) REFERENCES billing.catalog_product_limits (merchant_id, key) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.customer_limit_overrides IS 'A customer''s own capacity for a limit, overriding the product''s allowance. No row inherits the product''s allowance.';

CREATE INDEX customer_limit_overrides_limit_key_idx ON billing.customer_limit_overrides (merchant_id, limit_key);

CREATE TABLE billing.limit_windows (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    limit_key text NOT NULL CHECK (limit_key ~ '^[a-z][a-z0-9_-]{0,63}$' OR limit_key ~ '^spend:[0-9a-f]{64}$'),
    window_starts_at timestamptz NOT NULL,
    window_ends_at timestamptz,
    capacity bigint NOT NULL,
    adjusted bigint NOT NULL,
    reached_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, limit_key, window_starts_at),
    CONSTRAINT limit_windows_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT limit_windows_window_check CHECK (window_ends_at IS NULL OR window_ends_at > window_starts_at)
);
COMMENT ON TABLE billing.limit_windows IS 'How much of a usage limit a customer has used in each window (e.g. this hour or this billing period), against the capacity it had. Retention: rows are deleted a day after window_ends_at, 61 days after it once reached_at is set; a row without an end stays while its customer does.';
COMMENT ON COLUMN billing.limit_windows.limit_key IS 'A declared limit''s key, or spend:<hash> for a billing policy''s spend window.';
COMMENT ON COLUMN billing.limit_windows.window_starts_at IS '1970-01-01 for the one row of a lifetime or rate limit.';
COMMENT ON COLUMN billing.limit_windows.window_ends_at IS 'NULL for a lifetime or rate limit.';
COMMENT ON COLUMN billing.limit_windows.capacity IS 'Capacity at the last write, before adjustments; reads use the live capacity.';
COMMENT ON COLUMN billing.limit_windows.adjusted IS 'Capacity staff added to this window only (negative takes it away).';
COMMENT ON COLUMN billing.limit_windows.reached_at IS 'When usage and holds first reached capacity.';

CREATE INDEX limit_windows_window_ends_at_idx ON billing.limit_windows (merchant_id, window_ends_at)
    WHERE window_ends_at IS NOT NULL;

CREATE TABLE billing.leases (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_sync_at timestamptz NOT NULL,
    settled_through_n bigint NOT NULL CHECK (settled_through_n >= 0),
    closed_at timestamptz,
    receipts jsonb NOT NULL CHECK (jsonb_typeof(receipts) = 'array' AND octet_length(receipts::text) <= 262144),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT leases_last_sync_at_check CHECK (last_sync_at >= created_at),
    CONSTRAINT leases_closed_at_check CHECK (closed_at IS NULL OR closed_at >= created_at)
);
COMMENT ON TABLE billing.leases IS 'A connection from a host''s usage gate (or batch job) that reports usage and in-flight work against limits; it stays live 10 seconds after each sync. Retention: rows are deleted 61 days after last_sync_at.';
COMMENT ON COLUMN billing.leases.id IS 'The UUID the client chose; lse_ on the wire.';
COMMENT ON COLUMN billing.leases.settled_through_n IS 'The highest usage item number settled; items settle in order.';
COMMENT ON COLUMN billing.leases.closed_at IS 'Usage against a closed lease still settles.';
COMMENT ON COLUMN billing.leases.receipts IS 'The latest settlements'' receipts, oldest first.';

CREATE INDEX leases_last_sync_at_idx ON billing.leases (merchant_id, last_sync_at);

CREATE TABLE billing.usage_deliveries (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    lease_id uuid NOT NULL,
    customer_ids uuid[] NOT NULL CHECK (cardinality(customer_ids) > 0),
    events bytea NOT NULL CHECK (octet_length(events) > 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id)
);
COMMENT ON TABLE billing.usage_deliveries IS 'Accepted lease usage awaiting ClickHouse. The row is deleted on acknowledgment. The lease may be pruned before delivery.';
CREATE INDEX usage_deliveries_lease_idx ON billing.usage_deliveries (merchant_id, lease_id, id);
CREATE INDEX usage_deliveries_customers_idx ON billing.usage_deliveries USING gin (customer_ids);
CREATE INDEX usage_deliveries_created_at_idx ON billing.usage_deliveries (created_at, merchant_id, id);

CREATE TABLE billing.lease_in_flight (
    merchant_id uuid NOT NULL,
    lease_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    limit_key text NOT NULL CHECK ((limit_key ~ '^[a-z][a-z0-9_-]{0,63}$' AND limit_key <> 'balance') OR limit_key ~ '^spend:[0-9a-f]{64}$'),
    unit text NOT NULL CHECK (unit ~ '^[a-z][a-z0-9_]{0,63}$' OR unit ~ '^[A-Z0-9]{3,12}$'),
    amount bigint NOT NULL CHECK (amount > 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, limit_key, unit, lease_id),
    CONSTRAINT lease_in_flight_lease_id_fkey FOREIGN KEY (merchant_id, lease_id) REFERENCES billing.leases (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.lease_in_flight IS 'Work a gate has admitted but not yet settled, per lease and customer limit or spend window; other gates count it against the window''s capacity. Retention: rows; each sync replaces its lease''s rows, close clears them, and they go with the lease.';

CREATE INDEX lease_in_flight_lease_id_idx ON billing.lease_in_flight (merchant_id, lease_id);

CREATE TABLE billing.limit_adjustments (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    source_id text NOT NULL CHECK (octet_length(source_id) BETWEEN 1 AND 255),
    limit_key text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('adjust', 'reset')),
    amount bigint NOT NULL,
    window_starts_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, source_id),
    CONSTRAINT limit_adjustments_kind_amount_check CHECK ((kind = 'reset') = (amount = 0)),
    CONSTRAINT limit_adjustments_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT limit_adjustments_limit_key_fkey FOREIGN KEY (merchant_id, limit_key) REFERENCES billing.catalog_product_limits (merchant_id, key) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.limit_adjustments IS 'One staff adjustment or reset of a customer''s limit window. Retention: rows are deleted 61 days after created_at.';

CREATE INDEX limit_adjustments_created_at_idx ON billing.limit_adjustments (merchant_id, created_at);
CREATE INDEX limit_adjustments_limit_key_idx ON billing.limit_adjustments (merchant_id, limit_key);
CREATE INDEX limit_adjustments_reset_idx ON billing.limit_adjustments (merchant_id, customer_id, limit_key, window_starts_at DESC)
    WHERE kind = 'reset';

CREATE TABLE billing.usage_card_prints (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    print text NOT NULL CHECK (print ~ '^[0-9a-f]{16}$'),
    card jsonb NOT NULL CHECK (jsonb_typeof(card) = 'object'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, print)
);
COMMENT ON TABLE billing.usage_card_prints IS 'The price terms each usage print was accepted under, frozen so a later price change never re-rates past usage. Retention: permanent, never pruned.';

-- The posting queue. Its NOT NULL constraints keep the names of the table's
-- first spelling.
CREATE TABLE billing.usage_pending (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    due_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT usage_pending_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.usage_pending IS 'Queue of customers, per currency, with usage or running charges not yet posted to the ledger, and when each is next due to post.';
COMMENT ON COLUMN billing.usage_pending.due_at IS 'The end of the accounting-zone day of its oldest unposted usage or running charge.';

CREATE INDEX usage_pending_due_at_idx ON billing.usage_pending (due_at, merchant_id, customer_id, currency);

-- The running totals: what intake settled, per lease until a posting takes
-- it, then one posted row per period, meter cell and card print.
CREATE TABLE billing.usage_totals (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    period_starts_at timestamptz NOT NULL,
    period_ends_at timestamptz NOT NULL,
    meter_key text NOT NULL CHECK (btrim(meter_key) <> ''),
    cell text NOT NULL,
    print text NOT NULL,
    lapse_at timestamptz NOT NULL,
    lease_id uuid NOT NULL,
    quantity bigint NOT NULL CHECK (quantity >= 0),
    stated bigint NOT NULL CHECK (stated >= 0),
    requests bigint NOT NULL CHECK (requests > 0),
    amount bigint NOT NULL CHECK (amount >= 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, currency, period_starts_at, meter_key, cell, print, lapse_at, lease_id),
    CONSTRAINT usage_totals_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT usage_totals_print_fkey FOREIGN KEY (merchant_id, print) REFERENCES billing.usage_card_prints (merchant_id, print),
    CONSTRAINT usage_totals_period_check CHECK (period_ends_at > period_starts_at AND lapse_at >= period_starts_at AND lapse_at < period_ends_at),
    -- A posted row (no lease) is what postings took: nothing of it is pending.
    CONSTRAINT usage_totals_posted_check CHECK (lease_id <> '00000000-0000-0000-0000-000000000000' OR amount = 0 AND lapse_at = period_starts_at)
);
COMMENT ON TABLE billing.usage_totals IS 'Running usage totals per customer, currency, pricing period, meter cell and rate-card version: what is settled but unposted, then what each period posted. Retention: rows are deleted a day after their period''s late usage window closes (36 days after period_ends_at), once none of the period''s rows is unposted.';
COMMENT ON COLUMN billing.usage_totals.cell IS 'The meter''s matrix cell; empty without one.';
COMMENT ON COLUMN billing.usage_totals.lapse_at IS 'The latest lapse of a held credit lot at or before the usage, else the period''s start.';
COMMENT ON COLUMN billing.usage_totals.lease_id IS 'The settling lease; the nil UUID once posted.';
COMMENT ON COLUMN billing.usage_totals.amount IS 'Pending: the settled usage at intake''s provisional prices; zero once posted.';

CREATE INDEX usage_totals_closed_idx ON billing.usage_totals (merchant_id, period_ends_at)
    WHERE lease_id = '00000000-0000-0000-0000-000000000000';

-- What each posting took. Its NOT NULL constraints keep the names of the
-- table's first spelling.
CREATE TABLE billing.usage_receipts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    cut_at timestamptz NOT NULL,
    reason text NOT NULL CHECK (reason IN ('daily', 'billing', 'credit', 'purge')),
    amount bigint NOT NULL,
    lines jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    forgiven bigint NOT NULL,
    charges jsonb NOT NULL,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT usage_receipts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    -- A posting never fails for its size: lines and charges have no cap.
    CONSTRAINT usage_receipts_lines_check CHECK (jsonb_typeof(lines) = 'array'),
    CONSTRAINT usage_receipts_charges_check CHECK (jsonb_typeof(charges) = 'array'),
    -- A receipt takes something; its lines may net to zero.
    CONSTRAINT usage_receipts_taken_check CHECK (jsonb_array_length(lines) + jsonb_array_length(charges) > 0),
    -- Only a merchant's unit forgives: it is never owed.
    CONSTRAINT usage_receipts_forgiven_check CHECK (forgiven = 0
        OR currency NOT IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR'))
);
COMMENT ON TABLE billing.usage_receipts IS 'What each usage posting charged a customer in one currency (per period, meter and running charge, and what was forgiven); never changed. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.usage_receipts.cut_at IS 'Usage before it was taken: a credit lot''s lapse, else the posting''s instant plus the clock skew.';
COMMENT ON COLUMN billing.usage_receipts.reason IS 'What forced the posting: the daily cut, a usage invoice, a credit movement or a merchant purge.';
COMMENT ON COLUMN billing.usage_receipts.amount IS 'Lines plus charges: what the posting took less what it credited.';
COMMENT ON COLUMN billing.usage_receipts.lines IS '[{period_starts_at, period_ends_at, meter_key, cell, print, requests, quantity, stated, amount, forgiven}]; a period whose price fell has negative lines.';
COMMENT ON COLUMN billing.usage_receipts.forgiven IS 'Of amount, what the ledger did not take.';
COMMENT ON COLUMN billing.usage_receipts.charges IS '[{running_charge_id, starts_at, ends_at, amount}] per running charge taken.';

-- A customer's receipts in time: where a period's forgiveness is read.
CREATE INDEX usage_receipts_customer_idx ON billing.usage_receipts (merchant_id, customer_id, currency, cut_at);
-- Receipts with a line that forgave or took forgiveness back, however they net.
CREATE INDEX usage_receipts_forgiven_idx ON billing.usage_receipts (merchant_id, cut_at)
    WHERE jsonb_path_exists(lines, '$[*] ? (@.forgiven != 0)');

-- ---------------------------------------------------------------------------
-- Notifications and events
-- ---------------------------------------------------------------------------

CREATE TABLE billing.customer_messages (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    event_id uuid NOT NULL,
    event_type text NOT NULL CHECK (octet_length(event_type) BETWEEN 1 AND 255),
    channel text NOT NULL CHECK (channel IN ('email')),
    status text NOT NULL CHECK (status IN ('queued', 'sending', 'sent', 'disabled', 'readonly', 'test_environment', 'no_contact', 'rate_limited', 'failed')),
    attempts integer NOT NULL CHECK (attempts >= 0),
    last_error_code text CHECK (last_error_code ~ '^[a-z][a-z0-9_]{0,63}$'),
    recipient text CHECK (octet_length(recipient) BETWEEN 3 AND 320),
    sent_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT customer_messages_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT customer_messages_event_id_channel_key UNIQUE (merchant_id, event_id, channel),
    CONSTRAINT customer_messages_sent_check CHECK ((status = 'sent') = (sent_at IS NOT NULL)),
    CONSTRAINT customer_messages_addressed_check CHECK (status NOT IN ('sending', 'sent') OR recipient IS NOT NULL)
);
COMMENT ON TABLE billing.customer_messages IS 'Each message to a customer about one billing fact on one channel (email today), and whether and when it was sent. Retention: rows are deleted two years (731 days) after created_at.';
COMMENT ON COLUMN billing.customer_messages.event_id IS 'The fact it is about, ntf_<event_id> in the event log; kept after the fact is pruned. Its message is the fact''s deduplication.';
COMMENT ON COLUMN billing.customer_messages.status IS 'Settled by the send job: sent, or why not; readonly is never sent later.';
COMMENT ON COLUMN billing.customer_messages.sent_at IS 'When the sender accepted the message.';

CREATE INDEX customer_messages_customer_idx ON billing.customer_messages (merchant_id, customer_id, created_at, id);
CREATE INDEX customer_messages_created_at_idx ON billing.customer_messages (merchant_id, created_at, id);

CREATE TABLE billing.notification_issue_revisions (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    issue_key text NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    withdrawn boolean NOT NULL,
    source_event uuid,
    PRIMARY KEY (merchant_id, customer_id, issue_key),
    CONSTRAINT notification_issue_revisions_merchant_id_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.notification_issue_revisions IS 'A revision counter per customer inbox notice (e.g. a failed payment on one subscription), so its publishes and withdrawals reach the account inbox in order.';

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
COMMENT ON COLUMN billing.eventlog_streams.recorded_at IS 'When its last fact was recorded; a later one is recorded no earlier.';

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
COMMENT ON COLUMN billing.eventlog_events.erased_at IS 'When the customer''s erasure cleared the fact''s subject and data; its position and id stay for cursors and deduplication, and no read lists it.';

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
-- Operator findings
-- ---------------------------------------------------------------------------

CREATE TABLE billing.operator_findings (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    finding_type text NOT NULL CHECK (finding_type ~ '^(pull|derive|life|consistency|notify|catalog|books|mrr|card|import)\.[a-z0-9_]+(\.[a-z0-9_]+)?$'),
    rail text,
    psp_id uuid,
    cause_key text NOT NULL,
    severity text NOT NULL CHECK (severity IN ('critical', 'high', 'medium', 'low')),
    status text NOT NULL CHECK (status IN ('auto_fixed', 'reconcile_required', 'requires_review', 'fixed', 'ignored')),
    recommended_action text,
    first_seen_run uuid,
    last_seen_run uuid,
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    resolved_at timestamptz,
    resolution text CHECK (resolution IN ('auto_vanished', 'enforced', 'admin_fixed', 'ignored', 'approved', 'dismissed', 'superseded', 'foreign')),
    operator_notes text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    evidence jsonb,
    resolved_by text,
    notified_at timestamptz,
    notified_severity text,
    change jsonb,
    source text,
    evidence_digest text,
    approval_run_id uuid,
    import_id uuid,
    dismissed_at timestamptz,
    episode integer NOT NULL DEFAULT 1,
    opened_at timestamptz NOT NULL DEFAULT now(),
    previous_resolved_at timestamptz,
    subject_count integer NOT NULL DEFAULT 0,
    alert_pending_at timestamptz,
    notified_episode integer,
    acknowledged_episode integer,
    acknowledged_at timestamptz,
    acknowledged_by text CHECK (acknowledged_by <> ''),
    snoozed_until timestamptz,
    snoozed_episode integer,
    snoozed_severity text,
    snoozed_by text CHECK (snoozed_by <> ''),
    last_subject_key text CHECK (last_subject_key <> ''),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT operator_findings_approval_run_id_fkey FOREIGN KEY (merchant_id, approval_run_id) REFERENCES billing.maintenance_runs (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT operator_findings_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT operator_findings_import_id_fkey FOREIGN KEY (merchant_id, import_id) REFERENCES billing.imports (merchant_id, id) ON DELETE SET NULL (import_id),
    CONSTRAINT operator_findings_change_check CHECK (change IS NULL OR (
        finding_type LIKE 'pull.%' AND jsonb_typeof(change) = 'object'
        AND (change ->> 'kind') IN ('create_subscription', 'record_charge', 'record_refund', 'adopt_subscription', 'cancel_subscription', 'update_card', 'revoke_access', 'refund_charge_after_cancel', 'cancel_provider_schedule', 'collect_skipped_renewal', 'correct_subscription')
    )),
    CONSTRAINT operator_findings_proposal_resolution_check CHECK (resolution NOT IN ('approved', 'dismissed', 'superseded', 'foreign') OR finding_type LIKE 'pull.%'),
    CONSTRAINT operator_findings_source_check CHECK ((finding_type LIKE 'pull.%') = (source IS NOT NULL) AND source IN ('pull', 'verification')),
    CONSTRAINT operator_findings_resolved_fields_check CHECK (
        (status IN ('auto_fixed', 'fixed', 'ignored') AND resolved_at IS NOT NULL AND resolution IS NOT NULL)
        OR (status IN ('reconcile_required', 'requires_review') AND resolved_at IS NULL AND resolution IS NULL)
    ),
    CONSTRAINT operator_findings_approval_run_check CHECK ((resolution IS NOT DISTINCT FROM 'approved') = (approval_run_id IS NOT NULL)),
    CONSTRAINT operator_findings_evidence_digest_check CHECK ((change IS NULL) = (evidence_digest IS NULL) AND evidence_digest ~ '^[0-9a-f]{64}$'),
    CONSTRAINT operator_findings_import_id_check CHECK (import_id IS NULL OR finding_type LIKE 'import.%'),
    CONSTRAINT operator_findings_psp_check CHECK ((rail IS NULL) = (psp_id IS NULL)),
    CONSTRAINT operator_findings_ignored_check CHECK (status <> 'ignored' OR finding_type LIKE 'pull.%'),
    CONSTRAINT operator_findings_episode_check CHECK (episode >= 1 AND subject_count >= 0),
    CONSTRAINT operator_findings_acknowledged_check CHECK ((acknowledged_episode IS NULL) = (acknowledged_at IS NULL) AND (acknowledged_at IS NULL) = (acknowledged_by IS NULL)),
    CONSTRAINT operator_findings_snoozed_check CHECK ((snoozed_episode IS NULL) = (snoozed_by IS NULL) AND (snoozed_severity IS NULL) = (snoozed_episode IS NULL)
        AND snoozed_severity IN ('critical', 'high', 'medium', 'low'))
);
COMMENT ON TABLE billing.operator_findings IS 'Problems needing attention or a decision (a mismatch with a PSP, a stuck operation, a proposed fix...), one per cause, with its alerts and resolution. Retention: resolved findings are deleted 12 months (366 days) after they were resolved and last seen.';
COMMENT ON COLUMN billing.operator_findings.psp_id IS 'Part of the identity; a pull.* finding''s absence is proven only by a complete read of this PSP.';
COMMENT ON COLUMN billing.operator_findings.cause_key IS 'What the finding stands for within its type and PSP: empty for one per type and PSP, else a cause or a record.';
COMMENT ON COLUMN billing.operator_findings.first_seen_run IS 'The pass that first saw it (names no row); NULL when raised outside a pass.';
COMMENT ON COLUMN billing.operator_findings.last_seen_run IS 'A pass resolves the findings it did not see again.';
COMMENT ON COLUMN billing.operator_findings.operator_notes IS 'Notes from a manual resolution, and an approve''s failures.';
COMMENT ON COLUMN billing.operator_findings.evidence IS 'Optional keys: provider, local, remote, intent, resolution.';
COMMENT ON COLUMN billing.operator_findings.resolved_by IS 'Who resolved it by hand; NULL for an automatic resolution.';
COMMENT ON COLUMN billing.operator_findings.notified_severity IS 'The severity notified_episode alerted at; a graver one alerts again.';
COMMENT ON COLUMN billing.operator_findings.change IS 'A pull.* proposal''s change and what approving it executes; NULL on findings only dismissing resolves.';
COMMENT ON COLUMN billing.operator_findings.source IS 'What raised a pull.* finding: a PSP read (pull) or a by-id read of an uncertain record (verification).';
COMMENT ON COLUMN billing.operator_findings.evidence_digest IS 'SHA-256 of the change''s kind and evidence; a dismissed proposal returns only with another digest.';
COMMENT ON COLUMN billing.operator_findings.approval_run_id IS 'The approval run that applied the proposal; undo-run reverses it.';
COMMENT ON COLUMN billing.operator_findings.import_id IS 'The import an import.* finding names; NULL once it is deleted.';
COMMENT ON COLUMN billing.operator_findings.dismissed_at IS 'The last dismissal, kept on reopening: an import''s Apply never approves a dismissed proposal.';
COMMENT ON COLUMN billing.operator_findings.episode IS '1 when first opened, one more each time it reopens.';
COMMENT ON COLUMN billing.operator_findings.opened_at IS 'When the current episode opened.';
COMMENT ON COLUMN billing.operator_findings.previous_resolved_at IS 'When the previous episode closed; reopening soon after one that alerted is a flap.';
COMMENT ON COLUMN billing.operator_findings.subject_count IS 'Open records in operator_finding_records; the finding closes when the last clears.';
COMMENT ON COLUMN billing.operator_findings.alert_pending_at IS 'When this episode''s alert became pending; it is sent after the digest window.';
COMMENT ON COLUMN billing.operator_findings.notified_episode IS 'The episode last alerted, or claimed silently.';
COMMENT ON COLUMN billing.operator_findings.acknowledged_episode IS 'The episode a person acknowledged.';
COMMENT ON COLUMN billing.operator_findings.snoozed_until IS 'Hides snoozed_episode until then, unless it grows graver than snoozed_severity.';
COMMENT ON COLUMN billing.operator_findings.last_subject_key IS 'The record the finding last saw.';

CREATE INDEX operator_findings_alert_pending_idx ON billing.operator_findings (alert_pending_at)
    WHERE alert_pending_at IS NOT NULL;
CREATE INDEX operator_findings_approval_run_id_idx ON billing.operator_findings (merchant_id, approval_run_id)
    WHERE approval_run_id IS NOT NULL;
CREATE INDEX operator_findings_finding_type_idx ON billing.operator_findings (finding_type)
    WHERE status IN ('reconcile_required', 'requires_review');
CREATE UNIQUE INDEX operator_findings_finding_type_psp_id_cause_key_key ON billing.operator_findings (merchant_id, finding_type, psp_id, cause_key) NULLS NOT DISTINCT;
CREATE UNIQUE INDEX operator_findings_id_finding_type_key ON billing.operator_findings (merchant_id, id, finding_type);
CREATE INDEX operator_findings_import_id_idx ON billing.operator_findings (merchant_id, import_id)
    WHERE import_id IS NOT NULL;
CREATE INDEX operator_findings_open_idx ON billing.operator_findings (merchant_id, finding_type, psp_id)
    WHERE status IN ('reconcile_required', 'requires_review');
CREATE INDEX operator_findings_proposals_idx ON billing.operator_findings (merchant_id, status, source, psp_id)
    WHERE finding_type ~~ 'pull.%';
CREATE INDEX operator_findings_resolved_idx ON billing.operator_findings (merchant_id, GREATEST(resolved_at, last_seen_at))
    WHERE resolved_at IS NOT NULL;

-- The records a finding's cause affects.
CREATE TABLE billing.operator_finding_records (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    finding_id uuid NOT NULL,
    finding_type text NOT NULL,
    subject_key text NOT NULL,
    last_seen_at timestamptz NOT NULL,
    cleared_at timestamptz,
    evidence jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    dismissed_at timestamptz,
    dismissed_by text CHECK (dismissed_by <> ''),
    PRIMARY KEY (merchant_id, finding_id, subject_key),
    CONSTRAINT operator_finding_records_dismissed_check CHECK ((dismissed_at IS NULL) = (dismissed_by IS NULL) AND (dismissed_at IS NULL OR cleared_at IS NOT NULL)),
    CONSTRAINT operator_finding_records_finding_fkey FOREIGN KEY (merchant_id, finding_id, finding_type)
        REFERENCES billing.operator_findings (merchant_id, id, finding_type) ON DELETE CASCADE,
    CONSTRAINT operator_finding_records_subject_key_check CHECK (subject_key <> '')
);
COMMENT ON TABLE billing.operator_finding_records IS 'The individual records (subscriptions, payments, intents...) a finding is about, each open until it clears; the finding closes when its last record clears. Retention: deleted with their finding.';
COMMENT ON COLUMN billing.operator_finding_records.finding_type IS 'The finding''s type, for lookups of a record by type.';
COMMENT ON COLUMN billing.operator_finding_records.subject_key IS 'The affected record: a subscription, payment, intent or provider object, in the raiser''s words.';
COMMENT ON COLUMN billing.operator_finding_records.evidence IS 'The record''s own evidence as last seen.';
COMMENT ON COLUMN billing.operator_finding_records.dismissed_at IS 'When a person dismissed the record: it stays cleared, and its subject seen again raises nothing.';
CREATE INDEX operator_finding_records_open_idx ON billing.operator_finding_records (merchant_id, finding_type, subject_key)
    WHERE cleared_at IS NULL;
CREATE INDEX operator_finding_records_dismissed_idx ON billing.operator_finding_records (merchant_id, finding_type, subject_key)
    WHERE dismissed_at IS NOT NULL;

-- ---------------------------------------------------------------------------
-- MRR
-- ---------------------------------------------------------------------------

CREATE TABLE billing.subscription_mrr (
    merchant_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    product_id uuid NOT NULL,
    price_id uuid NOT NULL,
    mrr bigint NOT NULL CHECK (mrr >= 0),
    ends_at timestamptz,
    changed_at timestamptz NOT NULL,
    cause text NOT NULL CHECK (cause IN ('subscribed', 'resumed', 'renewed', 'price_change', 'seat_change', 'canceled', 'merchant_canceled', 'expired', 'chargeback', 'upgrade', 'prune', 'undo', 'unknown')),
    recorded_currency text NOT NULL CHECK (recorded_currency ~ '^[A-Z0-9]{3,12}$'),
    recorded_product_id uuid NOT NULL,
    recorded_price_id uuid NOT NULL,
    recorded_mrr bigint NOT NULL CHECK (recorded_mrr >= 0),
    risk text[] NOT NULL,
    recorded_risk text[] NOT NULL,
    risk_changed_at timestamptz,
    recorded_ends_at timestamptz,
    PRIMARY KEY (merchant_id, subscription_id),
    CONSTRAINT subscription_mrr_subscription_id_fkey FOREIGN KEY (merchant_id, customer_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_mrr_risk_check CHECK (risk <@ ARRAY['past_due', 'needs_payment_method', 'unverified']::text[] AND (risk = '{}' OR mrr > 0)),
    CONSTRAINT subscription_mrr_recorded_risk_check CHECK (recorded_risk <@ ARRAY['past_due', 'needs_payment_method', 'unverified']::text[] AND (recorded_risk = '{}' OR recorded_mrr > 0)),
    CONSTRAINT subscription_mrr_risk_changed_at_check CHECK ((risk = '{}' AND recorded_risk = '{}') OR risk_changed_at IS NOT NULL)
);
COMMENT ON TABLE billing.subscription_mrr IS 'What each subscription adds to monthly recurring revenue (MRR) now, in its currency, and whether that MRR is at risk; MRR movements are settled from it.';
COMMENT ON COLUMN billing.subscription_mrr.ends_at IS 'When a cancellation at period end takes the subscription out of MRR; NULL when none is scheduled. Nothing runs then: the scheduled movement written at the cancel counts from that instant.';
COMMENT ON COLUMN billing.subscription_mrr.changed_at IS 'The business instant of the change not yet recorded, or of the last one recorded: the writer''s updated_at.';
COMMENT ON COLUMN billing.subscription_mrr.cause IS 'Why the row last changed; the movement it settles into takes the cause of its largest change.';
COMMENT ON COLUMN billing.subscription_mrr.risk IS 'Why the subscription''s MRR is at risk now from its status: past_due, needs_payment_method and unverified (unconfirmed: awaiting its provider is none), in that order; empty when it is not at risk or adds no MRR. Canceled at its period end, it keeps them until its MRR ends. card_expiring and delinquent are read from state when MRR at risk is read.';
COMMENT ON COLUMN billing.subscription_mrr.recorded_risk IS 'The reasons its open risk episodes record.';
COMMENT ON COLUMN billing.subscription_mrr.risk_changed_at IS 'The business instant of the latest change of its reasons.';
COMMENT ON COLUMN billing.subscription_mrr.recorded_ends_at IS 'The end the movements last counted.';

CREATE INDEX subscription_mrr_customer_id_idx ON billing.subscription_mrr (merchant_id, customer_id);
CREATE INDEX subscription_mrr_ends_at_idx ON billing.subscription_mrr (merchant_id, ends_at)
    WHERE ends_at IS NOT NULL;

CREATE TABLE billing.mrr_movements (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    kind text NOT NULL CHECK (kind IN ('new', 'expansion', 'contraction', 'churn', 'reactivation', 'correction')),
    delta bigint NOT NULL CHECK (delta <> 0),
    mrr_before bigint NOT NULL CHECK (mrr_before >= 0),
    mrr_after bigint NOT NULL CHECK (mrr_after >= 0),
    logo_delta integer NOT NULL CHECK (abs(logo_delta) <= 1),
    cohort_at timestamptz NOT NULL,
    cause text NOT NULL CHECK (cause IN ('subscribed', 'resumed', 'renewed', 'price_change', 'seat_change', 'canceled', 'merchant_canceled', 'expired', 'chargeback', 'upgrade', 'prune', 'undo', 'unknown')),
    voluntary boolean,
    occurred_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    scheduled boolean NOT NULL,
    customer_logo_delta integer NOT NULL CHECK (abs(customer_logo_delta) <= 1),
    imported boolean NOT NULL,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT mrr_movements_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT mrr_movements_amount_check CHECK (mrr_after = mrr_before + delta),
    CONSTRAINT mrr_movements_voluntary_check CHECK ((voluntary IS NOT NULL) = (kind = 'churn')),
    CONSTRAINT mrr_movements_scheduled_check CHECK (NOT scheduled OR kind IN ('churn', 'contraction'))
);
COMMENT ON TABLE billing.mrr_movements IS 'Each change in a customer''s MRR in one currency (new, expansion, contraction, churn, reactivation, correction): the history MRR reports sum. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.mrr_movements.logo_delta IS '1 when the customer gains MRR from none, -1 when it loses all, 0 otherwise.';
COMMENT ON COLUMN billing.mrr_movements.cohort_at IS 'When the customer first had MRR in the currency in the record: its cohort.';
COMMENT ON COLUMN billing.mrr_movements.occurred_at IS 'The business instant of the change: its writer''s, or the end a cancellation at period end runs to.';
COMMENT ON COLUMN billing.mrr_movements.scheduled IS 'Dated at a period end decided earlier: a later settlement of the customer deletes and writes it again while its date is ahead.';
COMMENT ON COLUMN billing.mrr_movements.customer_logo_delta IS '1 when the customer gains MRR in a first currency, -1 when it loses it in its last, 0 otherwise: distinct customers.';
COMMENT ON COLUMN billing.mrr_movements.imported IS 'Written from its subscriptions'' history by a read of their provider: the next history of the customer writes its imported movements again with its own.';

CREATE INDEX mrr_movements_customer_id_idx ON billing.mrr_movements (merchant_id, customer_id, currency, occurred_at);
-- Reads by instant: index-only range scans of a merchant's facts.
CREATE INDEX mrr_movements_occurred_at_idx ON billing.mrr_movements (merchant_id, occurred_at)
    INCLUDE (currency, kind, delta, logo_delta, customer_logo_delta, customer_id, voluntary, cause, scheduled, id, mrr_before);
CREATE INDEX mrr_movements_cohort_at_idx ON billing.mrr_movements (merchant_id, cohort_at)
    INCLUDE (currency, occurred_at, delta, logo_delta, customer_id);

-- A movement is never rewritten. A scheduled or imported one is provisional:
-- deleted when its writer writes the customer's ends or history again. An
-- unknown cause is no fact: a provider read may fill it in, once, and change
-- nothing else.
CREATE FUNCTION billing.guard_mrr_movement() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' AND (OLD.scheduled OR OLD.imported) THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.cause = 'unknown' AND NEW.cause <> 'unknown'
        AND to_jsonb(NEW) - 'cause' - 'voluntary' = to_jsonb(OLD) - 'cause' - 'voluntary' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is not permitted on immutable billing facts in %', TG_OP, TG_TABLE_NAME USING ERRCODE='23514';
END;
$$;

CREATE TRIGGER immutable_mrr_movements BEFORE UPDATE OR DELETE ON billing.mrr_movements
    FOR EACH ROW EXECUTE FUNCTION billing.guard_mrr_movement();
CREATE TRIGGER immutable_mrr_movements_truncate BEFORE TRUNCATE ON billing.mrr_movements
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.mrr_movement_lines (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    movement_id uuid,
    subscription_id uuid NOT NULL,
    product_id uuid NOT NULL,
    price_id uuid NOT NULL,
    delta bigint NOT NULL CHECK (delta <> 0),
    mrr_before bigint NOT NULL CHECK (mrr_before >= 0),
    mrr_after bigint NOT NULL CHECK (mrr_after >= 0),
    subscriber_delta integer NOT NULL CHECK (abs(subscriber_delta) <= 1),
    cause text NOT NULL CHECK (cause IN ('subscribed', 'resumed', 'renewed', 'price_change', 'seat_change', 'canceled', 'merchant_canceled', 'expired', 'chargeback', 'upgrade', 'prune', 'undo', 'unknown')),
    occurred_at timestamptz NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    imported boolean NOT NULL,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT mrr_movement_lines_movement_id_fkey FOREIGN KEY (merchant_id, movement_id) REFERENCES billing.mrr_movements (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT mrr_movement_lines_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT mrr_movement_lines_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT mrr_movement_lines_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT mrr_movement_lines_amount_check CHECK (mrr_after = mrr_before + delta)
);
COMMENT ON TABLE billing.mrr_movement_lines IS 'Each subscription''s part of an MRR movement: its product, price and change of MRR. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.mrr_movement_lines.imported IS 'A subscription''s change its history wrote: the next history of the customer writes it again.';

CREATE INDEX mrr_movement_lines_movement_id_idx ON billing.mrr_movement_lines (merchant_id, movement_id);
CREATE INDEX mrr_movement_lines_subscription_id_idx ON billing.mrr_movement_lines (merchant_id, subscription_id);
CREATE INDEX mrr_movement_lines_occurred_at_idx ON billing.mrr_movement_lines (merchant_id, occurred_at)
    INCLUDE (currency, product_id, delta, subscriber_delta, subscription_id, movement_id, cause, id, mrr_before, price_id);

-- A line is as immutable as its movement.
CREATE FUNCTION billing.guard_mrr_movement_line() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' AND OLD.imported THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'DELETE' AND EXISTS (SELECT 1 FROM billing.mrr_movements v WHERE v.merchant_id = OLD.merchant_id AND v.id = OLD.movement_id AND v.scheduled) THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.cause = 'unknown' AND NEW.cause <> 'unknown' AND to_jsonb(NEW) - 'cause' = to_jsonb(OLD) - 'cause' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is not permitted on immutable billing facts in %', TG_OP, TG_TABLE_NAME USING ERRCODE='23514';
END;
$$;

CREATE TRIGGER immutable_mrr_movement_lines BEFORE UPDATE OR DELETE ON billing.mrr_movement_lines
    FOR EACH ROW EXECUTE FUNCTION billing.guard_mrr_movement_line();
CREATE TRIGGER immutable_mrr_movement_lines_truncate BEFORE TRUNCATE ON billing.mrr_movement_lines
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.subscription_cancellations (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    cancel_type text CHECK (cancel_type IN ('user', 'merchant', 'expired', 'chargeback', 'upgrade', 'provider', 'abandoned', 'unknown')),
    decided_at timestamptz NOT NULL,
    reversed_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_cancellations_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.subscription_cancellations IS 'Each decision to cancel a subscription, with when it was decided and, if it was resumed, when that was undone; cancellation reports count these. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.subscription_cancellations.decided_at IS 'When the cancel was decided: as its source dates it, else the earliest evidence (its subscription''s end, or when it was recorded).';

CREATE INDEX subscription_cancellations_decided_at_idx ON billing.subscription_cancellations (merchant_id, decided_at);
CREATE UNIQUE INDEX subscription_cancellations_open_idx ON billing.subscription_cancellations (merchant_id, subscription_id) WHERE reversed_at IS NULL;

CREATE TRIGGER immutable_subscription_cancellations_delete BEFORE DELETE ON billing.subscription_cancellations
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.mrr_risk_cases (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    entry_reason text NOT NULL CHECK (entry_reason IN ('past_due', 'needs_payment_method', 'unverified')),
    opened_at timestamptz NOT NULL,
    mrr_at_entry bigint NOT NULL CHECK (mrr_at_entry > 0),
    closed_at timestamptz,
    outcome text CHECK (outcome IN ('recovered', 'churned', 'superseded')),
    mrr_at_exit bigint CHECK (mrr_at_exit >= 0),
    voluntary boolean,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT mrr_risk_cases_subscription_id_fkey FOREIGN KEY (merchant_id, customer_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT mrr_risk_cases_closed_check CHECK ((closed_at IS NULL) = (outcome IS NULL) AND (closed_at IS NULL) = (mrr_at_exit IS NULL) AND (closed_at IS NULL OR closed_at >= opened_at)),
    CONSTRAINT mrr_risk_cases_voluntary_check CHECK ((voluntary IS NOT NULL) = COALESCE(outcome = 'churned', false))
);
COMMENT ON TABLE billing.mrr_risk_cases IS 'Stretches when a subscription''s MRR was at risk (past due, needs a card, unverified...), from first reason to recovery or churn; recovery rates come from these. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.mrr_risk_cases.mrr_at_exit IS 'The MRR recovered, or the MRR at risk when it churned.';

CREATE UNIQUE INDEX mrr_risk_cases_subscription_id_key ON billing.mrr_risk_cases (merchant_id, subscription_id)
    WHERE closed_at IS NULL;
CREATE INDEX mrr_risk_cases_closed_at_idx ON billing.mrr_risk_cases (merchant_id, closed_at)
    INCLUDE (currency, entry_reason, outcome, mrr_at_exit, subscription_id) WHERE closed_at IS NOT NULL;

CREATE TRIGGER immutable_mrr_risk_cases_delete BEFORE DELETE ON billing.mrr_risk_cases
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.mrr_risk_episodes (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    case_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    reason text NOT NULL CHECK (reason IN ('past_due', 'needs_payment_method', 'unverified', 'any')),
    entered_at timestamptz NOT NULL,
    mrr_at_entry bigint NOT NULL CHECK (mrr_at_entry > 0),
    left_at timestamptz,
    mrr_at_exit bigint CHECK (mrr_at_exit >= 0),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT mrr_risk_episodes_case_id_fkey FOREIGN KEY (merchant_id, case_id) REFERENCES billing.mrr_risk_cases (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT mrr_risk_episodes_left_check CHECK ((left_at IS NULL) = (mrr_at_exit IS NULL) AND (left_at IS NULL OR left_at >= entered_at))
);
COMMENT ON TABLE billing.mrr_risk_episodes IS 'Each reason within an MRR risk case, from when it began to when it ended, at the MRR then at risk. Retention: permanent, never pruned.';

CREATE UNIQUE INDEX mrr_risk_episodes_subscription_id_reason_key ON billing.mrr_risk_episodes (merchant_id, subscription_id, reason)
    WHERE left_at IS NULL;
CREATE INDEX mrr_risk_episodes_case_id_idx ON billing.mrr_risk_episodes (merchant_id, case_id);
CREATE INDEX mrr_risk_episodes_entered_at_idx ON billing.mrr_risk_episodes (merchant_id, entered_at)
    INCLUDE (currency, reason, mrr_at_entry, subscription_id);
CREATE INDEX mrr_risk_episodes_left_at_idx ON billing.mrr_risk_episodes (merchant_id, left_at)
    INCLUDE (currency, reason, mrr_at_entry, subscription_id) WHERE left_at IS NOT NULL;

CREATE TRIGGER immutable_mrr_risk_episodes_delete BEFORE DELETE ON billing.mrr_risk_episodes
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();

