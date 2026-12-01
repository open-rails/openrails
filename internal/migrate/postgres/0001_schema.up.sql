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

CREATE FUNCTION billing.running_charge_total(p_rate_per_hour bigint, p_started_at timestamptz, p_at timestamptz) RETURNS bigint
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT div(p_rate_per_hour::numeric * greatest(floor(extract(epoch FROM p_at - p_started_at)), 0) * 2 + 3600, 7200)::bigint
$$;
COMMENT ON FUNCTION billing.running_charge_total(p_rate_per_hour bigint, p_started_at timestamptz, p_at timestamptz) IS 'What a running charge has charged by p_at: its rate times the whole seconds since p_started_at (never negative), over 3600, rounded half up.';

-- Reporting helpers.
CREATE FUNCTION billing.billing_cycle_label(p_hours integer) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT CASE
    WHEN p_hours IS NULL THEN 'one_time'
    WHEN p_hours < 24 THEN 'hourly'
    WHEN p_hours < 48 THEN 'daily'
    WHEN p_hours < 336 THEN 'weekly'
    WHEN p_hours < 1440 THEN 'monthly'
    WHEN p_hours < 3600 THEN 'quarterly'
    WHEN p_hours < 6480 THEN 'semiannual'
    ELSE 'annual'
END
$$;
COMMENT ON FUNCTION billing.billing_cycle_label(p_hours integer) IS 'Analytics cadence bucket for a price access window.';

-- A cycle as one comparable value: calendar months, the named hour cadences
-- as their months (as billing.price_mrr counts them), else hours.
CREATE FUNCTION billing.cadence(p_months integer, p_hours integer) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT CASE WHEN p_months > 0 THEN p_months || 'M'
            WHEN p_hours IN (720, 2160, 4320, 8760) THEN (CASE p_hours WHEN 720 THEN 1 WHEN 2160 THEN 3 WHEN 4320 THEN 6 ELSE 12 END) || 'M'
            WHEN p_hours > 0 THEN p_hours || 'H' END
$$;

-- Trigger helpers shared by tables in several sections.
CREATE FUNCTION billing.subscription_history_attribution(mid uuid, entity uuid, action text, version bigint) RETURNS jsonb
LANGUAGE plpgsql AS $$
DECLARE a jsonb := COALESCE(NULLIF(current_setting('openrails.subscription_history',true),''),'{}')::jsonb;
BEGIN
    IF a->>'merchant_id'=mid::text AND a->>'action'=action AND (
        (a->>'entity_id'=entity::text AND (a->>'version')::bigint=version)
        OR (action='update' AND (a->'versions'->>entity::text)::bigint=version)
    ) THEN RETURN a; END IF;
    RETURN '{}'::jsonb;
END;
$$;

CREATE FUNCTION billing.release_ended_ownership_claims() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_TABLE_NAME = 'subscriptions' THEN
        IF NEW.status = 'canceled' OR NEW.deleted_at IS NOT NULL THEN
            DELETE FROM billing.ownership_claims
            WHERE merchant_id = NEW.merchant_id AND holder_type = 'subscription' AND holder_id = NEW.id;
        END IF;
    ELSIF NEW.revoked_at IS NOT NULL OR NEW.deleted_at IS NOT NULL THEN
        DELETE FROM billing.ownership_claims
        WHERE merchant_id = NEW.merchant_id AND holder_type = 'product_access' AND holder_id = NEW.id;
    END IF;
    RETURN NEW;
END;
$$;

-- The event log's flush: numbers the transaction's staged events into their
-- streams, each stream locked in (source, scope) order and notified at commit.
CREATE FUNCTION billing.flush_event_log(p_schema text) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'pg_temp' AS $$
DECLARE
 s record; e record; next_position bigint; stamp timestamptz;
BEGIN
 -- Every scope touched by this transaction is known before taking any locks.
 FOR s IN SELECT DISTINCT source,scope FROM "billing".eventlog_pending
          WHERE transaction_id=pg_current_xact_id() ORDER BY source,scope
 LOOP
  INSERT INTO "billing".eventlog_streams(source,scope) VALUES(s.source,s.scope) ON CONFLICT DO NOTHING;
  PERFORM 1 FROM "billing".eventlog_streams WHERE source=s.source AND scope=s.scope FOR UPDATE;
  -- Delivered at commit, so a LISTENing consumer reads when its stream has moved (version 2).
  PERFORM pg_notify(p_schema || '.eventlog', s.source || ' ' || s.scope);
 END LOOP;
 FOR e IN SELECT * FROM "billing".eventlog_pending WHERE transaction_id=pg_current_xact_id() ORDER BY ordinal
 LOOP
  IF EXISTS(SELECT 1 FROM "billing".eventlog_events WHERE source=e.source AND scope=e.scope AND id=e.id) THEN
   IF EXISTS(SELECT 1 FROM "billing".eventlog_events WHERE source=e.source AND scope=e.scope AND id=e.id
     AND event_source=e.event_source AND event_type=e.event_type AND version=e.version
     AND occurred_at=e.occurred_at AND subject_type=e.subject_type AND subject_id=e.subject_id AND data=e.data) THEN
    CONTINUE;
   END IF;
   RAISE EXCEPTION 'event ID already records a different fact' USING ERRCODE='23505';
  END IF;
  UPDATE "billing".eventlog_streams SET position=position+1,head_id=coalesce(e.boundary,e.id),
   recorded_at=greatest(recorded_at,clock_timestamp())
   WHERE source=e.source AND scope=e.scope RETURNING position,recorded_at INTO next_position,stamp;
  INSERT INTO "billing".eventlog_events(source,scope,position,id,boundary,event_source,event_type,version,occurred_at,recorded_at,subject_type,subject_id,data)
   VALUES(e.source,e.scope,next_position,e.id,coalesce(e.boundary,e.id),e.event_source,e.event_type,e.version,e.occurred_at,stamp,e.subject_type,e.subject_id,e.data);
 END LOOP;
 DELETE FROM "billing".eventlog_pending WHERE transaction_id=pg_current_xact_id();
END $$;

-- Everything a transaction keeps at commit, after every statement-time lock,
-- in one order: each merchant's ledger rollups, then each merchant's MRR,
-- merchants in id order, again until neither queue holds work, then the event
-- streams. A new commit-time step takes its place in this sequence. Ledger or
-- MRR work queued once the streams are flushing would lock out of order: it
-- is refused.
CREATE FUNCTION billing.settle_commit(p_schema text) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    v_merchant uuid;
BEGIN
    IF current_setting('openrails.event_log_flushed', true) = 'true'
       AND (EXISTS (SELECT 1 FROM billing.ledger_rollup_pending) OR EXISTS (SELECT 1 FROM billing.subscription_mrr WHERE dirty)) THEN
        RAISE EXCEPTION 'settle_commit: ledger or MRR work queued after the event log flushed' USING ERRCODE = '55000';
    END IF;
    LOOP
        FOR v_merchant IN SELECT DISTINCT merchant_id FROM billing.ledger_rollup_pending ORDER BY merchant_id LOOP
            PERFORM billing.settle_ledger_rollups(v_merchant);
        END LOOP;
        FOR v_merchant IN SELECT DISTINCT merchant_id FROM billing.subscription_mrr WHERE dirty ORDER BY merchant_id LOOP
            PERFORM billing.settle_mrr(v_merchant);
        END LOOP;
        EXIT WHEN NOT EXISTS (SELECT 1 FROM billing.ledger_rollup_pending)
              AND NOT EXISTS (SELECT 1 FROM billing.subscription_mrr WHERE dirty);
    END LOOP;
    PERFORM set_config('openrails.event_log_flushed', 'true', true);
    PERFORM billing.flush_event_log(p_schema);
    IF EXISTS (SELECT 1 FROM billing.ledger_rollup_pending) OR EXISTS (SELECT 1 FROM billing.subscription_mrr WHERE dirty) THEN
        RAISE EXCEPTION 'settle_commit: ledger or MRR work queued after the event log flushed' USING ERRCODE = '55000';
    END IF;
END;
$$;

-- Every commit-time queue fires this one settler: the first event whose row
-- is still unsettled runs the whole sequence; every later one finds its row
-- settled and returns.
CREATE FUNCTION billing.settle_at_commit() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' SET enable_seqscan TO off SET plan_cache_mode TO force_custom_plan AS $$
BEGIN
    IF TG_TABLE_NAME = 'ledger_rollup_pending' THEN
        PERFORM 1 FROM billing.ledger_rollup_pending WHERE merchant_id = NEW.merchant_id AND transfer_id = NEW.transfer_id;
    ELSIF TG_TABLE_NAME = 'subscription_mrr' THEN
        PERFORM 1 FROM billing.subscription_mrr WHERE merchant_id = NEW.merchant_id AND customer_id = NEW.customer_id AND subscription_id = NEW.subscription_id AND dirty;
    ELSE
        PERFORM 1 FROM billing.eventlog_pending WHERE ordinal = NEW.ordinal;
    END IF;
    IF FOUND THEN
        PERFORM billing.settle_commit(TG_TABLE_SCHEMA);
    END IF;
    RETURN NULL;
END;
$$;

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
COMMENT ON TABLE billing.merchants IS 'Merchant directory: whose books a row goes on. Global by design; every other table is scoped by merchant_id. Carries billing state only, no authorization. Merchants are registered explicitly; there is no default merchant.';
COMMENT ON COLUMN billing.merchants.slug IS 'The merchant''s public name: unique among live rows and never equal to another merchant''s unexpired former name (merchant_slug_aliases). OpenRails owns it; AuthKit groups carry no name.';
COMMENT ON COLUMN billing.merchants.permission_group_id IS 'The merchant''s own AuthKit permission-group id: a merchant IS a top-level `merchant` group, child of `root`. Bare `text`, NO FK into the auth schema. NULL for a host-owned merchant without a control plane.';
COMMENT ON COLUMN billing.merchants.slug_changed_at IS 'When the merchant was last renamed; NULL if never. The rename interval counts from here.';
COMMENT ON COLUMN billing.merchants.tenant_id IS 'Explicit immutable business tenant associated one-to-one with this billing identity. NULL is the legacy unbound mode; never inferred from an issuer, name, default account tenant or request. The matching permission group has this merchant ID.';

CREATE UNIQUE INDEX merchants_permission_group_id_key ON billing.merchants (permission_group_id)
    WHERE permission_group_id IS NOT NULL;
CREATE INDEX merchants_retired_at_id_idx ON billing.merchants (retired_at, id)
    WHERE retired_at IS NOT NULL AND group_release_completed_at IS NULL;
CREATE UNIQUE INDEX merchants_slug_key ON billing.merchants (slug) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX merchants_tenant_id_key ON billing.merchants (tenant_id) WHERE tenant_id IS NOT NULL;

CREATE FUNCTION billing.create_event_log_stream() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
 INSERT INTO billing.eventlog_streams(source,scope) VALUES('openrails',NEW.id::text) ON CONFLICT DO NOTHING;
 RETURN NEW;
END;
$$;

CREATE FUNCTION billing.discard_deleted_merchant_eventlog() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
 DELETE FROM billing.eventlog_pending WHERE source='openrails' AND scope=OLD.id::text;
 RETURN OLD;
END;
$$;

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

CREATE FUNCTION billing.guard_merchant_restore() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing' AS $$
BEGIN
    IF OLD.retired_at IS NOT NULL AND NEW.retired_at IS DISTINCT FROM OLD.retired_at THEN
        RAISE EXCEPTION 'merchant retirement is irreversible' USING ERRCODE='23514';
    END IF;
    IF NEW.deleted_at IS NULL AND NEW.status='active' THEN

        IF (
        OLD.retired_at IS NOT NULL OR EXISTS (
            SELECT 1 FROM billing.maintenance_runs r
             WHERE r.merchant_id=OLD.id AND r.kind='merchant_purge'
               AND r.affected->>'database_purged'='true'
        )
    ) THEN
        RAISE EXCEPTION 'retired or purged merchant cannot be restored' USING ERRCODE='23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
REVOKE ALL ON FUNCTION billing.guard_merchant_restore() FROM PUBLIC;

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

CREATE TRIGGER discard_deleted_merchant_eventlog BEFORE DELETE ON billing.merchants
    FOR EACH ROW EXECUTE FUNCTION billing.discard_deleted_merchant_eventlog();
CREATE TRIGGER guard_merchant_name BEFORE INSERT OR UPDATE OF slug, deleted_at ON billing.merchants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_merchant_name();
CREATE TRIGGER guard_merchant_restore BEFORE UPDATE ON billing.merchants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_merchant_restore();
CREATE TRIGGER immutable_merchant_group_binding BEFORE UPDATE OF permission_group_id ON billing.merchants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_merchant_group_binding();
CREATE TRIGGER merchant_event_log_stream AFTER INSERT ON billing.merchants
    FOR EACH ROW EXECUTE FUNCTION billing.create_event_log_stream();
CREATE TRIGGER merchants_tenant_binding_immutable BEFORE UPDATE OF tenant_id, permission_group_id ON billing.merchants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_merchant_tenant_binding();

CREATE TABLE billing.merchant_slug_aliases (
    slug text NOT NULL,
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    expires_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (slug)
);
COMMENT ON TABLE billing.merchant_slug_aliases IS 'Former merchant names. An unexpired alias forwards to its merchant and blocks every other claim of the name; expires_at NULL keeps it forever. Written by a rename, removed when its merchant takes the name back, when it expires and is claimed, or when its merchant leaves the directory.';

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
    changed_by text CHECK (changed_by <> ''),
    reason text CHECK (reason <> ''),
    changed_at timestamptz,
    PRIMARY KEY (merchant_id),
    CONSTRAINT merchant_controls_change_check CHECK ((changed_by IS NULL) = (reason IS NULL) AND (reason IS NULL) = (changed_at IS NULL))
);
COMMENT ON TABLE billing.merchant_controls IS 'One merchant''s operator controls; no row is writes readonly, rebills held, destructive actions disarmed, so a new merchant writes nothing until an operator turns its writes on. A copy of the billing book writes nothing whatever writes says. Export sets the source''s writes readonly and restore the destination''s; each change is a change_log entry (object_type controls).';
COMMENT ON COLUMN billing.merchant_controls.writes IS 'Provider writes: full, limited (what the system initiates waits) or readonly (nothing reaches a provider).';
COMMENT ON COLUMN billing.merchant_controls.rebills_held IS 'The rebill brake: merchant-initiated charges (renewals and rebills OpenRails charges, dunning retries, scheduled usage collection) wait until it is released; customer-initiated charges never wait.';
COMMENT ON COLUMN billing.merchant_controls.destructive_armed IS 'Destructive convergence (cancellation, revocation, provider deletes, pull overwrites) runs only when armed; arm once the merchant''s first pull has been reviewed.';
COMMENT ON COLUMN billing.merchant_controls.first_pull_completed_at IS 'When a completed pull first surveyed the merchant, so its findings are ready to review; a destructive decision rests on no older evidence. Stamped once, never a control.';
COMMENT ON COLUMN billing.merchant_controls.changed_by IS 'Who made the last change, with its reason and instant; NULL until a control changes.';

-- Exclusive work holds a lease row its holder renews while it runs, not a
-- session's advisory lock: no connection is held for it, and a holder that
-- dies stops renewing, so its lease lapses.
CREATE TABLE billing.merchant_leases (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    kind text NOT NULL CHECK (kind IN ('pull')),
    holder uuid NOT NULL,
    expires_at timestamptz NOT NULL,
    claimed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, kind)
);
COMMENT ON TABLE billing.merchant_leases IS 'A merchant''s exclusive work while it runs, one row per kind: pull is one mutating provider pull at a time (a provider refresh or a prune), across every replica and the operator''s CLI. Its holder renews expires_at while the work runs and deletes the row when it ends; a holder that stops renewing loses it at expires_at.';
COMMENT ON COLUMN billing.merchant_leases.holder IS 'The run holding it: a token each claim draws.';
COMMENT ON COLUMN billing.merchant_leases.expires_at IS 'When another run may take it over unless its holder renews it first.';
COMMENT ON COLUMN billing.merchant_leases.claimed_at IS 'When its holder took it.';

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
COMMENT ON TABLE billing.change_log IS 'Configuration history: each change to a catalog object (product, price, meter, limit) or a configuration document (merchant, messages, psp, custodian), who made it and how. A catalog entry commits with its change; a configuration entry is written when OpenRails writes the document, or when a load finds a change made outside it. Credentials are never recorded. Nothing on a billing path reads it. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.change_log.actor IS 'staff:<invoker>, customer:<invoker>, provider:<rail>, or system, file or vault where no person acted.';
COMMENT ON COLUMN billing.change_log.object_id IS 'The object''s key: product:price for a price, the merchant id for the merchant and messages documents.';
COMMENT ON COLUMN billing.change_log.changes IS 'The changed fields'' values before and after, versioned per action; a credential reads "changed".';
COMMENT ON COLUMN billing.change_log.operation_id IS 'The operation the change belongs to, when one names it.';

CREATE INDEX change_log_object_idx ON billing.change_log (merchant_id, object_type, object_id, occurred_at);
CREATE INDEX change_log_occurred_at_idx ON billing.change_log (merchant_id, occurred_at);

-- Append-only. A merchant purge keeps it, like the ledger and the grant log.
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
    name text NOT NULL,
    declared boolean NOT NULL,
    token_sha256 bytea NOT NULL CHECK (octet_length(token_sha256) = 32),
    last_used_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CHECK (name = btrim(name) AND name <> '' AND octet_length(name) <= 128)
);
COMMENT ON TABLE billing.provisioning_tokens IS 'Bearer tokens a merchant''s directory presents at /scim/v2, stored as their SHA-256. Revoking deletes the row.';
COMMENT ON COLUMN billing.provisioning_tokens.declared IS 'The merchant declaration''s secrets.scim_token: at most one per merchant, replaced when the declaration changes it.';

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
COMMENT ON TABLE billing.dashboard_configs IS 'Per-merchant dashboard widget layout: [{id, title, viz (kpi|stat|line|area|bar|donut|table|cohort|funnel|heading|programs), query, grid{x,y,w,h}, fixed_range}]. Absent row = the health overview built in code for the merchant''s profile.';
COMMENT ON COLUMN billing.dashboard_configs.updated_by IS 'Acting principal (user id) of the last PUT; informational.';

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
COMMENT ON TABLE billing.idempotency_keys IS 'One claim per (merchant, operation, key). processing = owned until lease_expires_at, then reclaimable by exactly one caller; succeeded = replay result; failed = reclaimable. token fences a superseded owner; claims counts claims. Rows past expires_at are deleted by retention. Retention: rows are deleted at expires_at.';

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
    PRIMARY KEY (singleton)
);
COMMENT ON TABLE billing.book_identity IS 'Global by design, one row: the PostgreSQL cluster (system identifier), database and schema this billing book was armed in. Every provider write reads it; anywhere else the book is a copy and is readonly until `openrails book arm`. A promoted physical replica keeps all three; a physical clone does too, so rotate PSP credentials before running one.';
COMMENT ON COLUMN billing.book_identity.book_id IS 'The book''s logical identity, written into every provider object OpenRails creates; kept by arm_book and by a dump and restore of the database.';
COMMENT ON COLUMN billing.book_identity.tagging_started_at IS 'When the book began tagging provider objects with book_id; an untagged object created before it predates the tag.';

CREATE FUNCTION billing.arm_book(p_armed_by text, p_armed_at timestamptz) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    INSERT INTO billing.book_identity (singleton, system_identifier, database_oid, schema_oid, armed_by, armed_at)
    SELECT true, s.system_identifier::text, d.oid, c.relnamespace, p_armed_by, p_armed_at
    FROM pg_control_system() s, pg_database d, pg_class c
    WHERE d.datname = current_database() AND c.oid = 'billing.book_identity'::regclass
    ON CONFLICT (singleton) DO UPDATE SET
        system_identifier = EXCLUDED.system_identifier,
        database_oid = EXCLUDED.database_oid,
        schema_oid = EXCLUDED.schema_oid,
        armed_by = EXCLUDED.armed_by,
        armed_at = EXCLUDED.armed_at;
END;
$$;

CREATE FUNCTION billing.book_armed() RETURNS boolean
LANGUAGE plpgsql STABLE SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    RETURN EXISTS (SELECT 1 FROM billing.book_identity b, pg_control_system() s, pg_database d
        WHERE b.singleton AND b.system_identifier = s.system_identifier::text
          AND d.datname = current_database() AND b.database_oid = d.oid
          AND b.schema_oid = (SELECT c.relnamespace FROM pg_class c WHERE c.oid = 'billing.book_identity'::regclass));
END;
$$;

SELECT billing.arm_book('migration', now());

CREATE TABLE billing.periodic_leases (
    kind text NOT NULL CHECK (kind <> ''),
    holder text NOT NULL CHECK (holder <> ''),
    expires_at timestamptz NOT NULL,
    claimed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (kind)
);
COMMENT ON TABLE billing.periodic_leases IS 'Global by design: which fleet (River schema) queues a periodic kind''s pass for the database, one row per kind, taken over once expired; and which run of a pass is running, renewed while it runs and deleted when it ends. A row is deleted 30 days after it expired.';
COMMENT ON COLUMN billing.periodic_leases.kind IS 'The periodic job''s id: its job kind, or the name its schedule gave; a running pass''s is its kind with .run.';
COMMENT ON COLUMN billing.periodic_leases.holder IS 'The holding fleet''s River schema, which renews its own lease; or a running pass''s token.';
COMMENT ON COLUMN billing.periodic_leases.expires_at IS 'When another fleet may take the kind over: a fraction of the period after the claim.';

CREATE TABLE billing.solana_crankers (
    name text NOT NULL CHECK (btrim(name) <> ''),
    public_key text NOT NULL CHECK (btrim(public_key) <> ''),
    pinned_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (name)
);
COMMENT ON TABLE billing.solana_crankers IS 'Global by design: the deployment''s Solana crankers, each pinned to the public key it first had. A cranker whose key now differs is refused, so a Vault Transit rotation never silently becomes another cranker. A row is never rewritten.';
COMMENT ON COLUMN billing.solana_crankers.name IS 'The listed cranker without its secret: vault_transit:<key> or local_keypair:<public key>.';
COMMENT ON COLUMN billing.solana_crankers.public_key IS 'The public key the cranker had on its first use.';

-- The event store attached to this database (Deps.ClickHouse): its identity,
-- recorded when one first attaches, so New refuses an empty or different
-- ClickHouse under a database that has used one.
CREATE TABLE billing.event_store (
    singleton boolean NOT NULL CHECK (singleton),
    store_id uuid NOT NULL,
    attached_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (singleton)
);
COMMENT ON TABLE billing.event_store IS 'Global by design, one row: the identity of the ClickHouse event store this database''s usage lives in, recorded when one first attaches. New refuses a store with another identity: an empty or different ClickHouse.';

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
COMMENT ON TABLE billing.custodians IS 'Custodian identities. A row is one merchant-owned account with a third-party card custodian, the target of the cards it holds, whose configuration (settings, credentials, archived) is the custodian document in a file or Vault; or, kind platform, the merchant''s partition of the deployment''s platform vault, which the engine records and no document configures. Custody is orthogonal to the rail: this says who holds the card, psps says who charges it.';
COMMENT ON COLUMN billing.custodians.key IS 'The custodian''s manifest key (merchants.<slug>.custodians.<key>) — the name a PSP entry references.';
COMMENT ON COLUMN billing.custodians.kind IS 'The custodian: basis_theory or hyperswitch (a merchant''s vendor account), or platform (the deployment''s platform vault). Same vocabulary as payment_methods.custodian, minus ''psp'' (which is the absence of a third-party custodian, not an account).';
COMMENT ON COLUMN billing.custodians.account_id IS 'The custodian-native identity: the vendor''s tenant id, operator-declared (there is no runtime whoami); for platform, <tenant id>/<merchant id>.';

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
    CONSTRAINT psps_environment_check CHECK (CASE WHEN (rail = 'solana') THEN (environment IN ('mainnet', 'devnet', 'testnet')) ELSE (environment IN ('live', 'test', 'sandbox')) END)
);
COMMENT ON TABLE billing.psps IS 'Merchant PSP identities. A row is one merchant-owned account on one rail, the target of every payment, subscription and card that names it, with what OpenRails discovers about it; its configuration (settings, credentials, archived) is the PSP document in a file or Vault. The rail vocabulary lives here only; every table that stores rail beside psp_id references (merchant_id, id, rail).';
COMMENT ON COLUMN billing.psps.key IS 'The merchant''s name for the PSP (e.g. mobius): the key of its document. One current PSP holds a key.';
COMMENT ON COLUMN billing.psps.environment IS 'The PSP''s declared environment, its rail''s own: nmi live, test or sandbox; stripe live or test; ccbill live or sandbox; solana mainnet, devnet or testnet.';
COMMENT ON COLUMN billing.psps.account_id IS 'Operator-declared account identity on the rail (Stripe acct_, NMI gateway id, CCBill account-subaccount, Solana signer address).';
COMMENT ON COLUMN billing.psps.credentials_validated_at IS 'When the provider last accepted the stored credentials; NULL when never checked.';
COMMENT ON COLUMN billing.psps.webhook_endpoint_id IS 'The provider webhook endpoint OpenRails manages for this PSP.';
COMMENT ON COLUMN billing.psps.credential_fingerprint IS 'HMAC-SHA256, under a key held in Vault, of the credential naming the gateway account (NMI security_key, Stripe secret_key). Cleared when the PSP archives.';
COMMENT ON COLUMN billing.psps.credential_duplicate_at IS 'When this PSP was found to declare a gateway account another live PSP on its rail already declares. Its credentials are not read, so it stays disarmed, until it is archived or given its own.';
COMMENT ON COLUMN billing.psps.superseded_at IS 'When OpenRails found the PSP''s key naming another account. A superseded PSP takes no new work and drains, as an archived one does.';
COMMENT ON COLUMN billing.psps.live IS 'The PSP''s money class: whether its environment moves real money (live, mainnet). A PSP''s identity is (rail, live, account_id); a sandbox merchant''s PSPs are non-live, a live merchant''s live.';
COMMENT ON COLUMN billing.psps.webhook_digest IS 'SHA-256 of the pinned Stripe API version, the handled event types and the webhook URL the PSP''s managed endpoint was last settled at; NULL until one is.';

CREATE INDEX psps_environment_rail_created_at_id_idx ON billing.psps (merchant_id, environment, rail, created_at DESC, id DESC);
CREATE UNIQUE INDEX psps_key_key ON billing.psps (merchant_id, lower(key)) WHERE superseded_at IS NULL;
CREATE UNIQUE INDEX psps_live_credential_fingerprint_key ON billing.psps (rail, environment, credential_fingerprint)
    WHERE credential_duplicate_at IS NULL AND credential_fingerprint IS NOT NULL;
CREATE UNIQUE INDEX psps_rail_live_account_id_key ON billing.psps (rail, live, account_id);

CREATE TABLE billing.psp_refresh_watermarks (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id uuid NOT NULL,
    event_domain text NOT NULL,
    watermark_at timestamptz NOT NULL,
    rows_read integer CHECK (rows_read IS NULL OR rows_read >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, psp_id, event_domain),
    CONSTRAINT psp_refresh_watermarks_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CHECK (event_domain IN ('events', 'applied_events', 'completed_events', 'history', 'history_rows', 'transactions'))
);
COMMENT ON TABLE billing.psp_refresh_watermarks IS 'PSP refresh cursors, per (merchant, PSP, domain): the exclusive lower bound of the next bounded event window, or, for history, the exclusive upper bound of the next window read back. A failed or partial provider read never moves watermark_at.';
COMMENT ON COLUMN billing.psp_refresh_watermarks.event_domain IS 'events is observed provider-window progress; applied_events is complete provider-window coverage with required financial receipts recovered; completed_events is a fully caught-up captured target; history is how far back the provider''s history has been read, history_rows the start of the earliest window of it the provider answered any row in; transactions is the instant through which the daily read has read the provider''s new transactions. None is provider finality or a cross-database clone fence.';
COMMENT ON COLUMN billing.psp_refresh_watermarks.rows_read IS 'transactions: how many transactions the latest daily read answered; null for every other domain and before a daily read has read any window.';

-- Known-through per PSP: what OpenRails has read of each PSP, so a PSP it
-- cannot read is reported stale and nothing infers from its silence.
CREATE TABLE billing.psp_freshness (
    merchant_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    read_at timestamptz,
    failing_since timestamptz,
    failed_at timestamptz,
    failure text,
    imported_through timestamptz,
    stale_since timestamptz,
    notified_at timestamptz,
    caught_up_at timestamptz,
    catch_up jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    imported_from text CHECK (imported_from IN ('as_of', 'latest_record')),
    PRIMARY KEY (merchant_id, psp_id),
    CONSTRAINT psp_freshness_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT psp_freshness_failure_check CHECK ((failing_since IS NULL) = (failure IS NULL) AND (failed_at IS NULL) = (failure IS NULL)
        AND (failing_since IS NULL OR failed_at >= failing_since)
        AND (failure IS NULL OR failure IN ('not_configured', 'credentials_refused', 'unreachable'))),
    CONSTRAINT psp_freshness_notified_check CHECK (notified_at IS NULL OR stale_since IS NOT NULL),
    CONSTRAINT psp_freshness_catch_up_check CHECK ((caught_up_at IS NULL) = (catch_up IS NULL)
        AND (catch_up IS NULL OR jsonb_typeof(catch_up) = 'object')),
    CONSTRAINT psp_freshness_imported_check CHECK ((imported_through IS NULL) = (imported_from IS NULL))
);
COMMENT ON TABLE billing.psp_freshness IS 'What OpenRails has read of each PSP, the evidence its known-through is derived from: the last provider read that succeeded, the failure of the reads since, the latest import''s evidence instant, and the stale episode (stale_since) during which nothing infers from the PSP''s silence. A PSP with no row has never been read, imported or found unreadable.';
COMMENT ON COLUMN billing.psp_freshness.read_at IS 'The last provider read of the PSP that succeeded.';
COMMENT ON COLUMN billing.psp_freshness.failing_since IS 'The first failed read since read_at; NULL while reads succeed.';
COMMENT ON COLUMN billing.psp_freshness.failed_at IS 'The last failed read; a stale PSP is tried again an hour after it.';
COMMENT ON COLUMN billing.psp_freshness.failure IS 'Why its reads fail: not_configured (no credentials to read with), credentials_refused (the provider refused them) or unreachable (the provider did not answer).';
COMMENT ON COLUMN billing.psp_freshness.imported_through IS 'The evidence instant of the latest import naming the PSP; imported_from says how it was found.';
COMMENT ON COLUMN billing.psp_freshness.stale_since IS 'When the PSP''s record stopped being complete through now; NULL while it is. The overdue detector and the passes that infer from absence skip its subscriptions until a catch-up read clears it.';
COMMENT ON COLUMN billing.psp_freshness.notified_at IS 'When the stale episode''s psp.stale event and alert were queued, once it reached warning or critical; its end then queues psp.recovered.';
COMMENT ON COLUMN billing.psp_freshness.imported_from IS 'How imported_through was found: as_of, an import''s own evidence instant; latest_record, for an import that recorded none, the latest event the provider reported of what it brought (a subscription''s start or a payment): complete through at least it.';
COMMENT ON COLUMN billing.psp_freshness.catch_up IS 'What the last catch-up read found in the gap: from, through, and the renewals paid, failed, canceled and still unconfirmed.';

CREATE INDEX psp_freshness_stale_idx ON billing.psp_freshness (merchant_id, psp_id)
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
    amount text CHECK (amount IS NULL OR amount ~ '^[0-9]+(\.[0-9]+)?$'),
    currency text CHECK (currency IS NULL OR currency ~ '^[A-Z][A-Z0-9]{2,9}$'),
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
    CONSTRAINT provider_catalog_objects_text_check CHECK ((product_ref IS NULL OR product_ref <> '') AND (name IS NULL OR name <> '')),
    CONSTRAINT provider_catalog_objects_interval_check CHECK (billing_interval_hours IS NULL OR billing_interval_months IS NULL),
    CONSTRAINT provider_catalog_objects_interval_positive_check CHECK (
        (billing_interval_hours IS NULL OR billing_interval_hours > 0)
        AND (billing_interval_months IS NULL OR billing_interval_months > 0)
    )
);
COMMENT ON TABLE billing.provider_catalog_objects IS 'What a PSP''s catalog says, as OpenRails last observed it: Stripe products and prices (active or not) and NMI plans (prices). Provider truth only, never written by a person: pulls, webhooks and by-id reads upsert it, the latest observation winning. amount is the decimal major-unit amount the provider states; currency is NULL where the provider names none (NMI). deleted_at is set only when a by-id read finds the object gone. A provider price is mapped by a provider price bound to it.';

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
COMMENT ON TABLE billing.operation_log IS 'Operations history: each phase of each provider operation OpenRails ran (attempting before the provider call, then its result or a hold), and an operator''s approval or cancel of one waiting; who wanted it and where it was sent. Attempting and result entries are written ahead, on their own, and never rolled back; a hold, an approval or a cancel commits with the intent''s transition. Append-only: update and truncate are refused, and a delete is refused unless retention or a merchant purge makes it (billing.guard_operation_log_delete). Retention: rows are deleted 25 months (761 days) after occurred_at.';
COMMENT ON COLUMN billing.operation_log.actor IS 'Who wanted the operation: staff:<invoker>, customer:<invoker>, provider:<rail>, or system.';
COMMENT ON COLUMN billing.operation_log.object_id IS 'The provider intent''s id; an entry whose intent was never recorded names itself.';
COMMENT ON COLUMN billing.operation_log.changes IS 'Version 1: the intent type (kind), attempt, origin, executor, idempotency key, the outcome''s scrubbed reason, a hold''s reason_code and scrubbed evidence. Never credentials, card data or provider bodies.';
COMMENT ON COLUMN billing.operation_log.operation_id IS 'The provider intent the entry belongs to; kept after retention deletes the intent.';
COMMENT ON COLUMN billing.operation_log.psp_id IS 'The PSP the operation was sent to. Required unless it was sent to a custodian (operation_log_addressed_check).';
COMMENT ON COLUMN billing.operation_log.custodian_id IS 'The custodian the operation was sent to, for custodian-addressed intents.';
COMMENT ON COLUMN billing.operation_log.subscription_id IS 'The subscription the operation acted on, for a subscription''s history.';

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
    expected_rows bigint CHECK (expected_rows IS NULL OR expected_rows >= 0),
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
        (kind IN ('prune', 'approval', 'merchant_purge', 'usage_discard') AND btrim(actor) <> ''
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
COMMENT ON TABLE billing.maintenance_runs IS 'Typed maintenance run headers: reversible destructive work, billing restore receipts and immutable purge inventories. Each kind has explicit columns and constraints; before-images remain in destructive_run_before_images. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.maintenance_runs.coverage IS 'The coverage proof authorizing a destructive run, retained unchanged for audit and undo.';
COMMENT ON COLUMN billing.maintenance_runs.expected_rows IS 'The operator-confirmed or planned affected row count.';
COMMENT ON COLUMN billing.maintenance_runs.inventory_manifest IS 'Purge row counts, secret names, and omitted resources. Not a backup and never an undo image.';
COMMENT ON COLUMN billing.maintenance_runs.run_class IS 'Derived from the immutable kind. Child foreign keys include it, so stamped rows, intents and before-images reference only destructive runs.';

CREATE INDEX maintenance_runs_kind_started_at_idx ON billing.maintenance_runs (merchant_id, kind, started_at DESC);
-- One receipt, on the maintenance ledger, protects the narrow
-- restore-only trigger suppression. An application-set GUC alone does nothing.
CREATE UNIQUE INDEX maintenance_runs_merchant_id_key ON billing.maintenance_runs (merchant_id)
    WHERE kind = 'billing_restore';

CREATE FUNCTION billing.guard_billing_restore_receipt() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $_$
DECLARE item record; occupied boolean;
BEGIN
    IF TG_OP='DELETE' THEN
        IF OLD.kind='billing_restore' THEN
            RAISE EXCEPTION 'billing restore receipts are immutable' USING ERRCODE='23514';
        END IF;
        RETURN OLD;
    END IF;
    IF NEW.kind<>'billing_restore' AND (TG_OP='INSERT' OR OLD.kind<>'billing_restore') THEN RETURN NEW; END IF;
    IF NEW.merchant_id IS DISTINCT FROM billing.current_merchant_id() THEN
        RAISE EXCEPTION 'billing restore merchant mismatch' USING ERRCODE='42501';
    END IF;
    -- The merchant row is the serialization point used by begin_billing_restore
    -- and by FK-backed first writes. No database-owner exemption or GUC-only
    -- permission can create a receipt for an occupied destination.
    PERFORM 1 FROM billing.merchants WHERE id=NEW.merchant_id AND status='active' AND deleted_at IS NULL FOR UPDATE;
    IF NOT FOUND THEN RAISE EXCEPTION 'billing restore merchant missing or inactive' USING ERRCODE='P0002'; END IF;
    IF TG_OP='INSERT' THEN
        IF NEW.status<>'running' OR NEW.finished_at IS NOT NULL OR NEW.summary IS NOT NULL THEN
            RAISE EXCEPTION 'billing restore receipts must begin running and unfinished' USING ERRCODE='23514';
        END IF;
        FOR item IN SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
            JOIN pg_attribute a ON a.attrelid=c.oid AND a.attname='merchant_id' AND NOT a.attisdropped
            WHERE n.nspname=TG_TABLE_SCHEMA AND c.relkind IN ('r','p')
              -- Every merchant-scoped table but the directory's own identity rows
              -- (former names, host claims); a test keeps this list complete.
              AND c.relname = ANY(ARRAY[
                  'access_report_lines',
                  'access_reports',
                  'balance_watches',
                  'bank_accounts',
                  'books_starts',
                  'carts',
                  'catalog_applications',
                  'catalog_field_owners',
                  'catalog_limits',
                  'catalog_meters',
                  'catalog_product_limits',
                  'catalog_rate_cards',
                  'credit_grant_events',
                  'credit_grants',
                  'credit_reversal_shares',
                  'custodians',
                  'customer_delinquency',
                  'customer_invoice_profiles',
                  'customer_limit_overrides',
                  'customer_low_balance_lines',
                  'customer_messages',
                  'customer_paid_totals',
                  'customers',
                  'dashboard_configs',
                  'destructive_actions',
                  'destructive_holds',
                  'destructive_run_before_images',
                  'disputes',
                  'eventlog_events',
                  'fraud_reports',
                  'grants',
                  'host_outbox',
                  'idempotency_keys',
                  'invoice_attempts',
                  'invoice_lines',
                  'invoices',
                  'lease_in_flight',
                  'leases',
                  'ledger_accounts',
                  'ledger_daily',
                  'ledger_rollup_pending',
                  'ledger_transfers',
                  'ledger_type_totals',
                  'ledger_units',
                  'limit_adjustments',
                  'limit_windows',
                  'maintenance_runs',
                  'mandates',
                  'merchant_leases',
                  'money_settings',
                  'mrr_movement_lines',
                  'mrr_movements',
                  'mrr_risk_cases',
                  'mrr_risk_episodes',
                  'nmi_bulk_checkpoints',
                  'notification_events',
                  'operation_log',
                  'owed_items',
                  'ownership_claims',
                  'payment_attempts',
                  'payment_method_versions',
                  'payment_methods',
                  'payments',
                  'price_keys',
                  'price_migrations',
                  'price_psp_bindings',
                  'prices',
                  'product_access',
                  'product_entitlements',
                  'products',
                  'provider_bills',
                  'provider_charge_attributions',
                  'provider_cycle_receipts',
                  'provider_intents',
                  'provider_listed_rebills',
                  'provider_schedules',
                  'psp_customers',
                  'psp_freshness',
                  'psp_reads',
                  'psp_refresh_watermarks',
                  'psps',
                  'rebill_cycles',
                  'reconciliation_findings',
                  'reported_attempts',
                  'revenue_schedules',
                  'running_charges',
                  'scheduled_changes',
                  'solana_pay_receipts',
                  'solana_pay_references',
                  'solana_subscriptions',
                  'stored_card_checks',
                  'stripe_fee_reads',
                  'stripe_payout_reads',
                  'subscription_billing_changes',
                  'subscription_cancellations',
                  'subscription_end_claims',
                  'subscription_mrr',
                  'subscription_paid_through_claims',
                  'subscription_status_transitions',
                  'subscription_verifications',
                  'subscriptions',
                  'unpriced_purchases',
                  'usage_card_prints',
                  'usage_pending',
                  'usage_receipts',
                  'usage_totals',
                  'webhook_events',
                  'webhook_health',
                  'webhook_health_daily']::text[])
        LOOP
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM %I.%I WHERE merchant_id=$1)',TG_TABLE_SCHEMA,item.relname)
                INTO occupied USING NEW.merchant_id;
            IF occupied THEN RAISE EXCEPTION 'billing restore destination is not empty: %',item.relname USING ERRCODE='55000'; END IF;
        END LOOP;
        IF EXISTS (SELECT 1 FROM billing.merchant_controls c WHERE c.merchant_id=NEW.merchant_id
            AND (c.destructive_armed OR c.first_pull_completed_at IS NOT NULL)) THEN
            RAISE EXCEPTION 'billing restore destination is not empty: merchant_controls' USING ERRCODE='55000';
        END IF;
    ELSE
        IF OLD.kind<>'billing_restore' OR NEW.kind<>'billing_restore'
           OR OLD.status<>'running' OR NEW.status<>'completed'
           OR NEW.finished_at IS NULL
           OR (to_jsonb(NEW)-ARRAY['status','finished_at','summary','run_class']) IS DISTINCT FROM (to_jsonb(OLD)-ARRAY['status','finished_at','summary','run_class'])
           OR NOT EXISTS (SELECT 1 FROM billing.maintenance_runs r WHERE r.id=OLD.id AND r.merchant_id=OLD.merchant_id
               AND r.xmin=pg_current_xact_id_if_assigned()::xid)
           OR OLD.id::text IS DISTINCT FROM current_setting('openrails.billing_restore_id',true)
           OR NEW.summary->>'digest' IS NULL OR NEW.summary->>'digest' !~ '^[0-9a-f]{64}$'
           OR jsonb_typeof(NEW.summary->'rows') IS DISTINCT FROM 'number'
           OR (NEW.summary->>'rows')::numeric < 0
           OR (NEW.summary->>'rows')::numeric <> trunc((NEW.summary->>'rows')::numeric) THEN
            RAISE EXCEPTION 'invalid billing restore receipts transition' USING ERRCODE='23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$_$;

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

CREATE TRIGGER guard_billing_restore_receipt BEFORE INSERT OR DELETE OR UPDATE ON billing.maintenance_runs
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_restore_receipt();
CREATE TRIGGER immutable_maintenance_run_facts BEFORE UPDATE ON billing.maintenance_runs
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('finished_at', 'status', 'summary', 'affected', 'reversed_at', 'reversed_by', 'note', 'run_class');
CREATE TRIGGER immutable_maintenance_runs_delete BEFORE DELETE ON billing.maintenance_runs
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_maintenance_runs_truncate BEFORE TRUNCATE ON billing.maintenance_runs
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE CONSTRAINT TRIGGER require_finished_billing_restore AFTER INSERT OR UPDATE ON billing.maintenance_runs DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION billing.require_finished_billing_restore();

CREATE FUNCTION billing.begin_billing_restore(p_merchant uuid) RETURNS uuid
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE receipt uuid;
BEGIN
    IF p_merchant IS DISTINCT FROM billing.current_merchant_id() THEN
        RAISE EXCEPTION 'billing restore merchant mismatch' USING ERRCODE='42501';
    END IF;
    PERFORM 1 FROM billing.merchants WHERE id=p_merchant AND status='active' AND deleted_at IS NULL FOR UPDATE;
    IF NOT FOUND THEN RAISE EXCEPTION 'billing restore merchant missing or inactive' USING ERRCODE='P0002'; END IF;
    SELECT id INTO receipt FROM billing.maintenance_runs WHERE merchant_id=p_merchant AND kind='billing_restore' AND status='completed';
    IF receipt IS NOT NULL THEN RETURN receipt; END IF;
    INSERT INTO billing.maintenance_runs(merchant_id,kind,actor) VALUES(p_merchant,'billing_restore','merchantarchive') RETURNING id INTO receipt;
    PERFORM set_config('openrails.billing_restore_id',receipt::text,true);
    RETURN receipt;
END;
$$;
REVOKE ALL ON FUNCTION billing.begin_billing_restore(p_merchant uuid) FROM PUBLIC;

CREATE FUNCTION billing.billing_restore_active(p_merchant uuid) RETURNS boolean
LANGUAGE plpgsql STABLE SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF p_merchant IS DISTINCT FROM billing.current_merchant_id() THEN RETURN false; END IF;
    RETURN EXISTS (SELECT 1 FROM billing.maintenance_runs r
        WHERE r.merchant_id=p_merchant AND r.kind='billing_restore' AND r.status='running'
        AND r.id::text=current_setting('openrails.billing_restore_id',true)
        AND r.xmin=pg_current_xact_id_if_assigned()::xid);
END;
$$;
REVOKE ALL ON FUNCTION billing.billing_restore_active(p_merchant uuid) FROM PUBLIC;

CREATE FUNCTION billing.finish_billing_restore(p_merchant uuid, p_digest text, p_rows bigint) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $_$
BEGIN
    IF NOT billing.billing_restore_active(p_merchant) OR p_digest IS NULL OR p_rows IS NULL OR p_digest !~ '^[0-9a-f]{64}$' OR p_rows<0 THEN
        RAISE EXCEPTION 'invalid billing restore finalization' USING ERRCODE='23514';
    END IF;
    SET CONSTRAINTS billing.ledger_rollups_settle IMMEDIATE;
    SET CONSTRAINTS billing.credit_grants_require_books IMMEDIATE;
    UPDATE billing.maintenance_runs SET status='completed',finished_at=now(),summary=jsonb_build_object('digest',p_digest,'rows',p_rows)
        WHERE merchant_id=p_merchant AND kind='billing_restore' AND id::text=current_setting('openrails.billing_restore_id',true);
END;
$_$;
REVOKE ALL ON FUNCTION billing.finish_billing_restore(p_merchant uuid, p_digest text, p_rows bigint) FROM PUBLIC;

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
    CONSTRAINT destructive_run_before_images_table_check CHECK (table_name IN ('subscriptions', 'entitlements', 'product_access'))
);
COMMENT ON TABLE billing.destructive_run_before_images IS 'The row as it stood immediately before a destructive run updated it, so the run can be reversed. A soft-delete stamp reverses deletes; this reverses updates. One image per (run, table, row), pinned to exactly one run. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.destructive_run_before_images.before IS 'to_jsonb(row) verbatim, captured server-side inside the run. Complete evidence; the restore reads an explicit typed column projection out of it rather than rewriting the whole row.';
COMMENT ON COLUMN billing.destructive_run_before_images.restored_at IS 'When the reverse replayed this image. NULL after a completed reversal means the image was captured as evidence but deliberately never replayed: entitlement rows are RECOMPUTED from the append-only grant log by Converge, never restored. Restoring one directly could make it disagree with its grant, which recomputation cannot.';
COMMENT ON COLUMN billing.destructive_run_before_images.after_lifecycle_rev IS 'The subscription''s lifecycle_rev right after the run''s write. The reverse restores the row only while lifecycle_rev still equals it; NULL (an access image, or a write the run never sealed) is never restored.';

CREATE UNIQUE INDEX destructive_run_before_images_identity_key ON billing.destructive_run_before_images (merchant_id, destructive_run_id, table_name, row_id);
COMMENT ON INDEX billing.destructive_run_before_images_identity_key IS 'Merchant-led. One image per (run, table, row) WITHIN a merchant — the second capture inside a run is the run''s own later write, not the state it inherited, and must never displace the first (the capture is ON CONFLICT DO NOTHING for that reason). Also serves the by-run reads of the reverse, so no separate (merchant_id, destructive_run_id) index is kept.';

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
    kind text NOT NULL,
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
    state text NOT NULL,
    started_at timestamptz,
    finished_at timestamptz,
    completion_sequence bigint,
    result text CHECK (result <> '' AND octet_length(result) <= 2048),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT destructive_actions_admission_sequence_key UNIQUE (admission_sequence),
    CHECK (kind IN ('refund', 'cancel_subscription', 'delete_payment_method', 'block_payment_method', 'revoke_credit', 'revoke_access', 'waive_order', 'mark_uncollectible', 'catalog_change', 'configuration_change', 'erase_contact')),
    CONSTRAINT destructive_actions_lifecycle_check CHECK (
        (state = 'reserved' AND started_at IS NULL AND finished_at IS NULL)
        OR (state IN ('started', 'uncertain') AND started_at IS NOT NULL AND finished_at IS NULL)
        OR (state = 'succeeded' AND started_at IS NOT NULL AND finished_at IS NOT NULL AND completion_sequence IS NOT NULL)
        OR (state = 'no_effect' AND finished_at IS NOT NULL)
    ),
    CHECK (state IN ('reserved', 'started', 'succeeded', 'no_effect', 'uncertain'))
);
COMMENT ON TABLE billing.destructive_actions IS 'Admitted destructive command audit, immutable authority and admission facts with explicit outcome; not a counter or request-body store. Proven no-effect retries create another immutable attempt. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.destructive_actions.origin IS 'staff: a staff or application actor, counted and held. host: the embedded host''s own in-process work, audited but never counted or held. automation: named autonomous work on its own budget.';

CREATE INDEX destructive_actions_actor_recent_idx ON billing.destructive_actions (actor_key, GREATEST(admitted_at, finished_at)) INCLUDE (units)
    WHERE state = 'succeeded' AND origin = 'staff';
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
CREATE INDEX destructive_actions_merchant_recent_idx ON billing.destructive_actions (merchant_id, origin, GREATEST(admitted_at, finished_at)) INCLUDE (units)
    WHERE state = 'succeeded';
CREATE INDEX destructive_actions_pending_idx ON billing.destructive_actions (merchant_id, actor_key) INCLUDE (units)
    WHERE state IN ('reserved', 'started', 'uncertain');
CREATE INDEX destructive_actions_pending_target_idx ON billing.destructive_actions (merchant_id, target, actor_issuer, actor_id, request_digest)
    WHERE state IN ('reserved', 'started', 'uncertain');
CREATE INDEX destructive_actions_recent_idx ON billing.destructive_actions (GREATEST(admitted_at, finished_at)) INCLUDE (units)
    WHERE state = 'succeeded' AND origin = 'staff';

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
    scope text NOT NULL CHECK (scope IN ('actor', 'merchant', 'deployment', 'erasure')),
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
        (cleared_at IS NULL AND clear_through_sequence IS NULL AND cleared_by_issuer IS NULL AND cleared_by_id IS NULL AND clear_reason IS NULL)
        OR (cleared_at IS NOT NULL AND clear_through_sequence IS NOT NULL AND clear_through_sequence >= 0 AND cleared_by_issuer IS NOT NULL AND btrim(cleared_by_issuer) <> '' AND cleared_by_id IS NOT NULL AND btrim(cleared_by_id) <> '' AND clear_reason IS NOT NULL AND btrim(clear_reason) <> '' AND (cleared_by_issuer IS DISTINCT FROM actor_issuer OR cleared_by_id IS DISTINCT FROM actor_id))
    )
);
COMMENT ON TABLE billing.destructive_holds IS 'Deployment-authoritative destructive incident episodes. Merchant_id identifies only the triggering tenant; actor/deployment holds span tenants. An audited clear ends one episode, never an ordinary finding resolution. Retention: permanent, never pruned.';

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

-- The NOT NULL constraints keep the names of the table's first spelling.
CREATE TABLE billing.customer_destructive_reservations (
    merchant_id uuid CONSTRAINT user_destructive_reservations_merchant_id_not_null NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    customer_id uuid CONSTRAINT user_destructive_reservations_customer_id_not_null NOT NULL,
    action_key text CONSTRAINT user_destructive_reservations_action_key_not_null NOT NULL CHECK (action_key <> '' AND octet_length(action_key) <= 512),
    kind text CONSTRAINT user_destructive_reservations_kind_not_null NOT NULL CHECK (kind IN ('delete_payment_method', 'cancel_subscription')),
    reserved_at timestamptz CONSTRAINT user_destructive_reservations_reserved_at_not_null NOT NULL,
    PRIMARY KEY (merchant_id, action_key)
);
COMMENT ON TABLE billing.customer_destructive_reservations IS 'Merchant-global customer card-delete and soft-cancel rolling-hour/day rate reservations. No actor can obtain a separate budget. customer_id is an opaque identity and deliberately has no cascading customer FK. The canonical operation/card/subscription remains authoritative after pruning. Retention: rows are deleted 24 hours after reserved_at.';

CREATE INDEX customer_destructive_reservations_expiry_idx ON billing.customer_destructive_reservations (reserved_at, merchant_id, action_key);
CREATE INDEX customer_destructive_reservations_window_idx ON billing.customer_destructive_reservations (merchant_id, reserved_at) INCLUDE (customer_id);

-- ---------------------------------------------------------------------------
-- Customers
-- ---------------------------------------------------------------------------

CREATE TABLE billing.customers (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    issuer text CHECK (issuer IS NULL OR (issuer = btrim(issuer) AND issuer <> '')),
    created_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    billing_policy text CHECK (billing_policy <> ''),
    signed_in_at timestamptz,
    PRIMARY KEY (merchant_id, id)
);
COMMENT ON TABLE billing.customers IS 'OpenRails payable identity: (merchant_id, issuer, id), id being the issuer''s stable UUID subject. A credential of another issuer never acts on the row.';
COMMENT ON COLUMN billing.customers.issuer IS 'The trusted issuer whose subject id is, fixed when the row is created; NULL is the host''s own users (its native issuer).';
COMMENT ON COLUMN billing.customers.billing_policy IS 'The billing policy staff assigned this customer, by its name in the merchant''s settings; NULL follows the tier, then the default.';
COMMENT ON COLUMN billing.customers.signed_in_at IS 'When the customer first signed in here with a credential its issuer gave it: never a merchant''s assertion, a pay URL or a host''s mapping. NULL until then. A standalone server names a customer from its own accounts only once it is set. An archive never carries it.';

CREATE INDEX customers_billing_policy_idx ON billing.customers (merchant_id, billing_policy)
    WHERE billing_policy IS NOT NULL;
CREATE INDEX customers_id_idx ON billing.customers (id, merchant_id);

CREATE TABLE billing.customer_contacts (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    email text,
    display_name text,
    user_name text,
    active boolean,
    provisioned_at timestamptz,
    directory_updated_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id),
    CONSTRAINT customer_contacts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CHECK (email IS NULL OR (email = btrim(email) AND email <> '' AND octet_length(email) <= 320)),
    CHECK (
        display_name IS NULL
        OR (display_name = btrim(display_name) AND display_name <> '' AND octet_length(display_name) <= 256)
    ),
    CHECK (user_name IS NULL OR (user_name = btrim(user_name) AND user_name <> '' AND octet_length(user_name) <= 256))
);
COMMENT ON TABLE billing.customer_contacts IS 'A customer''s contact as the merchant''s directory last reported it, when OpenRails is not embedded beside that directory: pushed over SCIM, or recorded from a verified access token''s claims. Newest wins by directory_updated_at. Erasure keeps the row without its values, so an older report cannot restore them.';
COMMENT ON COLUMN billing.customer_contacts.active IS 'SCIM active, shown and never enforced: the host''s auth decides who signs in. NULL when no SCIM client reported it.';
COMMENT ON COLUMN billing.customer_contacts.provisioned_at IS 'When a SCIM client created this User (its meta.created); NULL when no SCIM client holds it: claims alone recorded it, or it was deleted.';
COMMENT ON COLUMN billing.customer_contacts.directory_updated_at IS 'When the directory last changed these values, as it reported (a SCIM resource''s meta.lastModified, a token''s updated_at claim), else when OpenRails received a SCIM write. NULL when claims without updated_at recorded it: any dated report replaces it. An older report is ignored.';
COMMENT ON COLUMN billing.customer_contacts.updated_at IS 'When OpenRails last wrote the contact: its SCIM meta.lastModified, the customer read''s synced_at.';

CREATE INDEX customer_contacts_email_idx ON billing.customer_contacts (merchant_id, lower(email))
    WHERE email IS NOT NULL;
CREATE INDEX customer_contacts_provisioned_idx ON billing.customer_contacts (merchant_id, provisioned_at, customer_id)
    WHERE provisioned_at IS NOT NULL;
CREATE UNIQUE INDEX customer_contacts_user_name_key ON billing.customer_contacts (merchant_id, lower(user_name))
    WHERE provisioned_at IS NOT NULL;

CREATE TABLE billing.customer_invoice_profiles (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    net_terms_days integer NOT NULL,
    collection_method text NOT NULL,
    po_number text,
    tax jsonb NOT NULL,
    billing_contacts jsonb NOT NULL,
    memo text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id),
    CONSTRAINT customer_invoice_profiles_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT customer_invoice_profiles_net_terms_check CHECK (net_terms_days >= 0),
    CHECK (collection_method IN ('charge_automatically', 'send_invoice'))
);
COMMENT ON TABLE billing.customer_invoice_profiles IS 'Per-payer enterprise invoicing profile: net-N terms, collection method (charge_automatically | send_invoice for manual remittance) and document fields (PO, tax, contacts) snapshotted onto invoices at finalize.';

CREATE TABLE billing.customer_delinquency (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    state text NOT NULL CHECK (state IN ('current', 'grace', 'delinquent')),
    overdue_started_at timestamptz,
    entered_at timestamptz NOT NULL,
    overdue_amount bigint NOT NULL,
    overdue_invoices bigint NOT NULL,
    transition_seq bigint NOT NULL,
    evaluated_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    next_evaluation_at timestamptz,
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT customer_delinquency_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT customer_delinquency_overdue_started_at_check CHECK (
        (state = 'current' AND overdue_started_at IS NULL)
        OR (state <> 'current' AND overdue_started_at IS NOT NULL)
    ),
    CONSTRAINT customer_delinquency_amount_check CHECK (overdue_amount >= 0 AND overdue_invoices >= 0)
);
COMMENT ON TABLE billing.customer_delinquency IS 'Per-(merchant, payer, currency) arrears delinquency state: current -> grace -> delinquent, derived from overdue open usage invoices against the merchant''s declared grace window and amount floor. Evaluated when a usage invoice of the payer changes and at next_evaluation_at; a payer with an open usage invoice has a row. A projection of invoice truth; only the transition watermarks (entered_at, transition_seq) are not recomputable. Delinquency NEVER revokes an entitlement: it refuses new spend at admission and emits a host_outbox signal; the operator owns the shutoff.';
COMMENT ON COLUMN billing.customer_delinquency.overdue_started_at IS 'The oldest overdue due_at behind this state — the clock the grace window is measured on, not the moment we noticed.';
COMMENT ON COLUMN billing.customer_delinquency.transition_seq IS 'Bumped only when state changes; the idempotency coordinate of the emitted host_outbox row.';
COMMENT ON COLUMN billing.customer_delinquency.next_evaluation_at IS 'The next instant time alone changes this payer''s delinquency in the currency: a usage invoice falling due or its grace window running out. Null: only a change to its usage invoices or policy does.';

CREATE INDEX customer_delinquency_customer_id_currency_idx ON billing.customer_delinquency (merchant_id, customer_id, currency)
    WHERE state <> 'current';
CREATE INDEX customer_delinquency_due_idx ON billing.customer_delinquency (next_evaluation_at, merchant_id, customer_id, currency)
    WHERE next_evaluation_at IS NOT NULL;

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
COMMENT ON TABLE billing.psp_customers IS 'A customer''s customer object at one PSP. Two PSPs on one rail hold independent mappings.';
COMMENT ON COLUMN billing.psp_customers.remote_customer_ref IS 'The PSP''s own customer id (Stripe cus_). Unique only within the PSP that minted it.';

CREATE UNIQUE INDEX psp_customers_customer_id_psp_id_key ON billing.psp_customers (merchant_id, customer_id, psp_id);
CREATE UNIQUE INDEX psp_customers_psp_id_remote_customer_ref_key ON billing.psp_customers (merchant_id, psp_id, remote_customer_ref);

-- ---------------------------------------------------------------------------
-- Catalog
-- ---------------------------------------------------------------------------

CREATE FUNCTION billing.assign_object_revision() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' THEN
        NEW.revision := COALESCE(NEW.revision, 1);
    ELSIF NEW.revision IS DISTINCT FROM OLD.revision
       OR (to_jsonb(NEW)-ARRAY['updated_at','revision']) IS DISTINCT FROM (to_jsonb(OLD)-ARRAY['updated_at','revision']) THEN
        NEW.revision := OLD.revision + 1;
    ELSE
        NEW.revision := OLD.revision;
    END IF;
    RETURN NEW;
END $$;

-- Individual services acquire the merchant lock first. This trigger also
-- fences direct imports and module writes, keeping them visible to application CAS.
CREATE FUNCTION billing.catalog_authored_write() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE mid uuid;
BEGIN
    IF TG_OP='UPDATE' AND NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
    IF TG_OP='DELETE' THEN mid := OLD.merchant_id; ELSE mid := NEW.merchant_id; END IF;
    IF current_setting('openrails.catalog_batch_merchant_id',true) IS DISTINCT FROM mid::text
        AND NOT (mid::text = ANY(string_to_array(COALESCE(current_setting('openrails.catalog_revision_merchant_ids',true),''),','))) THEN
        -- A writer that did not lock the merchant first (a direct import or a
        -- module write) may already hold a child-row lock. Rather than wait
        -- behind a merchant-first transaction while holding it, it is refused
        -- with a retryable serialization conflict instead of deadlocking.
        BEGIN
            PERFORM id FROM billing.merchants WHERE id=mid FOR NO KEY UPDATE NOWAIT;
        EXCEPTION WHEN lock_not_available THEN
            RAISE EXCEPTION 'concurrent catalog authoring; retry the transaction' USING ERRCODE='40001';
        END;
        UPDATE billing.merchants SET catalog_revision=catalog_revision+1 WHERE id=mid;
        PERFORM set_config('openrails.catalog_revision_merchant_ids',concat_ws(',',NULLIF(current_setting('openrails.catalog_revision_merchant_ids',true),''),mid::text),true);
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
END $$;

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
    revision bigint NOT NULL CHECK (revision >= 1),
    credit_grant jsonb,
    ownership text CHECK (ownership IN ('unique', 'consumable', 'extend')),
    deleted_at timestamptz,
    required_entitlements text[] COLLATE "C" NOT NULL DEFAULT '{}',
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT products_key_key UNIQUE (merchant_id, key),
    CONSTRAINT products_deleted_archived_check CHECK (deleted_at IS NULL OR archived),
    CONSTRAINT products_credit_grant_object CHECK (
        credit_grant IS NULL
        OR (jsonb_typeof(credit_grant) = 'object' AND COALESCE(((credit_grant ->> 'currency') ~ '^[A-Z0-9]{3,12}$'), false) AND COALESCE((((credit_grant ->> 'expires_after_days'))::integer BETWEEN 1 AND 36500), false) AND ((COALESCE((((credit_grant ->> 'amount'))::bigint > 0), false) AND NOT (COALESCE(((credit_grant ->> 'from_payment'))::boolean, false))) OR (NOT (credit_grant ? 'amount') AND COALESCE(((credit_grant ->> 'from_payment'))::boolean, false))))
    ),
    CHECK (cardinality(required_entitlements) <= 100 AND array_position(required_entitlements, NULL::text) IS NULL)
);
COMMENT ON TABLE billing.products IS 'Catalog products; retire with archived, never delete. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.products.tier_group IS 'Semantic group name for mutually-exclusive products (e.g., "premium"). NULL: in no group (an empty name is stored as NULL). Products in same group require upgrade/downgrade, not parallel ownership.';
COMMENT ON COLUMN billing.products.tier_rank IS 'Tier ranking within group. Higher = more premium. Used to determine upgrade (higher rank) vs downgrade (lower rank) direction.';
COMMENT ON COLUMN billing.products.revision IS 'Advances on every change to the product, its keys or its rate cards; never on a change to its prices.';
COMMENT ON COLUMN billing.products.credit_grant IS 'Purchased currency credit policy; accepted purchases freeze amount and expiry duration.';
COMMENT ON COLUMN billing.products.ownership IS 'unique (one live holding per customer, per tier group when set), consumable (units stack, quantity counts them) or extend (a later purchase starts when the current window ends). NULL derives it: consumable for a credit product, extend when every price is one-time with an access duration, unique otherwise.';
COMMENT ON COLUMN billing.products.deleted_at IS 'When the product was deleted: nothing referenced it. Reads leave it out; declaring its key again revives it.';
COMMENT ON COLUMN billing.products.required_entitlements IS 'Entitlement keys a customer must hold when ordering the product, in byte order; empty: anyone may buy it.';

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

-- Product identity cannot change underneath live billing or paid access.
-- The product UPDATE owns the row lock; subscription inserts and reactivations take
-- FOR SHARE on that same row before copying tier_group, serializing both orders.
CREATE FUNCTION billing.products_guard_tier_group() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.tier_group IS DISTINCT FROM OLD.tier_group AND EXISTS (
        SELECT 1 FROM billing.subscriptions s
        WHERE s.merchant_id = OLD.merchant_id AND s.product_id = OLD.id
          AND s.deleted_at IS NULL
          AND s.status IN ('active', 'pending', 'past_due', 'awaiting_method', 'unverified')
          AND (EXISTS (
                SELECT 1 FROM billing.scheduled_changes c
                WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.status = 'scheduled')
            OR EXISTS (
                SELECT 1 FROM billing.provider_intents i
                WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
                  AND i.intent_type IN ('nmi_upgrade', 'stripe_tier_change', 'initial_membership')
                  AND i.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')))
    ) THEN
        RAISE EXCEPTION 'product tier group cannot change while a live subscription has a plan change in flight'
            USING ERRCODE = '23514', CONSTRAINT = 'products_live_subscription_tier_group';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION billing.products_propagate_tier_group() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.tier_group IS DISTINCT FROM OLD.tier_group THEN
        UPDATE billing.subscriptions SET tier_group = NEW.tier_group
        WHERE merchant_id = NEW.merchant_id AND product_id = NEW.id AND deleted_at IS NULL;
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER catalog_authored_product BEFORE INSERT OR DELETE OR UPDATE ON billing.products
    FOR EACH ROW EXECUTE FUNCTION billing.catalog_authored_write();

CREATE TRIGGER immutable_product_identity BEFORE UPDATE ON billing.products
    FOR EACH ROW EXECUTE FUNCTION billing.guard_product_identity();
CREATE TRIGGER no_product_delete BEFORE DELETE ON billing.products
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER no_product_truncate BEFORE TRUNCATE ON billing.products
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER product_revision BEFORE INSERT OR UPDATE ON billing.products
    FOR EACH ROW EXECUTE FUNCTION billing.assign_object_revision();
CREATE TRIGGER trg_products_guard_tier_group BEFORE UPDATE OF tier_group ON billing.products
    FOR EACH ROW EXECUTE FUNCTION billing.products_guard_tier_group();
CREATE TRIGGER trg_products_propagate_tier_group AFTER UPDATE OF tier_group ON billing.products
    FOR EACH ROW EXECUTE FUNCTION billing.products_propagate_tier_group();

CREATE TABLE billing.product_entitlements (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    product_id uuid NOT NULL,
    entitlement text COLLATE "C" NOT NULL,
    added_at timestamptz NOT NULL,
    removed_at timestamptz,
    added_by text NOT NULL CHECK (octet_length(added_by) BETWEEN 1 AND 255),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT product_entitlements_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CHECK (octet_length(entitlement) BETWEEN 1 AND 256 AND btrim(entitlement) <> ''),
    CONSTRAINT product_entitlements_window_check CHECK (removed_at IS NULL OR removed_at >= added_at)
);
COMMENT ON TABLE billing.product_entitlements IS 'The entitlement keys each product grants, with valid-time history: a key holds for [added_at, removed_at). Holders derive their keys from these rows at check time. Rows are never deleted; removal closes a row. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.product_entitlements.added_at IS 'When the key started being granted. Keys that predate this history (migrated or restored from older archives) hold from 0001-01-01.';
COMMENT ON COLUMN billing.product_entitlements.removed_at IS 'When the key stopped being granted; equal to added_at for a key added and removed at the same instant.';
COMMENT ON COLUMN billing.product_entitlements.added_by IS 'Who added the key: a catalog application id (sha256:...), an operator, or migration.';

CREATE INDEX product_entitlements_entitlement_idx ON billing.product_entitlements (merchant_id, entitlement) INCLUDE (product_id, added_at, removed_at);
COMMENT ON INDEX billing.product_entitlements_entitlement_idx IS 'The products granting a key: exact checks, reverse lookups and ReplaceEntitlements.';
CREATE UNIQUE INDEX product_entitlements_live_key ON billing.product_entitlements (merchant_id, product_id, entitlement)
    WHERE removed_at IS NULL;
CREATE INDEX product_entitlements_product_idx ON billing.product_entitlements (merchant_id, product_id, entitlement, added_at) INCLUDE (removed_at);
COMMENT ON INDEX billing.product_entitlements_product_idx IS 'One product''s keys in byte order: prefix reads probe it once per held product.';

CREATE FUNCTION billing.catalog_authored_entitlements() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE mid uuid;
BEGIN
    FOR mid IN SELECT DISTINCT merchant_id FROM changed LOOP
        IF current_setting('openrails.catalog_batch_merchant_id',true) IS DISTINCT FROM mid::text
        AND NOT (mid::text = ANY(string_to_array(COALESCE(current_setting('openrails.catalog_revision_merchant_ids',true),''),','))) THEN
            BEGIN
                PERFORM id FROM billing.merchants WHERE id=mid FOR NO KEY UPDATE NOWAIT;
            EXCEPTION WHEN lock_not_available THEN
                RAISE EXCEPTION 'concurrent catalog authoring; retry the transaction' USING ERRCODE='40001';
            END;
            UPDATE billing.merchants SET catalog_revision=catalog_revision+1 WHERE id=mid;
            PERFORM set_config('openrails.catalog_revision_merchant_ids',concat_ws(',',NULLIF(current_setting('openrails.catalog_revision_merchant_ids',true),''),mid::text),true);
        END IF;
    END LOOP;
    RETURN NULL;
END $$;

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

CREATE TRIGGER catalog_authored_entitlements_insert AFTER INSERT ON billing.product_entitlements REFERENCING NEW TABLE AS changed
    FOR EACH STATEMENT EXECUTE FUNCTION billing.catalog_authored_entitlements();
CREATE TRIGGER catalog_authored_entitlements_update AFTER UPDATE ON billing.product_entitlements REFERENCING NEW TABLE AS changed
    FOR EACH STATEMENT EXECUTE FUNCTION billing.catalog_authored_entitlements();
CREATE TRIGGER immutable_product_entitlement_history BEFORE DELETE OR UPDATE ON billing.product_entitlements
    FOR EACH ROW EXECUTE FUNCTION billing.guard_product_entitlement_history();
CREATE TRIGGER immutable_product_entitlement_history_truncate BEFORE TRUNCATE ON billing.product_entitlements
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE FUNCTION billing.escape_price_key(key text) RETURNS text
LANGUAGE plpgsql IMMUTABLE STRICT SET search_path TO 'pg_catalog' AS $$
DECLARE
    bytes bytea := convert_to(key, 'UTF8');
    result text := '';
    value integer;
BEGIN
    FOR i IN 0..length(bytes)-1 LOOP
        value := get_byte(bytes, i);
        IF value BETWEEN 65 AND 90 OR value BETWEEN 97 AND 122 OR value BETWEEN 48 AND 57 OR value IN (45, 46, 95, 126) THEN
            result := result || chr(value);
        ELSE
            result := result || '%' || upper(lpad(to_hex(value), 2, '0'));
        END IF;
    END LOOP;
    RETURN result;
END;
$$;

CREATE TABLE billing.prices (
    id uuid NOT NULL DEFAULT uuidv7(),
    product_id uuid NOT NULL,
    amount bigint NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    archived boolean NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    access_duration_hours integer,
    trial_unit_amount bigint,
    trial_duration_hours integer,
    key text NOT NULL,
    revision bigint NOT NULL,
    customer_amount jsonb,
    billing_interval_hours integer,
    quantity jsonb,
    deleted_at timestamptz,
    public_id text NOT NULL,
    provider_owned boolean NOT NULL DEFAULT false,
    provider_psp_id uuid,
    provider_snapshot jsonb,
    billing_interval_months integer,
    provider_access_default boolean NOT NULL DEFAULT false,
    sell_via text[],
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT prices_id_product_id_key UNIQUE (merchant_id, id, product_id),
    CONSTRAINT prices_product_amount_window_key UNIQUE NULLS NOT DISTINCT (merchant_id, product_id, key, amount, currency, access_duration_hours, billing_interval_hours, trial_unit_amount, trial_duration_hours, customer_amount, billing_interval_months, provider_access_default, quantity),
    CONSTRAINT prices_product_key_revision_key UNIQUE (merchant_id, product_id, key, revision),
    CONSTRAINT prices_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT prices_provider_psp_fkey FOREIGN KEY (merchant_id, provider_psp_id) REFERENCES billing.psps (merchant_id, id),
    CONSTRAINT prices_amount_nonneg_check CHECK (amount >= 0),
    CONSTRAINT prices_customer_amount_terms CHECK (
        customer_amount IS NULL
        OR (jsonb_typeof(customer_amount) = 'object' AND amount = 0 AND billing_interval_hours IS NULL AND access_duration_hours IS NULL AND trial_unit_amount IS NULL AND trial_duration_hours IS NULL AND customer_amount ? 'min_amount' AND customer_amount ? 'max_amount' AND COALESCE((((customer_amount ->> 'min_amount'))::bigint > 0), false) AND COALESCE((((customer_amount ->> 'max_amount'))::bigint >= ((customer_amount ->> 'min_amount'))::bigint), false))
    ),
    CONSTRAINT prices_deleted_archived_check CHECK (deleted_at IS NULL OR archived),
    CONSTRAINT prices_access_duration_positive_check CHECK (access_duration_hours IS NULL OR access_duration_hours > 0),
    CONSTRAINT prices_provider_access_default_check CHECK (NOT provider_access_default OR (provider_owned AND access_duration_hours IS NULL)),
    CONSTRAINT prices_trial_amount_nonneg_check CHECK (trial_unit_amount IS NULL OR trial_unit_amount >= 0),
    CONSTRAINT prices_trial_both_or_neither_check CHECK ((trial_unit_amount IS NULL) = (trial_duration_hours IS NULL)),
    CONSTRAINT prices_trial_needs_billing_interval_check CHECK (trial_unit_amount IS NULL OR billing_interval_hours IS NOT NULL),
    CONSTRAINT prices_trial_period_positive_check CHECK (trial_duration_hours IS NULL OR trial_duration_hours > 0),
    CONSTRAINT prices_key_nonempty_check CHECK (btrim(key) <> ''),
    CONSTRAINT prices_revision_nonnegative CHECK (revision >= 0),
    CONSTRAINT prices_quantity_terms CHECK (
        quantity IS NULL
        OR (jsonb_typeof(quantity) = 'object' AND billing_interval_hours IS NOT NULL AND customer_amount IS NULL AND quantity ? 'min' AND quantity ? 'max' AND COALESCE((((quantity ->> 'min'))::integer >= 1), false) AND COALESCE((((quantity ->> 'max'))::integer >= ((quantity ->> 'min'))::integer AND ((quantity ->> 'max'))::integer <= 10000), false))
    ),
    CONSTRAINT prices_billing_interval_positive_check CHECK (billing_interval_hours IS NULL OR billing_interval_hours > 0),
    CONSTRAINT prices_calendar_cadence_check CHECK (
        billing_interval_months IS NULL
        OR (billing_interval_hours IS NULL AND customer_amount IS NULL AND billing_interval_months BETWEEN 1 AND 1200)
    ),
    CONSTRAINT prices_provider_snapshot_check CHECK (
        (provider_psp_id IS NULL AND provider_snapshot IS NULL AND NOT provider_owned)
        OR (provider_owned AND provider_psp_id IS NOT NULL AND provider_snapshot IS NOT NULL AND jsonb_typeof(provider_snapshot) = 'object' AND COALESCE(((provider_snapshot ->> 'psp_id') = provider_psp_id::text), false))
    ),
    CONSTRAINT prices_sell_via_check CHECK (
        sell_via IS NULL
        OR (NOT provider_owned AND cardinality(sell_via) > 0 AND sell_via <@ ARRAY['card', 'solana'])
    )
);
COMMENT ON TABLE billing.prices IS 'Immutable financial price versions; retire with archived, never delete. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.prices.amount IS 'Price amount in row currency micros (1 major unit = 1,000,000).';
COMMENT ON COLUMN billing.prices.access_duration_hours IS 'Access granted by each purchase in hours; NULL means no scheduled expiry, independently of billing cadence.';
COMMENT ON COLUMN billing.prices.trial_unit_amount IS 'Optional first-phase price (micros); 0 = free trial; NULL = no trial.';
COMMENT ON COLUMN billing.prices.trial_duration_hours IS 'Optional trial first-phase length in HOURS; NULL = no trial.';
COMMENT ON COLUMN billing.prices.key IS 'Product-local handle for an immutable price version chain. One live row per (merchant_id, product_id, key); archived versions retain their key and product.';
COMMENT ON COLUMN billing.prices.customer_amount IS 'Immutable inclusive customer-selected deposit bounds in currency micros; NULL means fixed amount.';
COMMENT ON COLUMN billing.prices.billing_interval_hours IS 'Recurring billing cadence in hours; NULL means one-time. Recurring subscriptions bill until canceled.';
COMMENT ON COLUMN billing.prices.quantity IS 'Seat bounds {min, max} of a recurring price sold per seat; amount is per seat. NULL: the price has no quantity.';
COMMENT ON COLUMN billing.prices.deleted_at IS 'When the price was deleted, with its product or its key: nothing referenced it. Reads leave it out; declaring the same terms again revives it.';
COMMENT ON COLUMN billing.prices.public_id IS 'Public immutable ID product-key:price-key:v1. Percent-encoded keys; financial versions start at one. UUID id remains a private foreign key.';
COMMENT ON COLUMN billing.prices.provider_owned IS 'A provider owns and runs the price: its one price_psp_bindings row names the PSP and the provider object, whose terms this row caches. False: ours, bound only to the Solana plans OpenRails published for it.';
COMMENT ON COLUMN billing.prices.provider_snapshot IS 'Immutable provider object and native cadence accepted for this price version; retained even when its normalized lookup binding moves to a newer version.';
COMMENT ON COLUMN billing.prices.billing_interval_months IS 'Calendar-month cadence, independent of fixed hours. Own subscriptions retain their original UTC calendar anchor in accepted agreements; provider-owned subscriptions retain provider-observed periods.';
COMMENT ON COLUMN billing.prices.provider_access_default IS 'Access ends at the verified provider service-period end. False retains the explicit hourly access duration, including all pre-split accepted terms.';
COMMENT ON COLUMN billing.prices.sell_via IS 'The methods one of our prices sells through: card (the merchant''s card vault and charge PSPs) and solana. NULL: every method the merchant has. Settable like archived; it is not a term.';

CREATE INDEX prices_archived_created_at_id_idx ON billing.prices (merchant_id, archived, created_at DESC, id DESC);
CREATE INDEX prices_created_at_id_idx ON billing.prices (merchant_id, created_at DESC, id DESC);
CREATE UNIQUE INDEX prices_key_key ON billing.prices (merchant_id, product_id, key) WHERE NOT archived;
CREATE INDEX prices_public_id_idx ON billing.prices (merchant_id, sha256(public_id::bytea));

CREATE FUNCTION billing.assign_price_public_id() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing' AS $$
DECLARE product_key text;
BEGIN
    SELECT key INTO STRICT product_key FROM billing.products
    WHERE merchant_id = NEW.merchant_id AND id = NEW.product_id;
    NEW.public_id := billing.escape_price_key(product_key) || ':'
        || billing.escape_price_key(NEW.key) || ':v' || (NEW.revision + 1)::text;
    RETURN NEW;
END;
$$;

CREATE FUNCTION billing.assign_price_revision() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.revision IS NULL THEN
        SELECT COALESCE(MAX(revision) + 1, 0) INTO NEW.revision FROM billing.prices
        WHERE merchant_id=NEW.merchant_id AND product_id=NEW.product_id AND key=NEW.key;
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION billing.step_price_key() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP='UPDATE' AND (to_jsonb(NEW)-ARRAY['updated_at']) IS NOT DISTINCT FROM (to_jsonb(OLD)-ARRAY['updated_at']) THEN
        RETURN NULL;
    END IF;
    INSERT INTO billing.price_keys AS k (merchant_id, product_id, key, revision)
    VALUES (NEW.merchant_id, NEW.product_id, NEW.key, 1)
    ON CONFLICT (merchant_id, product_id, key) DO UPDATE SET revision = k.revision + 1, updated_at = now();
    RETURN NULL;
END $$;

CREATE TRIGGER catalog_authored_price BEFORE INSERT OR DELETE OR UPDATE ON billing.prices
    FOR EACH ROW EXECUTE FUNCTION billing.catalog_authored_write();

CREATE TRIGGER immutable_price_terms BEFORE DELETE OR UPDATE ON billing.prices
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('archived', 'updated_at', 'deleted_at', 'sell_via');
CREATE TRIGGER no_price_truncate BEFORE TRUNCATE ON billing.prices
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER price_key_revision AFTER INSERT OR UPDATE ON billing.prices
    FOR EACH ROW EXECUTE FUNCTION billing.step_price_key();
CREATE TRIGGER price_revision BEFORE INSERT ON billing.prices
    FOR EACH ROW EXECUTE FUNCTION billing.assign_price_revision();
CREATE TRIGGER price_z_public_id BEFORE INSERT ON billing.prices
    FOR EACH ROW EXECUTE FUNCTION billing.assign_price_public_id();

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
COMMENT ON TABLE billing.price_keys IS 'One row per price key of a product: its revision advances on every change to any of its versions or their PSP links. Written only by the prices and price_psp_bindings triggers, which rebuild it on restore.';

-- Account identity owns provider price objects. Labels live only on psps.
CREATE TABLE billing.price_psp_bindings (
    merchant_id uuid NOT NULL,
    price_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    plan_id text,
    price_ref text,
    recurring_billing_option_id text,
    plan_pda text,
    flex_id text,
    configuration jsonb NOT NULL,
    PRIMARY KEY (merchant_id, price_id, psp_id),
    CONSTRAINT price_psp_bindings_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT price_psp_bindings_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT price_psp_bindings_plan_ref_nonempty_check CHECK (plan_id IS NULL OR btrim(plan_id) <> ''),
    CONSTRAINT price_psp_bindings_price_ref_nonempty_check CHECK (price_ref IS NULL OR btrim(price_ref) <> ''),
    CONSTRAINT price_psp_bindings_configuration_identity_check CHECK (NOT (configuration ?| ARRAY['psp_id', 'rail', 'plan_id', 'price_id', 'recurring_billing_option_id', 'plan_pda', 'flex_id'])),
    CONSTRAINT price_psp_bindings_configuration_object_check CHECK (jsonb_typeof(configuration) = 'object')
);
COMMENT ON TABLE billing.price_psp_bindings IS 'A price''s objects at its PSPs: the one provider object a provider price mirrors, or the Solana plans OpenRails published for one of ours. Each rail uses its own reference column.';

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

CREATE FUNCTION billing.guard_price_binding_owner() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE owned boolean; binding_rail text;
BEGIN
    SELECT p.provider_owned INTO owned FROM billing.prices p WHERE p.merchant_id = NEW.merchant_id AND p.id = NEW.price_id FOR UPDATE;
    SELECT s.rail INTO binding_rail FROM billing.psps s WHERE s.merchant_id = NEW.merchant_id AND s.id = NEW.psp_id;
    IF owned IS DISTINCT FROM (binding_rail IN ('nmi', 'stripe', 'ccbill')) THEN
        RAISE EXCEPTION 'price % cannot bind a % object: our prices bind only Solana plans, provider prices only their provider''s object', NEW.price_id, binding_rail USING ERRCODE = '23514';
    END IF;
    IF owned AND EXISTS (SELECT 1 FROM billing.price_psp_bindings b WHERE b.merchant_id = NEW.merchant_id AND b.price_id = NEW.price_id AND b.psp_id <> NEW.psp_id) THEN
        RAISE EXCEPTION 'provider price % binds one PSP', NEW.price_id USING ERRCODE = '23514';
    END IF;
    IF owned AND (NEW.plan_pda IS NOT NULL
        OR (binding_rail = 'nmi' AND (NEW.plan_id IS NULL OR NEW.price_ref IS NOT NULL OR NEW.flex_id IS NOT NULL OR NEW.recurring_billing_option_id IS NOT NULL))
        OR (binding_rail = 'stripe' AND (NEW.price_ref IS NULL OR NEW.plan_id IS NOT NULL OR NEW.flex_id IS NOT NULL OR NEW.recurring_billing_option_id IS NOT NULL))
        OR (binding_rail = 'ccbill' AND (NEW.plan_id IS NOT NULL OR NEW.price_ref IS NOT NULL OR (NEW.flex_id IS NULL AND NEW.recurring_billing_option_id IS NULL)))) THEN
        RAISE EXCEPTION 'provider price % must name its provider object on %', NEW.price_id, binding_rail USING ERRCODE = '23514';
    END IF;
    IF NOT owned AND (NEW.price_ref IS NOT NULL OR NEW.flex_id IS NOT NULL OR NEW.recurring_billing_option_id IS NOT NULL OR (NEW.plan_id IS NOT NULL AND NEW.plan_pda IS NULL)) THEN
        RAISE EXCEPTION 'our price % binds only a published Solana plan', NEW.price_id USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;

CREATE FUNCTION billing.step_price_key_binding() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE binding billing.price_psp_bindings%ROWTYPE;
BEGIN
    IF TG_OP='UPDATE' AND NEW IS NOT DISTINCT FROM OLD THEN
        RETURN NULL;
    END IF;
    IF TG_OP='DELETE' THEN binding := OLD; ELSE binding := NEW; END IF;
    UPDATE billing.price_keys k SET revision = k.revision + 1, updated_at = now()
      FROM billing.prices p
     WHERE p.merchant_id = binding.merchant_id AND p.id = binding.price_id
       AND k.merchant_id = p.merchant_id AND k.product_id = p.product_id AND k.key = p.key;
    RETURN NULL;
END $$;

CREATE TRIGGER catalog_authored_binding BEFORE INSERT OR DELETE OR UPDATE ON billing.price_psp_bindings
    FOR EACH ROW EXECUTE FUNCTION billing.catalog_authored_write();
CREATE TRIGGER price_binding_owner BEFORE INSERT OR UPDATE ON billing.price_psp_bindings
    FOR EACH ROW EXECUTE FUNCTION billing.guard_price_binding_owner();
CREATE TRIGGER price_key_binding_revision AFTER INSERT OR DELETE OR UPDATE ON billing.price_psp_bindings
    FOR EACH ROW EXECUTE FUNCTION billing.step_price_key_binding();

CREATE TABLE billing.price_migrations (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    from_price_id uuid,
    from_product_id uuid,
    from_price_key text CHECK (from_price_key <> ''),
    to_price_id uuid NOT NULL,
    effective_at timestamptz NOT NULL,
    fallback_policy text NOT NULL,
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
    CHECK (fallback_policy IN ('keep_grandfathered', 'cancel_at_period_end')),
    CONSTRAINT price_migrations_counts_check CHECK (subscriptions_matched >= 0 AND subscriptions_skipped BETWEEN 0 AND subscriptions_matched)
);
COMMENT ON TABLE billing.price_migrations IS 'One move of subscribers from a price (from_price_id), or from every version of a price key but the target (from_product_id, from_price_key), to to_price_id at each subscription''s first renewal on or after effective_at. Matched and skipped are facts of creation (a skipped subscription gets no scheduled change); progress is counted from the scheduled_changes that carry price_migration_id. Its command settles when its last move resolves. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.price_migrations.fallback_policy IS 'The operator''s choice for subscriptions whose provider cannot be moved from OpenRails (CCBill, Solana, an unreachable NMI schedule): keep_grandfathered leaves them on the old price; cancel_at_period_end records that they should end, which OpenRails does not do.';
COMMENT ON COLUMN billing.price_migrations.canceled_at IS 'When its still-scheduled changes were canceled; a canceled migration is never re-driven.';
COMMENT ON COLUMN billing.price_migrations.destructive_action_id IS 'Original admitted cohort action; unresolved scheduled or blocked changes retain its reservation.';

CREATE INDEX price_migrations_created_at_id_idx ON billing.price_migrations (merchant_id, created_at DESC, id DESC);
CREATE UNIQUE INDEX price_migrations_destructive_action_key ON billing.price_migrations (merchant_id, destructive_action_id)
    WHERE destructive_action_id IS NOT NULL;
CREATE INDEX price_migrations_from_key_created_at_id_idx ON billing.price_migrations (merchant_id, from_product_id, from_price_key, created_at DESC, id DESC)
    WHERE from_price_key IS NOT NULL;
CREATE INDEX price_migrations_from_price_id_idx ON billing.price_migrations (merchant_id, from_price_id)
    WHERE from_price_id IS NOT NULL;
CREATE INDEX price_migrations_to_price_id_idx ON billing.price_migrations (merchant_id, to_price_id);

CREATE TABLE billing.catalog_meters (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    key text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    event_type text,
    value_property text,
    aggregation text,
    unit text,
    group_by jsonb NOT NULL,
    revision bigint NOT NULL CHECK (revision >= 1),
    PRIMARY KEY (merchant_id, key),
    CONSTRAINT catalog_meters_key_nonempty_check CHECK (btrim(key) <> ''),
    CHECK (aggregation IS NULL OR aggregation IN ('sum', 'count', 'max', 'min', 'unique_count', 'latest'))
);
COMMENT ON TABLE billing.catalog_meters IS 'Billing meter registry. Meters are billed-later usage streams, distinct from usage limits.';
COMMENT ON COLUMN billing.catalog_meters.event_type IS 'Usage event type for rate-card meters; defaults to key when omitted.';
COMMENT ON COLUMN billing.catalog_meters.value_property IS 'JSON/dimension property carrying the numeric quantity to aggregate.';
COMMENT ON COLUMN billing.catalog_meters.aggregation IS 'Aggregation mode for rate-card meters.';
COMMENT ON COLUMN billing.catalog_meters.group_by IS 'Dimension name -> event metadata/dimension property mapping for matrix pricing.';
COMMENT ON COLUMN billing.catalog_meters.revision IS 'Advances on every change to the meter or its rate card.';

CREATE INDEX catalog_meters_event_type_idx ON billing.catalog_meters (merchant_id, COALESCE(NULLIF(event_type, ''::text), key));

CREATE TRIGGER catalog_authored_meter BEFORE INSERT OR DELETE OR UPDATE ON billing.catalog_meters
    FOR EACH ROW EXECUTE FUNCTION billing.catalog_authored_write();
CREATE TRIGGER catalog_meter_revision BEFORE INSERT OR UPDATE ON billing.catalog_meters
    FOR EACH ROW EXECUTE FUNCTION billing.assign_object_revision();

CREATE TABLE billing.catalog_rate_cards (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    product_id uuid NOT NULL,
    ordinal integer NOT NULL,
    meter_key text,
    payment_term text CHECK (payment_term IN ('in_advance', 'in_arrears')),
    filter jsonb NOT NULL,
    allowance jsonb,
    price jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT catalog_rate_cards_meter_key_fkey FOREIGN KEY (merchant_id, meter_key) REFERENCES billing.catalog_meters (merchant_id, key) ON DELETE RESTRICT,
    CONSTRAINT catalog_rate_cards_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT catalog_rate_cards_ordinal_positive_check CHECK (ordinal >= 1),
    CONSTRAINT catalog_rate_cards_payment_term_metered_check CHECK ((meter_key IS NULL) = (payment_term IS NOT NULL))
);
COMMENT ON TABLE billing.catalog_rate_cards IS 'Rate cards: product usage and flat prices expressed as charge-model JSON. The only metered-pricing engine.';
COMMENT ON COLUMN billing.catalog_rate_cards.payment_term IS 'When a flat fee is collected; null for a metered card, whose charges are posted when usage is recorded.';

CREATE UNIQUE INDEX catalog_rate_cards_meter_key_key ON billing.catalog_rate_cards (merchant_id, meter_key)
    WHERE meter_key IS NOT NULL;
CREATE UNIQUE INDEX catalog_rate_cards_product_id_ordinal_key ON billing.catalog_rate_cards (merchant_id, product_id, ordinal);

CREATE TRIGGER catalog_authored_rate_card BEFORE INSERT OR DELETE OR UPDATE ON billing.catalog_rate_cards
    FOR EACH ROW EXECUTE FUNCTION billing.catalog_authored_write();

CREATE TABLE billing.catalog_limits (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    key text NOT NULL CHECK (key ~ '^[a-z][a-z0-9_-]{0,63}$' AND key <> 'balance'),
    unit text NOT NULL CHECK (unit ~ '^[a-z][a-z0-9_]{0,63}$' OR unit ~ '^[A-Z0-9]{3,12}$'),
    reset_kind text NOT NULL CHECK (reset_kind IN ('fixed', 'billing_period', 'session', 'rolling', 'rate', 'lifetime')),
    window_seconds integer CHECK (window_seconds BETWEEN 1 AND 31622400),
    reset_anchor text CHECK (reset_anchor IN ('subscription', 'first_use')),
    overrun text NOT NULL CHECK (overrun IN ('require_estimate', 'admit_while_positive')),
    revision bigint NOT NULL CHECK (revision >= 1),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    counts jsonb NOT NULL,
    PRIMARY KEY (merchant_id, key),
    CONSTRAINT catalog_limits_window_check CHECK ((window_seconds IS NOT NULL) = (reset_kind IN ('fixed', 'session', 'rolling', 'rate'))),
    CONSTRAINT catalog_limits_anchor_check CHECK ((reset_anchor IS NOT NULL) = (reset_kind = 'fixed')),
    CONSTRAINT catalog_limits_counts_check CHECK (jsonb_typeof(counts) = 'array'),
    CONSTRAINT catalog_limits_currency_counts_check CHECK (unit ~ '^[a-z]' OR counts = '[]'::jsonb)
);
COMMENT ON TABLE billing.catalog_limits IS 'Usage limits the merchant declares: what a limit counts (its unit and counts), when its window resets, and how a request that crosses it is admitted. Capacity comes from products (catalog_product_limits) or a customer override. The built-in limit balance is never declared.';
COMMENT ON COLUMN billing.catalog_limits.unit IS 'A named unit (lowercase) or a currency code. A currency limit counts the rated amount and has no counts.';
COMMENT ON COLUMN billing.catalog_limits.window_seconds IS 'The window of a fixed, session, rolling or rate limit; null for billing_period and lifetime.';
COMMENT ON COLUMN billing.catalog_limits.reset_anchor IS 'What a fixed window tiles from: the customer''s subscription or its first use; null for every other reset.';
COMMENT ON COLUMN billing.catalog_limits.revision IS 'Advances on every change to the limit.';
COMMENT ON COLUMN billing.catalog_limits.counts IS 'How usage counts toward the limit: each count (meter, weight, per, filter) adds an event''s quantity × weight ÷ per, rounded half up, in declaration order.';

CREATE TRIGGER catalog_authored_limit BEFORE INSERT OR DELETE OR UPDATE ON billing.catalog_limits
    FOR EACH ROW EXECUTE FUNCTION billing.catalog_authored_write();
CREATE TRIGGER catalog_limit_revision BEFORE INSERT OR UPDATE ON billing.catalog_limits
    FOR EACH ROW EXECUTE FUNCTION billing.assign_object_revision();

CREATE TABLE billing.catalog_product_limits (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    product_id uuid NOT NULL,
    limit_key text NOT NULL,
    capacity bigint NOT NULL CHECK (capacity >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, product_id, limit_key),
    CONSTRAINT catalog_product_limits_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT catalog_product_limits_limit_key_fkey FOREIGN KEY (merchant_id, limit_key) REFERENCES billing.catalog_limits (merchant_id, key) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.catalog_product_limits IS 'The capacity a product gives a limit in each window. A customer''s capacity is the sum over its live products, unless an override replaces it.';

CREATE INDEX catalog_product_limits_limit_key_idx ON billing.catalog_product_limits (merchant_id, limit_key);

CREATE TRIGGER catalog_authored_product_limit BEFORE INSERT OR DELETE OR UPDATE ON billing.catalog_product_limits
    FOR EACH ROW EXECUTE FUNCTION billing.catalog_authored_write();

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
COMMENT ON TABLE billing.catalog_applications IS 'Permanent compact replay receipts, retained and restored with the merchant billing book; never expire by HTTP idempotency TTL. Retention: permanent, never pruned.';

CREATE INDEX catalog_applications_merchant_hash_idx ON billing.catalog_applications (merchant_id, request_sha256, applied_revision DESC);

CREATE FUNCTION billing.guard_catalog_application_receipt() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
 RAISE EXCEPTION 'catalog application receipts are immutable' USING ERRCODE='23514';
END $$;

CREATE TRIGGER immutable_catalog_application_receipt BEFORE DELETE OR UPDATE ON billing.catalog_applications
    FOR EACH ROW EXECUTE FUNCTION billing.guard_catalog_application_receipt();

CREATE TABLE billing.catalog_field_owners (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    object text NOT NULL CHECK (object IN ('product', 'price', 'meter', 'limit')),
    key text NOT NULL CHECK (key <> '' AND octet_length(key) <= 255),
    price_key text NOT NULL,
    field text NOT NULL,
    manager text NOT NULL CHECK (manager IN ('apply', 'edit')),
    actor text NOT NULL CHECK (actor <> '' AND octet_length(actor) <= 255),
    set_at timestamptz NOT NULL,
    PRIMARY KEY (merchant_id, object, key, price_key, field, manager),
    CONSTRAINT catalog_field_owners_field_check CHECK (
        (object = 'product' AND field IN ('display_name', 'description', 'tier_group', 'tier_rank', 'archived', 'ownership', 'entitlements', 'required_entitlements', 'credit_grant', 'rate_cards', 'limits'))
        OR (object = 'price' AND field IN ('currency', 'unit_amount', 'access_duration_hours', 'billing_interval_hours', 'billing_interval_months', 'provider_access_default', 'trial_unit_amount', 'trial_duration_hours', 'customer_amount', 'quantity', 'archived', 'sell_via', 'provider'))
        OR (object = 'meter' AND field IN ('event_type', 'value_property', 'aggregation', 'unit', 'group_by'))
        OR (object = 'limit' AND field IN ('unit', 'reset', 'overrun', 'counts'))
    ),
    CONSTRAINT catalog_field_owners_price_key_check CHECK ((object = 'price') = (price_key <> '') AND octet_length(price_key) <= 255)
);
COMMENT ON TABLE billing.catalog_field_owners IS 'Which manager set each catalog field: apply (a catalog document) or edit (an individual edit), and who and when. Both own a field set to an equal value. A document skips an object whose field it names an edit set differently.';
COMMENT ON COLUMN billing.catalog_field_owners.key IS 'The product, meter or limit key; a price''s product key.';
COMMENT ON COLUMN billing.catalog_field_owners.price_key IS 'A price''s key; empty for a product, meter or limit.';
COMMENT ON COLUMN billing.catalog_field_owners.actor IS 'apply: the document''s application id; edit: the signed-in user, or api.';

-- ---------------------------------------------------------------------------
-- Payment methods
-- ---------------------------------------------------------------------------

CREATE TABLE billing.payment_methods (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    rail text NOT NULL,
    psp_id uuid,
    custodian text NOT NULL,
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
    network_token_status text,
    network_token_par text CHECK (network_token_par <> ''),
    charge_via text NOT NULL CHECK (charge_via IN ('pan_proxy', 'network_token')),
    park_reason text CHECK (park_reason <> ''),
    parked_at timestamptz,
    account_updater_checked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    status text NOT NULL,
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
    CHECK (custodian IN ('psp', 'basis_theory', 'hyperswitch', 'platform')),
    CONSTRAINT payment_methods_custodian_identity_check CHECK ((custodian = 'psp') = (custodian_id IS NULL)),
    CONSTRAINT payment_methods_card_expiry_pair_check CHECK ((card_exp_month IS NULL) = (card_exp_year IS NULL)),
    CHECK (network_token_status IN ('active', 'inactive', 'suspended', 'deleted')),
    CONSTRAINT payment_methods_setup_ref_check CHECK ((status = 'requires_action') = (setup_ref IS NOT NULL) AND setup_ref <> ''),
    CHECK (status IN ('requires_action', 'active', 'closed', 'replaced', 'removed', 'disputed'))
);
COMMENT ON TABLE billing.payment_methods IS 'The card account a customer chose, held at one PSP or custodian. Its card is the latest of its payment_method_versions; its issuer may reissue it under the same method.';
COMMENT ON COLUMN billing.payment_methods.rail IS 'Rail the instrument is charged on: nmi or stripe.';
COMMENT ON COLUMN billing.payment_methods.psp_id IS 'The PSP that holds the instrument when custodian = psp. NULL for a card a third-party custodian holds: routing picks the PSP for each charge.';
COMMENT ON COLUMN billing.payment_methods.custodian IS 'Who holds the instrument: psp (the processor itself), basis_theory or hyperswitch (the merchant''s third-party vault), or platform (the deployment''s platform vault, in the merchant''s partition); a vault proxies the card to the processor at charge time.';
COMMENT ON COLUMN billing.payment_methods.rail_customer_ref IS 'Customer-scope rail handle (NMI customer_vault_id, one per card); empty when the customer scope lives in psp_customers (Stripe).';
COMMENT ON COLUMN billing.payment_methods.rail_method_ref IS 'Instrument-scope handle: NMI billing_id, Stripe pm_, or the custodian token.';
COMMENT ON COLUMN billing.payment_methods.card_brand IS 'Card brand as the provider or custodian reports it.';
COMMENT ON COLUMN billing.payment_methods.card_last4 IS 'Last four digits of the card number.';
COMMENT ON COLUMN billing.payment_methods.card_exp_month IS 'Expiry month, 1-12; the card is valid through the end of that month.';
COMMENT ON COLUMN billing.payment_methods.card_exp_year IS 'Four-digit expiry year.';
COMMENT ON COLUMN billing.payment_methods.metadata IS 'Billing details the customer entered with the card.';
COMMENT ON COLUMN billing.payment_methods.fingerprint IS 'The holder''s fingerprint of the card''s current number; earlier numbers'' are in payment_method_versions.';
COMMENT ON COLUMN billing.payment_methods.network_token_id IS 'Custodian network token id; empty when none is provisioned.';
COMMENT ON COLUMN billing.payment_methods.network_token_status IS 'Network token lifecycle status; empty when none is provisioned.';
COMMENT ON COLUMN billing.payment_methods.network_token_par IS 'Payment account reference from network token provisioning.';
COMMENT ON COLUMN billing.payment_methods.charge_via IS 'How a custodian card reaches the processor: pan_proxy or network_token.';
COMMENT ON COLUMN billing.payment_methods.park_reason IS 'Non-empty while the method cannot be charged for a holder-side reason (a deletion in flight, a custody token gone): charges fail loudly and nothing is canceled because of it.';
COMMENT ON COLUMN billing.payment_methods.parked_at IS 'When the instrument was parked; NULL when it is not.';
COMMENT ON COLUMN billing.payment_methods.account_updater_checked_at IS 'When the card''s vault last answered an account-updater request for it; NULL when never.';
COMMENT ON COLUMN billing.payment_methods.status IS 'requires_action (being saved: the customer completes the bank''s authentication, setup_ref); active; closed (the bank closed the account); replaced (another method took its place, replaced_by_id); removed; disputed (a charge to it was charged back: it is never charged again). The last four are final.';
COMMENT ON COLUMN billing.payment_methods.replaced_by_id IS 'The method that replaced this one, when status is replaced.';
COMMENT ON COLUMN billing.payment_methods.contact_cardholder_at IS 'When the issuer last asked for the cardholder to be contacted; cleared by the next change to the card.';
COMMENT ON COLUMN billing.payment_methods.setup_ref IS 'The provider''s setup awaiting the customer (a Stripe SetupIntent) while status is requires_action.';
COMMENT ON COLUMN billing.payment_methods.capture IS 'Private accepted custodian card-save binding, encrypted SDK authorization until completion, then token hash and canonical method identity. Never payment authority.';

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

CREATE FUNCTION billing.release_inactive_default() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF OLD.status = 'active' AND NEW.status <> 'active' THEN
        UPDATE billing.money_settings SET default_payment_method_id = NULL, updated_at = now()
        WHERE merchant_id = NEW.merchant_id AND customer_id = NEW.customer_id AND default_payment_method_id = NEW.id;
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER guard_payment_method_status BEFORE UPDATE OF status, replaced_by_id ON billing.payment_methods
    FOR EACH ROW EXECUTE FUNCTION billing.guard_payment_method_status();
CREATE TRIGGER release_inactive_default AFTER UPDATE OF status ON billing.payment_methods
    FOR EACH ROW EXECUTE FUNCTION billing.release_inactive_default();

CREATE TABLE billing.payment_method_versions (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    payment_method_id uuid NOT NULL,
    source text NOT NULL,
    kind text NOT NULL,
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
    network_token_status text,
    network_token_par text CHECK (network_token_par <> ''),
    effective_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT payment_method_versions_event_key UNIQUE (merchant_id, payment_method_id, source, event_ref),
    CONSTRAINT payment_method_versions_custodian_id_fkey FOREIGN KEY (merchant_id, custodian_id) REFERENCES billing.custodians (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT payment_method_versions_payment_method_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT payment_method_versions_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CHECK (source IN ('customer_save', 'customer_edit', 'stripe_updater', 'nmi_acu', 'basis_theory_updater', 'hyperswitch_updater', 'network_token', 'provider_read')),
    CHECK (kind IN ('saved', 'updated', 'brand_changed', 'closed', 'contact_cardholder')),
    CONSTRAINT payment_method_versions_holder_check CHECK ((psp_id IS NULL) <> (custodian_id IS NULL)),
    CONSTRAINT payment_method_versions_card_expiry_pair_check CHECK ((card_exp_month IS NULL) = (card_exp_year IS NULL)),
    CHECK (network_token_status IN ('active', 'inactive', 'suspended', 'deleted'))
);
COMMENT ON TABLE billing.payment_method_versions IS 'Append-only history of the card behind a payment method: one row per save, customer edit, updater or network change, closure or contact advice, with the card as its holder reported it at that version. Replays of one source event are one row. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.payment_method_versions.source IS 'Who reported the change: customer_save, customer_edit, stripe_updater, nmi_acu, basis_theory_updater, hyperswitch_updater, network_token or provider_read (OpenRails read the holder).';
COMMENT ON COLUMN billing.payment_method_versions.kind IS 'saved; updated (a new number, expiry, holder handle or network token, under the same brand); brand_changed; closed; contact_cardholder.';
COMMENT ON COLUMN billing.payment_method_versions.event_ref IS 'The source''s event, notice or operation; one row per method, source and event.';
COMMENT ON COLUMN billing.payment_method_versions.psp_id IS 'The PSP holding the card at this version, for a PSP-held card; with custodian_id, the scope of its fingerprint.';
COMMENT ON COLUMN billing.payment_method_versions.custodian_id IS 'The custodian holding the card at this version, for a custodian-held card.';
COMMENT ON COLUMN billing.payment_method_versions.fingerprint IS 'The holder''s fingerprint of the card number at this version; a reissued number has a new one.';
COMMENT ON COLUMN billing.payment_method_versions.network_token_par IS 'Payment account reference, where the holder reports one.';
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

CREATE FUNCTION billing.subscription_history_card_version() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE a jsonb;
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NEW; END IF;
    a := billing.subscription_history_attribution(NEW.merchant_id,NEW.id,'card_version',0);
    INSERT INTO billing.subscription_billing_changes
        (merchant_id,subscription_id,kind,decision,from_payment_method_id,to_payment_method_id,method_version_id,origin,actor,executor,operation_id)
    SELECT s.merchant_id,s.id,'card_version',NEW.kind,NEW.payment_method_id,NEW.payment_method_id,NEW.id,
        COALESCE(a->>'origin',NEW.source),a->>'actor',COALESCE(a->>'executor',NEW.source),(a->>'operation_id')::uuid
    FROM billing.subscriptions s
    WHERE s.merchant_id=NEW.merchant_id AND s.customer_id=NEW.customer_id
      AND billing.subscription_payment_method_id(s.merchant_id,s.customer_id,s.payment_method_id,s.price_id,s.rail,s.collection_policy)=NEW.payment_method_id
      AND s.deleted_at IS NULL AND s.status IN ('active','past_due','awaiting_method','unverified');
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_payment_method_version_update BEFORE UPDATE ON billing.payment_method_versions
    FOR EACH ROW EXECUTE FUNCTION billing.guard_payment_method_version_update();
CREATE TRIGGER trg_subscription_history_card_version AFTER INSERT ON billing.payment_method_versions
    FOR EACH ROW EXECUTE FUNCTION billing.subscription_history_card_version();

CREATE TABLE billing.stored_card_checks (
    merchant_id uuid NOT NULL,
    payment_method_id uuid NOT NULL,
    due_at timestamptz NOT NULL,
    PRIMARY KEY (merchant_id, payment_method_id),
    CONSTRAINT stored_card_checks_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.stored_card_checks IS 'When the ahead-of-renewal pass next looks at a card a vault must be asked about; -infinity after its renewals changed. Derived from subscriptions; deleted when nothing is due.';

CREATE INDEX stored_card_checks_due_at_idx ON billing.stored_card_checks (due_at);

CREATE FUNCTION billing.mark_stored_card_check(p_merchant uuid, p_method uuid) RETURNS void
LANGUAGE sql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
INSERT INTO billing.stored_card_checks (merchant_id, payment_method_id, due_at)
SELECT pm.merchant_id, pm.id, '-infinity' FROM billing.payment_methods pm
 WHERE pm.merchant_id = p_merchant AND pm.id = p_method
   AND pm.custodian IN ('basis_theory', 'platform') AND pm.status = 'active'
ON CONFLICT (merchant_id, payment_method_id) DO UPDATE SET due_at = '-infinity';
$$;

CREATE TABLE billing.money_settings (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    billing_mode text NOT NULL CHECK (billing_mode IN ('prepaid', 'arrears')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    tier text,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    credit_limit_amount bigint NOT NULL DEFAULT 0,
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
    CONSTRAINT money_settings_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT money_settings_credit_limit_amount_nonneg_check CHECK (credit_limit_amount >= 0)
);
COMMENT ON TABLE billing.money_settings IS 'Per-(merchant, customer, currency) spend policy and money-in config. Amount values use the row currency internal precision. Admission reads billing_mode + credit_limit_amount + the ledger balance; arrears owed exposure is derived from open invoices.';
COMMENT ON COLUMN billing.money_settings.currency IS 'System currency code (USD/EUR/JPY); the Go registry is the authority. Stablecoins and crypto tokens are payment assets, not account currencies.';
COMMENT ON COLUMN billing.money_settings.credit_limit_amount IS 'Admin-set arrears credit line in the row currency internal precision. 0 = no arrears capacity; prepaid balance may still be spent.';
COMMENT ON COLUMN billing.money_settings.default_payment_method_id IS 'The customer''s default card in this currency: it collects their invoices and pays every card subscription in the currency without a card of its own.';
COMMENT ON COLUMN billing.money_settings.collection_revoked_at IS 'When the customer revoked its collection agreement in the currency: from then admission spends only its balance, whatever billing_mode, until a new default card gives another.';
COMMENT ON COLUMN billing.money_settings.credit_limit_override IS 'False inherits the merchant usage-billing limit; true honors credit_limit_amount including zero.';
COMMENT ON COLUMN billing.money_settings.usage_billing_anchor IS 'Fixed monthly UTC anchor used for usage pricing and invoicing; threshold payments never alter it.';
COMMENT ON COLUMN billing.money_settings.usage_next_bill_at IS 'Next monthly usage bill date; null while nothing is pending, set again from the next accrual. A below-minimum balance advances it while its unbilled accruals carry forward.';
COMMENT ON COLUMN billing.money_settings.usage_due_at IS 'When the usage account is next checked: its next bill date, or now once spending crossed its threshold, an admission asked to collect or the merchant''s usage terms changed. Null: nothing is pending.';

CREATE INDEX money_settings_usage_due_at_idx ON billing.money_settings (usage_due_at, merchant_id, customer_id, currency)
    WHERE usage_due_at IS NOT NULL;

CREATE FUNCTION billing.default_card_marks_stored_card_check() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NEW.default_payment_method_id IS NOT NULL AND (TG_OP = 'INSERT' OR OLD.default_payment_method_id IS DISTINCT FROM NEW.default_payment_method_id) THEN
        PERFORM billing.mark_stored_card_check(NEW.merchant_id, NEW.default_payment_method_id);
    END IF;
    RETURN NULL;
END;
$$;

CREATE FUNCTION billing.subscription_history_default_card() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE a jsonb;
BEGIN
    a := billing.subscription_history_attribution(NEW.merchant_id,NEW.customer_id,'default:'||NEW.currency,0);
    PERFORM set_config('openrails.subscription_history','',true);
    IF billing.billing_restore_active(NEW.merchant_id) OR OLD.default_payment_method_id IS NOT DISTINCT FROM NEW.default_payment_method_id THEN RETURN NEW; END IF;
    INSERT INTO billing.subscription_billing_changes
        (merchant_id,subscription_id,kind,from_payment_method_id,to_payment_method_id,origin,actor,executor,operation_id)
    SELECT s.merchant_id,s.id,'default_card',OLD.default_payment_method_id,NEW.default_payment_method_id,
        a->>'origin',a->>'actor',a->>'executor',(a->>'operation_id')::uuid
    FROM billing.subscriptions s JOIN billing.prices p ON p.merchant_id=s.merchant_id AND p.id=s.price_id
    WHERE s.merchant_id=NEW.merchant_id AND s.customer_id=NEW.customer_id AND p.currency=NEW.currency
      AND s.payment_method_id IS NULL AND s.rail IN ('stripe','nmi') AND s.collection_policy IN ('engine','nmi_schedule')
      AND s.deleted_at IS NULL AND s.status IN ('active','past_due','awaiting_method','unverified');
    RETURN NEW;
END;
$$;

CREATE TRIGGER money_settings_mark_stored_card_check AFTER INSERT OR UPDATE OF default_payment_method_id ON billing.money_settings
    FOR EACH ROW EXECUTE FUNCTION billing.default_card_marks_stored_card_check();
CREATE TRIGGER trg_subscription_history_default AFTER UPDATE OF default_payment_method_id ON billing.money_settings
    FOR EACH ROW EXECUTE FUNCTION billing.subscription_history_default_card();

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
    facts_authority text NOT NULL DEFAULT 'provider' CHECK (facts_authority IN ('host', 'provider')),
    rail_subscription_key text GENERATED ALWAYS AS (billing.rail_subscription_key(rail, rail_subscription_id)) STORED,
    retry_advised_at timestamptz,
    checkout_invoice_id uuid,
    unverified_reason text,
    provider_ended_at timestamptz,
    first_seen_at timestamptz,
    last_seen_at timestamptz,
    provider_amount bigint,
    provider_currency text,
    provider_interval_months integer,
    provider_interval_hours integer,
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
    CONSTRAINT subscriptions_last_seen_check CHECK (last_seen_at IS NULL OR status = 'canceled' AND ended_at IS NULL),
    CONSTRAINT subscriptions_provider_terms_check CHECK (CASE
        WHEN provider_amount IS NULL THEN provider_currency IS NULL AND provider_interval_months IS NULL AND provider_interval_hours IS NULL
        ELSE provider_amount >= 0 AND provider_currency IS NOT NULL AND (provider_interval_months IS NULL) <> (provider_interval_hours IS NULL)
             AND COALESCE(provider_interval_months BETWEEN 1 AND 1200, true) AND COALESCE(provider_interval_hours > 0, true) END),
    CONSTRAINT subscriptions_resumed_case_check CHECK (resumed_at IS NULL OR status IN ('past_due', 'awaiting_method'))
);
COMMENT ON TABLE billing.subscriptions IS 'Core subscription records tracking user billing relationships';
COMMENT ON COLUMN billing.subscriptions.price_id IS 'What the subscription bills. NULL on a provider-run subscription its source did not know the price of: it adds no MRR until its provider''s record or a later book states the price.';
COMMENT ON COLUMN billing.subscriptions.product_id IS 'Denormalized product ID for efficient user+product lookups without joining prices';
COMMENT ON COLUMN billing.subscriptions.status IS 'Local lifecycle, answering one question: will we attempt to rebill? pending = not started; active/past_due/awaiting_method = yes; unverified = the provider must tell us; canceled = never again, with cancel_type saying why. Provider vocabulary is mapped onto this set at the boundary.';
COMMENT ON COLUMN billing.subscriptions.payment_method_id IS 'The subscription''s own card. NULL on a card subscription (NMI, or Stripe collected by OpenRails) follows its customer''s default card for the currency of its price.';
COMMENT ON COLUMN billing.subscriptions.canceled_at IS 'When the cancel was decided; NULL on a canceled subscription whose source did not record when (an import). ended_at is when its access ends or ended.';
COMMENT ON COLUMN billing.subscriptions.cancel_type IS 'Why a canceled subscription ended: user or merchant (a decided cancel), chargeback, expired (a failed payment: dunning spent, a non-recoverable decline, or a lapse), provider (its provider ended it, saying no more), abandoned (its first payment never completed), upgrade, or unknown (its source recorded the end, not why; a provider read refines it).';
COMMENT ON COLUMN billing.subscriptions.tier_group IS 'Copied from products.tier_group by trg_subscriptions_set_tier_group. Backs subscriptions_customer_id_tier_group_key: one live subscription per (customer, tier group). Regrouping is refused while the product has a live plan change.';
COMMENT ON COLUMN billing.subscriptions.deletion_scheduled_at IS 'Set while the provider schedule of a canceled subscription may still bill: from the local cancel until its stop intent verifies the schedule gone. Holds the customer''s product and tier-group slot. On NMI it is also when the deferred delete runs.';
COMMENT ON COLUMN billing.subscriptions.psp_id IS 'PSP that produced this remote subscription mirror row. Required.';
COMMENT ON COLUMN billing.subscriptions.deleted_at IS 'Soft delete: set, the row is invisible to every live read. Only `openrails prune` sets it, and `openrails undo-run` clears it.';
COMMENT ON COLUMN billing.subscriptions.access_duration_hours_snapshot IS 'Access duration accepted for the current paid phase in hours; NULL means no scheduled expiry. Retained independently of repricing.';
COMMENT ON COLUMN billing.subscriptions.quantity IS 'Seats of a per-seat price: renewals bill the unit price times this. NULL unless the price is sold per seat; only an engine-owned NMI or Stripe subscription has seats.';
COMMENT ON COLUMN billing.subscriptions.provider_access_default_snapshot IS 'The accepted access choice for this phase: verified provider service-period end, otherwise the explicit access_duration_hours_snapshot. Existing accepted windows are never inferred to be defaults.';
COMMENT ON COLUMN billing.subscriptions.facts_authority IS 'host: a host''s legacy book landed the row and may still converge it; provider: provider evidence owns it, and a host book skips it. Moves only from host to provider.';
COMMENT ON COLUMN billing.subscriptions.rail_subscription_key IS 'rail_subscription_id as an identity (billing.rail_subscription_key): every lookup by provider id matches it. A provider contact matching it spelled otherwise rewrites rail_subscription_id to the provider''s spelling.';
COMMENT ON COLUMN billing.subscriptions.retry_advised_at IS 'The earliest retry the network''s advice allowed, when that advice set the scheduled retry: at or past the next renewal it deferred every retry, and the case ends at grace_ends_at. NULL when the dunning policy set it.';
COMMENT ON COLUMN billing.subscriptions.checkout_invoice_id IS 'The checkout whose payment created the subscription; NULL for one bought before checkouts were recorded, imported or started at its provider.';
COMMENT ON COLUMN billing.subscriptions.unverified_reason IS 'Why an unverified subscription is: awaiting_provider (no read of its provider since it became unverified: our record is stale) or unconfirmed (its provider was read and could not tell). NULL unless unverified.';
COMMENT ON COLUMN billing.subscriptions.provider_ended_at IS 'When OpenRails ended the subscription at its provider ahead of its paid period''s end: a Stripe subscription canceled while not paid up, or found delinquent when its cancel is sent, is ended at once, which stops the retries of its open invoice. Set, the cancel is final; access still runs to ended_at. NULL otherwise.';
COMMENT ON COLUMN billing.subscriptions.started_at IS 'When it began; NULL when no source recorded it yet (an imported row awaiting its provider''s read).';
COMMENT ON COLUMN billing.subscriptions.current_period_starts_at IS 'When the current period began; NULL with current_period_ends_at set when no source recorded it (an import knows the paid-through, not the paid cycle''s start). Its cycle is its price''s.';
COMMENT ON COLUMN billing.subscriptions.ended_at IS 'When it ended or ends; NULL on a canceled row whose source recorded that it ended, not when (last_seen_at then bounds it).';
COMMENT ON COLUMN billing.subscriptions.first_seen_at IS 'Set only when started_at is NULL: the earliest evidence OpenRails holds that it had begun (a recorded charge of it, its cancel decision, its end). Readers of when it is known to exist take COALESCE(started_at, first_seen_at); nothing reads it as the start, and it moves no MRR.';
COMMENT ON COLUMN billing.subscriptions.last_seen_at IS 'Set exactly when a canceled row''s end is unknown: the latest evidence OpenRails holds that it was live (a charge attempt of it, its cancel decision, else when it was first seen). It grants nothing and adds no MRR or churn until its provider''s record or a later book dates the end.';
COMMENT ON COLUMN billing.subscriptions.provider_amount IS 'What the provider charges each cycle for all its seats, in provider_currency''s native units, as a read of the provider states it; NULL when no read stated terms (its price then values it). Set with provider_currency and one interval.';
COMMENT ON COLUMN billing.subscriptions.provider_currency IS 'The currency of provider_amount.';
COMMENT ON COLUMN billing.subscriptions.provider_interval_months IS 'The provider''s cycle in calendar months; exactly one of the two intervals is set with provider_amount.';
COMMENT ON COLUMN billing.subscriptions.provider_interval_hours IS 'The provider''s cycle in hours (a day count times 24).';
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
CREATE UNIQUE INDEX subscriptions_customer_id_product_id_key ON billing.subscriptions (merchant_id, customer_id, product_id)
    WHERE deleted_at IS NULL AND (status IN ('active', 'pending', 'past_due', 'awaiting_method', 'unverified') OR deletion_scheduled_at IS NOT NULL);
CREATE UNIQUE INDEX subscriptions_customer_id_tier_group_key ON billing.subscriptions (merchant_id, customer_id, tier_group)
    WHERE tier_group IS NOT NULL AND deleted_at IS NULL AND (status IN ('active', 'pending', 'past_due', 'awaiting_method', 'unverified') OR deletion_scheduled_at IS NOT NULL);
CREATE INDEX subscriptions_destructive_run_id_idx ON billing.subscriptions (merchant_id, destructive_run_id)
    WHERE destructive_run_id IS NOT NULL;
CREATE INDEX subscriptions_destructive_scale_idx ON billing.subscriptions (merchant_id, customer_id, price_id)
    WHERE status IN ('active', 'past_due') AND deleted_at IS NULL;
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

CREATE FUNCTION billing.close_landed_park() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.rail_subscription_id IS NULL OR NEW.deleted_at IS NOT NULL THEN
        RETURN NULL;
    END IF;
    WITH closed AS (
        UPDATE billing.parked_provider_subscriptions p
        SET released_at = now(), released_by = 'landed'
        WHERE p.merchant_id = NEW.merchant_id AND p.psp_id = NEW.psp_id
          AND billing.rail_subscription_key(p.rail, p.subscription_ref) = NEW.rail_subscription_key
          AND p.released_at IS NULL
        RETURNING p.subscription_ref
    )
    UPDATE billing.finding_subjects s
    SET cleared_at = now(), updated_at = now()
    FROM closed, billing.reconciliation_findings f
    WHERE s.merchant_id = NEW.merchant_id AND s.finding_type IN ('life.subscription.unattributed', 'catalog.price.unmapped')
      AND s.subject_key = closed.subscription_ref AND s.cleared_at IS NULL
      AND f.merchant_id = s.merchant_id AND f.id = s.finding_id AND f.psp_id = NEW.psp_id;
    RETURN NULL;
END;
$$;

CREATE FUNCTION billing.preserve_subscription_collection_policy() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'billing', 'pg_catalog' AS $$
BEGIN
 IF NEW.collection_policy IS DISTINCT FROM OLD.collection_policy THEN
  RAISE EXCEPTION 'subscription collection policy is immutable' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END;
$$;

CREATE FUNCTION billing.subscription_marks_stored_card_check() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NEW.deleted_at IS NOT NULL OR NEW.current_period_ends_at IS NULL OR NEW.status NOT IN ('active', 'past_due', 'awaiting_method') THEN
        RETURN NULL;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.current_period_ends_at IS NOT DISTINCT FROM NEW.current_period_ends_at AND OLD.status IS NOT DISTINCT FROM NEW.status
       AND OLD.payment_method_id IS NOT DISTINCT FROM NEW.payment_method_id AND OLD.deleted_at IS NOT DISTINCT FROM NEW.deleted_at THEN
        RETURN NULL;
    END IF;
    PERFORM billing.mark_stored_card_check(NEW.merchant_id,
        billing.subscription_payment_method_id(NEW.merchant_id, NEW.customer_id, NEW.payment_method_id, NEW.price_id, NEW.rail, NEW.collection_policy));
    RETURN NULL;
END;
$$;

-- A writer that states what was unknown clears its bound.
CREATE FUNCTION billing.subscriptions_bounds_stated() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NEW.started_at IS NOT NULL THEN
        NEW.first_seen_at := NULL;
    END IF;
    IF NEW.status <> 'canceled' OR NEW.ended_at IS NOT NULL THEN
        NEW.last_seen_at := NULL;
    END IF;
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.subscriptions_bounds_stated() IS 'A start or end a later write states replaces its bound: first_seen_at goes with a start, last_seen_at with an end or a resume.';

CREATE FUNCTION billing.subscriptions_facts_authority_one_way() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.facts_authority = 'provider' AND NEW.facts_authority = 'host' THEN
        RAISE EXCEPTION 'subscription % facts authority moves only from host to provider', OLD.id
            USING ERRCODE = '23514', CONSTRAINT = 'subscriptions_facts_authority_one_way';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION billing.subscriptions_lifecycle_single_writer() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    changed text[] := '{}';
BEGIN
    IF NEW.status IS DISTINCT FROM OLD.status THEN changed := changed || format('status %s->%s', OLD.status, NEW.status); END IF;
    IF NEW.current_period_starts_at IS DISTINCT FROM OLD.current_period_starts_at THEN changed := changed || 'current_period_starts_at'::text; END IF;
    IF NEW.current_period_ends_at IS DISTINCT FROM OLD.current_period_ends_at THEN changed := changed || 'current_period_ends_at'::text; END IF;
    IF NEW.cancel_type IS DISTINCT FROM OLD.cancel_type THEN changed := changed || 'cancel_type'::text; END IF;
    IF NEW.canceled_at IS DISTINCT FROM OLD.canceled_at THEN changed := changed || 'canceled_at'::text; END IF;
    IF NEW.ended_at IS DISTINCT FROM OLD.ended_at THEN changed := changed || 'ended_at'::text; END IF;
    IF NEW.lifecycle_rev IS DISTINCT FROM OLD.lifecycle_rev AND NEW.lifecycle_rev <> OLD.lifecycle_rev + 1 THEN
        RAISE EXCEPTION 'subscription % lifecycle_rev must advance by one (% -> %)', OLD.id, OLD.lifecycle_rev, NEW.lifecycle_rev
            USING ERRCODE = '55000', CONSTRAINT = 'subscriptions_lifecycle_single_writer';
    END IF;
    IF cardinality(changed) > 0 AND NEW.lifecycle_rev = OLD.lifecycle_rev THEN
        RAISE EXCEPTION 'subscription % lifecycle fields changed outside a lifecycle decision: %', OLD.id, array_to_string(changed, ', ')
            USING ERRCODE = '55000', CONSTRAINT = 'subscriptions_lifecycle_single_writer';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION billing.subscriptions_record_billing_change() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE a jsonb;
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NEW; END IF;
    a := billing.subscription_history_attribution(NEW.merchant_id,NEW.id,'update',OLD.row_version);
    IF OLD.payment_method_id IS DISTINCT FROM NEW.payment_method_id THEN
        INSERT INTO billing.subscription_billing_changes
            (merchant_id,subscription_id,kind,decision,from_payment_method_id,to_payment_method_id,origin,actor,executor,operation_id)
        VALUES (NEW.merchant_id,NEW.id,'card_selection',a->>'decision',OLD.payment_method_id,NEW.payment_method_id,
            a->>'origin',a->>'actor',a->>'executor',(a->>'operation_id')::uuid);
    END IF;
    IF ROW(OLD.next_retry_at,OLD.last_retry_at,OLD.retry_attempts,OLD.transient_retries,OLD.grace_ends_at) IS DISTINCT FROM ROW(NEW.next_retry_at,NEW.last_retry_at,NEW.retry_attempts,NEW.transient_retries,NEW.grace_ends_at) THEN
        INSERT INTO billing.subscription_billing_changes
            (merchant_id,subscription_id,kind,decision,from_next_retry_at,to_next_retry_at,from_last_retry_at,to_last_retry_at,from_retry_attempts,to_retry_attempts,from_transient_retries,to_transient_retries,from_grace_ends_at,to_grace_ends_at,origin,actor,executor,operation_id)
        VALUES (NEW.merchant_id,NEW.id,'retry_schedule',a->>'decision',OLD.next_retry_at,NEW.next_retry_at,OLD.last_retry_at,NEW.last_retry_at,OLD.retry_attempts,NEW.retry_attempts,OLD.transient_retries,NEW.transient_retries,OLD.grace_ends_at,NEW.grace_ends_at,
            a->>'origin',a->>'actor',a->>'executor',(a->>'operation_id')::uuid);
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION billing.subscriptions_record_status_transition() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE a jsonb;
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NEW; END IF;
    IF TG_OP='INSERT' THEN
        a := billing.subscription_history_attribution(NEW.merchant_id,NEW.id,'insert',0);
        INSERT INTO billing.subscription_status_transitions
            (merchant_id,subscription_id,to_status,cancel_type,occurred_at,decision,to_current_period_ends_at,origin,actor,executor,operation_id)
        VALUES (NEW.merchant_id,NEW.id,NEW.status,NEW.cancel_type,NEW.updated_at,'created',NEW.current_period_ends_at,
            a->>'origin',a->>'actor',a->>'executor',(a->>'operation_id')::uuid);
    ELSIF OLD.status IS DISTINCT FROM NEW.status OR OLD.current_period_ends_at IS DISTINCT FROM NEW.current_period_ends_at THEN
        a := billing.subscription_history_attribution(NEW.merchant_id,NEW.id,'update',OLD.row_version);
        INSERT INTO billing.subscription_status_transitions
            (merchant_id,subscription_id,from_status,to_status,cancel_type,occurred_at,decision,from_current_period_ends_at,to_current_period_ends_at,origin,actor,executor,operation_id)
        VALUES (NEW.merchant_id,NEW.id,OLD.status,NEW.status,NEW.cancel_type,NEW.updated_at,a->>'decision',OLD.current_period_ends_at,NEW.current_period_ends_at,
            a->>'origin',a->>'actor',a->>'executor',(a->>'operation_id')::uuid);
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION billing.subscriptions_row_version() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    unchanged billing.subscriptions := NEW;
BEGIN
    unchanged.facts_authority := OLD.facts_authority;
    unchanged.provider_read_at := OLD.provider_read_at;
    unchanged.row_version := OLD.row_version;
    unchanged.destructive_run_class := OLD.destructive_run_class;
    unchanged.rail_subscription_key := OLD.rail_subscription_key;
    unchanged.checkout_invoice_id := OLD.checkout_invoice_id;
    IF billing.rail_subscription_key(NEW.rail, NEW.rail_subscription_id) IS NOT DISTINCT FROM OLD.rail_subscription_key THEN
        unchanged.rail_subscription_id := OLD.rail_subscription_id;
    END IF;
    IF unchanged IS NOT DISTINCT FROM OLD THEN
        RETURN NEW;
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$;

CREATE FUNCTION billing.subscriptions_set_tier_group() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NEW; END IF;
    SELECT prod.tier_group INTO NEW.tier_group
    FROM billing.products AS prod
    WHERE prod.id = NEW.product_id AND prod.merchant_id = NEW.merchant_id
    FOR SHARE;
    RETURN NEW;
END;
$$;

-- Deferred to commit so a row that enters and leaves unverified in one
-- transaction (an import resolving what it seeded) is neither tracked nor read.
CREATE FUNCTION billing.subscriptions_track_unverified() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    current_status text;
    entered_at timestamp with time zone;
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NULL; END IF;
    SELECT s.status, s.updated_at INTO current_status, entered_at
      FROM billing.subscriptions s
     WHERE s.merchant_id = NEW.merchant_id AND s.id = NEW.id AND s.deleted_at IS NULL;
    IF current_status = 'unverified' THEN
        INSERT INTO billing.subscription_verifications (merchant_id, subscription_id, unverified_at)
        VALUES (NEW.merchant_id, NEW.id, entered_at)
        ON CONFLICT (merchant_id, subscription_id) DO NOTHING;
        IF FOUND THEN
            PERFORM pg_notify('openrails_unverified:' || TG_TABLE_SCHEMA, NEW.merchant_id::text || ':' || NEW.id::text);
        END IF;
    ELSE
        DELETE FROM billing.subscription_verifications WHERE merchant_id = NEW.merchant_id AND subscription_id = NEW.id;
    END IF;
    RETURN NULL;
END;
$$;

CREATE FUNCTION billing.void_ended_renewal_invoices() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NEW.status = 'canceled' OR NEW.deleted_at IS NOT NULL THEN
        WITH voided AS (
            UPDATE billing.invoices o
            SET status = 'void', payment_status = 'requires_payment_method', voided_at = now(), updated_at = now()
            WHERE o.merchant_id = NEW.merchant_id AND o.subscription_id = NEW.id AND o.origin = 'subscription' AND o.collection_owner = 'engine' AND o.status = 'open'
            RETURNING o.id, o.customer_id, o.total, o.currency)
        INSERT INTO billing.host_outbox (merchant_id, event_type, subject_type, subject_id, amount, currency, occurred_at, data, dedupe_key)
        SELECT NEW.merchant_id, 'invoice.voided', 'invoice', v.id, v.total, v.currency, now(),
               jsonb_build_object('customer_id', v.customer_id, 'status', 'void', 'payment_status', 'requires_payment_method'),
               'invoice.voided:' || v.id
        FROM voided v
        ON CONFLICT (merchant_id, dedupe_key) DO NOTHING;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER subscriptions_close_landed_park AFTER INSERT ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.close_landed_park();
CREATE TRIGGER subscriptions_collection_policy_immutable BEFORE UPDATE OF collection_policy ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.preserve_subscription_collection_policy();
CREATE TRIGGER subscriptions_facts_authority_one_way BEFORE UPDATE OF facts_authority ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_facts_authority_one_way();
CREATE TRIGGER subscriptions_lifecycle_single_writer BEFORE UPDATE ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_lifecycle_single_writer();
CREATE TRIGGER subscriptions_mark_stored_card_check AFTER INSERT OR UPDATE ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscription_marks_stored_card_check();
CREATE TRIGGER subscriptions_release_ownership_claims AFTER UPDATE OF status, deleted_at ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.release_ended_ownership_claims();
CREATE TRIGGER subscriptions_row_version BEFORE UPDATE ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_row_version();
CREATE TRIGGER subscriptions_void_renewal_invoices AFTER UPDATE OF status, deleted_at ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.void_ended_renewal_invoices();
CREATE TRIGGER trg_subscriptions_billing_changes AFTER UPDATE OF payment_method_id, next_retry_at, last_retry_at, retry_attempts, transient_retries, grace_ends_at ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_record_billing_change();

CREATE TRIGGER trg_subscriptions_bounds_stated BEFORE UPDATE OF started_at, ended_at, status ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_bounds_stated();
CREATE TRIGGER trg_subscriptions_set_tier_group BEFORE INSERT OR UPDATE OF product_id, tier_group, status, deleted_at ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_set_tier_group();
CREATE TRIGGER trg_subscriptions_status_transition AFTER INSERT OR UPDATE OF status, current_period_ends_at ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_record_status_transition();
CREATE CONSTRAINT TRIGGER trg_subscriptions_track_unverified AFTER INSERT OR UPDATE OF status ON billing.subscriptions DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_track_unverified();

-- An unverified subscription enters awaiting its provider; a read of the
-- provider that cannot tell makes it unconfirmed.
CREATE FUNCTION billing.subscriptions_unverified_reason() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status <> 'unverified' THEN
        NEW.unverified_reason := NULL;
    ELSIF TG_OP = 'INSERT' OR OLD.status <> 'unverified' THEN
        NEW.unverified_reason := COALESCE(NEW.unverified_reason, 'awaiting_provider');
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER subscriptions_unverified_reason BEFORE INSERT OR UPDATE OF status, unverified_reason ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_unverified_reason();

CREATE TABLE billing.subscription_status_transitions (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    subscription_id uuid NOT NULL,
    from_status text,
    to_status text NOT NULL,
    cancel_type text,
    occurred_at timestamptz NOT NULL DEFAULT now(),
    decision text,
    from_current_period_ends_at timestamptz,
    to_current_period_ends_at timestamptz,
    origin text,
    actor text,
    executor text,
    operation_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_status_transitions_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT,
    CHECK (from_status IN ('pending', 'active', 'past_due', 'awaiting_method', 'canceled', 'unverified')),
    CONSTRAINT subscription_status_transitions_real_transition_check CHECK (
        from_status IS DISTINCT FROM to_status
        OR from_current_period_ends_at IS DISTINCT FROM to_current_period_ends_at
    ),
    CHECK (to_status IN ('pending', 'active', 'past_due', 'awaiting_method', 'canceled', 'unverified')),
    CHECK (cancel_type IN ('user', 'merchant', 'expired', 'chargeback', 'upgrade', 'provider', 'abandoned', 'unknown'))
);
COMMENT ON TABLE billing.subscription_status_transitions IS 'Append-only subscription status audit, written by trg_subscriptions_status_transition in the SAME tx as the status change. from_status NULL = row creation. Retention: rows are deleted 25 months (761 days) after occurred_at, by the cleanup job only.';
COMMENT ON COLUMN billing.subscription_status_transitions.cancel_type IS 'The subscription''s cancel_type at transition time (meaningful for to_status=canceled).';
COMMENT ON COLUMN billing.subscription_status_transitions.occurred_at IS 'When the change was made, by its writer''s clock (the subscription''s updated_at): an import''s at the instant it records.';

CREATE INDEX subscription_status_transitions_occurred_at_idx ON billing.subscription_status_transitions (merchant_id, occurred_at);
CREATE INDEX subscription_status_transitions_subscription_id_occurred_at_idx ON billing.subscription_status_transitions (merchant_id, subscription_id, occurred_at);

CREATE TRIGGER immutable_subscription_status_transitions BEFORE UPDATE ON billing.subscription_status_transitions
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER retained_subscription_status_transitions BEFORE DELETE ON billing.subscription_status_transitions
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
COMMENT ON TABLE billing.subscription_verifications IS 'One row per unverified subscription, kept by trg_subscriptions_track_unverified at commit. unverified_at dates entry (the row''s updated_at); reads/last_read_at record provider reads. Feeds life.unverified.backlog and the unresolved escalation.';

CREATE INDEX subscription_verifications_unverified_at_idx ON billing.subscription_verifications (merchant_id, unverified_at);

-- What OpenRails must read of a subscription at its PSP waits here, never
-- inline: one job per PSP reads the due rows oldest first, in the provider's
-- batches (NMI: 50 schedules a request), paced per account.
CREATE TABLE billing.psp_reads (
    merchant_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    reason text NOT NULL,
    due_at timestamptz NOT NULL,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error text CHECK (last_error <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, subscription_id, reason),
    CONSTRAINT psp_reads_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT psp_reads_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT psp_reads_reason_check CHECK (reason IN ('import', 'resolve_schedule', 'requested'))
);
COMMENT ON TABLE billing.psp_reads IS 'A subscription waiting for a read of its PSP, by reason: import is one an import landed, whose unknown price, start and end and whose history (charges, declines, refunds, its card) its provider gives; resolve_schedule is one a book named only by one of its charges, whose schedule the read finds; requested is one a person asked to read now. One job per PSP reads the due rows in its rail''s batches and deletes the rows its read settles; a read that fails is due again later. Derived from subscriptions; deleted when read.';
COMMENT ON COLUMN billing.psp_reads.due_at IS 'When the row is next read: at once, or after a failed read''s backoff.';
COMMENT ON COLUMN billing.psp_reads.attempts IS 'Reads that failed; the backoff grows with it.';
CREATE INDEX psp_reads_due_idx ON billing.psp_reads (merchant_id, psp_id, due_at, subscription_id);

CREATE TABLE billing.subscription_billing_changes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    occurred_at timestamptz NOT NULL DEFAULT now(),
    kind text NOT NULL,
    decision text,
    from_payment_method_id uuid,
    to_payment_method_id uuid,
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
    method_version_id uuid,
    origin text,
    actor text,
    executor text,
    operation_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_billing_changes_merchant_id_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT,
    CHECK (kind IN ('card_selection', 'default_card', 'card_version', 'retry_schedule'))
);
COMMENT ON TABLE billing.subscription_billing_changes IS 'Append-only observed subscription card and retry changes. References and before/after values are snapshots, not charging instructions. Retention: rows are deleted 25 months (761 days) after occurred_at, by the cleanup job only.';

CREATE INDEX subscription_billing_changes_history_idx ON billing.subscription_billing_changes (merchant_id, subscription_id, occurred_at DESC, id DESC);
CREATE INDEX subscription_billing_changes_retention_idx ON billing.subscription_billing_changes (merchant_id, occurred_at);

CREATE TRIGGER immutable_subscription_billing_changes BEFORE UPDATE ON billing.subscription_billing_changes
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER retained_subscription_billing_changes BEFORE DELETE ON billing.subscription_billing_changes
    FOR EACH ROW EXECUTE FUNCTION billing.guard_retention_delete('occurred_at', '761 days');

CREATE TABLE billing.scheduled_changes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    from_price_id uuid NOT NULL,
    price_id uuid NOT NULL,
    quantity integer CHECK (quantity IS NULL OR quantity >= 1),
    effective_at timestamptz NOT NULL,
    source text NOT NULL,
    price_migration_id uuid,
    status text NOT NULL,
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
    CHECK (status IN ('scheduled', 'applied', 'canceled', 'blocked', 'skipped')),
    CONSTRAINT scheduled_changes_quantity_max_check CHECK (quantity <= 10000)
);
COMMENT ON TABLE billing.scheduled_changes IS 'A subscription''s change waiting for its renewal: the price (price_id) and, for a per-seat price, the seats (quantity; NULL keeps the subscription''s) it bills from its first renewal on or after effective_at. At most one is scheduled per subscription. source is change (a tier or seat change) or migration (price_migration_id). A migration''s move its provider cannot take is blocked, one that no longer applies is skipped; both are terminal and blocked_reason says why. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.scheduled_changes.from_price_id IS 'The price the subscription billed when the change was scheduled; the change applies only while it still does.';
COMMENT ON COLUMN billing.scheduled_changes.blocked_reason IS 'Why a blocked or skipped move did not happen; NULL otherwise.';
COMMENT ON COLUMN billing.scheduled_changes.acknowledged_short_notice IS 'A price increase scheduled inside the merchant''s notice window under the request''s acknowledge_short_notice.';
COMMENT ON COLUMN billing.scheduled_changes.invoker IS 'The staff member who scheduled the change at the customer''s request, with reason; NULL for the customer''s own change and a migration.';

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
COMMENT ON TABLE billing.solana_subscriptions IS 'On-chain mirror of one Solana subscription: its program accounts, mint and next pull.';
COMMENT ON COLUMN billing.solana_subscriptions.merchant_address IS 'The plan''s owner: the deployment cranker that publishes it and pulls each renewal.';
COMMENT ON COLUMN billing.solana_subscriptions.treasury IS 'The merchant''s treasury: the plan''s destination, where every pull lands.';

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
    amount bigint CHECK (amount >= 0),
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    missed_at timestamptz,
    miss_reason text,
    quantity integer CHECK (quantity IS NULL OR quantity >= 1),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT rebill_cycles_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT rebill_cycles_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT rebill_cycles_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT rebill_cycles_missed_check CHECK ((missed_at IS NULL) = (miss_reason IS NULL)),
    CHECK (miss_reason IN ('held', 'refused', 'method_unusable', 'not_attempted', 'provider_skipped', 'provider_stalled', 'provider_reversed', 'provider_unrecorded', 'schedule_gone'))
);
COMMENT ON TABLE billing.rebill_cycles IS 'One expected rebill per (subscription, due_at): the moment its paid period came due. Its attempts are payment_attempts.cycle_id, and the attempts a host reported reported_attempts.cycle_id. Retention: rows are deleted 25 months (761 days) after due_at, once their attempts are gone.';
COMMENT ON COLUMN billing.rebill_cycles.missed_at IS 'When the cycle passed its owner''s deadline with no attempt; a later attempt still attaches to the cycle.';
COMMENT ON COLUMN billing.rebill_cycles.quantity IS 'Seats the cycle bills; NULL unless the subscription is per seat.';
COMMENT ON COLUMN billing.rebill_cycles.amount IS 'What the cycle bills. NULL on a cycle a host''s reported attempts make of a subscription with no price or accepted schedule: a run of its attempts closed by an approval or its end, due_at its first attempt, counted in the outcome rates only, never in revenue or MRR and not listed among the renewals.';

CREATE INDEX rebill_cycles_customer_id_idx ON billing.rebill_cycles (merchant_id, customer_id);
CREATE INDEX rebill_cycles_due_at_idx ON billing.rebill_cycles (merchant_id, due_at);
CREATE INDEX rebill_cycles_psp_id_due_at_idx ON billing.rebill_cycles (merchant_id, psp_id, due_at);
CREATE UNIQUE INDEX rebill_cycles_subscription_id_due_at_key ON billing.rebill_cycles (merchant_id, subscription_id, due_at);

-- ---------------------------------------------------------------------------
-- Ledger
-- ---------------------------------------------------------------------------

-- A PSP's payout leaves its cash clearing for cash_in_transit and lands in a
-- bank account's bank_cash; what the PSP holds back sits in its
-- processor_reserve until released. Bank cash is scoped by bank account, as
-- cash clearing is by PSP.
CREATE TABLE billing.bank_accounts (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    psp_id uuid NOT NULL,
    ref text NOT NULL CHECK (ref <> '' AND octet_length(ref) <= 256),
    name text CHECK (name <> ''),
    last4 text CHECK (last4 ~ '^[0-9A-Za-z]{1,4}$'),
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT bank_accounts_psp_id_ref_key UNIQUE (merchant_id, psp_id, ref),
    CONSTRAINT bank_accounts_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.bank_accounts IS 'A bank account, or card, a PSP pays the merchant out to, as that PSP names it: recorded by the first payout read that names it. Its bank_cash account holds what PSPs deposited there. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.bank_accounts.ref IS 'The PSP''s id for it: a Stripe external account (ba_, card_) or payout method.';
COMMENT ON COLUMN billing.bank_accounts.name IS 'The bank''s name, or a card''s brand, as the PSP reports it.';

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
    bank_account_id uuid,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT ledger_accounts_customer_id_currency_id_key UNIQUE (merchant_id, customer_id, currency, id),
    CONSTRAINT ledger_accounts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT ledger_accounts_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id),
    CONSTRAINT ledger_accounts_bank_account_id_fkey FOREIGN KEY (merchant_id, bank_account_id) REFERENCES billing.bank_accounts (merchant_id, id),
    CONSTRAINT ledger_accounts_type_check CHECK (
        book = 'units' AND class = 'held' AND account_type = 'customer_units'
        OR book = 'units' AND class = 'owed' AND account_type = 'customer_owed'
        OR book = 'units' AND class = 'issued' AND account_type IN ('units_sold', 'units_granted')
        OR book = 'units' AND class = 'retired' AND account_type IN ('units_redeemed', 'units_expired', 'units_revoked', 'units_refunded')
        OR book = 'general' AND class = 'asset' AND account_type IN ('cash_clearing', 'cash_in_transit', 'processor_reserve', 'bank_cash', 'external_receipts', 'usage_receivable')
        OR book = 'general' AND class = 'contra_asset' AND account_type = 'allowance_doubtful'
        OR book = 'general' AND class = 'liability' AND account_type IN ('unapplied_cash', 'deferred_revenue', 'deferred_revenue_credit', 'tax_payable')
        OR book = 'general' AND class = 'revenue' AND account_type IN ('subscription_revenue', 'one_time_revenue', 'usage_revenue', 'breakage_revenue')
        OR book = 'general' AND class = 'contra_revenue' AND account_type IN ('refunds', 'chargebacks', 'revenue_adjustments', 'promotional_credit')
        OR book = 'general' AND class = 'expense' AND account_type IN ('processor_fees', 'chargeback_fees', 'bad_debt')
        OR book = 'general' AND class = 'equity' AND account_type = 'opening_balance_equity'),
    CONSTRAINT ledger_accounts_scope_check CHECK (CASE
        WHEN account_type IN ('customer_units', 'customer_owed', 'usage_receivable', 'deferred_revenue_credit') THEN customer_id IS NOT NULL AND psp_id IS NULL AND bank_account_id IS NULL
        WHEN account_type IN ('cash_clearing', 'cash_in_transit', 'processor_reserve') THEN customer_id IS NULL AND psp_id IS NOT NULL AND bank_account_id IS NULL
        WHEN account_type = 'bank_cash' THEN customer_id IS NULL AND psp_id IS NULL AND bank_account_id IS NOT NULL
        ELSE customer_id IS NULL AND psp_id IS NULL AND bank_account_id IS NULL
    END),
    -- The general ledger's sign rules are the chart's, and it holds only the
    -- registry's currencies (internal/currency), never a merchant's own unit.
    CONSTRAINT ledger_accounts_general_sign_check CHECK (book = 'units'
        OR debits_must_not_exceed_credits = (account_type IN ('allowance_doubtful', 'unapplied_cash', 'deferred_revenue', 'deferred_revenue_credit'))
        AND credits_must_not_exceed_debits = (account_type IN ('usage_receivable', 'cash_in_transit'))),
    CONSTRAINT ledger_accounts_general_currency_check CHECK (book = 'units'
        OR currency IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR')),
    CONSTRAINT ledger_accounts_owed_currency_check CHECK (account_type <> 'customer_owed'
        OR currency IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR'))
);
COMMENT ON TABLE billing.ledger_accounts IS 'Double-entry accounts of two books: the units book (a customer''s units held and owed, at face) and the general ledger (money, registry currencies only). One account belongs to one (merchant, book, currency); its counters are maintained from immutable ledger_transfers, except a merchant-wide general-ledger account''s, which stay 0: its balance is its ledger_type_totals row. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.ledger_accounts.customer_id IS 'Set for customer-scoped accounts (customer_units, customer_owed, usage_receivable, deferred_revenue_credit); NULL for system accounts, one per merchant, currency and PSP.';
COMMENT ON COLUMN billing.ledger_accounts.account_type IS 'The account''s role in its book (books.Chart). customer_owed is per customer: its negated balance is what the customer owes, read O(1) on the admission path.';
COMMENT ON COLUMN billing.ledger_accounts.debits_must_not_exceed_credits IS 'Sign rule: the balance (credits - debits) may not go below zero. Set by the chart. The units book refuses a breach, less a floor the transfer supplies; the general ledger never refuses one: it raises books.sign_breach, a merchant-wide account''s on its type total at commit.';
COMMENT ON COLUMN billing.ledger_accounts.credits_posted IS 'Maintained counter: posted credits, for O(1) balance reads.';
COMMENT ON COLUMN billing.ledger_accounts.debits_posted IS 'Maintained counter: posted debits, for O(1) balance reads.';
COMMENT ON COLUMN billing.ledger_accounts.book IS 'units or general. A transfer never crosses books.';
COMMENT ON COLUMN billing.ledger_accounts.class IS 'The account type''s class, which sets its normal side: units book held, owed, issued, retired or clearing; general ledger asset, contra_asset, liability, revenue, contra_revenue, expense or equity.';
COMMENT ON COLUMN billing.ledger_accounts.psp_id IS 'The PSP of a cash_clearing, cash_in_transit or processor_reserve account, one per PSP and currency; NULL for every other account.';
COMMENT ON COLUMN billing.ledger_accounts.bank_account_id IS 'The bank account of a bank_cash account, one per bank account and currency; NULL for every other account.';
COMMENT ON CONSTRAINT ledger_accounts_owed_currency_check ON billing.ledger_accounts IS 'Nothing is owed in a merchant''s unit: an arrears account holds a registry currency.';

CREATE UNIQUE INDEX ledger_accounts_account_type_currency_psp_id_key ON billing.ledger_accounts (merchant_id, account_type, currency, psp_id, bank_account_id) NULLS NOT DISTINCT
    WHERE customer_id IS NULL;
CREATE UNIQUE INDEX ledger_accounts_customer_id_account_type_currency_key ON billing.ledger_accounts (merchant_id, customer_id, account_type, currency)
    WHERE customer_id IS NOT NULL;

CREATE FUNCTION billing.guard_ledger_account_facts() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    -- Only a nested trigger may maintain counters. The existing transfer
    -- AFTER INSERT trigger is their sole writer; ordinary UPDATE cannot forge
    -- trigger nesting, and no caller-set session setting grants this permission.
    -- Keep the existing row locks/arithmetic: rescanning transfers here would
    -- change multi-row insertion and concurrent transfer snapshot semantics.
    IF TG_OP='DELETE' OR pg_trigger_depth()<2
       OR (to_jsonb(NEW)-ARRAY['debits_posted','credits_posted']) IS DISTINCT FROM
          (to_jsonb(OLD)-ARRAY['debits_posted','credits_posted']) THEN
        RAISE EXCEPTION 'ledger account facts are immutable; counters are maintained by transfer insertion' USING ERRCODE='23514';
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
    allow_debit_negative_up_to bigint NOT NULL,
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
        book = 'units' AND transfer_type IN ('deposit', 'credit_spend', 'credit_expire', 'credit_revoke', 'credit_reinstate', 'owed_accrual', 'owed_payment', 'owed_writeoff', 'owed_repayment', 'owed_reopened', 'credit_refund', 'credit_refund_restore', 'credit_refund_funding', 'usage_reversed')
        OR book = 'general' AND transfer_type IN ('cash_received', 'cash_applied', 'cash_returned', 'revenue_adjusted', 'revenue_recognized', 'refund_deferred', 'refund_recognized', 'chargeback_deferred', 'chargeback_recognized', 'dispute_won', 'credit_released', 'credit_breakage', 'credit_forfeited', 'credit_forfeit_reversed', 'promotional_credit_applied', 'usage_accrued', 'usage_collected', 'usage_repaid', 'usage_waived', 'usage_reopened', 'bad_debt', 'bad_debt_recovery', 'processor_fee', 'chargeback_fee', 'payout_sent', 'cash_deposited', 'reserve_held', 'reserve_released', 'opening_balance', 'usage_reversed')),
    CONSTRAINT ledger_transfers_debit_floor_nonnegative_check CHECK (allow_debit_negative_up_to >= 0),
    CONSTRAINT ledger_transfers_coordinate_not_blank_check CHECK (operation <> '' AND source <> '' AND source_id <> ''),
    -- A general-ledger transfer carries no floor: its sign rules never refuse.
    CONSTRAINT ledger_transfers_general_floor_check CHECK (book = 'units' OR allow_debit_negative_up_to = 0),
    CONSTRAINT ledger_transfers_revenue_schedule_check CHECK (book = 'general' OR revenue_schedule_id IS NULL)
);
COMMENT ON TABLE billing.ledger_transfers IS 'Immutable double-entry transfers. Append-only. A transfer moves amount debit->credit within ONE (merchant, book, currency) ledger; capture/void/refund/expiry are NEW rows, never updates. ledger_accounts counters and the ledger_daily and ledger_type_totals rollups are maintained projections of this table. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.ledger_transfers.allow_debit_negative_up_to IS 'Debit-account floor used by the counter trigger for debits_must_not_exceed_credits accounts. Usually 0; arrears paths pass the current credit-line allowance.';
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
COMMENT ON INDEX billing.ledger_transfers_operation_once_key IS 'The structural once-only key for EVERY transfer type. ledger.ApplyIdempotent and books.Post insert ON CONFLICT DO NOTHING against this index, so a replay is refused by the database rather than by a check-then-insert in Go. credit_grant_id, invoice_line_id and book are part of the identity (one debit per operation per FIFO lot; one posting per invoice line; usage_reversed''s leg in each book); NULLS NOT DISTINCT because the owed/payment legs carry no lot and system transfers carry no customer.';
CREATE INDEX ledger_transfers_source_source_id_idx ON billing.ledger_transfers (merchant_id, source, source_id);

-- The general ledger records what happened and never refuses a posting for a
-- sign rule: a breach is the finding books.sign_breach, one per account type,
-- currency and (for a customer's account) customer, reopened by a later
-- breach once resolved and kept if ignored.
CREATE FUNCTION billing.record_sign_breach(p_merchant uuid, p_account_type text, p_currency text, p_customer uuid, p_credits bigint, p_debits bigint) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    v_id uuid;
    v_evidence jsonb := jsonb_strip_nulls(jsonb_build_object('account_type', p_account_type, 'currency', p_currency, 'customer_id', p_customer,
                                                             'credits_posted', p_credits::text, 'debits_posted', p_debits::text));
BEGIN
    INSERT INTO billing.reconciliation_findings AS f (merchant_id, finding_type, cause_key, last_subject_key, severity, status, recommended_action, evidence, alert_pending_at)
    VALUES (p_merchant, 'books.sign_breach', p_account_type || '/' || p_currency, COALESCE('customer:' || p_customer::text, p_account_type || '/' || p_currency), 'high', 'requires_review',
            'The general ledger''s ' || p_account_type || ' in ' || p_currency || ' crossed its sign rule. Find the posting that drew it (a reversal of money received before the books, or a writer bound by a balance it cannot read) and correct it.',
            v_evidence, now())
    ON CONFLICT (merchant_id, finding_type, psp_id, cause_key) DO UPDATE SET
        episode = CASE WHEN f.status IN ('reconcile_required', 'requires_review') THEN f.episode ELSE f.episode + 1 END,
        opened_at = CASE WHEN f.status IN ('reconcile_required', 'requires_review') THEN f.opened_at ELSE now() END,
        previous_resolved_at = CASE WHEN f.status IN ('reconcile_required', 'requires_review') THEN f.previous_resolved_at ELSE f.resolved_at END,
        alert_pending_at = CASE WHEN f.status = 'requires_review' THEN f.alert_pending_at ELSE now() END,
        status = 'requires_review', resolved_at = NULL, resolution = NULL, resolved_by = NULL,
        severity = EXCLUDED.severity, recommended_action = EXCLUDED.recommended_action,
        evidence = EXCLUDED.evidence, last_subject_key = EXCLUDED.last_subject_key, last_seen_at = now(), updated_at = now()
    RETURNING f.id INTO v_id;
    INSERT INTO billing.finding_subjects AS s (merchant_id, finding_id, finding_type, subject_key, last_seen_at, evidence)
    VALUES (p_merchant, v_id, 'books.sign_breach', COALESCE('customer:' || p_customer::text, p_account_type || '/' || p_currency), now(), v_evidence)
    ON CONFLICT (merchant_id, finding_id, subject_key) DO UPDATE SET
        last_seen_at = now(), cleared_at = NULL, evidence = EXCLUDED.evidence, updated_at = now();
END;
$$;

CREATE FUNCTION billing.ledger_transfers_apply_counters() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'billing', 'pg_catalog' AS $$
DECLARE
    acc billing.ledger_accounts%ROWTYPE;
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NEW; END IF;
    FOR acc IN
        SELECT *
        FROM billing.ledger_accounts
        WHERE merchant_id = NEW.merchant_id
          AND id IN (NEW.debit_account_id, NEW.credit_account_id)
          AND (book = 'units' OR customer_id IS NOT NULL)
        ORDER BY id
        -- Counters do not change account keys. FK checks may already hold
        -- KEY SHARE locks; upgrading those to FOR UPDATE can deadlock peers.
        FOR NO KEY UPDATE
    LOOP
        IF acc.id = NEW.debit_account_id THEN
            IF acc.debits_must_not_exceed_credits AND acc.credits_posted - acc.debits_posted - NEW.amount < -NEW.allow_debit_negative_up_to THEN
                IF acc.book = 'units' THEN
                    RAISE EXCEPTION 'ledger_insufficient_funds: balance %, amount %, floor %', acc.credits_posted - acc.debits_posted, NEW.amount, NEW.allow_debit_negative_up_to;
                END IF;
                PERFORM billing.record_sign_breach(NEW.merchant_id, acc.account_type, acc.currency, acc.customer_id, acc.credits_posted, acc.debits_posted + NEW.amount);
            END IF;
            UPDATE billing.ledger_accounts SET debits_posted = debits_posted + NEW.amount
             WHERE merchant_id = NEW.merchant_id AND id = acc.id;
        ELSE
            IF acc.credits_must_not_exceed_debits AND acc.debits_posted - acc.credits_posted - NEW.amount < 0 THEN
                IF acc.book = 'units' THEN
                    RAISE EXCEPTION 'ledger_credit_constraint: credit account % would exceed debits', acc.id;
                END IF;
                PERFORM billing.record_sign_breach(NEW.merchant_id, acc.account_type, acc.currency, acc.customer_id, acc.credits_posted + NEW.amount, acc.debits_posted);
            END IF;
            UPDATE billing.ledger_accounts SET credits_posted = credits_posted + NEW.amount
             WHERE merchant_id = NEW.merchant_id AND id = acc.id;
        END IF;
    END LOOP;
    RETURN NEW;
END;
$$;

CREATE TRIGGER immutable_ledger_transfers BEFORE DELETE OR UPDATE ON billing.ledger_transfers
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_ledger_transfers_truncate BEFORE TRUNCATE ON billing.ledger_transfers
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER trg_ledger_transfers_apply_counters AFTER INSERT ON billing.ledger_transfers
    FOR EACH ROW EXECUTE FUNCTION billing.ledger_transfers_apply_counters();

-- A transfer stays in one book and currency, and a customer's account moves
-- only in that customer's transfers.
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
    bank_account_id uuid,
    CONSTRAINT ledger_type_totals_account_type_key UNIQUE NULLS NOT DISTINCT (merchant_id, book, currency, account_type, psp_id, bank_account_id),
    CONSTRAINT ledger_type_totals_posted_check CHECK (credits_posted >= 0 AND debits_posted >= 0)
);
COMMENT ON TABLE billing.ledger_type_totals IS 'What every account of one type was credited and debited, summed: one row per merchant, book, currency, account type and its PSP (cash_clearing, cash_in_transit, processor_reserve) or bank account (bank_cash). It is a merchant-wide general-ledger account''s balance, since that account keeps no counters; settling it raises books.sign_breach when it crosses that account''s sign rule, and never refuses the commit. Kept at commit for the transfers a transaction posted; ledger-audit and the billing restore check recompute it from ledger_transfers.';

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
    bank_account_id uuid,
    CONSTRAINT ledger_daily_bucket_key UNIQUE NULLS NOT DISTINCT (merchant_id, book, currency, account_type, bucket_at, transfer_type, psp_id, bank_account_id, product_id),
    CONSTRAINT ledger_daily_amounts_check CHECK (credits >= 0 AND debits >= 0)
);
COMMENT ON TABLE billing.ledger_daily IS 'What the transfers of one type credited and debited the accounts of one type in one 15-minute UTC bucket of effective_at: per merchant, book, currency, account type, bucket, transfer type, the account''s PSP or bank account, and product. A reader groups buckets into days in the accounting timezone; a value at a past instant is the total less the flows after it. Kept at commit for the transfers a transaction posted; ledger-audit and the billing restore check recompute it from ledger_transfers. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.ledger_daily.bucket_at IS 'The start of the 15-minute UTC bucket: date_bin(''15 minutes'', effective_at, ''2000-01-01 00:00:00+00'').';

-- Only the commit-time settlement writes the rollups.
CREATE FUNCTION billing.guard_ledger_rollups() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' OR pg_trigger_depth() < 2 THEN
        RAISE EXCEPTION '% is maintained by transfer insertion', TG_TABLE_NAME USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_ledger_type_totals BEFORE INSERT OR DELETE OR UPDATE ON billing.ledger_type_totals
    FOR EACH ROW EXECUTE FUNCTION billing.guard_ledger_rollups();
CREATE TRIGGER immutable_ledger_type_totals_truncate BEFORE TRUNCATE ON billing.ledger_type_totals
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER guard_ledger_daily BEFORE INSERT OR DELETE OR UPDATE ON billing.ledger_daily
    FOR EACH ROW EXECUTE FUNCTION billing.guard_ledger_rollups();
CREATE TRIGGER immutable_ledger_daily_truncate BEFORE TRUNCATE ON billing.ledger_daily
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- The rollups are kept at commit, once every account the transaction moves is
-- locked: a transfer only queues itself here, and the first deferred firing
-- folds every queued transfer in, locking rollup rows in one order.
CREATE TABLE billing.ledger_rollup_pending (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    transfer_id uuid NOT NULL,
    PRIMARY KEY (merchant_id, transfer_id)
);
COMMENT ON TABLE billing.ledger_rollup_pending IS 'Transfers this transaction posted whose rollups it has not yet kept: transaction scratch, empty at commit.';

CREATE FUNCTION billing.ledger_transfers_queue_rollups() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    INSERT INTO billing.ledger_rollup_pending (merchant_id, transfer_id) VALUES (NEW.merchant_id, NEW.id);
    RETURN NULL;
END;
$$;

CREATE TRIGGER trg_ledger_transfers_rollups AFTER INSERT ON billing.ledger_transfers
    FOR EACH ROW EXECUTE FUNCTION billing.ledger_transfers_queue_rollups();

-- Folds a merchant's queued transfers into the rollups: each total, then each
-- bucket, in key order, then empties the queue. A merchant-wide general-ledger
-- account's total this settlement moved, locked here, that crosses the
-- account's sign rule raises books.sign_breach; it never refuses the commit.
CREATE FUNCTION billing.settle_ledger_rollups(p_merchant uuid) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    INSERT INTO billing.ledger_type_totals AS r (merchant_id, book, currency, account_type, psp_id, bank_account_id, credits_posted, debits_posted)
    SELECT p_merchant, t.book, t.currency, a.account_type, a.psp_id, a.bank_account_id,
           sum(CASE WHEN a.id = t.credit_account_id THEN t.amount ELSE 0 END)::bigint,
           sum(CASE WHEN a.id = t.debit_account_id THEN t.amount ELSE 0 END)::bigint
      FROM billing.ledger_rollup_pending p
      JOIN billing.ledger_transfers t ON t.merchant_id = p.merchant_id AND t.id = p.transfer_id
      JOIN billing.ledger_accounts a ON a.merchant_id = t.merchant_id AND a.id IN (t.debit_account_id, t.credit_account_id)
     WHERE p.merchant_id = p_merchant
     GROUP BY 2, 3, 4, 5, 6
     ORDER BY 2, 3, 4, 5, 6
    ON CONFLICT (merchant_id, book, currency, account_type, psp_id, bank_account_id) DO UPDATE
    SET credits_posted = r.credits_posted + EXCLUDED.credits_posted, debits_posted = r.debits_posted + EXCLUDED.debits_posted;
    PERFORM billing.record_sign_breach(p_merchant, t.account_type, t.currency, NULL, t.credits_posted, t.debits_posted)
       FROM billing.ledger_type_totals t
       JOIN billing.ledger_accounts a ON a.merchant_id = t.merchant_id AND a.book = t.book AND a.customer_id IS NULL
        AND a.account_type = t.account_type AND a.currency = t.currency AND a.psp_id IS NOT DISTINCT FROM t.psp_id
        AND a.bank_account_id IS NOT DISTINCT FROM t.bank_account_id
      WHERE t.merchant_id = p_merchant AND t.book = 'general'
        AND (a.debits_must_not_exceed_credits AND t.debits_posted > t.credits_posted
             OR a.credits_must_not_exceed_debits AND t.credits_posted > t.debits_posted)
        AND EXISTS (SELECT 1 FROM billing.ledger_rollup_pending p
                      JOIN billing.ledger_transfers x ON x.merchant_id = p.merchant_id AND x.id = p.transfer_id
                     WHERE p.merchant_id = p_merchant AND a.id IN (x.debit_account_id, x.credit_account_id))
      ORDER BY t.account_type, t.currency;
    INSERT INTO billing.ledger_daily AS r (merchant_id, book, currency, account_type, bucket_at, transfer_type, psp_id, bank_account_id, product_id, credits, debits)
    SELECT p_merchant, t.book, t.currency, a.account_type, date_bin('15 minutes', t.effective_at, TIMESTAMPTZ '2000-01-01 00:00:00+00'),
           t.transfer_type, a.psp_id, a.bank_account_id, t.product_id,
           sum(CASE WHEN a.id = t.credit_account_id THEN t.amount ELSE 0 END)::bigint,
           sum(CASE WHEN a.id = t.debit_account_id THEN t.amount ELSE 0 END)::bigint
      FROM billing.ledger_rollup_pending p
      JOIN billing.ledger_transfers t ON t.merchant_id = p.merchant_id AND t.id = p.transfer_id
      JOIN billing.ledger_accounts a ON a.merchant_id = t.merchant_id AND a.id IN (t.debit_account_id, t.credit_account_id)
     WHERE p.merchant_id = p_merchant
     GROUP BY 2, 3, 4, 5, 6, 7, 8, 9
     ORDER BY 2, 3, 4, 5, 6, 7, 8, 9
    ON CONFLICT (merchant_id, book, currency, account_type, bucket_at, transfer_type, psp_id, bank_account_id, product_id) DO UPDATE
    SET credits = r.credits + EXCLUDED.credits, debits = r.debits + EXCLUDED.debits;
    DELETE FROM billing.ledger_rollup_pending WHERE merchant_id = p_merchant;
END;
$$;

CREATE CONSTRAINT TRIGGER ledger_rollups_settle AFTER INSERT ON billing.ledger_rollup_pending DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION billing.settle_at_commit();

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
COMMENT ON TABLE billing.ledger_units IS 'A merchant''s own unit as the units book first counted it: written when a catalog write first names it or the book first holds it, under the units lock a settings change takes, with the scale its document in the file or Vault then declared. Loading a configuration that rescales or removes it serves this scale instead, with a finding. Retention: permanent, never pruned.';

CREATE TRIGGER immutable_ledger_units BEFORE DELETE OR UPDATE ON billing.ledger_units FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_ledger_units_truncate BEFORE TRUNCATE ON billing.ledger_units FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- When a merchant's general ledger booked its first receipt, by the clock
-- that stamps payments and invoices: the books' start. Recorded once, by the
-- payment writer that first books money; a later booking of an older payment
-- never moves it. ledger-audit checks only what was stored since.
CREATE TABLE billing.books_starts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    started_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT books_starts_pkey PRIMARY KEY (merchant_id)
);
COMMENT ON TABLE billing.books_starts IS 'One row per merchant: when its general ledger booked its first receipt, by the clock that stamps payments and invoices. ledger-audit checks the postings of what was stored since; what came before waits for the books'' rebuild. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.books_starts.started_at IS 'When the first receipt was booked, by the payment writer''s clock.';

CREATE TRIGGER immutable_books_starts BEFORE DELETE OR UPDATE ON billing.books_starts
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_books_starts_truncate BEFORE TRUNCATE ON billing.books_starts
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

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
                AND t.bank_account_id IS NOT DISTINCT FROM a.bank_account_id
           WHERE a.merchant_id=p_merchant GROUP BY a.book, a.currency
           HAVING sum(CASE WHEN a.book='general' AND a.customer_id IS NULL THEN coalesce(t.credits_posted::numeric-t.debits_posted::numeric,0)
                           ELSE a.credits_posted::numeric-a.debits_posted::numeric END)<>0)
       OR EXISTS (SELECT 1 FROM billing.ledger_transfers t
           JOIN billing.ledger_accounts d ON d.merchant_id=t.merchant_id AND d.id=t.debit_account_id
           JOIN billing.ledger_accounts c ON c.merchant_id=t.merchant_id AND c.id=t.credit_account_id WHERE t.merchant_id=p_merchant
           AND (d.currency<>t.currency OR c.currency<>t.currency OR d.book<>t.book OR c.book<>t.book
                OR (d.customer_id IS NOT NULL AND d.customer_id IS DISTINCT FROM t.customer_id)
                OR (c.customer_id IS NOT NULL AND c.customer_id IS DISTINCT FROM t.customer_id)))
       OR EXISTS (WITH legs AS (SELECT t.book, t.currency, a.account_type, a.psp_id, a.bank_account_id,
                CASE WHEN a.id=t.credit_account_id THEN t.amount ELSE 0 END AS credit,
                CASE WHEN a.id=t.debit_account_id THEN t.amount ELSE 0 END AS debit
                FROM billing.ledger_transfers t JOIN billing.ledger_accounts a ON a.merchant_id=t.merchant_id AND a.id IN (t.debit_account_id, t.credit_account_id)
                WHERE t.merchant_id=p_merchant),
            logged AS (SELECT book, currency, account_type, psp_id, bank_account_id, sum(credit)::bigint AS credits, sum(debit)::bigint AS debits FROM legs GROUP BY 1, 2, 3, 4, 5),
            kept AS (SELECT book, currency, account_type, psp_id, bank_account_id, credits_posted, debits_posted FROM billing.ledger_type_totals WHERE merchant_id=p_merchant)
           (SELECT * FROM logged EXCEPT SELECT * FROM kept) UNION ALL (SELECT * FROM kept EXCEPT SELECT * FROM logged))
       OR EXISTS (WITH legs AS (SELECT t.book, t.currency, a.account_type,
                date_bin('15 minutes', t.effective_at, TIMESTAMPTZ '2000-01-01 00:00:00+00') AS bucket_at, t.transfer_type, a.psp_id, a.bank_account_id, t.product_id,
                CASE WHEN a.id=t.credit_account_id THEN t.amount ELSE 0 END AS credit,
                CASE WHEN a.id=t.debit_account_id THEN t.amount ELSE 0 END AS debit
                FROM billing.ledger_transfers t JOIN billing.ledger_accounts a ON a.merchant_id=t.merchant_id AND a.id IN (t.debit_account_id, t.credit_account_id)
                WHERE t.merchant_id=p_merchant),
            logged AS (SELECT book, currency, account_type, bucket_at, transfer_type, psp_id, bank_account_id, product_id, sum(credit)::bigint AS credits, sum(debit)::bigint AS debits FROM legs GROUP BY 1, 2, 3, 4, 5, 6, 7, 8),
            kept AS (SELECT book, currency, account_type, bucket_at, transfer_type, psp_id, bank_account_id, product_id, credits, debits FROM billing.ledger_daily WHERE merchant_id=p_merchant)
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

-- orders_attempt_id_fkey references order_attempts and is added after it.
-- orders_payment_id_fkey references payments and is added after it.
CREATE TABLE billing.invoices (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    origin text NOT NULL CHECK (origin IN ('customer', 'merchant', 'subscription', 'usage')),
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
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT invoices_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    CONSTRAINT invoices_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT invoices_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id),
    CONSTRAINT invoices_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id),
    CONSTRAINT invoices_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id),
    CONSTRAINT invoices_checkout_invoice_id_fkey FOREIGN KEY (merchant_id, checkout_invoice_id) REFERENCES billing.invoices (merchant_id, id) ON DELETE SET NULL (checkout_invoice_id) DEFERRABLE INITIALLY DEFERRED,
    -- The registry's currencies (internal/currency); every other code is a merchant's unit.
    CONSTRAINT invoices_complete_payment_check CHECK (status <> 'complete' OR total = 0 OR payment_id IS NOT NULL OR origin = 'usage' OR collection_owner <> 'engine'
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
        AND (status <> 'complete' OR amount_paid IS NULL OR amount_paid = total)
        AND collection_failure_count >= 0
        AND (next_collection_attempt_at IS NULL OR origin = 'usage')
        AND (collection_failed_at IS NULL OR origin = 'usage')
    ),
    CONSTRAINT invoices_canceled_check CHECK (status <> 'canceled' OR canceled_at IS NOT NULL),
    CONSTRAINT invoices_complete_check CHECK ((status = 'complete') = (number IS NOT NULL AND completed_at IS NOT NULL)),
    CONSTRAINT invoices_expired_check CHECK (status <> 'expired' OR expired_at IS NOT NULL),
    CONSTRAINT invoices_payment_status_check CHECK (CASE status WHEN 'open' THEN (payment_status IN ('requires_payment_method', 'requires_action')) WHEN 'processing' THEN (payment_status = 'processing') WHEN 'complete' THEN (payment_status = 'succeeded') ELSE (payment_status IN ('requires_payment_method', 'succeeded')) END),
    CHECK (status IN ('open', 'processing', 'complete', 'canceled', 'expired', 'void', 'uncollectible')),
    CONSTRAINT invoices_succeeded_check CHECK ((payment_status = 'succeeded') = (status = 'complete' OR payment_id IS NOT NULL)),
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
COMMENT ON TABLE billing.invoices IS 'One payable (in_ id): frozen lines and total in one currency, paid by at most one live invoice attempt at a time: a purchase, or a renewal of an engine-owned subscription. A decline leaves it open with last_payment_error; it is numbered from invoice_number_seq when complete. idempotency_key is the scoped Idempotency-Key of the request that created it, kept as long as the invoice. Retention: unpaid canceled and expired invoices that never started a payment attempt are deleted 397 days after they closed; every other invoice is permanent.';
COMMENT ON COLUMN billing.invoices.origin IS 'customer (the customer''s own purchase), merchant (an unpaid invoice the merchant created for them), subscription (a renewal of an engine-owned subscription) or usage (owed charges billed in arrears for a period).';
COMMENT ON COLUMN billing.invoices.status IS 'open (takes payment, or awaits the customer''s action on it), processing (the provider has its payment), complete (paid and fulfilled), canceled or expired (a purchase closed unpaid), void (a renewal its subscription''s end left unowed, or a usage invoice the merchant voided), uncollectible (a usage invoice the merchant wrote off; collecting it reopens it).';
COMMENT ON COLUMN billing.invoices.number IS 'The invoice number, taken from invoice_number_seq when the invoice completes; unique per merchant, not consecutive.';
COMMENT ON COLUMN billing.invoices.payment_method_id IS 'The card the latest attempt charged; a card the attempt saved from the customer''s token stays as evidence after it is removed.';
COMMENT ON COLUMN billing.invoices.attempt_id IS 'The invoice attempt last started for the invoice.';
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
COMMENT ON COLUMN billing.invoices.subscription_bill_kind IS 'Initial observed enrollment, renewal, or a separate adjustment bill; NULL on a provider receipt of a subscription whose start no source recorded, on or before its earliest evidence (it may be the initial). Provider bills use scoped provider identity rather than period timestamps as document identity.';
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
COMMENT ON CONSTRAINT invoices_complete_payment_check ON billing.invoices IS 'A complete invoice was paid by its payment, unless it was free, is a usage invoice, is collected by a provider, or is in a merchant''s unit: the customer''s balance paid it, in credit_spend legs naming the invoice.';

-- Checkout measures read checkouts by creation and sales by payment.
CREATE INDEX invoices_checkout_created_at_idx ON billing.invoices (merchant_id, created_at)
    WHERE purchase_number IS NOT NULL;
CREATE INDEX invoices_checkout_invoice_id_idx ON billing.invoices (merchant_id, checkout_invoice_id)
    WHERE checkout_invoice_id IS NOT NULL;
CREATE INDEX invoices_closed_at_unpaid_idx ON billing.invoices (merchant_id, COALESCE(canceled_at, expired_at))
    WHERE status IN ('canceled', 'expired') AND payment_id IS NULL AND attempt_id IS NULL;
CREATE INDEX invoices_created_at_id_idx ON billing.invoices (merchant_id, created_at DESC, id DESC);
CREATE INDEX invoices_customer_id_created_at_id_idx ON billing.invoices (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX invoices_customer_purchases_idx ON billing.invoices (merchant_id, customer_id)
    WHERE status = 'complete' AND (origin IN ('customer', 'merchant') OR subscription_bill_kind = 'initial');
CREATE INDEX invoices_due_at_open_idx ON billing.invoices (merchant_id, due_at)
    WHERE status = 'open' AND due_at IS NOT NULL;
CREATE INDEX invoices_expires_at_live_idx ON billing.invoices (merchant_id, expires_at) WHERE status = 'open';
CREATE INDEX invoices_id_idx ON billing.invoices (id);
CREATE UNIQUE INDEX invoices_idempotency_key_key ON billing.invoices (merchant_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;
CREATE UNIQUE INDEX invoices_number_key ON billing.invoices (merchant_id, number) WHERE number IS NOT NULL;
CREATE UNIQUE INDEX invoices_open_lines_key ON billing.invoices (merchant_id, customer_id, lines_digest)
    WHERE status = 'open' AND lines_digest IS NOT NULL;
CREATE UNIQUE INDEX invoices_pay_url_secret_hash_key ON billing.invoices (pay_url_secret_hash)
    WHERE pay_url_secret_hash IS NOT NULL;
CREATE INDEX invoices_payment_method_id_idx ON billing.invoices (merchant_id, payment_method_id)
    WHERE payment_method_id IS NOT NULL;
CREATE UNIQUE INDEX invoices_renewal_key ON billing.invoices (merchant_id, subscription_id, period_starts_at)
    WHERE origin = 'subscription' AND collection_owner = 'engine' AND subscription_bill_kind = 'renewal';
CREATE INDEX invoices_sale_completed_at_idx ON billing.invoices (merchant_id, completed_at)
    WHERE purchase_number IS NOT NULL AND status = 'complete';
CREATE INDEX invoices_subscription_period_idx ON billing.invoices (merchant_id, subscription_id, period_starts_at)
    WHERE origin = 'subscription';
CREATE INDEX invoices_usage_collection_due_idx ON billing.invoices (next_collection_attempt_at, merchant_id, id)
    WHERE origin = 'usage' AND status = 'open' AND collection_method = 'charge_automatically' AND next_collection_attempt_at IS NOT NULL;
CREATE INDEX invoices_usage_open_idx ON billing.invoices (merchant_id, customer_id, currency)
    WHERE origin = 'usage' AND status IN ('open', 'processing', 'uncollectible');
CREATE UNIQUE INDEX invoices_usage_period_key ON billing.invoices (merchant_id, customer_id, currency, period_starts_at, period_ends_at)
    WHERE origin = 'usage';

-- Every writer of a subscription's bill (engine renewals, provider bills,
-- imports) copies the subscription's checkout: one row read.
CREATE FUNCTION billing.assign_checkout_invoice() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    SELECT s.checkout_invoice_id INTO NEW.checkout_invoice_id
    FROM billing.subscriptions s
    WHERE s.merchant_id = NEW.merchant_id AND s.id = NEW.subscription_id;
    RETURN NEW;
END;
$$;
CREATE TRIGGER assign_checkout_invoice BEFORE INSERT ON billing.invoices
    FOR EACH ROW WHEN (NEW.origin = 'subscription' AND NEW.checkout_invoice_id IS NULL) EXECUTE FUNCTION billing.assign_checkout_invoice();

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
    credit_grant_snapshot jsonb,
    invoice_id uuid,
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
    CONSTRAINT payments_invoice_required CHECK (invoice_id IS NOT NULL),
    CONSTRAINT payments_refund_reason_check CHECK ((refund_reason IS NULL) OR (refund_reason IN ('requested_by_customer', 'duplicate', 'fraudulent', 'fraud_warning', 'dispute_prevention', 'charged_after_cancel', 'other', 'unknown'))),
    CONSTRAINT payments_refund_reason_kind_check CHECK ((refund_reason IS NOT NULL) = ((reversal_kind IS NOT NULL) AND (reversal_kind = 'refund')))
);
COMMENT ON TABLE billing.payments IS 'Records of all payment transactions. Retention: permanent, never pruned.';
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
COMMENT ON COLUMN billing.payments.credit_grant_snapshot IS 'Accepted credit promise and first successful fulfillment dates; independent of subsequent catalog edits.';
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
CREATE INDEX payments_destructive_scale_idx ON billing.payments (merchant_id, customer_id, purchased_at)
    WHERE status = 'succeeded' AND amount > 0 AND refunded_payment_id IS NULL AND deleted_at IS NULL;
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

CREATE FUNCTION billing.enqueue_payment_settlement_event() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NEW; END IF;
    IF NEW.status = 'succeeded'
       AND NEW.amount > 0
       AND NEW.refunded_payment_id IS NULL
       AND NEW.money_movement = 'rail'
       AND (TG_OP = 'INSERT' OR OLD.status IS DISTINCT FROM NEW.status)
    THEN
        INSERT INTO billing.host_outbox (merchant_id, event_type, subject_type, subject_id, payment_id, amount, currency, occurred_at, dedupe_key)
        VALUES (NEW.merchant_id, 'payment.settled', 'payment', NEW.id, NEW.id, NEW.amount, NEW.currency,
                COALESCE(NEW.purchased_at, NEW.created_at, now()), 'payment:' || NEW.id::text)
        ON CONFLICT (merchant_id, dedupe_key) DO NOTHING;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER payments_enqueue_settlement_event AFTER INSERT OR UPDATE OF status ON billing.payments
    FOR EACH ROW EXECUTE FUNCTION billing.enqueue_payment_settlement_event();

-- Trust tiers graduate by what a customer paid. customer_paid_totals keeps,
-- per customer and currency, what it paid net of refunds and chargebacks and
-- when it first paid; the payments trigger writes it in the transaction that
-- settles, refunds or charges back a payment, and billing.trust_tier reads it
-- with the merchant's rules.

CREATE TABLE billing.customer_paid_totals (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    net_paid_amount bigint NOT NULL,
    first_paid_at timestamptz,
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT customer_paid_totals_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id)
);
COMMENT ON TABLE billing.customer_paid_totals IS 'What a customer paid in a currency, net of refunds and chargebacks, and when it first paid: what the merchant''s trust tier rules read. Written only by the payments trigger, which rebuilds it on restore.';
COMMENT ON COLUMN billing.customer_paid_totals.net_paid_amount IS 'Settled receipts (books.ReceiptOf: taken at a rail on a PSP, or recorded by the merchant) plus the signed amounts of their settled refunds, chargebacks and won disputes, in native units.';
COMMENT ON COLUMN billing.customer_paid_totals.first_paid_at IS 'The earliest settled receipt''s purchased_at; NULL when none counts.';

-- A payment's part in its customer's paid totals: a settled receipt adds its
-- amount and may be the first payment; a settled refund, chargeback or won
-- dispute of a receipt adds its own signed amount. A receipt that stops
-- counting (pruned or deleted) hands first_paid_at to the next one.
CREATE FUNCTION billing.payment_paid_totals() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    sign integer;
    p record;
    receipt boolean;
BEGIN
    FOREACH sign IN ARRAY CASE TG_OP WHEN 'INSERT' THEN ARRAY[1] WHEN 'DELETE' THEN ARRAY[-1] ELSE ARRAY[-1, 1] END LOOP
        IF sign < 0 THEN p := OLD; ELSE p := NEW; END IF;
        CONTINUE WHEN p.deleted_at IS NOT NULL;
        receipt := p.reversal_kind IS NULL AND p.amount > 0 AND p.status IN ('succeeded', 'refunded')
            AND (p.channel = 'manual' OR p.money_movement = 'rail' AND p.psp_id IS NOT NULL);
        CONTINUE WHEN NOT receipt AND NOT (p.reversal_kind IS NOT NULL AND p.status = 'succeeded' AND p.amount <> 0
            AND EXISTS (SELECT 1 FROM billing.payments o WHERE o.merchant_id = p.merchant_id AND o.id = p.refunded_payment_id
                AND (o.channel = 'manual' OR o.money_movement = 'rail' AND o.psp_id IS NOT NULL)));
        INSERT INTO billing.customer_paid_totals AS t (merchant_id, customer_id, currency, net_paid_amount, first_paid_at)
        VALUES (p.merchant_id, p.customer_id, p.currency, sign * p.amount, CASE WHEN receipt AND sign > 0 THEN p.purchased_at END)
        ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE
            SET net_paid_amount = t.net_paid_amount + EXCLUDED.net_paid_amount, first_paid_at = LEAST(t.first_paid_at, EXCLUDED.first_paid_at);
        IF receipt AND sign < 0 THEN
            UPDATE billing.customer_paid_totals t SET first_paid_at = (
                SELECT min(o.purchased_at) FROM billing.payments o
                WHERE o.merchant_id = p.merchant_id AND o.customer_id = p.customer_id AND o.currency = p.currency
                  AND o.deleted_at IS NULL AND o.reversal_kind IS NULL AND o.amount > 0 AND o.status IN ('succeeded', 'refunded')
                  AND (o.channel = 'manual' OR o.money_movement = 'rail' AND o.psp_id IS NOT NULL))
            WHERE t.merchant_id = p.merchant_id AND t.customer_id = p.customer_id AND t.currency = p.currency
              AND t.first_paid_at = p.purchased_at;
        END IF;
    END LOOP;
    RETURN NULL;
END;
$$;
CREATE TRIGGER payments_paid_totals AFTER INSERT OR DELETE OR UPDATE OF status, amount, currency, deleted_at, purchased_at, money_movement, psp_id ON billing.payments
    FOR EACH ROW EXECUTE FUNCTION billing.payment_paid_totals();

-- A customer's trust tier in one currency: its explicit level, else the
-- highest tier whose rule its paid totals meet at p_now, else the default.
-- p_trust is the merchant's {default: tier, rules: {currency: [{tier,
-- net_paid_amount, days}]}}, each currency's highest tier first
-- (merchantconfig.Settings.TrustParam).
CREATE FUNCTION billing.trust_tier(p_trust jsonb, p_currency text, p_explicit text, p_net_paid bigint, p_first_paid_at timestamptz, p_now timestamptz) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT COALESCE(NULLIF(p_explicit, ''), (
    SELECT r.rule ->> 'tier'
    FROM jsonb_array_elements(p_trust -> 'rules' -> p_currency) WITH ORDINALITY AS r(rule, n)
    WHERE COALESCE(p_net_paid, 0) >= (r.rule ->> 'net_paid_amount')::bigint
      AND ((r.rule ->> 'days')::integer = 0 OR p_first_paid_at <= p_now - (r.rule ->> 'days')::integer * interval '24 hours')
    ORDER BY r.n
    LIMIT 1), p_trust ->> 'default')
$$;

ALTER TABLE billing.invoices ADD CONSTRAINT invoices_payment_id_fkey
    FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE billing.invoice_attempts (
    id uuid NOT NULL DEFAULT uuidv7(),
    rail text NOT NULL,
    status text NOT NULL,
    amount bigint,
    currency text CHECK (currency IS NULL OR currency ~ '^[A-Z0-9]{3,12}$'),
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
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT invoice_attempts_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT invoice_attempts_customer_id_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT invoice_attempts_customer_id_subscription_id_fkey FOREIGN KEY (merchant_id, customer_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, customer_id, id),
    CONSTRAINT invoice_attempts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT invoice_attempts_destructive_run_id_destructive_run_class_fkey FOREIGN KEY (merchant_id, destructive_run_id, destructive_run_class) REFERENCES billing.maintenance_runs (merchant_id, id, run_class) ON DELETE RESTRICT,
    CONSTRAINT invoice_attempts_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id),
    CHECK (status IN ('created', 'requires_action', 'processing', 'succeeded', 'failed', 'expired', 'canceled'))
);
COMMENT ON TABLE billing.invoice_attempts IS 'An invoice payment attempt: provider execution and any customer action are tied to the invoice. Retention: attempts that expired without reaching a provider are deleted 90 days after expires_at; every other attempt is permanent.';
COMMENT ON COLUMN billing.invoice_attempts.psp_id IS 'PSP selected for this attempt. Required.';
COMMENT ON COLUMN billing.invoice_attempts.deleted_at IS 'Soft delete: set, the row is invisible to every live read. Only `openrails prune` sets it, and `openrails undo-run` clears it.';
COMMENT ON COLUMN billing.invoice_attempts.invoice_id IS 'The invoice this payment attempt pays.';

CREATE INDEX invoice_attempts_customer_id_idx ON billing.invoice_attempts (merchant_id, customer_id);
CREATE INDEX invoice_attempts_destructive_run_id_idx ON billing.invoice_attempts (merchant_id, destructive_run_id)
    WHERE destructive_run_id IS NOT NULL;
CREATE INDEX invoice_attempts_expires_at_abandoned_idx ON billing.invoice_attempts (merchant_id, expires_at)
    WHERE status = 'expired' AND deleted_at IS NULL AND payment_id IS NULL AND subscription_id IS NULL AND transaction_id IS NULL;
CREATE INDEX invoice_attempts_expires_at_expirable_idx ON billing.invoice_attempts (merchant_id, expires_at)
    WHERE expires_at IS NOT NULL AND deleted_at IS NULL AND status IN ('created', 'requires_action');
CREATE INDEX invoice_attempts_invoice_id_idx ON billing.invoice_attempts (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL;
CREATE UNIQUE INDEX invoice_attempts_invoice_id_live_key ON billing.invoice_attempts (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL AND status IN ('created', 'requires_action', 'processing') AND deleted_at IS NULL;
CREATE INDEX invoice_attempts_payment_id_idx ON billing.invoice_attempts (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX invoice_attempts_psp_id_idx ON billing.invoice_attempts (merchant_id, psp_id);
CREATE UNIQUE INDEX invoice_attempts_psp_id_reference_key ON billing.invoice_attempts (merchant_id, psp_id, reference)
    WHERE reference IS NOT NULL AND deleted_at IS NULL;
CREATE UNIQUE INDEX invoice_attempts_psp_id_transaction_id_key ON billing.invoice_attempts (merchant_id, psp_id, transaction_id)
    WHERE transaction_id IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX invoice_attempts_subscription_id_idx ON billing.invoice_attempts (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;
CREATE UNIQUE INDEX invoice_attempts_transaction_id_key ON billing.invoice_attempts (transaction_id)
    WHERE rail = 'solana' AND transaction_id IS NOT NULL AND deleted_at IS NULL;

ALTER TABLE billing.invoices ADD CONSTRAINT invoices_attempt_id_fkey
    FOREIGN KEY (merchant_id, attempt_id) REFERENCES billing.invoice_attempts (merchant_id, id) ON DELETE SET NULL (attempt_id) DEFERRABLE INITIALLY DEFERRED;

-- Holds for every new row; rows that predate it are not checked.
ALTER TABLE billing.invoice_attempts ADD CONSTRAINT invoice_attempts_invoice_terms_check
    CHECK (invoice_id IS NOT NULL AND amount IS NOT NULL AND currency IS NOT NULL) NOT VALID;

CREATE TABLE billing.grants (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    product_id uuid,
    kind text NOT NULL CHECK (kind IN ('entitlement', 'ownership', 'access')),
    source_type text NOT NULL,
    source_id text CHECK (octet_length(source_id) BETWEEN 1 AND 255),
    payment_id uuid,
    event text NOT NULL CHECK (event IN ('grant', 'revoke', 'expire', 'supersede')),
    supersedes_id uuid,
    spec_snapshot jsonb,
    starts_at timestamptz,
    ends_at timestamptz,
    reason text,
    created_at timestamptz NOT NULL DEFAULT now(),
    actor text CHECK (actor IS NULL OR octet_length(actor) BETWEEN 1 AND 255),
    grant_reason text,
    quantity integer CHECK (quantity IS NULL OR quantity >= 1),
    import_as_of timestamptz,
    import_root_id uuid,
    first_seen_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT grants_customer_id_id_key UNIQUE (merchant_id, customer_id, id),
    CONSTRAINT grants_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT grants_customer_id_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT grants_customer_id_supersedes_id_fkey FOREIGN KEY (merchant_id, customer_id, supersedes_id) REFERENCES billing.grants (merchant_id, customer_id, id),
    CONSTRAINT grants_import_root_id_fkey FOREIGN KEY (merchant_id, customer_id, import_root_id) REFERENCES billing.grants (merchant_id, customer_id, id),
    CONSTRAINT grants_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CONSTRAINT grants_access_product_check CHECK (kind <> 'access' OR (product_id IS NOT NULL AND spec_snapshot IS NULL AND source_id IS NOT NULL)),
    CONSTRAINT grants_access_grant_reason_check CHECK (
        NOT (kind = 'access' AND source_type = 'grant' AND event = 'grant')
        OR (grant_reason IS NOT NULL AND actor IS NOT NULL)
    ),
    CONSTRAINT grants_grant_reason_check CHECK (
        grant_reason IS NULL
        OR (grant_reason IN ('comp', 'staff', 'import', 'migration') AND kind = 'access' AND source_type = 'grant')
    ),
    CONSTRAINT grants_import_metadata_check CHECK (
        (import_as_of IS NULL AND import_root_id IS NULL)
        OR (import_as_of IS NOT NULL AND kind = 'access' AND event = 'grant' AND source_type = 'grant' AND grant_reason = 'import' AND actor = 'import')
    ),
    CHECK (source_type IN ('purchase', 'subscription', 'admin', 'grace', 'grant')),
    CONSTRAINT grants_event_supersedes_check CHECK ((event = 'grant') = (supersedes_id IS NULL)),
    CONSTRAINT grants_termination_no_window_check CHECK (event = 'grant' OR ends_at IS NULL),
    CONSTRAINT grants_valid_window_check CHECK (ends_at IS NULL OR COALESCE(starts_at, first_seen_at) < ends_at),
    CONSTRAINT grants_first_seen_check CHECK (CASE WHEN event = 'grant' THEN (starts_at IS NULL) = (first_seen_at IS NOT NULL)
        ELSE starts_at IS NOT NULL AND first_seen_at IS NULL END)
);
COMMENT ON TABLE billing.grants IS 'Append-only grant ledger. Immutable events (grant/revoke/expire/supersede); the live product access windows and ownership are DERIVED projections folded from this log. Credit lots are credit_grants. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.grants.kind IS 'access: a product for a window, whose keys are read from the product at check time. entitlement and ownership are history from before product access.';
COMMENT ON COLUMN billing.grants.event IS 'Grant roots a grant; revoke/expire/supersede are new rows referencing it via supersedes_id. The grant row is never updated.';
COMMENT ON COLUMN billing.grants.spec_snapshot IS 'The keys a historical entitlement grant carried; NULL on access grants.';
COMMENT ON COLUMN billing.grants.actor IS 'Who granted a free product: the operator or credential. Required on grant-sourced access grants.';
COMMENT ON COLUMN billing.grants.grant_reason IS 'Why a free product was granted: comp, staff, import or migration. Required on grant-sourced access grants; reason stays a free-text note.';
COMMENT ON COLUMN billing.grants.quantity IS 'Seats an access grant gives: its per-seat subscription''s quantity; NULL otherwise.';
COMMENT ON COLUMN billing.grants.import_as_of IS 'Evidence horizon of an imported admin grant declaration. NULL on grants recorded before import revisions were supported.';
COMMENT ON COLUMN billing.grants.import_root_id IS 'Original imported admin grant for a replacement window. Replacements take effect no earlier than import_as_of; the root retains the permanent source key.';
COMMENT ON COLUMN billing.grants.first_seen_at IS 'Set exactly when a grant''s start is unknown: the earliest evidence it was held (an imported comp''s first as_of, a period''s import as_of). Its window is known held from there; nothing reads it as the start.';
COMMENT ON COLUMN billing.grants.starts_at IS 'A grant''s start, NULL when no source recorded it (first_seen_at then bounds it); a revoke, expire or supersede event''s valid-time instant.';
COMMENT ON CONSTRAINT grants_termination_no_window_check ON billing.grants IS 'Only grant events carry an access window; revoke/expire/supersede are window-less point events (valid-time instant on starts_at, transaction time on created_at).';

CREATE UNIQUE INDEX grants_access_idempotency_key ON billing.grants (merchant_id, source_id)
    WHERE kind = 'access' AND event = 'grant' AND source_type = 'grant' AND grant_reason <> 'migration' AND import_root_id IS NULL;
COMMENT ON INDEX billing.grants_access_idempotency_key IS 'A free product grant root permanently owns its source id. Imported replacements reference that root.';
CREATE UNIQUE INDEX grants_access_once_key ON billing.grants (merchant_id, customer_id, product_id, source_type, source_id, starts_at) NULLS NOT DISTINCT
    WHERE kind = 'access' AND event = 'grant' AND source_type <> 'grace' AND import_root_id IS NULL;
CREATE UNIQUE INDEX grants_access_purchase_key ON billing.grants (merchant_id, payment_id, product_id)
    WHERE kind = 'access' AND event = 'grant' AND source_type = 'purchase';

CREATE INDEX grants_customer_id_kind_idx ON billing.grants (merchant_id, customer_id, kind)
    WHERE event = 'grant';

CREATE UNIQUE INDEX grants_import_revision_key ON billing.grants (merchant_id, source_id, import_as_of)
    WHERE import_as_of IS NOT NULL;
CREATE INDEX grants_payment_id_idx ON billing.grants (merchant_id, payment_id) WHERE payment_id IS NOT NULL;
CREATE INDEX grants_product_id_idx ON billing.grants (merchant_id, product_id) WHERE product_id IS NOT NULL;

CREATE INDEX grants_source_type_source_id_idx ON billing.grants (merchant_id, source_type, source_id)
    WHERE source_id IS NOT NULL;
CREATE UNIQUE INDEX grants_supersedes_id_key ON billing.grants (merchant_id, supersedes_id)
    WHERE supersedes_id IS NOT NULL;

CREATE TRIGGER immutable_grants BEFORE DELETE OR UPDATE ON billing.grants
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_grants_truncate BEFORE TRUNCATE ON billing.grants
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.product_access (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    product_id uuid NOT NULL,
    grant_id uuid NOT NULL,
    source_type text NOT NULL,
    source_id text NOT NULL CHECK (octet_length(source_id) BETWEEN 1 AND 255),
    payment_id uuid,
    starts_at timestamptz NOT NULL,
    ends_at timestamptz,
    revoked_at timestamptz,
    revoke_reason text,
    deleted_at timestamptz,
    destructive_run_id uuid,
    destructive_run_class text GENERATED ALWAYS AS (CASE WHEN destructive_run_id IS NOT NULL THEN 'destructive' ELSE NULL END) STORED,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    quantity integer CHECK (quantity IS NULL OR quantity >= 1),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT product_access_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT product_access_destructive_run_id_fkey FOREIGN KEY (merchant_id, destructive_run_id, destructive_run_class) REFERENCES billing.maintenance_runs (merchant_id, id, run_class) ON DELETE RESTRICT,
    CONSTRAINT product_access_grant_id_fkey FOREIGN KEY (merchant_id, customer_id, grant_id) REFERENCES billing.grants (merchant_id, customer_id, id),
    CONSTRAINT product_access_payment_id_fkey FOREIGN KEY (merchant_id, customer_id, payment_id) REFERENCES billing.payments (merchant_id, customer_id, id),
    CONSTRAINT product_access_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id),
    CHECK (source_type IN ('purchase', 'subscription', 'grace', 'grant')),
    CONSTRAINT product_access_valid_time_window_check CHECK (ends_at IS NULL OR starts_at < ends_at),
    CONSTRAINT product_access_revoke_fields_together_check CHECK ((revoked_at IS NULL) = (revoke_reason IS NULL))
);
COMMENT ON TABLE billing.product_access IS 'Product access windows projected from access grants: a purchase, a subscription period, a grace allowance or a free grant of one product for [starts_at, ends_at). A customer holds the keys the product grants while a window is live; windows may overlap and reads take their union. Rebuildable from the grant ledger.';
COMMENT ON COLUMN billing.product_access.source_id IS 'The source''s own id: the payment of a purchase, the subscription of a period or grace allowance, the idempotency key of a free grant.';
COMMENT ON COLUMN billing.product_access.deleted_at IS 'A window removed before it started (a canceled future period or a refunded future rental): it never granted access.';
COMMENT ON COLUMN billing.product_access.quantity IS 'Seats the window gives, from its grant; NULL unless per seat.';
COMMENT ON COLUMN billing.product_access.starts_at IS 'When the window is known held from: its grant''s start, or for a grant whose start no source recorded, its grant''s first_seen_at. Readers of the start itself read the grant.';

CREATE INDEX product_access_closed_at_idx ON billing.product_access (merchant_id, LEAST(COALESCE(ends_at, 'infinity'::timestamp with time zone), COALESCE(revoked_at, 'infinity'::timestamp with time zone)))
    WHERE (ends_at IS NOT NULL OR revoked_at IS NOT NULL) AND deleted_at IS NULL;
CREATE INDEX product_access_customer_created_idx ON billing.product_access (merchant_id, customer_id, id);
CREATE INDEX product_access_customer_idx ON billing.product_access (merchant_id, customer_id, product_id) INCLUDE (starts_at, ends_at, quantity)
    WHERE revoked_at IS NULL AND deleted_at IS NULL;
COMMENT ON INDEX billing.product_access_customer_idx IS 'A customer''s live products, windows and seats: exact checks probe it per product granting a key; prefix reads walk it once.';
CREATE INDEX product_access_destructive_run_id_idx ON billing.product_access (merchant_id, destructive_run_id)
    WHERE destructive_run_id IS NOT NULL;
CREATE UNIQUE INDEX product_access_grant_key ON billing.product_access (merchant_id, grant_id)
    WHERE deleted_at IS NULL;
-- The members read finds open-ended windows (grants, renewal grace held
-- indefinitely) without scanning every window.
CREATE INDEX product_access_open_idx ON billing.product_access (merchant_id, starts_at)
    WHERE ends_at IS NULL AND revoked_at IS NULL AND deleted_at IS NULL;
COMMENT ON INDEX billing.product_access_open_idx IS 'Windows with no end and not revoked: the members read takes them with the windows closing in its range (product_access_closed_at_idx).';
CREATE INDEX product_access_payment_idx ON billing.product_access (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX product_access_product_idx ON billing.product_access (merchant_id, product_id, customer_id) INCLUDE (starts_at, ends_at)
    WHERE revoked_at IS NULL AND deleted_at IS NULL;
COMMENT ON INDEX billing.product_access_product_idx IS 'A product''s live holders in customer order: reverse lookups and affected-holder counts.';
CREATE INDEX product_access_source_idx ON billing.product_access (merchant_id, source_type, source_id);

CREATE TRIGGER product_access_release_ownership_claims AFTER UPDATE OF revoked_at, deleted_at ON billing.product_access
    FOR EACH ROW EXECUTE FUNCTION billing.release_ended_ownership_claims();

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
COMMENT ON TABLE billing.invoice_lines IS 'One line of an invoice, frozen at creation: a price, its quantity (seats on a per-seat recurring price, units of a consumable, NULL on any other recurring price) and amounts, the ownership rule it was sold under, and what paying it produced (subscription_id, product_access_id). Retention: deleted with their invoice.';
COMMENT ON COLUMN billing.invoice_lines.claim_key IS 'product:<id> or tier_group:<group>: the ownership a unique line claims while its invoice is live.';
COMMENT ON COLUMN billing.invoice_lines.source IS 'A usage line''s accrual source (e.g. metered:<meter>); NULL on a priced line.';
COMMENT ON COLUMN billing.invoice_lines.provider_amount IS 'The finalized provider amount is authoritative, including exact seat rounding and explicit signed provider adjustments; quantity and unit amount remain the accepted snapshot.';
COMMENT ON COLUMN billing.invoice_lines.provider_access_default IS 'Frozen access choice accepted on a provider bill: use its verified service-period end, otherwise the explicit hourly duration.';
COMMENT ON COLUMN billing.invoice_lines.billing_interval_months IS 'Accepted calendar-month cadence. NULL preserves historical fixed-hour and one-time lines. The initial completed invoice fixes the UTC calendar anchor.';
COMMENT ON COLUMN billing.invoice_lines.price_id IS 'The price the line was sold at. NULL on a source line, and on an imported sale whose source recorded no price (it names its product).';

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
    revoked_at timestamptz,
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
COMMENT ON TABLE billing.credit_grants IS 'Credit lots: units of a currency or merchant unit credited to a customer''s balance, spent soonest expiry first. Every movement of a lot''s units is a ledger transfer naming it; units_credited and units_debited count the legs on its balance account. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.credit_grants.account_id IS 'The customer''s balance account the lot''s units sit in; only legs on it move the lot''s counters.';
COMMENT ON COLUMN billing.credit_grants.unit IS 'What the lot counts: a registry currency, or a merchant-defined unit.';
COMMENT ON COLUMN billing.credit_grants.funding_source IS 'purchase and recurring were paid (a one-off invoice line, or a recurring price''s cycle); grant and promotion were given; import came from another system and may declare what was paid.';
COMMENT ON COLUMN billing.credit_grants.paid_amount IS 'What was paid for the lot, in paid_currency (a registry currency); NULL for a gift. A pack of a merchant''s unit is paid in any currency: its rate is paid_amount over units, bonus units included.';
COMMENT ON COLUMN billing.credit_grants.source IS 'The label the funding named, part of its once-only key.';
COMMENT ON COLUMN billing.credit_grants.source_id IS 'The funding''s own id: the caller''s key, or the payment that bought the lot. Unique per customer.';
COMMENT ON COLUMN billing.credit_grants.invoker IS 'Who funded the lot: the customer, or the staff or host that granted it.';
COMMENT ON COLUMN billing.credit_grants.revoked_at IS 'When the lot''s live revocation took effect; kept by its credit_grant_events.';
COMMENT ON COLUMN billing.credit_grants.units_credited IS 'Units the ledger credited to the lot on its balance account: deposits, bonuses, restores and reinstatements. Kept by ledger_transfers_apply_lot_counters.';
COMMENT ON COLUMN billing.credit_grants.units_debited IS 'Units the ledger debited from the lot on its balance account: spends, repayments, expiries, revocations and refunds. Remaining is units_credited - units_debited.';
COMMENT ON COLUMN billing.credit_grants.units_refunding IS 'Units pending refunds of the lot''s payment withdrew from its balance (credit_refund at their own ids): off the balance at once, their money still deferred until each refund settles, or back on the balance (credit_refund_restore) when one fails. Kept by billing.credit_grant_refunding.';
COMMENT ON COLUMN billing.credit_grants.deferred_credited IS 'Money of the lot''s price the general ledger deferred: legs crediting its customer''s deferred_revenue_credit in paid_currency (in unit for a lot given back at face, a usage reversal) that name the lot. Kept by ledger_transfers_apply_lot_deferred.';
COMMENT ON COLUMN billing.credit_grants.deferred_debited IS 'Money of the lot released from deferral: spent, broken, forfeited or refunded. deferred_credited - deferred_debited is what its remaining units are worth at its rate.';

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
    WHERE revoked_at IS NULL AND units_credited > units_debited;
COMMENT ON INDEX billing.credit_grants_live_idx IS 'Lots with units left: spending, expiry and balance watches read only these.';
CREATE INDEX credit_grants_refunding_idx ON billing.credit_grants (merchant_id, customer_id, unit)
    WHERE units_refunding > 0;
CREATE INDEX credit_grants_unposted_idx ON billing.credit_grants (merchant_id, created_at, id)
    WHERE units_credited = 0;
CREATE INDEX credit_grants_revoked_idx ON billing.credit_grants (merchant_id, customer_id)
    WHERE revoked_at IS NOT NULL AND units_credited > units_debited;

-- The money counters are the ledger's, like the unit counters.
CREATE FUNCTION billing.guard_credit_grant_facts() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF (NEW.units_credited <> 0 OR NEW.units_debited <> 0 OR NEW.units_refunding <> 0 OR NEW.revoked_at IS NOT NULL
            OR NEW.deferred_credited <> 0 OR NEW.deferred_debited <> 0)
           AND NOT billing.billing_restore_active(NEW.merchant_id) THEN
            RAISE EXCEPTION 'a credit grant starts with no posted, refunding, deferred or revoked units' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
    -- Only a nested trigger moves the counters and revoked_at: the transfer
    -- and event inserts are their writers. units_refunding is state.
    IF TG_OP = 'DELETE'
       OR (to_jsonb(NEW) - ARRAY['units_credited', 'units_debited', 'units_refunding', 'revoked_at', 'deferred_credited', 'deferred_debited']) IS DISTINCT FROM
          (to_jsonb(OLD) - ARRAY['units_credited', 'units_debited', 'units_refunding', 'revoked_at', 'deferred_credited', 'deferred_debited'])
       OR (pg_trigger_depth() < 2 AND (NEW.units_credited, NEW.units_debited, NEW.revoked_at, NEW.deferred_credited, NEW.deferred_debited)
           IS DISTINCT FROM (OLD.units_credited, OLD.units_debited, OLD.revoked_at, OLD.deferred_credited, OLD.deferred_debited)) THEN
        RAISE EXCEPTION 'credit grant facts are immutable; its ledger transfers and events keep its counters' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- A paid lot defers its price in the transaction that records it: its
-- credit_issue leg exists at commit, or the books.credit.unapplied finding
-- that its payment brought too little to apply. A restore brings lots and
-- legs as they were, a lot from before the credit books with none.
CREATE FUNCTION billing.credit_grants_require_books() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) OR NEW.paid_amount IS NULL THEN RETURN NULL; END IF;
    IF NOT EXISTS (SELECT 1 FROM billing.ledger_transfers
        WHERE merchant_id = NEW.merchant_id AND credit_grant_id = NEW.id AND book = 'general' AND operation = 'credit_issue')
       AND NOT EXISTS (SELECT 1 FROM billing.finding_subjects
        WHERE merchant_id = NEW.merchant_id AND finding_type = 'books.credit.unapplied' AND subject_key = 'credit_grant:' || NEW.id) THEN
        RAISE EXCEPTION 'credit_books_unposted: paid credit lot % has no general-ledger issue', NEW.id USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER guard_credit_grant_facts BEFORE INSERT OR DELETE OR UPDATE ON billing.credit_grants
    FOR EACH ROW EXECUTE FUNCTION billing.guard_credit_grant_facts();
CREATE TRIGGER immutable_credit_grants_truncate BEFORE TRUNCATE ON billing.credit_grants
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE CONSTRAINT TRIGGER credit_grants_require_books AFTER INSERT ON billing.credit_grants DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION billing.credit_grants_require_books();

ALTER TABLE billing.ledger_transfers ADD CONSTRAINT ledger_transfers_credit_grant_id_fkey
    FOREIGN KEY (merchant_id, credit_grant_id) REFERENCES billing.credit_grants (merchant_id, id);

-- A leg on its lot's balance account moves the lot's counters; a leg that
-- names the lot on another account (a cash or revenue leg) does not.
CREATE FUNCTION billing.ledger_transfers_apply_lot_counters() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NEW; END IF;
    UPDATE billing.credit_grants
    SET units_credited = units_credited + CASE WHEN account_id = NEW.credit_account_id THEN NEW.amount ELSE 0 END,
        units_debited = units_debited + CASE WHEN account_id = NEW.debit_account_id THEN NEW.amount ELSE 0 END
    WHERE merchant_id = NEW.merchant_id AND id = NEW.credit_grant_id
      AND account_id IN (NEW.debit_account_id, NEW.credit_account_id);
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_ledger_transfers_apply_lot_counters AFTER INSERT ON billing.ledger_transfers
    FOR EACH ROW WHEN (NEW.credit_grant_id IS NOT NULL) EXECUTE FUNCTION billing.ledger_transfers_apply_lot_counters();

-- A general-ledger leg on the lot's deferred account moves its money
-- counters; one that names the lot on another account does not.
CREATE FUNCTION billing.ledger_transfers_apply_lot_deferred() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NEW; END IF;
    UPDATE billing.credit_grants g
    SET deferred_credited = g.deferred_credited + CASE WHEN a.id = NEW.credit_account_id THEN NEW.amount ELSE 0 END,
        deferred_debited = g.deferred_debited + CASE WHEN a.id = NEW.debit_account_id THEN NEW.amount ELSE 0 END
    FROM billing.ledger_accounts a
    WHERE g.merchant_id = NEW.merchant_id AND g.id = NEW.credit_grant_id
      AND a.merchant_id = NEW.merchant_id AND a.id IN (NEW.debit_account_id, NEW.credit_account_id)
      AND a.account_type = 'deferred_revenue_credit' AND a.customer_id = g.customer_id AND a.currency = COALESCE(g.paid_currency, g.unit);
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_ledger_transfers_apply_lot_deferred AFTER INSERT ON billing.ledger_transfers
    FOR EACH ROW WHEN (NEW.book = 'general' AND NEW.credit_grant_id IS NOT NULL) EXECUTE FUNCTION billing.ledger_transfers_apply_lot_deferred();

CREATE TABLE billing.credit_grant_events (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    credit_grant_id uuid NOT NULL,
    event text NOT NULL CHECK (event IN ('revoke', 'reinstate')),
    effective_at timestamptz NOT NULL,
    reason text CHECK (reason <> ''),
    actor text CHECK (octet_length(actor) BETWEEN 1 AND 255),
    created_at timestamptz NOT NULL DEFAULT now(),
    request_key text CHECK (octet_length(request_key) BETWEEN 1 AND 200),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT credit_grant_events_credit_grant_id_fkey FOREIGN KEY (merchant_id, credit_grant_id) REFERENCES billing.credit_grants (merchant_id, id)
);
COMMENT ON TABLE billing.credit_grant_events IS 'Append-only revocations and reinstatements of credit lots; each sets or clears its lot''s revoked_at. The units they move are ledger transfers. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.credit_grant_events.effective_at IS 'When the event takes effect (valid time); created_at is when it was recorded.';
COMMENT ON COLUMN billing.credit_grant_events.request_key IS 'The Idempotency-Key the event was made under, if any: a retry under it replays the event.';

CREATE INDEX credit_grant_events_credit_grant_id_idx ON billing.credit_grant_events (merchant_id, credit_grant_id, created_at);
CREATE UNIQUE INDEX credit_grant_events_request_key_key ON billing.credit_grant_events (merchant_id, credit_grant_id, request_key)
    WHERE request_key IS NOT NULL;

CREATE FUNCTION billing.credit_grant_events_apply() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NEW; END IF;
    UPDATE billing.credit_grants
    SET revoked_at = CASE WHEN NEW.event = 'revoke' THEN NEW.effective_at END
    WHERE merchant_id = NEW.merchant_id AND id = NEW.credit_grant_id
      AND (revoked_at IS NULL) = (NEW.event = 'revoke');
    IF NOT FOUND THEN
        RAISE EXCEPTION 'a credit grant is revoked only while live and reinstated only while revoked' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_credit_grant_events_apply AFTER INSERT ON billing.credit_grant_events
    FOR EACH ROW EXECUTE FUNCTION billing.credit_grant_events_apply();
CREATE TRIGGER immutable_credit_grant_events BEFORE DELETE OR UPDATE ON billing.credit_grant_events
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_credit_grant_events_truncate BEFORE TRUNCATE ON billing.credit_grant_events
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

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
COMMENT ON TABLE billing.credit_reversal_shares IS 'Each settled reversal''s share of the paid credit lot its payment bought, decided when it first settled, zero included, and never changed: the record of the lot''s returned money and units. A refund or chargeback has one row, its own (origin_id = reversal_id); a recovery has one per chargeback it restored, or one of its own, zero, when it restored none. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.credit_reversal_shares.origin_id IS 'The reversal whose share this is: the row''s own, or the chargeback a recovery restored.';
COMMENT ON COLUMN billing.credit_reversal_shares.cash IS 'The lot''s money it took, or restored of origin_id''s, in the lot''s paid_currency.';
COMMENT ON COLUMN billing.credit_reversal_shares.units IS 'The lot''s units it took, or restored of origin_id''s, in the lot''s unit.';

CREATE INDEX credit_reversal_shares_credit_grant_id_idx ON billing.credit_reversal_shares (merchant_id, credit_grant_id, origin_id);

CREATE TRIGGER immutable_credit_reversal_shares BEFORE DELETE OR UPDATE ON billing.credit_reversal_shares
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_credit_reversal_shares_truncate BEFORE TRUNCATE ON billing.credit_reversal_shares
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- What a lot's pending refunds withdrew: their credit_refund legs, less what
-- a release restored.
CREATE FUNCTION billing.credit_grant_refunding(p_merchant uuid, p_lot uuid) RETURNS bigint
LANGUAGE sql STABLE SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
    SELECT COALESCE(sum(CASE lt.transfer_type WHEN 'credit_refund' THEN lt.amount ELSE -lt.amount END), 0)::bigint
    FROM billing.credit_grants g
    JOIN billing.payments r ON r.merchant_id = g.merchant_id AND r.refunded_payment_id = g.payment_id
        AND r.status = 'pending' AND r.amount < 0 AND r.deleted_at IS NULL
    JOIN billing.ledger_transfers lt ON lt.merchant_id = g.merchant_id AND lt.credit_grant_id = g.id AND lt.book = 'units'
        AND lt.operation = 'purchased_credit_refund' AND lt.source_id = r.id::text
        AND lt.transfer_type IN ('credit_refund', 'credit_refund_restore')
    WHERE g.merchant_id = p_merchant AND g.id = p_lot AND g.payment_id IS NOT NULL
$$;

-- A restore skips the triggers: its lots must agree with their legs, money
-- included, and events.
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
        LEFT JOIN LATERAL (SELECT e.event, e.effective_at FROM billing.credit_grant_events e
            WHERE e.merchant_id = g.merchant_id AND e.credit_grant_id = g.id
            ORDER BY e.created_at DESC, e.id DESC LIMIT 1) e ON true
        WHERE g.merchant_id = p_merchant
          AND (g.units_credited <> l.credited OR g.units_debited <> l.debited
               OR g.deferred_credited <> m.credited OR g.deferred_debited <> m.debited
               OR g.revoked_at IS DISTINCT FROM CASE WHEN e.event = 'revoke' THEN e.effective_at END)) THEN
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
COMMENT ON TABLE billing.revenue_schedules IS 'One row per paid invoice line, and per currency its money was paid in, whose revenue the general ledger defers: what was funded (credited to deferred_revenue), what has been recognised, and over what service. A line priced in a merchant''s own unit is funded by its lots'' money, in each lot''s paid currency. A ratable schedule recognises by elapsed service at every midnight on the 1st in the merchant''s accounting timezone and at its end; a point-in-time one at once. Retention: permanent, never pruned.';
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

-- A service that ends early ends its schedules there: they fall due then, and
-- the recognition job forfeits what remains. An end undone or moved later
-- (a reactivation, a destructive run's undo) makes them due at the old end, and
-- the job takes back what it forfeited and recognises on. A replaced
-- subscription's schedules (an upgrade) keep running.
CREATE FUNCTION billing.end_revenue_schedules() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    ended timestamptz;
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NULL; END IF;
    IF TG_TABLE_NAME = 'subscriptions' THEN
        ended := CASE WHEN NEW.cancel_type IS DISTINCT FROM 'upgrade' THEN NEW.ended_at END;
        UPDATE billing.revenue_schedules s
           SET ended_at = CASE WHEN ended < s.service_ends_at THEN GREATEST(ended, s.service_starts_at) END,
               next_recognition_at = LEAST(s.next_recognition_at, s.ended_at), updated_at = now()
         WHERE s.merchant_id = NEW.merchant_id AND s.subscription_id = NEW.id
           AND s.ended_at IS NOT NULL AND (ended IS NULL OR ended > s.ended_at);
        UPDATE billing.revenue_schedules s
           SET ended_at = GREATEST(ended, s.service_starts_at),
               next_recognition_at = LEAST(s.next_recognition_at, GREATEST(ended, s.service_starts_at)), updated_at = now()
         WHERE s.merchant_id = NEW.merchant_id AND s.subscription_id = NEW.id
           AND s.next_recognition_at IS NOT NULL AND ended < s.service_ends_at
           AND (s.ended_at IS NULL OR ended < s.ended_at);
        RETURN NULL;
    END IF;
    ended := LEAST(COALESCE(NEW.revoked_at, 'infinity'), COALESCE(NEW.deleted_at, 'infinity'), COALESCE(NEW.ends_at, 'infinity'));
    UPDATE billing.revenue_schedules s
       SET ended_at = CASE WHEN ended < s.service_ends_at THEN GREATEST(ended, s.service_starts_at) END,
           next_recognition_at = LEAST(s.next_recognition_at, s.ended_at), updated_at = now()
     WHERE s.merchant_id = NEW.merchant_id AND s.product_access_id = NEW.id
       AND s.ended_at IS NOT NULL AND ended > s.ended_at;
    UPDATE billing.revenue_schedules s
       SET ended_at = GREATEST(ended, s.service_starts_at),
           next_recognition_at = LEAST(s.next_recognition_at, GREATEST(ended, s.service_starts_at)), updated_at = now()
     WHERE s.merchant_id = NEW.merchant_id AND s.product_access_id = NEW.id
       AND s.next_recognition_at IS NOT NULL AND ended < s.service_ends_at
       AND (s.ended_at IS NULL OR ended < s.ended_at);
    RETURN NULL;
END;
$$;

CREATE TRIGGER subscriptions_end_revenue_schedules AFTER UPDATE OF ended_at, cancel_type ON billing.subscriptions
    FOR EACH ROW WHEN (NEW.ended_at IS DISTINCT FROM OLD.ended_at OR NEW.cancel_type IS DISTINCT FROM OLD.cancel_type)
    EXECUTE FUNCTION billing.end_revenue_schedules();
CREATE TRIGGER product_access_end_revenue_schedules AFTER UPDATE OF revoked_at, deleted_at, ends_at ON billing.product_access
    FOR EACH ROW WHEN (NEW.revoked_at IS DISTINCT FROM OLD.revoked_at OR NEW.deleted_at IS DISTINCT FROM OLD.deleted_at OR NEW.ends_at IS DISTINCT FROM OLD.ends_at)
    EXECUTE FUNCTION billing.end_revenue_schedules();

CREATE TABLE billing.carts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    lines jsonb NOT NULL,
    last_changed_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id),
    CONSTRAINT carts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CHECK (jsonb_typeof(lines) = 'array' AND jsonb_array_length(lines) <= 100)
);
COMMENT ON TABLE billing.carts IS 'A customer''s cart: up to 100 lines ({price_id, quantity, amount}, in the order added), priced live as an invoice preview. Every change goes through one function in one transaction and sets last_changed_at; an invoice made from the cart takes its lines. Retention: carts are deleted 30 days after last_changed_at.';
COMMENT ON COLUMN billing.carts.lines IS 'JSON array of {price_id, quantity, amount}: quantity and amount as on an invoice line, absent when not given.';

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
    status text NOT NULL DEFAULT 'pending',
    metadata jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT owed_items_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT owed_items_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT owed_items_status_check CHECK (status IN ('pending', 'billed', 'voided') AND (invoice_id IS NOT NULL) = (status = 'billed'))
);
COMMENT ON TABLE billing.owed_items IS 'Owed charges awaiting their usage invoice: an accrual is born pending and gates arrears exposure; finalization moves it onto an invoice (invoice_id, status billed), so it bills once. Retention: permanent, never pruned.';

CREATE INDEX owed_items_billed_idx ON billing.owed_items (merchant_id, customer_id, currency, accrued_at)
    WHERE invoice_id IS NOT NULL;
CREATE INDEX owed_items_invoice_id_idx ON billing.owed_items (merchant_id, invoice_id);
CREATE INDEX owed_items_pending_idx ON billing.owed_items (merchant_id, customer_id, currency, accrued_at)
    WHERE invoice_id IS NULL AND status = 'pending';
CREATE UNIQUE INDEX owed_items_source_key ON billing.owed_items (merchant_id, customer_id, currency, source_type, source_id);

CREATE TABLE billing.ownership_claims (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    claim_key text NOT NULL CHECK (claim_key ~ '^(product|tier_group):.+$'),
    invoice_id uuid NOT NULL,
    holder_type text NOT NULL CHECK (holder_type IN ('invoice', 'subscription', 'product_access')),
    holder_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, claim_key),
    CONSTRAINT ownership_claims_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT ownership_claims_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE CASCADE,
    CONSTRAINT ownership_claims_holder_check CHECK (holder_type <> 'invoice' OR holder_id = invoice_id)
);
COMMENT ON TABLE billing.ownership_claims IS 'At most one live ownership per customer and key (product or tier group). An invoice claims its unique lines when created; paying hands each claim to the subscription or product access it produced; cancel, expiry, the subscription''s end or the access''s revocation deletes it.';

CREATE INDEX ownership_claims_holder_idx ON billing.ownership_claims (merchant_id, holder_type, holder_id);
CREATE INDEX ownership_claims_invoice_id_idx ON billing.ownership_claims (merchant_id, customer_id, invoice_id);

CREATE TABLE billing.solana_pay_references (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    reference text NOT NULL,
    invoice_attempt_id uuid NOT NULL,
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
    CONSTRAINT solana_pay_references_invoice_attempt_id_key UNIQUE (merchant_id, invoice_attempt_id),
    CONSTRAINT solana_pay_references_invoice_attempt_id_fkey FOREIGN KEY (merchant_id, invoice_attempt_id) REFERENCES billing.invoice_attempts (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT solana_pay_references_signature_check CHECK ((status = 'confirmed') = (signature IS NOT NULL)),
    CONSTRAINT solana_pay_references_window_check CHECK (watch_ends_at >= expires_at),
    CONSTRAINT solana_pay_references_built_check CHECK ((built_transaction IS NULL) = (built_valid_height IS NULL))
);
COMMENT ON TABLE billing.solana_pay_references IS 'One Solana Pay reference per invoice attempt. pending = awaiting a transfer landed by expires_at; confirmed = one signature credited (or mirrored); expired = nothing credited by expires_at. Purchase references stay watched until watch_ends_at so a second or late transfer is recorded, then retention deletes the settled row. seen_until is the newest signature whose older history is fully processed; scan_stack holds the before-cursors of an unfinished walk down the history and scan_below the cursor whose older signatures were just processed, so no signature is ever skipped however many land on the reference; a reference is never collected mid-walk. built_transaction is the one transaction-request tx offered while its blockhash can still land. Retention: settled references are deleted after their 7-day watch window.';

CREATE INDEX solana_pay_references_next_poll_at_idx ON billing.solana_pay_references (next_poll_at);
CREATE INDEX solana_pay_references_watch_ends_at_idx ON billing.solana_pay_references (watch_ends_at)
    WHERE status <> 'pending';

CREATE FUNCTION billing.solana_pay_references_wake() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('openrails_solana_pay:' || TG_TABLE_SCHEMA, '');
    RETURN NULL;
END;
$$;

CREATE TRIGGER solana_pay_references_wake AFTER INSERT OR UPDATE OF next_poll_at, status, watch_ends_at ON billing.solana_pay_references
    FOR EACH ROW EXECUTE FUNCTION billing.solana_pay_references_wake();

CREATE TABLE billing.solana_pay_receipts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    reference text NOT NULL,
    signature text NOT NULL,
    invoice_attempt_id uuid NOT NULL,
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
    CONSTRAINT solana_pay_receipts_invoice_attempt_id_fkey FOREIGN KEY (merchant_id, invoice_attempt_id) REFERENCES billing.invoice_attempts (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT solana_pay_receipts_payment_id_fkey FOREIGN KEY (merchant_id, payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT solana_pay_receipts_disposition_check CHECK (
        (disposition = 'credited' AND payment_id IS NOT NULL AND (review_reason IS NULL OR review_reason = 'overpaid'))
        OR (disposition = 'review' AND payment_id IS NULL AND review_reason IN ('already_paid', 'late', 'underpaid', 'session_closed', 'wrong_asset', 'unreadable', 'settle_failed'))
        OR (disposition = 'duplicate' AND payment_id IS NULL AND review_reason = 'claimed_elsewhere')
        OR (disposition = 'ignored' AND payment_id IS NULL AND review_reason IS NULL)
    ),
    CONSTRAINT solana_pay_receipts_resolution_check CHECK ((resolved_at IS NULL) = (resolution IS NULL) AND (resolved_at IS NULL OR review_reason IS NOT NULL)),
    CONSTRAINT solana_pay_receipts_amounts_check CHECK (expected_amount >= 0 AND received_amount >= 0)
);
COMMENT ON TABLE billing.solana_pay_receipts IS 'Every signature observed on a Solana Pay reference, recorded once. credited = the invoice attempt was paid by it (overpaid flags the excess for refund); review = money that was not credited (already_paid, late, underpaid, session_closed, wrong_asset, unreadable, settle_failed) and needs a refund or operator decision, closed by resolved_at; duplicate = the transfer already settled another reference; ignored = no value to the merchant (deleted with its reference). A transfer to one recipient in one mint is credited or reviewed at most once across every reference. Unresolved reviews refuse the billing archive. Retention: permanent for credited and review receipts; an ignored receipt goes with its settled reference.';

CREATE INDEX solana_pay_receipts_created_at_idx ON billing.solana_pay_receipts (merchant_id, created_at)
    WHERE review_reason IS NOT NULL AND resolved_at IS NULL;
CREATE INDEX solana_pay_receipts_invoice_attempt_id_idx ON billing.solana_pay_receipts (merchant_id, invoice_attempt_id);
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
    status text NOT NULL,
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
    CHECK (status IN ('pending', 'in_flight', 'succeeded', 'unknown_needs_verify', 'failed_retryable', 'failed_terminal', 'superseded', 'expired')),
    CONSTRAINT provider_intents_addressed_check CHECK (psp_id IS NOT NULL OR custodian_id IS NOT NULL),
    -- A person's approval of a waiting system-initiated operation: it then
    -- runs as that person's request once writes allow it.
    CONSTRAINT provider_intents_approval_check CHECK ((approved_at IS NULL) = (approved_by IS NULL) AND (approved_at IS NULL OR origin = 'system'))
);
COMMENT ON TABLE billing.provider_intents IS 'Durable, effectively-once outbox for outbound provider mutations. One row per logical intent (unique per merchant on idempotency_key). Each is run by its own openrails.provider_operation River job, queued in the transaction that records it (a manual card removal runs only on request); an ambiguous outcome is resolved by provider reads before any retry. Retention: finished intents that only instructed a provider (cancel, update, archive, vault, token, account updater) are deleted 25 months (761 days) after they last changed; an intent that moved or refused money, enrolled a membership or erased a card is permanent.';
COMMENT ON COLUMN billing.provider_intents.rail IS 'Rail the mutation targets (e.g. ''nmi'', ''stripe'').';
COMMENT ON COLUMN billing.provider_intents.intent_type IS 'Registry key selecting the per-type semantics (executor, verifier, relevance, backoff), for example nmi_delete_subscription or manual_rebill.';
COMMENT ON COLUMN billing.provider_intents.idempotency_key IS 'Deterministic identity of the logical intent within the merchant. Re-enqueues conflict here: a pending intent is refreshed, a superseded/expired one revived (relevance returned), anything else untouched — effectively-once per logical intent.';
COMMENT ON COLUMN billing.provider_intents.lease_expires_at IS 'The running attempt''s claim. An in_flight row whose lease elapsed lost its attempt and becomes unknown_needs_verify: a provider read settles it before any retry.';
COMMENT ON COLUMN billing.provider_intents.origin IS 'Who wanted this mutation: user/admin-origin intents execute under a limited write posture (reactive completion), system-origin intents require full. Nothing executes under readonly.';
COMMENT ON COLUMN billing.provider_intents.actor IS 'The invoker that produced a user/admin-origin intent: the party that acted, the subject itself when it acted itself. NULL for system-origin. Keys the anti-credential-compromise rate ceiling (per-invoker + per-merchant rolling-hour count of destructive ops).';
COMMENT ON COLUMN billing.provider_intents.last_failure_reason IS 'Why the most recent attempt did not succeed (mode parked, kill switch, provider down, declined...). Recorded on the intent, never surfaced as an error.';
COMMENT ON COLUMN billing.provider_intents.expires_at IS 'End of the relevance window: past this instant the intent expires with a finding instead of firing stale (NULL = relevance governed solely by the type''s relevance check).';
COMMENT ON COLUMN billing.provider_intents.result_evidence IS 'How the terminal status was established (e.g. {"verified_absent": true} for a delete confirmed by a provider read).';
COMMENT ON COLUMN billing.provider_intents.psp_id IS 'PSP the outbound intent was enqueued against. Required unless the intent is custodian-addressed (provider_intents_addressed_check).';
COMMENT ON COLUMN billing.provider_intents.destructive_run_id IS 'The destructive run whose pass enqueued this intent. The reverse of that run supersedes the ones still pending/failed_retryable and reports the rest — succeeded ones as irreversible provider-side divergence, in_flight/unknown_needs_verify ones as ambiguous. Attribution only: never cleared, never used to delete a row.';
COMMENT ON COLUMN billing.provider_intents.custodian_id IS 'The custodian this outbound write is addressed to, for intents that target a custodian rather than a gateway account (the batch account updater). NULL for the ordinary PSP-addressed intent. Composite FK: an intent can only reference ITS OWN merchant''s custodian.';
COMMENT ON COLUMN billing.provider_intents.subject IS 'The subject whose authority produced a user/admin-origin intent: the staff member, application or customer. NULL for system-origin.';
COMMENT ON COLUMN billing.provider_intents.credential IS 'How the subject proved itself for a user/admin-origin intent, as kind:id (session:…, api_key:…). NULL for system-origin.';
COMMENT ON COLUMN billing.provider_intents.destructive_action_id IS 'Original admitted command; recovery and necessary consequences reuse its authority and never spend another unit.';
COMMENT ON COLUMN billing.provider_intents.sent_attempt IS 'The attempt the destructive-volume breaker last admitted to the provider, set under its lock before the call. An in_flight intent counts against the breaker''s budget only while this is its current attempt: a claim alone sends nothing.';
COMMENT ON COLUMN billing.provider_intents.approved_at IS 'When a person approved this system-origin operation; it then executes as a person''s request (under a limited write posture, and not held by held rebills). NULL until approved. The approval and its reason are an operations-history entry.';
COMMENT ON COLUMN billing.provider_intents.approved_by IS 'Who approved this system-origin operation, as the operations history names a staff actor. NULL until approved.';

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
CREATE INDEX provider_intents_invoice_attempt_idx ON billing.provider_intents (merchant_id, (payload ->> 'order_attempt_id'::text))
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
    snapshot jsonb NOT NULL,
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
    CHECK (jsonb_typeof(snapshot) = 'object' AND octet_length(snapshot::text) <= 262144),
    CONSTRAINT provider_bills_settlement_check CHECK (
        non_cash_amount >= 0
        AND (settled_at IS NULL) = (settlement_source IS NULL)
        AND settlement_source IN ('cash', 'credit', 'out_of_band', 'mixed')
    )
);
COMMENT ON TABLE billing.provider_bills IS 'Scoped immutable provider bill identity and accepted invoice snapshot. Multiple verified aliases can name one invoice. Settlement proof never executes collection. Retention: permanent with the financial invoice.';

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
COMMENT ON TABLE billing.provider_schedules IS 'Immutable accepted provider schedule versions: first due instant, cadence and the accepted bill a provider-run renewal must match. Retention: permanent, never pruned.';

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
COMMENT ON TABLE billing.provider_cycle_receipts IS 'Verified provider transactions bound once to one due cycle of an accepted schedule version. Retention: permanent, never pruned.';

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
COMMENT ON TABLE billing.provider_listed_rebills IS 'Provider observations: each rebill a CCBill DataLink read listed, first listed at listed_at: its transaction id and subscription id without leading zeros, and the amount as DataLink states it. A callback-recorded rebill no read lists under its subscription is raised as pull.charge.unconfirmed. Retention: rows are deleted 90 days after listed_at.';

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
COMMENT ON TABLE billing.webhook_events IS 'webhook dedup truth: one row per applied event of a source (a PSP, or a custodian). Event ids are unique within the account that sent them. Pending/lease state is the claim in idempotency_keys; a row here means effects are durably applied. Retention: completed events are deleted 90 days after completed_at.';
COMMENT ON COLUMN billing.webhook_events.op IS 'webhook.<source>.<event_type>.';

CREATE INDEX webhook_events_completed_at_idx ON billing.webhook_events (merchant_id, completed_at);

CREATE TRIGGER immutable_webhook_event_content BEFORE UPDATE ON billing.webhook_events
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.webhook_health (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    psp_id uuid,
    custodian_id uuid,
    last_accepted_at timestamptz,
    last_pull_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT webhook_health_psp_id_custodian_id_key UNIQUE NULLS NOT DISTINCT (merchant_id, psp_id, custodian_id),
    CONSTRAINT webhook_health_custodian_id_fkey FOREIGN KEY (merchant_id, custodian_id) REFERENCES billing.custodians (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT webhook_health_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT webhook_health_source_check CHECK ((psp_id IS NULL) <> (custodian_id IS NULL))
);
COMMENT ON TABLE billing.webhook_health IS 'inbound-webhook health per event source (a PSP, or a custodian): accepted and pull watermarks. last_accepted_at is stamped only by verified webhooks; last_pull_at is the PSP refresh watermark the drift gate uses.';
COMMENT ON COLUMN billing.webhook_health.last_accepted_at IS 'Last verified webhook from the source; silence age is measured from here (or created_at when nothing was ever accepted).';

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
COMMENT ON TABLE billing.webhook_health_daily IS 'UTC-day webhook counter buckets per event source, backing the webhook_rejects and webhook_drift_events windowed metrics. Retention: rows are deleted 13 months (397 days) after day_at.';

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
    status text NOT NULL,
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
    ),
    CHECK (status IN ('active', 'requires_reconsent', 'revoked', 'ended'))
);
COMMENT ON TABLE billing.mandates IS 'A customer''s consent to stored-credential use of one saved card, and the network lineage its storing transaction established: recurring for one subscription, unscheduled for collection in one currency, card_on_file for one-click reuse. Merchant-initiated charges run only under an active mandate and send its references. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.mandates.payment_method_id IS 'The card the agreement is on. NULL only after an ended or revoked mandate''s card was deleted.';
COMMENT ON COLUMN billing.mandates.psp_id IS 'The gateway account its provider references belong to; a charge through another account never cites them.';
COMMENT ON COLUMN billing.mandates.kind IS 'recurring (one subscription), unscheduled (collection in one currency) or card_on_file (reuse for one-click buys).';
COMMENT ON COLUMN billing.mandates.subscription_id IS 'The subscription a recurring mandate covers.';
COMMENT ON COLUMN billing.mandates.currency IS 'The collection currency an unscheduled mandate covers.';
COMMENT ON COLUMN billing.mandates.status IS 'active; requires_reconsent (merchant-initiated charges wait for fresh consent); revoked (the customer withdrew); ended.';
COMMENT ON COLUMN billing.mandates.end_reason IS 'Why a revoked or ended mandate stopped: replaced, brand_changed, closed, customer_revoked, subscription_ended, payment_method_removed or disputed (a charge on the card was charged back).';
COMMENT ON COLUMN billing.mandates.card_brand IS 'The card brand the agreement was established on.';
COMMENT ON COLUMN billing.mandates.initial_transaction_id IS 'The provider''s id of the storing transaction (NMI transactionid, Stripe pi_ or seti_). NULL until one is approved; written once.';
COMMENT ON COLUMN billing.mandates.network_transaction_id IS 'The scheme transaction id (Visa TID, Mastercard Trace ID) of the storing transaction, where the provider returns it; written once.';
COMMENT ON COLUMN billing.mandates.transaction_link_id IS 'The Mastercard Transaction Link ID of the storing transaction, where the provider returns it; written once.';
COMMENT ON COLUMN billing.mandates.storing_attempt_id IS 'The payment attempt of the storing transaction, while it is retained.';
COMMENT ON COLUMN billing.mandates.accepted_at IS 'When the customer gave the consent; NULL when no source recorded it (an imported agreement).';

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
COMMENT ON TABLE billing.payment_attempts IS 'One row per authorization answered by a PSP: the $0 card verification, sales, rebills and retries. Never the PAN or CVV. purchase_id groups one buyer''s attempts on one target (purchase_target: a price id or card_save) until the target is approved. Retention: rows are deleted 25 months (761 days) after attempted_at.';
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

CREATE FUNCTION billing.card_network(p_brand text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT CASE lower(regexp_replace(coalesce(p_brand, ''), '[^A-Za-z]', '', 'g'))
    WHEN '' THEN 'unknown'
    WHEN 'unknown' THEN 'unknown'
    WHEN 'visa' THEN 'visa'
    WHEN 'mastercard' THEN 'mastercard'
    WHEN 'mc' THEN 'mastercard'
    WHEN 'amex' THEN 'amex'
    WHEN 'americanexpress' THEN 'amex'
    WHEN 'discover' THEN 'discover'
    WHEN 'disc' THEN 'discover'
    WHEN 'jcb' THEN 'jcb'
    WHEN 'diners' THEN 'diners'
    WHEN 'dinersclub' THEN 'diners'
    WHEN 'unionpay' THEN 'unionpay'
    WHEN 'chinaunionpay' THEN 'unionpay'
    ELSE 'other'
END
$$;
COMMENT ON FUNCTION billing.card_network(p_brand text) IS 'The card network a brand as a provider spells it belongs to: visa, mastercard, amex, discover, jcb, diners, unionpay, other, or unknown when none is named.';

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
    CONSTRAINT disputes_payment_check CHECK ((payment_id IS NULL) = (customer_id IS NULL)),
    CONSTRAINT disputes_money_check CHECK ((payment_id IS NOT NULL) OR ((reversal_payment_id IS NULL) AND (recovery_payment_id IS NULL))),
    CONSTRAINT disputes_amount_currency_check CHECK ((amount IS NULL) = (currency IS NULL)),
    CONSTRAINT disputes_chargeback_check CHECK ((kind = 'chargeback') = (chargeback_at IS NOT NULL)),
    CONSTRAINT disputes_outcome_check CHECK ((status IN ('open', 'closed')) OR (kind = 'chargeback')),
    CONSTRAINT disputes_closed_check CHECK ((closed_at IS NOT NULL) = (status IN ('won', 'lost', 'closed')))
);
COMMENT ON TABLE billing.disputes IS 'One provider dispute case: an issuer''s inquiry, a chargeback, or a dispute resolved before it was filed. Its money is the payments mirror rows it names. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.disputes.provider_ref IS 'The case as its rail names it: a Stripe dispute id, an NMI chargeback id (else the charge''s transaction id) or a CCBill transaction id (else the subscription id); its reversal''s transaction id is chargeback:<provider_ref> on NMI and CCBill.';
COMMENT ON COLUMN billing.disputes.payment_id IS 'The disputed charge; NULL when the rail''s report matched no single charge (customer_id is NULL with it).';
COMMENT ON COLUMN billing.disputes.kind IS 'inquiry (the issuer asked; nothing was withdrawn), chargeback, prevented (resolved before it was filed: an RDR refund or a Compelling Evidence 3.0 block), or unknown (a status the rail had not reported before: nothing is booked). Only a chargeback counts in a network ratio.';
COMMENT ON COLUMN billing.disputes.network IS 'The card network, as billing.card_network names it.';
COMMENT ON COLUMN billing.disputes.reason IS 'The reason family the network code or the provider''s reason belongs to.';
COMMENT ON COLUMN billing.disputes.reason_code IS 'The network''s reason code (Visa 10.4, Mastercard 4853), verbatim.';
COMMENT ON COLUMN billing.disputes.provider_reason IS 'The provider''s reason, verbatim.';
COMMENT ON COLUMN billing.disputes.amount IS 'The disputed amount in native units of currency; both are NULL when the report named no currency it could be matched in.';
COMMENT ON COLUMN billing.disputes.status IS 'open (awaiting the decision), won, lost, closed (an inquiry or prevention that never became a chargeback), or unreported (the rail reports chargebacks but never their outcome).';
COMMENT ON COLUMN billing.disputes.chargeback_at IS 'When the case became a chargeback: when it opened, or when the issuer escalated its inquiry. It dates the chargeback in the network ratios.';
COMMENT ON COLUMN billing.disputes.reversal_payment_id IS 'The negative payments row that reversed the charge.';
COMMENT ON COLUMN billing.disputes.recovery_payment_id IS 'The positive payments row that returned the money of a won dispute.';
COMMENT ON COLUMN billing.disputes.absorbed_refund_ref IS 'The provider refund an RDR resolution took as its own (Stripe''s re_ id), so each refund is booked once.';
COMMENT ON COLUMN billing.disputes.observed_via IS 'How OpenRails first learned of the case: notice (a provider''s notice) or pull (a reconcile pull); a case a pull found is acted on only once the merchant is armed.';
COMMENT ON COLUMN billing.disputes.responded_at IS 'When the chargeback''s automatic response finished: the charged card blocked and the customer''s other provider-billed subscriptions on it canceled at period end. NULL while it waits.';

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
COMMENT ON TABLE billing.fraud_reports IS 'An issuer''s report that a charge was fraud (Visa TC40, Mastercard SAFE) as its rail passes it on: a Stripe early fraud warning. Visa counts each in its monitoring ratio, refunded or not. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.fraud_reports.provider_ref IS 'The report as its rail names it: a Stripe early fraud warning id.';
COMMENT ON COLUMN billing.fraud_reports.fraud_type IS 'The kind of fraud the issuer reported, as Stripe names it.';
COMMENT ON COLUMN billing.fraud_reports.actionable IS 'Whether the charge could still be refunded to head off a dispute when the report arrived.';
COMMENT ON COLUMN billing.fraud_reports.amount IS 'The reported charge''s amount, in native units of currency.';
COMMENT ON COLUMN billing.fraud_reports.action IS 'What OpenRails decided: pending (an actionable report the merchant refunds, not yet answered), recorded (the report only: unactionable, or received while the merchant recorded reports only), refunded (the charge in full, refund_payment_id), nothing_to_refund (no refund remained possible) or disputed (an open dispute or an unbooked chargeback decides the charge).';
COMMENT ON COLUMN billing.fraud_reports.ended_at IS 'When the charge was refunded, what it paid for ended and its card blocked; NULL until then.';
COMMENT ON COLUMN billing.fraud_reports.responded_at IS 'When the response finished: with the end, the customer''s other provider-billed subscriptions on the card canceled at period end. NULL while it waits.';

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
COMMENT ON TABLE billing.network_activity_daily IS 'Per card PSP, network, currency and UTC day: settled sales, refunds, chargebacks, fraud chargebacks (reason fraud or unrecognized) and fraud reports, each counted and summed. Triggers on payments, disputes and fraud_reports keep it for every writer, a restore included. currency is empty for a chargeback that named none.';

CREATE INDEX network_activity_daily_day_at_idx ON billing.network_activity_daily (merchant_id, day_at);

CREATE FUNCTION billing.add_network_activity(p_merchant uuid, p_psp uuid, p_rail text, p_network text, p_currency text, p_at timestamptz, p_measure text, p_count bigint, p_amount bigint) RETURNS void
LANGUAGE sql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
INSERT INTO billing.network_activity_daily AS d (merchant_id, psp_id, rail, network, currency, day_at,
    sales, sales_amount, refunds, refund_amount, chargebacks, chargeback_amount,
    fraud_chargebacks, fraud_chargeback_amount, fraud_reports, fraud_report_amount)
VALUES (p_merchant, p_psp, p_rail, p_network, p_currency, date_trunc('day', p_at, 'UTC'),
    CASE WHEN p_measure = 'sale' THEN p_count ELSE 0 END, CASE WHEN p_measure = 'sale' THEN p_amount ELSE 0 END,
    CASE WHEN p_measure = 'refund' THEN p_count ELSE 0 END, CASE WHEN p_measure = 'refund' THEN p_amount ELSE 0 END,
    CASE WHEN p_measure = 'chargeback' THEN p_count ELSE 0 END, CASE WHEN p_measure = 'chargeback' THEN p_amount ELSE 0 END,
    CASE WHEN p_measure = 'fraud_chargeback' THEN p_count ELSE 0 END, CASE WHEN p_measure = 'fraud_chargeback' THEN p_amount ELSE 0 END,
    CASE WHEN p_measure = 'fraud_report' THEN p_count ELSE 0 END, CASE WHEN p_measure = 'fraud_report' THEN p_amount ELSE 0 END)
ON CONFLICT (merchant_id, psp_id, network, currency, day_at) DO UPDATE SET
    sales = d.sales + EXCLUDED.sales, sales_amount = d.sales_amount + EXCLUDED.sales_amount,
    refunds = d.refunds + EXCLUDED.refunds, refund_amount = d.refund_amount + EXCLUDED.refund_amount,
    chargebacks = d.chargebacks + EXCLUDED.chargebacks, chargeback_amount = d.chargeback_amount + EXCLUDED.chargeback_amount,
    fraud_chargebacks = d.fraud_chargebacks + EXCLUDED.fraud_chargebacks, fraud_chargeback_amount = d.fraud_chargeback_amount + EXCLUDED.fraud_chargeback_amount,
    fraud_reports = d.fraud_reports + EXCLUDED.fraud_reports, fraud_report_amount = d.fraud_report_amount + EXCLUDED.fraud_report_amount
$$;
REVOKE ALL ON FUNCTION billing.add_network_activity(p_merchant uuid, p_psp uuid, p_rail text, p_network text, p_currency text, p_at timestamptz, p_measure text, p_count bigint, p_amount bigint) FROM PUBLIC;

-- A settled card sale and a succeeded refund count on their own day; a pruned
-- row stops counting and an undo counts it again.
CREATE FUNCTION billing.payment_network_activity() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    sign integer;
    p record;
    measure text;
BEGIN
    FOREACH sign IN ARRAY CASE TG_OP WHEN 'INSERT' THEN ARRAY[1] WHEN 'DELETE' THEN ARRAY[-1] ELSE ARRAY[-1, 1] END LOOP
        IF sign < 0 THEN p := OLD; ELSE p := NEW; END IF;
        measure := CASE
            WHEN p.channel <> 'rail' OR p.rail NOT IN ('nmi', 'stripe', 'ccbill') OR p.deleted_at IS NOT NULL THEN NULL
            WHEN p.reversal_kind IS NULL AND p.money_movement = 'rail' AND p.amount > 0 AND p.status IN ('succeeded', 'refunded') THEN 'sale'
            WHEN p.reversal_kind = 'refund' AND p.status = 'succeeded' THEN 'refund'
        END;
        IF measure IS NOT NULL THEN
            PERFORM billing.add_network_activity(p.merchant_id, p.psp_id, p.rail, billing.card_network(p.card_brand), p.currency, p.purchased_at, measure, sign, sign * abs(p.amount));
        END IF;
    END LOOP;
    RETURN NULL;
END;
$$;

CREATE TRIGGER payments_network_activity AFTER INSERT OR DELETE OR UPDATE OF status, amount, currency, deleted_at, card_brand, purchased_at, psp_id, money_movement ON billing.payments
    FOR EACH ROW EXECUTE FUNCTION billing.payment_network_activity();

CREATE FUNCTION billing.dispute_network_activity() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    sign integer;
    d record;
BEGIN
    FOREACH sign IN ARRAY CASE TG_OP WHEN 'INSERT' THEN ARRAY[1] WHEN 'DELETE' THEN ARRAY[-1] ELSE ARRAY[-1, 1] END LOOP
        IF sign < 0 THEN d := OLD; ELSE d := NEW; END IF;
        IF d.kind = 'chargeback' THEN
            PERFORM billing.add_network_activity(d.merchant_id, d.psp_id, d.rail, d.network, coalesce(d.currency, ''), d.chargeback_at, 'chargeback', sign, sign * coalesce(d.amount, 0));
            IF d.reason IN ('fraud', 'unrecognized') THEN
                PERFORM billing.add_network_activity(d.merchant_id, d.psp_id, d.rail, d.network, coalesce(d.currency, ''), d.chargeback_at, 'fraud_chargeback', sign, sign * coalesce(d.amount, 0));
            END IF;
        END IF;
    END LOOP;
    RETURN NULL;
END;
$$;

CREATE TRIGGER disputes_network_activity AFTER INSERT OR DELETE OR UPDATE OF kind, chargeback_at, network, reason, amount, currency ON billing.disputes
    FOR EACH ROW EXECUTE FUNCTION billing.dispute_network_activity();

CREATE FUNCTION billing.fraud_report_network_activity() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    sign integer;
    f record;
BEGIN
    FOREACH sign IN ARRAY CASE TG_OP WHEN 'INSERT' THEN ARRAY[1] WHEN 'DELETE' THEN ARRAY[-1] ELSE ARRAY[-1, 1] END LOOP
        IF sign < 0 THEN f := OLD; ELSE f := NEW; END IF;
        PERFORM billing.add_network_activity(f.merchant_id, f.psp_id, f.rail, f.network, f.currency, f.reported_at, 'fraud_report', sign, sign * f.amount);
    END LOOP;
    RETURN NULL;
END;
$$;

CREATE TRIGGER fraud_reports_network_activity AFTER INSERT OR DELETE OR UPDATE OF network, amount, currency, reported_at ON billing.fraud_reports
    FOR EACH ROW EXECUTE FUNCTION billing.fraud_report_network_activity();

-- What a dispute response waits for changing wakes the waiting responses:
-- the destructive switch, a merchant's policy or write posture, the book
-- armed, a hold cleared. The payload is the schema.
CREATE FUNCTION billing.wake_dispute_responses() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    PERFORM pg_notify('openrails_dispute_responses', TG_TABLE_SCHEMA);
    RETURN NULL;
END;
$$;

CREATE TRIGGER book_identity_wake_dispute_responses AFTER INSERT OR UPDATE ON billing.book_identity
    FOR EACH STATEMENT EXECUTE FUNCTION billing.wake_dispute_responses();
CREATE TRIGGER destructive_holds_wake_dispute_responses AFTER UPDATE OF cleared_at ON billing.destructive_holds
    FOR EACH STATEMENT EXECUTE FUNCTION billing.wake_dispute_responses();
-- What a dispute response waits for changing wakes the waiting responses.
CREATE TRIGGER merchant_controls_wake_dispute_responses AFTER INSERT OR UPDATE OF writes, destructive_armed ON billing.merchant_controls
    FOR EACH STATEMENT EXECUTE FUNCTION billing.wake_dispute_responses();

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
COMMENT ON TABLE billing.stripe_fee_reads IS 'A Stripe charge, refund or dispute whose balance transactions the general ledger has yet to read for their fees: queued by the payment or dispute that records it, read by the billing pass''s stripe_fees scan, deleted once its fees post.';
COMMENT ON COLUMN billing.stripe_fee_reads.ref IS 'The Stripe object as the payment or dispute names it: a charge, payment intent or invoice for a payment, a refund, or a dispute.';
COMMENT ON COLUMN billing.stripe_fee_reads.due_at IS 'When it is read next; a failed read waits longer each time, and after eight failures waits (infinity) until its books.fee.unread finding is fixed; a dispute whose status changes is read again at once.';

CREATE INDEX stripe_fee_reads_due_at_idx ON billing.stripe_fee_reads (due_at, merchant_id, psp_id, ref);

-- Stripe payouts the general ledger has yet to read to their end: a payout
-- leaves cash clearing for cash_in_transit and lands in bank_cash, and what
-- the PSP holds back sits in processor_reserve until released.
CREATE TABLE billing.stripe_payout_reads (
    merchant_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    payout_id text NOT NULL CHECK (payout_id ~ '^po_[A-Za-z0-9_]{1,250}$'),
    due_at timestamptz NOT NULL,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error text CHECK (last_error <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, psp_id, payout_id),
    CONSTRAINT stripe_payout_reads_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.stripe_payout_reads IS 'A Stripe payout the general ledger has yet to read to its end: queued by each notice of it, read by the billing pass''s stripe_payouts scan, deleted once it is paid, failed or canceled and its reserve lines are read.';
COMMENT ON COLUMN billing.stripe_payout_reads.due_at IS 'When it is read next: a payout not yet paid at its arrival date and each hour after; a failed read waits longer each time, and after eight failures waits (infinity) until its books.payout.unread finding is fixed. A notice reads it at once.';

CREATE INDEX stripe_payout_reads_due_at_idx ON billing.stripe_payout_reads (due_at, merchant_id, psp_id, payout_id);

-- A Stripe payment that moved money and a Stripe refund (a re_ or pyr_
-- object) queue their fee read. A chargeback's own payment rows, and a
-- dispute's prevention refund (booked under the dispute's id), read through
-- their dispute. Each notice of a Stripe dispute queues its read unless one
-- waits; one that changes its status reads it at once and afresh.
CREATE FUNCTION billing.queue_stripe_fee_read() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE fresh boolean;
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NULL; END IF;
    IF TG_TABLE_NAME = 'payments' THEN
        IF NEW.rail IS DISTINCT FROM 'stripe' OR NEW.psp_id IS NULL OR NEW.money_movement <> 'rail' OR NEW.status <> 'succeeded'
           OR NEW.amount = 0 OR NEW.deleted_at IS NOT NULL OR NEW.transaction_id = ''
           OR coalesce(NEW.reversal_kind IN ('chargeback', 'dispute_reversal'), false)
           OR NEW.reversal_kind = 'refund' AND NEW.transaction_id !~ '^(re|pyr)_'
           OR TG_OP = 'UPDATE' AND OLD.status = 'succeeded' AND OLD.money_movement = 'rail' THEN
            RETURN NULL;
        END IF;
        INSERT INTO billing.stripe_fee_reads (merchant_id, psp_id, ref, kind, due_at)
        VALUES (NEW.merchant_id, NEW.psp_id, NEW.transaction_id, CASE WHEN NEW.reversal_kind = 'refund' THEN 'refund' ELSE 'payment' END, now())
        ON CONFLICT DO NOTHING;
    ELSIF NEW.rail = 'stripe' AND NEW.provider_ref <> '' THEN
        fresh := TG_OP = 'INSERT';
        IF NOT fresh THEN
            fresh := OLD.status IS DISTINCT FROM NEW.status;
        END IF;
        INSERT INTO billing.stripe_fee_reads AS r (merchant_id, psp_id, ref, kind, due_at)
        VALUES (NEW.merchant_id, NEW.psp_id, NEW.provider_ref, 'dispute', now())
        ON CONFLICT (merchant_id, psp_id, ref) DO UPDATE SET kind = 'dispute',
            due_at = CASE WHEN fresh THEN now() ELSE r.due_at END,
            attempts = CASE WHEN fresh THEN 0 ELSE r.attempts END,
            last_error = CASE WHEN fresh THEN NULL ELSE r.last_error END;
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER payments_queue_stripe_fee_read AFTER INSERT OR UPDATE OF status, money_movement ON billing.payments
    FOR EACH ROW EXECUTE FUNCTION billing.queue_stripe_fee_read();
CREATE TRIGGER disputes_queue_stripe_fee_read AFTER INSERT OR UPDATE OF status ON billing.disputes
    FOR EACH ROW EXECUTE FUNCTION billing.queue_stripe_fee_read();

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
    rules jsonb CHECK (rules IS NULL OR jsonb_typeof(rules) = 'array'),
    history_since timestamptz,
    history_through timestamptz,
    applied_at timestamptz,
    apply_requested_by text CHECK (apply_requested_by IS NULL OR apply_requested_by <> ''),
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
COMMENT ON TABLE billing.imports IS 'A merchant''s imports. Its book (kind book, one row) is what its host posts of what its providers cannot state, in batches as often as it likes: as_of and the counts are its latest batch''s. A roster (kind roster) is a read-only pull of one PSP''s customers, subscriptions and transaction history, linked to customers by its rules and landed through the same book once applied; as_of is when its roster was read, history_through how far its history has been read. imported, updated, skipped and blocked count the outcomes of what it landed. Deleting a roster deletes the records it last wrote.';
COMMENT ON COLUMN billing.imports.error_code IS 'Why a failed roster stopped when pulling it again would stop the same way: psp_credentials_rejected, psp_not_readable or pull_roster_implausible (the NMI roster listed under a tenth of the PSP''s live subscriptions).';
COMMENT ON COLUMN billing.imports.apply_requested_by IS 'The person who last asked to apply the roster.';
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
    facts jsonb CHECK (facts IS NULL OR jsonb_typeof(facts) = 'object'),
    data jsonb CHECK (data IS NULL OR jsonb_typeof(data) = 'object'),
    linked_via text CHECK (linked_via <> ''),
    manual_customer_id uuid,
    manual_price_id uuid,
    pending_end jsonb CHECK (pending_end IS NULL OR jsonb_typeof(pending_end) = 'object'),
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
    CONSTRAINT import_records_pending_end_subscription_check CHECK (pending_end IS NULL OR kind = 'subscription' AND object_id IS NOT NULL)
);
COMMENT ON TABLE billing.import_records IS 'One source id of an import and its outcome, kept across runs: import_id is the run that last wrote it. A book''s payment method, subscription, grant or purchase is keyed by the host''s source id; a roster''s customer, subscription or transaction by its PSP and provider ref, staged with the identity facts the provider holds for linking. State: unmatched, linked or conflict (its rules name different customers) while a roster links it; landed (object_id names what it landed as); a subscription a book named only by one of its charges awaiting_schedule (provider_ref the charge) until a read finds its schedule; a subscription awaiting_read until a read of its provider settles it (read), or unresolved when the read cannot find it; conflict when the book contradicts what a read established (an import.subscription.conflict finding); blocked when it did not land. Deleted with its import.';
COMMENT ON COLUMN billing.import_records.object_id IS 'What the record landed as: the subscription, the payment method, the comp''s current grant, the purchase''s first grant, or the customer.';
COMMENT ON COLUMN billing.import_records.facts IS 'A roster record''s identity facts (email, username, order id, vault ids), read by its rules.';
COMMENT ON COLUMN billing.import_records.manual_customer_id IS 'The customer the merchant linked a roster record to by hand; it wins over every rule.';
COMMENT ON COLUMN billing.import_records.pending_end IS 'Why a subscription ended and the customer''s feedback, as a book recorded them while a read of its provider held it live: applied when a read ends it (cancel_type, cancel_feedback, canceled_at).';
COMMENT ON COLUMN billing.import_records.manual_price_id IS 'The provider price the merchant picked by hand for a roster subscription whose provider names no plan (CCBill).';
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
    reason text NOT NULL,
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
    CONSTRAINT parked_provider_subscriptions_cause_check CHECK (
        (price_ref IS NULL OR price_ref <> '')
        AND (customer_ref IS NULL OR customer_ref <> '')
        AND (reason <> 'price_unmapped' OR price_ref IS NOT NULL)
    ),
    CHECK (reason IN ('price_unmapped', 'customer_unlinked', 'product_held')),
    CONSTRAINT parked_provider_subscriptions_released_check CHECK (
        (released_at IS NULL) = (released_by IS NULL)
        AND (released_by IS NULL OR released_by IN ('landed', 'converged', 'gone'))
    )
);
COMMENT ON TABLE billing.parked_provider_subscriptions IS 'Live provider subscriptions converge cannot land: its price is unmapped, its customer is linked to no one, or the customer already holds the product. One open park per (PSP, subscription); it mirrors the latest converge. Fixing the cause wakes converge; the park closes when the subscription lands by any path (released_by landed), when converge no longer needs it (converged) or when the provider ended it unlanded (gone). Retention: released parks are deleted 90 days after released_at.';
COMMENT ON COLUMN billing.parked_provider_subscriptions.price_ref IS 'The provider price or plan the subscription bills; set on every park whose provider names one.';
COMMENT ON COLUMN billing.parked_provider_subscriptions.customer_ref IS 'The provider customer the subscription bills: a Stripe customer, an NMI vault.';
COMMENT ON COLUMN billing.parked_provider_subscriptions.import_owned IS 'The PSP''s import owns the subscription (no pull yet, a pull pending, or staged unlanded): the park raises no finding, and the import lands it on Apply.';

CREATE INDEX parked_provider_subscriptions_customer_ref_idx ON billing.parked_provider_subscriptions (merchant_id, psp_id, reason, customer_ref)
    WHERE released_at IS NULL;
CREATE UNIQUE INDEX parked_provider_subscriptions_open_key ON billing.parked_provider_subscriptions (merchant_id, psp_id, subscription_ref)
    WHERE released_at IS NULL;
CREATE INDEX parked_provider_subscriptions_parked_at_id_idx ON billing.parked_provider_subscriptions (merchant_id, parked_at DESC, id DESC);
CREATE INDEX parked_provider_subscriptions_price_ref_idx ON billing.parked_provider_subscriptions (merchant_id, psp_id, reason, price_ref)
    WHERE released_at IS NULL;
CREATE INDEX parked_provider_subscriptions_released_at_idx ON billing.parked_provider_subscriptions (merchant_id, released_at)
    WHERE released_at IS NOT NULL;

-- A bulk verification read (roster and transactions by date range) resumes from
-- its last completed transaction page after a crash.
CREATE TABLE billing.nmi_bulk_checkpoints (
    merchant_id uuid NOT NULL,
    psp_id uuid NOT NULL,
    window_starts_at timestamptz NOT NULL,
    window_ends_at timestamptz NOT NULL,
    next_page integer NOT NULL,
    started_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, psp_id),
    CONSTRAINT nmi_bulk_checkpoints_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.nmi_bulk_checkpoints IS 'The in-progress bulk verification read per NMI account: its transaction window and the next page to read. Deleted when the pass completes.';

-- ---------------------------------------------------------------------------
-- Usage, balances and admission
-- ---------------------------------------------------------------------------

CREATE TABLE billing.running_charges (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    reference text NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    rate_per_hour bigint NOT NULL,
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
    CHECK (reference <> '' AND reference = btrim(reference) AND octet_length(reference) <= 255),
    CONSTRAINT running_charges_posted_check CHECK (
        posted_through_at >= started_at
        AND posted_amount = billing.running_charge_total(rate_per_hour, started_at, posted_through_at)
    ),
    CHECK (rate_per_hour > 0 AND rate_per_hour <= '1000000000000'::bigint),
    -- A stop posts nothing: a stopped charge is posted through its stop later.
    CONSTRAINT running_charges_stopped_at_check CHECK (stopped_at IS NULL OR posted_through_at <= stopped_at)
);
COMMENT ON TABLE billing.running_charges IS 'One row per running charge: a customer charged rate_per_hour (native units of currency) from started_at until stopped_at. No row changes while it runs but at its postings, which move what accrued through posted_through_at to the ledger; a stop posts nothing, and a stopped charge is posted through stopped_at by a later posting. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.running_charges.reference IS 'The host''s name for what it charges for: unique per merchant, and the identity a repeated start or stop is matched on.';
COMMENT ON COLUMN billing.running_charges.overdraft_amount IS 'How far below zero this charge lets a prepaid customer''s capacity reach; the smallest among a customer''s running charges applies.';
COMMENT ON COLUMN billing.running_charges.posted_amount IS 'What the ledger has been posted: running_charge_total through posted_through_at.';

CREATE INDEX running_charges_customer_id_currency_idx ON billing.running_charges (merchant_id, customer_id, currency)
    WHERE stopped_at IS NULL;
CREATE INDEX running_charges_unposted_idx ON billing.running_charges (merchant_id, customer_id, currency)
    WHERE stopped_at IS DISTINCT FROM posted_through_at;

CREATE TRIGGER immutable_running_charge_facts BEFORE DELETE OR UPDATE ON billing.running_charges
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('stopped_at', 'posted_through_at', 'posted_amount', 'updated_at');

CREATE TABLE billing.balance_watches (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    next_check_at timestamptz,
    depletes_at timestamptz,
    low_notified_at timestamptz,
    depleted_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    funded_at timestamptz,
    low_line_amount bigint,
    floor_amount bigint,
    look_each_change boolean NOT NULL DEFAULT true,
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT balance_watches_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.balance_watches IS 'One row per prepaid customer balance and per customer and currency with a running charge: when its balance is next looked at (a low line, the run-out, a credit lot lapse or the next 00:00 UTC, whichever is first) and what the last look found, including the lines a change is judged against. Its look job is queued by the change that crosses a line and for next_check_at; the billing pass looks at one whose job failed. Derived from the balance, the running charges and the billing mode; an arrears customer with no running charge has none.';
COMMENT ON COLUMN billing.balance_watches.next_check_at IS 'When the balance is next looked at; to_timestamp(0) once a change marks it due (updated_at is then when), null with nothing scheduled.';
COMMENT ON COLUMN billing.balance_watches.depletes_at IS 'When the customer''s capacity reaches zero at the rate of its running charges and the lapse of its credit lots, as last computed; in the past while it is at zero, null when nothing exact moves it.';
COMMENT ON COLUMN billing.balance_watches.low_notified_at IS 'When balance.low was sent for the current crossing; cleared by a look that finds the balance above its line after a funding.';
COMMENT ON COLUMN billing.balance_watches.depleted_at IS 'When balance.depleted was sent for the current crossing; cleared by a look that finds capacity above zero after a funding.';
COMMENT ON COLUMN billing.balance_watches.funded_at IS 'When the customer was funded (a deposit, a credit grant, a reinstatement or a payment of what it owes) since its last notice; only funding re-arms a notice, and a notice clears it.';
COMMENT ON COLUMN billing.balance_watches.low_line_amount IS 'The available amount (balance less held) at or under which the balance is low, as the last look found the line; null with no line.';
COMMENT ON COLUMN billing.balance_watches.floor_amount IS 'The available amount at or under which the balance is depleted, as the last look found it; null before a look.';
COMMENT ON COLUMN billing.balance_watches.look_each_change IS 'Every change is looked at: a running charge or a lot that lapses moves the run-out, or no look has stored the lines yet.';

CREATE INDEX balance_watches_depletes_at_idx ON billing.balance_watches (merchant_id, depletes_at);
CREATE INDEX balance_watches_next_check_at_idx ON billing.balance_watches (next_check_at, merchant_id, customer_id, currency)
    WHERE next_check_at IS NOT NULL;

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
COMMENT ON TABLE billing.customer_low_balance_lines IS 'A customer''s own low-balance amount per currency: its balance is low once what it may spend is at or under it; 0 turns the notice off. A customer with no row inherits the merchant''s settings.balance_notices.';

CREATE TABLE billing.customer_limit_overrides (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    limit_key text NOT NULL,
    capacity bigint NOT NULL CHECK (capacity >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, limit_key),
    CONSTRAINT customer_limit_overrides_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT customer_limit_overrides_limit_key_fkey FOREIGN KEY (merchant_id, limit_key) REFERENCES billing.catalog_limits (merchant_id, key) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.customer_limit_overrides IS 'A customer''s own capacity for a limit, in place of the sum its products give; no row inherits that sum.';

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
COMMENT ON TABLE billing.limit_windows IS 'One customer''s window of one limit, identified by the server clock: a session or first-use window a use opened, a window staff adjusted, or one whose usage reached capacity; a rolling limit''s bucket, a rate or lifetime limit''s one row, or a billing policy''s spend window (spend:<identity>). What usage took of it is in the event store (limit_usage). Usage settled after a window ended counts toward it no more. Retention: rows are deleted a day after window_ends_at, 61 days after it once reached_at is set; a row without an end stays while its customer does.';
COMMENT ON COLUMN billing.limit_windows.limit_key IS 'A declared limit''s key, or spend: and the hashed identity of a billing policy''s spend window, which is a fixed window in the request currency on its hashed anchor.';
COMMENT ON COLUMN billing.limit_windows.window_starts_at IS 'The window''s start; 1970-01-01 for the one row of a lifetime or rate limit.';
COMMENT ON COLUMN billing.limit_windows.window_ends_at IS 'The window''s end; null for a lifetime or rate limit.';
COMMENT ON COLUMN billing.limit_windows.capacity IS 'The capacity products or an override gave the limit at the row''s last write, without adjustments. Reads take the live capacity.';
COMMENT ON COLUMN billing.limit_windows.adjusted IS 'Capacity staff added to this window only (negative takes it away).';
COMMENT ON COLUMN billing.limit_windows.reached_at IS 'When a read first found usage and holds at the window''s capacity; a rate or lifetime limit''s one row keeps the first time.';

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
COMMENT ON TABLE billing.leases IS 'One gate''s lease, or a batch job''s usage stream: its numbered usage and its in-flight report. It is live while it is not closed and synced within the lease lifetime; a later sync makes it live again. Retention: rows are deleted 61 days after last_sync_at.';
COMMENT ON COLUMN billing.leases.id IS 'The UUID the client chose; lse_ on the wire.';
COMMENT ON COLUMN billing.leases.settled_through_n IS 'The highest usage item number settled. Items are numbered once per lease and settle in order.';
COMMENT ON COLUMN billing.leases.closed_at IS 'When a sync with close ended the lease and cleared its in-flight report. Usage against it still settles.';
COMMENT ON COLUMN billing.leases.receipts IS 'The receipts of the lease''s latest settlements, oldest first: each one''s from_n, through_n, the digest of its items and the numbers and codes of the items it refused.';

CREATE INDEX leases_last_sync_at_idx ON billing.leases (merchant_id, last_sync_at);

CREATE TABLE billing.lease_in_flight (
    merchant_id uuid NOT NULL,
    lease_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    limit_key text NOT NULL CHECK (limit_key ~ '^[a-z][a-z0-9_-]{0,63}$' AND limit_key <> 'balance' OR limit_key ~ '^spend:[0-9a-f]{64}$'),
    unit text NOT NULL CHECK (unit ~ '^[a-z][a-z0-9_]{0,63}$' OR unit ~ '^[A-Z0-9]{3,12}$'),
    amount bigint NOT NULL CHECK (amount > 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, limit_key, unit, lease_id),
    CONSTRAINT lease_in_flight_lease_id_fkey FOREIGN KEY (merchant_id, lease_id) REFERENCES billing.leases (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.lease_in_flight IS 'What a gate has had in flight for one customer''s declared limit or spend window across at least one sync: open tickets and usage a sync left unsettled. Other gates'' views and admissions count it as held in the limit''s current window while its lease is live; the balance is never reported. Retention: rows; each sync replaces its lease''s rows, close clears them, and they go with the lease.';
COMMENT ON COLUMN billing.lease_in_flight.limit_key IS 'A declared limit''s key, or a spend window''s spend:<identity>.';
COMMENT ON COLUMN billing.lease_in_flight.unit IS 'The limit''s unit.';

CREATE INDEX lease_in_flight_lease_id_idx ON billing.lease_in_flight (merchant_id, lease_id);

CREATE TABLE billing.limit_adjustments (
    merchant_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    source_id text NOT NULL CHECK (octet_length(source_id) BETWEEN 1 AND 255),
    limit_key text NOT NULL,
    amount bigint NOT NULL CHECK (amount <> 0),
    window_starts_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, source_id),
    CONSTRAINT limit_adjustments_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT limit_adjustments_limit_key_fkey FOREIGN KEY (merchant_id, limit_key) REFERENCES billing.catalog_limits (merchant_id, key) ON DELETE RESTRICT
);
COMMENT ON TABLE billing.limit_adjustments IS 'One staff adjustment of a customer''s limit window, so a retry with its source_id adds nothing again; the capacity it added is the window''s adjusted. Retention: rows are deleted 61 days after created_at.';

CREATE INDEX limit_adjustments_created_at_idx ON billing.limit_adjustments (merchant_id, created_at);
CREATE INDEX limit_adjustments_limit_key_idx ON billing.limit_adjustments (merchant_id, limit_key);

CREATE TABLE billing.usage_card_prints (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    print text NOT NULL CHECK (print ~ '^[0-9a-f]{16}$'),
    card jsonb NOT NULL CHECK (jsonb_typeof(card) = 'object'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, print)
);
COMMENT ON TABLE billing.usage_card_prints IS 'A rate card''s terms as usage was priced under them, by print (a hash of the terms), written when usage first names it: the event store''s charges name the print, and a period''s price is taken card by card in the order the prints were first written. Retention: permanent, never pruned.';

-- The posting queue. Its NOT NULL constraints keep the names of the table's
-- first spelling.
CREATE TABLE billing.usage_pending (
    merchant_id uuid CONSTRAINT usage_unposted_merchant_id_not_null NOT NULL,
    customer_id uuid CONSTRAINT usage_unposted_customer_id_not_null NOT NULL,
    currency text CONSTRAINT usage_unposted_currency_not_null NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    due_at timestamptz CONSTRAINT usage_unposted_due_at_not_null NOT NULL,
    updated_at timestamptz CONSTRAINT usage_unposted_updated_at_not_null NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, currency),
    CONSTRAINT usage_pending_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.usage_pending IS 'A customer with usage or a running charge in a currency no posting has taken: the posting queue. Intake holds the row FOR KEY SHARE from before it writes its usage until it commits, and writes it only to move due_at earlier; a running charge''s start writes it under the customer lock; a posting locks it FOR UPDATE, so it waits for every intake of the customer, and deletes it once nothing is unposted.';
COMMENT ON COLUMN billing.usage_pending.due_at IS 'When the daily posting takes it: the end of the merchant''s accounting-zone day its oldest unposted usage occurred in, or a running charge was last posted through.';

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
COMMENT ON TABLE billing.usage_totals IS 'A customer''s settled usage of one meter cell under one card print in one pricing period: the next item''s tier position, pending usage and what a posting prices. Intake adds to its lease''s row (only that lease''s syncs write it, so gates never wait on each other); a posting folds the rows it took into the posted row (lease_id the nil UUID) and deletes them. Retention: rows are deleted a day after their period''s late usage window closes (36 days after period_ends_at), once none of the period''s rows is unposted.';
COMMENT ON COLUMN billing.usage_totals.cell IS 'The meter''s matrix cell; empty for a meter without one (part of the key).';
COMMENT ON COLUMN billing.usage_totals.lapse_at IS 'The latest lapse at or before the usage occurred of a credit lot the customer held with units left, else the period''s start: a posting before a lot''s lapse takes the rows from before it.';
COMMENT ON COLUMN billing.usage_totals.lease_id IS 'The lease whose syncs settled the usage, until a posting takes it; the nil UUID for what postings took.';
COMMENT ON COLUMN billing.usage_totals.amount IS 'Pending: what the lease''s settled usage costs at the provisional prices intake gave it, never below zero; zero once posted.';

CREATE INDEX usage_totals_closed_idx ON billing.usage_totals (merchant_id, period_ends_at)
    WHERE lease_id = '00000000-0000-0000-0000-000000000000';

-- What each posting took. Its NOT NULL constraints keep the names of the
-- table's first spelling.
CREATE TABLE billing.usage_receipts (
    merchant_id uuid CONSTRAINT usage_postings_merchant_id_not_null NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid CONSTRAINT usage_postings_id_not_null NOT NULL DEFAULT uuidv7(),
    customer_id uuid CONSTRAINT usage_postings_customer_id_not_null NOT NULL,
    currency text CONSTRAINT usage_postings_currency_not_null NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    cut_at timestamptz CONSTRAINT usage_postings_cut_at_not_null NOT NULL,
    reason text CONSTRAINT usage_postings_reason_not_null NOT NULL,
    amount bigint CONSTRAINT usage_postings_amount_not_null NOT NULL,
    lines jsonb CONSTRAINT usage_postings_lines_not_null NOT NULL,
    created_at timestamptz CONSTRAINT usage_postings_created_at_not_null NOT NULL DEFAULT now(),
    forgiven bigint CONSTRAINT usage_postings_forgiven_not_null NOT NULL,
    charges jsonb NOT NULL,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT usage_receipts_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT usage_receipts_reason_check CHECK (reason IN ('daily', 'billing', 'credit', 'purge')),
    -- A posting never fails for its size: lines and charges have no cap.
    CONSTRAINT usage_receipts_lines_check CHECK (jsonb_typeof(lines) = 'array'),
    CONSTRAINT usage_receipts_charges_check CHECK (jsonb_typeof(charges) = 'array'),
    -- A receipt takes something; its lines may net to zero.
    CONSTRAINT usage_receipts_taken_check CHECK (jsonb_array_length(lines) + jsonb_array_length(charges) > 0),
    -- Only a merchant's unit forgives: it is never owed.
    CONSTRAINT usage_receipts_forgiven_check CHECK (forgiven = 0
        OR currency NOT IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR'))
);
COMMENT ON TABLE billing.usage_receipts IS 'What one posting took of a customer''s metered spend in a currency, never changed once written: per pricing period, meter cell and card print the price of the period''s settled quantity less what its earlier receipts took, and what each running charge accrued since its last posting. The posting draws the lots first, one credit_spend each, and leaves the rest owed in one owed_accrual, at (usage_posting, usage_receipt:<id>, 1); a period whose price fell is credited at the same coordinate as a lot, usage_reversed. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.usage_receipts.cut_at IS 'The receipt took the settled usage that occurred before it: a credit lot''s lapse, else all of it (the posting''s instant plus the usage clock skew).';
COMMENT ON COLUMN billing.usage_receipts.reason IS 'daily: once the accounting-zone day of the oldest pending usage or running charge ended; billing: before a usage invoice is billed; credit: before a credit lot''s expiry, revocation or refund, or an invoice paid from the balance; purge: before a merchant purge.';
COMMENT ON COLUMN billing.usage_receipts.amount IS 'The sum of the lines and charges: what the posting took less what it credited.';
COMMENT ON COLUMN billing.usage_receipts.lines IS 'Per pricing period, meter, cell and card print, what the posting added: [{period_starts_at, period_ends_at, meter_key, cell, print, requests, quantity, stated, amount, forgiven}]. A period''s receipts sum to the price of its settled usage; a period whose price fell has negative lines. forgiven is the line''s share of what a merchant''s unit could not take (positive) or took back (negative).';
COMMENT ON COLUMN billing.usage_receipts.forgiven IS 'The sum of the lines'' forgiven: of amount, what the ledger did not take. Zero in a registry currency.';
COMMENT ON COLUMN billing.usage_receipts.charges IS 'Each running charge the posting took, from its last posting to its end here: [{running_charge_id, starts_at, ends_at, amount}].';

-- A customer's receipts in time: where a period's forgiveness is read.
CREATE INDEX usage_receipts_customer_idx ON billing.usage_receipts (merchant_id, customer_id, currency, cut_at);
-- Receipts with a line that forgave or took forgiveness back, however they net.
CREATE INDEX usage_receipts_forgiven_idx ON billing.usage_receipts (merchant_id, cut_at)
    WHERE jsonb_path_exists(lines, '$[*] ? (@.forgiven != 0)');

-- ---------------------------------------------------------------------------
-- Notifications and events
-- ---------------------------------------------------------------------------

CREATE FUNCTION billing.event_log_data(value jsonb) RETURNS jsonb
LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $_$
DECLARE key text; prefix text;
BEGIN
    value := COALESCE(value,'{}'::jsonb);
    -- Keep monetary integers lossless for JavaScript consumers, just like the
    -- existing typed billing API. Do not reinterpret arbitrary payload fields.
    FOREACH key IN ARRAY ARRAY['amount','total','overdue_amount','amount_floor',
      'available_amount','owed_amount','accrual_rate_per_hour',
      'low_balance_amount','old_amount','new_amount','amount_due'] LOOP
        IF jsonb_typeof(value->key)='number' THEN
            value:=jsonb_set(value,ARRAY[key],to_jsonb(value->>key));
        END IF;
    END LOOP;
    FOR key,prefix IN SELECT * FROM (VALUES
      ('payment_id','pay_'),('product_id','prod_'),('subscription_id','sub_'),
      ('invoice_id','in_'),('mandate_id','mdt_'),('price_migration_id','pmig_'),
      ('from_product_id','prod_'),('to_product_id','prod_')) AS ids(key,prefix) LOOP
        IF value->>key ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN
            value:=jsonb_set(value,ARRAY[key],to_jsonb(prefix||(value->>key)));
        END IF;
    END LOOP;
    RETURN value;
END;
$_$;

CREATE FUNCTION billing.event_subject_id(kind text, id uuid) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
    SELECT CASE WHEN id IS NULL THEN NULL ELSE
      CASE kind WHEN 'payment' THEN 'pay_' WHEN 'product' THEN 'prod_'
      WHEN 'subscription' THEN 'sub_' WHEN 'invoice' THEN 'in_'
      WHEN 'mandate' THEN 'mdt_' WHEN 'destructive_hold' THEN 'dsh_' WHEN 'psp' THEN 'psp_' ELSE '' END || id::text END
$$;

CREATE TABLE billing.notification_events (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id),
    id uuid NOT NULL,
    customer_id uuid NOT NULL,
    event_type text NOT NULL,
    data jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now(),
    inserted_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT notification_events_merchant_id_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.notification_events IS 'Internal notification emission and deduplication journal; the public feed is eventlog_events, read through GET /v1/app/events. Retention: rows are deleted after at least 90 days from inserted_at and never earlier than the configured event retention, independently of readers.';

CREATE INDEX notification_events_customer_idx ON billing.notification_events (merchant_id, customer_id, created_at, id);
CREATE INDEX notification_events_delivery_idx ON billing.notification_events (inserted_at, merchant_id, id);
CREATE INDEX notification_events_ended_idx ON billing.notification_events (merchant_id, customer_id, created_at)
    WHERE event_type = 'premium_ended';

CREATE FUNCTION billing.capture_notification_event_log() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NEW; END IF;
    PERFORM billing.queue_event_log(billing.notification_event_record(NEW));
    RETURN NEW;
END;
$$;

CREATE FUNCTION billing.guard_notification_event() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF to_jsonb(OLD) IS DISTINCT FROM to_jsonb(NEW) THEN
        RAISE EXCEPTION 'notification events are immutable' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER notification_event_immutable BEFORE UPDATE ON billing.notification_events
    FOR EACH ROW EXECUTE FUNCTION billing.guard_notification_event();
CREATE TRIGGER notification_event_log_capture AFTER INSERT ON billing.notification_events
    FOR EACH ROW EXECUTE FUNCTION billing.capture_notification_event_log();

CREATE FUNCTION billing.notification_event_record(n billing.notification_events) RETURNS jsonb
LANGUAGE plpgsql STABLE SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE source_merchant uuid:=n.merchant_id; account uuid:=n.customer_id; authority text;
BEGIN
    SELECT COALESCE(issuer,'') INTO authority FROM billing.customers
      WHERE merchant_id=source_merchant AND id=account;
    RETURN jsonb_build_object('merchant_id',n.merchant_id,'id','ntf_'||n.id,'source','notification',
      'type',n.event_type,'occurred_at',n.created_at,'subject_type','customer',
      'subject_id',n.customer_id::text,'data',billing.event_log_data(n.data||
        jsonb_build_object('customer_id',account,'account_id',account,'account_issuer',authority)));
END;
$$;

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
COMMENT ON TABLE billing.customer_messages IS 'One message to a customer about one billing fact (a notification_events row) on one channel, and what became of it. No body is kept: it is the delivery log a dispute response cites. A fact sends at most one message per channel. Retention: rows are deleted two years (731 days) after created_at.';
COMMENT ON COLUMN billing.customer_messages.event_id IS 'The notification_events id of the fact; kept after the event itself is pruned.';
COMMENT ON COLUMN billing.customer_messages.status IS 'queued with its fact and send job until the job settles it, sending while the job hands it to the sender; then sent, or why not: disabled (the merchant does not send this event type), readonly (the merchant''s provider writes were readonly: never sent, then or later), test_environment (its PSP moves no real money), no_contact (no address), rate_limited (the customer''s hourly cap) or failed.';
COMMENT ON COLUMN billing.customer_messages.attempts IS 'Send attempts the job has made.';
COMMENT ON COLUMN billing.customer_messages.last_error_code IS 'Why the last attempt did not send; NULL after a send.';
COMMENT ON COLUMN billing.customer_messages.recipient IS 'The address the message was handed to.';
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
COMMENT ON TABLE billing.notification_issue_revisions IS 'Producer ordering for exact account-notification identities. No inbox payload, read state, event cursor, or delivery queue. Retained until customer deletion so delayed publication cannot revive resolved issues.';

CREATE TABLE billing.notification_channel_state (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE CASCADE,
    restore_required boolean NOT NULL DEFAULT false,
    PRIMARY KEY (merchant_id)
);
COMMENT ON TABLE billing.notification_channel_state IS 'Whether a financial archive restore still blocks the merchant''s inbox publication: the restore sets restore_required, and only restoring the source''s notification ordering clears it. No revision is reset implicitly.';

CREATE TABLE billing.host_outbox (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    event_type text NOT NULL,
    subject_type text NOT NULL,
    payment_id uuid,
    amount bigint,
    subject_id uuid NOT NULL,
    currency text,
    occurred_at timestamptz NOT NULL DEFAULT now(),
    data jsonb NOT NULL DEFAULT '{}',
    dedupe_key text NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT host_outbox_payment_id_fkey FOREIGN KEY (merchant_id, payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT host_outbox_currency_check CHECK (
        (currency IS NULL) = (event_type IN ('product.entitlements_changed', 'customer.network_linked', 'customer.network_unlinked', 'mandate.revoked', 'destructive.hold_opened', 'destructive.hold_cleared', 'psp.stale', 'psp.recovered'))
        AND (currency IS NULL OR currency ~ '^[A-Z0-9]{3,12}$')
    ),
    CONSTRAINT host_outbox_payload_check CHECK (
        (event_type = 'payment.settled' AND subject_type = 'payment' AND payment_id IS NOT NULL AND subject_id = payment_id AND amount IS NOT NULL AND amount > 0 AND data = '{}'::jsonb)
        OR (event_type IN ('delinquency.grace', 'delinquency.entered', 'delinquency.cleared', 'balance.low', 'balance.depleted') AND subject_type = 'customer' AND payment_id IS NULL AND amount IS NULL)
        OR (event_type = 'product.entitlements_changed' AND subject_type = 'product' AND payment_id IS NULL AND amount IS NULL)
        OR (event_type IN ('invoice.completed', 'invoice.requires_action', 'invoice.payment_failed', 'invoice.canceled', 'invoice.expired', 'invoice.voided') AND subject_type = 'invoice' AND payment_id IS NULL AND amount IS NOT NULL AND amount >= 0 AND currency IS NOT NULL)
        OR (event_type IN ('customer.network_linked', 'customer.network_unlinked') AND subject_type = 'customer' AND payment_id IS NULL AND amount IS NULL)
        OR (event_type = 'mandate.revoked' AND subject_type = 'mandate' AND payment_id IS NULL AND amount IS NULL)
        OR (event_type IN ('destructive.hold_opened', 'destructive.hold_cleared') AND subject_type = 'destructive_hold' AND payment_id IS NULL AND amount IS NULL AND currency IS NULL AND jsonb_typeof(data) = 'object')
        OR (event_type IN ('psp.stale', 'psp.recovered') AND subject_type = 'psp' AND payment_id IS NULL AND amount IS NULL AND currency IS NULL AND jsonb_typeof(data) = 'object')
    )
);
COMMENT ON TABLE billing.host_outbox IS 'Internal typed financial emission and deduplication journal; the public feed is eventlog_events, read through GET /v1/app/events. Retention: rows are deleted after at least 90 days from recorded_at and never earlier than the configured event retention, independently of readers.';
COMMENT ON COLUMN billing.host_outbox.currency IS 'The transition''s currency; NULL only for a product''s key change, which has none.';
COMMENT ON COLUMN billing.host_outbox.dedupe_key IS 'Deterministic per transition (delinquency:<customer>:<currency>:<transition_seq>) so a re-run collapses instead of instructing a second shutoff.';

CREATE UNIQUE INDEX host_outbox_dedupe_key_key ON billing.host_outbox (merchant_id, dedupe_key);
CREATE UNIQUE INDEX host_outbox_payment_id_key ON billing.host_outbox (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX host_outbox_retention_idx ON billing.host_outbox (merchant_id, recorded_at, id);

CREATE FUNCTION billing.capture_host_event_log() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NEW; END IF;
    PERFORM billing.queue_event_log(billing.host_event_record(NEW));
    RETURN NEW;
END;
$$;

CREATE TRIGGER host_event_log_capture AFTER INSERT ON billing.host_outbox
    FOR EACH ROW EXECUTE FUNCTION billing.capture_host_event_log();

CREATE FUNCTION billing.host_event_record(h billing.host_outbox) RETURNS jsonb
LANGUAGE plpgsql STABLE SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE payload jsonb; payment record;
    source_merchant uuid:=h.merchant_id; source_payment uuid:=h.payment_id;
    account uuid; authority text;
BEGIN
    payload:=h.data || jsonb_strip_nulls(jsonb_build_object('currency',NULLIF(h.currency,''),'amount',h.amount::text));
    IF h.subject_type='customer' THEN payload:=payload||jsonb_build_object('customer_id',h.subject_id::text); END IF;
    IF h.subject_type='invoice' THEN payload:=payload||jsonb_build_object('invoice_id','in_'||h.subject_id); END IF;
    IF h.subject_type='product' THEN payload:=payload||jsonb_build_object('product_id','prod_'||h.subject_id); END IF;
    IF h.subject_type='mandate' THEN payload:=payload||jsonb_build_object('mandate_id','mdt_'||h.subject_id); END IF;
    IF h.payment_id IS NOT NULL THEN
        SELECT customer_id,subscription_id,invoice_id INTO payment
        FROM billing.payments WHERE merchant_id=source_merchant AND id=source_payment;
        payload:=payload||jsonb_strip_nulls(jsonb_build_object('payment_id','pay_'||h.payment_id,
          'customer_id',payment.customer_id,'subscription_id',payment.subscription_id,'invoice_id',payment.invoice_id));
    END IF;
    -- A host fact may already name a different account (for example the
    -- network account linked to this merchant's customer). Keep that domain
    -- identity; only fill a missing generic customer-account snapshot.
    IF payload ? 'customer_id' AND NOT payload ? 'account_id' THEN
        account:=(payload->>'customer_id')::uuid;
        SELECT COALESCE(issuer,'') INTO authority FROM billing.customers
          WHERE merchant_id=source_merchant AND id=account;
        payload:=payload||jsonb_build_object('account_id',account,'account_issuer',authority);
    END IF;
    RETURN jsonb_build_object('merchant_id',h.merchant_id,'id','hev_'||h.id,'source','host',
      'type',h.event_type,'occurred_at',h.occurred_at,'subject_type',h.subject_type,
      'subject_id',billing.event_subject_id(h.subject_type,h.subject_id),'data',billing.event_log_data(payload));
END;
$$;

CREATE TABLE billing.eventlog_streams (
    source text NOT NULL,
    scope text NOT NULL,
    epoch text NOT NULL DEFAULT gen_random_uuid()::text,
    position bigint NOT NULL DEFAULT 0,
    head_id text NOT NULL DEFAULT '',
    pruned_through bigint NOT NULL DEFAULT 0,
    pruned_id text NOT NULL DEFAULT '',
    recorded_at timestamptz NOT NULL DEFAULT '-infinity',
    merchant_id uuid GENERATED ALWAYS AS (CASE WHEN source = 'openrails' THEN scope::uuid ELSE NULL::uuid END) STORED REFERENCES billing.merchants (id) ON DELETE CASCADE,
    PRIMARY KEY (source, scope)
);
COMMENT ON TABLE billing.eventlog_streams IS 'Shared committed event positions and retention boundaries; merchant-owned state.';

CREATE UNIQUE INDEX eventlog_merchant_stream ON billing.eventlog_streams (merchant_id)
    WHERE source = 'openrails';

CREATE TABLE billing.eventlog_events (
    source text NOT NULL,
    scope text NOT NULL,
    position bigint NOT NULL,
    id text NOT NULL,
    boundary text NOT NULL,
    event_source text NOT NULL,
    event_type text NOT NULL,
    version integer NOT NULL,
    occurred_at timestamptz NOT NULL,
    recorded_at timestamptz NOT NULL,
    subject_type text NOT NULL,
    subject_id text NOT NULL,
    data jsonb NOT NULL,
    merchant_id uuid GENERATED ALWAYS AS (CASE WHEN source = 'openrails' THEN scope::uuid ELSE NULL::uuid END) STORED,
    PRIMARY KEY (source, scope, "position"),
    CONSTRAINT eventlog_events_source_scope_id_key UNIQUE (source, scope, id),
    CONSTRAINT eventlog_events_source_scope_fkey FOREIGN KEY (source, scope) REFERENCES billing.eventlog_streams (source, scope) ON DELETE CASCADE
);
COMMENT ON TABLE billing.eventlog_events IS 'Shared retained merchant facts. Retention: events expire after the configured event retention, independently of reader progress.';

CREATE INDEX eventlog_events_source_scope_event_type_position_idx ON billing.eventlog_events (source, scope, event_type, "position");
CREATE INDEX eventlog_events_source_scope_recorded_at_position_idx ON billing.eventlog_events (source, scope, recorded_at, "position");
CREATE INDEX eventlog_expired_merchants ON billing.eventlog_events (recorded_at, merchant_id, "position")
    WHERE source = 'openrails';
CREATE INDEX eventlog_merchant_position ON billing.eventlog_events (merchant_id, "position");
CREATE INDEX eventlog_merchant_retention ON billing.eventlog_events (merchant_id, recorded_at, "position");
CREATE INDEX eventlog_merchant_type_position ON billing.eventlog_events (merchant_id, event_type, "position");

CREATE FUNCTION billing.eventlog_immutable() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'pg_temp' AS $$
BEGIN
 RAISE EXCEPTION 'retained event facts are immutable';
END $$;

CREATE TRIGGER eventlog_immutable BEFORE UPDATE ON billing.eventlog_events
    FOR EACH ROW EXECUTE FUNCTION billing.eventlog_immutable();

CREATE TABLE billing.eventlog_pending (
    ordinal bigint NOT NULL GENERATED ALWAYS AS IDENTITY,
    transaction_id xid8 NOT NULL DEFAULT pg_current_xact_id(),
    source text NOT NULL CHECK (source <> ''),
    scope text NOT NULL CHECK (scope <> ''),
    id text NOT NULL CHECK (id <> ''),
    boundary text,
    event_source text NOT NULL,
    event_type text NOT NULL CHECK (event_type <> ''),
    version integer NOT NULL CHECK (version > 0),
    occurred_at timestamptz NOT NULL,
    subject_type text NOT NULL DEFAULT '',
    subject_id text NOT NULL DEFAULT '',
    data jsonb NOT NULL,
    PRIMARY KEY (ordinal)
);
COMMENT ON TABLE billing.eventlog_pending IS 'Shared transaction scratch; empty after commit.';

CREATE INDEX eventlog_pending_transaction_id_idx ON billing.eventlog_pending (transaction_id);

CREATE CONSTRAINT TRIGGER eventlog_flush_at_commit AFTER INSERT ON billing.eventlog_pending DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION billing.settle_at_commit();

CREATE FUNCTION billing.queue_event_log(event jsonb) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE pinned text:=NULLIF(current_setting('openrails.merchant_id',true),'');
BEGIN
 IF pinned IS NOT NULL AND pinned IS DISTINCT FROM event->>'merchant_id' THEN
  RAISE EXCEPTION 'event source differs from the pinned merchant' USING ERRCODE='42501';
 END IF;
 INSERT INTO billing.eventlog_pending(source,scope,id,event_source,event_type,version,occurred_at,subject_type,subject_id,data)
 VALUES('openrails',event->>'merchant_id',event->>'id',event->>'source',event->>'type',
  coalesce((event->>'version')::integer,1),(event->>'occurred_at')::timestamptz,
  event->>'subject_type',event->>'subject_id',event->'data');
END;
$$;

CREATE TABLE billing.eventlog_migrations (
    version integer NOT NULL,
    PRIMARY KEY (version)
);
COMMENT ON TABLE billing.eventlog_migrations IS 'Installed shared event-log schema versions.';

INSERT INTO billing.eventlog_migrations (version) VALUES (1), (2);

-- ---------------------------------------------------------------------------
-- Reconciliation
-- ---------------------------------------------------------------------------

CREATE TABLE billing.reconciliation_findings (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    finding_type text NOT NULL,
    rail text,
    psp_id uuid,
    cause_key text CONSTRAINT reconciliation_findings_subject_key_not_null NOT NULL,
    severity text NOT NULL CHECK (severity IN ('critical', 'high', 'medium', 'low')),
    status text NOT NULL,
    recommended_action text,
    first_seen_run uuid,
    last_seen_run uuid,
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    resolved_at timestamptz,
    resolution text,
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
    acknowledged_by text,
    snoozed_until timestamptz,
    snoozed_episode integer,
    snoozed_severity text,
    snoozed_by text,
    last_subject_key text,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT reconciliation_findings_approval_run_id_fkey FOREIGN KEY (merchant_id, approval_run_id) REFERENCES billing.maintenance_runs (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT reconciliation_findings_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT reconciliation_findings_import_id_fkey FOREIGN KEY (merchant_id, import_id) REFERENCES billing.imports (merchant_id, id) ON DELETE SET NULL (import_id),
    CONSTRAINT reconciliation_findings_change_check CHECK (
        change IS NULL
        OR (finding_type ~~ 'pull.%' AND jsonb_typeof(change) = 'object' AND (change ->> 'kind') = ANY (ARRAY['create_subscription', 'record_charge', 'record_refund', 'adopt_subscription', 'cancel_subscription', 'update_card', 'revoke_access', 'refund_charge_after_cancel', 'cancel_provider_schedule', 'collect_skipped_renewal', 'correct_subscription']))
    ),
    CONSTRAINT reconciliation_findings_proposal_resolution_check CHECK (
        resolution IS NULL
        OR resolution NOT IN ('approved', 'dismissed', 'superseded', 'foreign')
        OR finding_type ~~ 'pull.%'
    ),
    CONSTRAINT reconciliation_findings_source_check CHECK (
        (finding_type ~~ 'pull.%') = (source IS NOT NULL)
        AND (source IS NULL OR source IN ('pull', 'verification'))
    ),
    CONSTRAINT reconciliation_findings_type_check CHECK (finding_type ~ '^(pull|derive|life|consistency|notify|catalog|books|mrr|card|import)\.[a-z0-9_]+(\.[a-z0-9_]+)?$'),
    CONSTRAINT reconciliation_findings_resolved_fields_check CHECK (
        (status IN ('auto_fixed', 'fixed', 'ignored') AND resolved_at IS NOT NULL AND resolution IS NOT NULL)
        OR (status IN ('reconcile_required', 'requires_review') AND resolved_at IS NULL AND resolution IS NULL)
    ),
    CHECK (status IN ('auto_fixed', 'reconcile_required', 'requires_review', 'fixed', 'ignored')),
    CONSTRAINT reconciliation_findings_approval_run_check CHECK ((NOT (resolution IS DISTINCT FROM 'approved')) = (approval_run_id IS NOT NULL)),
    CHECK (
        resolution IS NULL
        OR resolution IN ('auto_vanished', 'enforced', 'admin_fixed', 'ignored', 'approved', 'dismissed', 'superseded', 'foreign')
    ),
    CONSTRAINT reconciliation_findings_evidence_digest_check CHECK (
        (change IS NULL) = (evidence_digest IS NULL)
        AND (evidence_digest IS NULL OR evidence_digest ~ '^[0-9a-f]{64}$')
    ),
    CONSTRAINT reconciliation_findings_import_id_check CHECK (import_id IS NULL OR finding_type LIKE 'import.%'),
    CONSTRAINT reconciliation_findings_psp_check CHECK ((rail IS NULL) = (psp_id IS NULL)),
    CONSTRAINT reconciliation_findings_ignored_check CHECK (status <> 'ignored' OR finding_type LIKE 'pull.%'),
    CONSTRAINT reconciliation_findings_episode_check CHECK (episode >= 1 AND subject_count >= 0),
    CONSTRAINT reconciliation_findings_acknowledged_check CHECK ((acknowledged_episode IS NULL) = (acknowledged_at IS NULL) AND (acknowledged_at IS NULL) = (acknowledged_by IS NULL)),
    CONSTRAINT reconciliation_findings_snoozed_check CHECK ((snoozed_episode IS NULL) = (snoozed_by IS NULL) AND (snoozed_severity IS NULL) = (snoozed_episode IS NULL)
        AND (snoozed_severity IS NULL OR snoozed_severity IN ('critical', 'high', 'medium', 'low'))),
    CONSTRAINT reconciliation_findings_acknowledged_by_check CHECK (acknowledged_by <> ''),
    CONSTRAINT reconciliation_findings_snoozed_by_check CHECK (snoozed_by <> ''),
    CONSTRAINT reconciliation_findings_last_subject_key_check CHECK (last_subject_key <> '')
);
COMMENT ON TABLE billing.reconciliation_findings IS 'Findings: one incident per cause, keyed by (merchant, finding_type, psp_id, cause_key), with the records it affects in finding_subjects. internal/findings registers each type (severity, class issue/info/proposal, cause, resolver, alert). Statuses: reconcile_required and requires_review (open), auto_fixed, fixed, ignored (a dismissed or foreign proposal only). A finding closes when its last record clears, and clears its records when it closes. Retention: resolved findings are deleted 12 months (366 days) after they were resolved and last seen.';
COMMENT ON COLUMN billing.reconciliation_findings.psp_id IS 'The PSP the cause is on, when it is on one; part of the identity. A pull.* finding names the PSP whose read raised it: absence can be proven only by a complete read of this PSP.';
COMMENT ON COLUMN billing.reconciliation_findings.cause_key IS 'What one finding stands for within (merchant, finding_type, psp_id): empty for one finding per type and PSP, else the named cause (a plan, a price, an import) or, for a finding of one record, the record.';
COMMENT ON COLUMN billing.reconciliation_findings.first_seen_run IS 'The reconciliation pass that first saw this finding, an id naming no row; NULL when raised outside a pass (e.g. the intents volume breaker).';
COMMENT ON COLUMN billing.reconciliation_findings.last_seen_run IS 'The reconciliation pass that last saw this finding; a pass resolves the findings it did not see again.';
COMMENT ON COLUMN billing.reconciliation_findings.operator_notes IS 'Operator-entered notes attached when a finding is resolved manually, and the failures of an approve.';
COMMENT ON COLUMN billing.reconciliation_findings.evidence IS 'Machine-readable finding evidence. Optional nested keys: provider, local, remote, intent, resolution.';
COMMENT ON COLUMN billing.reconciliation_findings.resolved_by IS 'Authenticated admin identity stamped on manual resolution (approve or resolve via the findings queue, or a proposal''s approve or dismiss); NULL for automatic resolutions.';
COMMENT ON COLUMN billing.reconciliation_findings.notified_at IS 'When the finding last alerted.';
COMMENT ON COLUMN billing.reconciliation_findings.notified_severity IS 'The severity notified_episode alerted (or was claimed) at; a graver one alerts again.';
COMMENT ON COLUMN billing.reconciliation_findings.change IS 'A pull.* proposal''s change: its kind, subject, from and to, effects, the basis it was computed against, when its evidence was observed, the provider evidence and what approving it executes. NULL on findings only dismissing resolves.';
COMMENT ON COLUMN billing.reconciliation_findings.source IS 'What raised a pull.* finding: a PSP read (pull) or a by-id read of an uncertain record (verification). Set exactly on pull.* findings.';
COMMENT ON COLUMN billing.reconciliation_findings.evidence_digest IS 'sha256 of the change''s kind and provider evidence. A dismissed proposal is raised again only when a read yields another digest.';
COMMENT ON COLUMN billing.reconciliation_findings.approval_run_id IS 'The approval run (maintenance_runs kind approval) that applied this proposal; undo-run reverses it. Set exactly when the resolution is approved.';
COMMENT ON COLUMN billing.reconciliation_findings.import_id IS 'The import whose record an import.* finding names. NULL for any other finding, or once the import is deleted.';
COMMENT ON COLUMN billing.reconciliation_findings.dismissed_at IS 'When a person last dismissed this proposal, kept when it reopens: an import''s Apply never approves a proposal once dismissed.';
COMMENT ON COLUMN billing.reconciliation_findings.episode IS 'The finding''s episode: 1 when first opened, one more each time it opens again after closing.';
COMMENT ON COLUMN billing.reconciliation_findings.opened_at IS 'When the current episode opened.';
COMMENT ON COLUMN billing.reconciliation_findings.previous_resolved_at IS 'When the previous episode closed; an episode opening soon after one that alerted is a flap (findings.Spec.Hold).';
COMMENT ON COLUMN billing.reconciliation_findings.subject_count IS 'Open records the finding holds in finding_subjects, kept by trigger; the finding closes when the last clears.';
COMMENT ON COLUMN billing.reconciliation_findings.alert_pending_at IS 'When this episode''s alert became pending: it opened or came to need a person (or a snooze ends). The sweep sends it after the digest window; NULL when none is pending.';
COMMENT ON COLUMN billing.reconciliation_findings.notified_episode IS 'The episode last alerted (or claimed silently); the episode is alerted while it equals episode.';
COMMENT ON COLUMN billing.reconciliation_findings.acknowledged_episode IS 'The episode a person acknowledged; acknowledged while it equals episode.';
COMMENT ON COLUMN billing.reconciliation_findings.snoozed_until IS 'A snooze hides the episode snoozed_episode from the bell and the queue until snoozed_until, unless it grows graver than snoozed_severity.';
COMMENT ON COLUMN billing.reconciliation_findings.last_subject_key IS 'The record the finding last saw.';

CREATE INDEX reconciliation_findings_alert_pending_idx ON billing.reconciliation_findings (alert_pending_at)
    WHERE alert_pending_at IS NOT NULL;
CREATE INDEX reconciliation_findings_approval_run_id_idx ON billing.reconciliation_findings (merchant_id, approval_run_id)
    WHERE approval_run_id IS NOT NULL;
CREATE INDEX reconciliation_findings_finding_type_idx ON billing.reconciliation_findings (finding_type)
    WHERE status IN ('reconcile_required', 'requires_review');
CREATE UNIQUE INDEX reconciliation_findings_finding_type_psp_id_cause_key_key ON billing.reconciliation_findings (merchant_id, finding_type, psp_id, cause_key) NULLS NOT DISTINCT;
CREATE UNIQUE INDEX reconciliation_findings_id_finding_type_key ON billing.reconciliation_findings (merchant_id, id, finding_type);
CREATE INDEX reconciliation_findings_import_id_idx ON billing.reconciliation_findings (merchant_id, import_id)
    WHERE import_id IS NOT NULL;
CREATE INDEX reconciliation_findings_open_idx ON billing.reconciliation_findings (merchant_id, finding_type, psp_id)
    WHERE status IN ('reconcile_required', 'requires_review');
CREATE INDEX reconciliation_findings_proposals_idx ON billing.reconciliation_findings (merchant_id, status, source, psp_id)
    WHERE finding_type ~~ 'pull.%';
CREATE INDEX reconciliation_findings_resolved_idx ON billing.reconciliation_findings (merchant_id, GREATEST(resolved_at, last_seen_at))
    WHERE resolved_at IS NOT NULL;

-- The records a finding's cause affects.
CREATE TABLE billing.finding_subjects (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    finding_id uuid NOT NULL,
    finding_type text NOT NULL,
    subject_key text NOT NULL,
    last_seen_at timestamptz NOT NULL,
    cleared_at timestamptz,
    evidence jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, finding_id, subject_key),
    CONSTRAINT finding_subjects_finding_fkey FOREIGN KEY (merchant_id, finding_id, finding_type)
        REFERENCES billing.reconciliation_findings (merchant_id, id, finding_type) ON DELETE CASCADE,
    CONSTRAINT finding_subjects_subject_key_check CHECK (subject_key <> '')
);
COMMENT ON TABLE billing.finding_subjects IS 'The records a finding''s cause affects: one row per (finding, subject_key), open until it clears (cleared_at). A finding closes when its last record clears, and clears every record when it closes. Retention: deleted with their finding.';
COMMENT ON COLUMN billing.finding_subjects.finding_type IS 'The finding''s type, for lookups of a record by type.';
COMMENT ON COLUMN billing.finding_subjects.subject_key IS 'The affected record: a subscription, payment, intent or provider object, in the raiser''s words.';
COMMENT ON COLUMN billing.finding_subjects.evidence IS 'The record''s own evidence as last seen.';
CREATE INDEX finding_subjects_open_idx ON billing.finding_subjects (merchant_id, finding_type, subject_key)
    WHERE cleared_at IS NULL;

-- A finding's open records keep its count; the last to clear closes it.
CREATE FUNCTION billing.shift_finding_subject_counts(p_merchants uuid[], p_findings uuid[], p_deltas integer[]) RETURNS void
LANGUAGE sql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
    UPDATE billing.reconciliation_findings f
       SET subject_count = f.subject_count + d.delta,
           status = CASE WHEN f.subject_count + d.delta = 0 AND f.status IN ('reconcile_required', 'requires_review') THEN 'fixed' ELSE f.status END,
           resolution = CASE WHEN f.subject_count + d.delta = 0 AND f.status IN ('reconcile_required', 'requires_review') THEN 'auto_vanished' ELSE f.resolution END,
           resolved_at = CASE WHEN f.subject_count + d.delta = 0 AND f.status IN ('reconcile_required', 'requires_review') THEN now() ELSE f.resolved_at END,
           alert_pending_at = CASE WHEN f.subject_count + d.delta = 0 AND f.status IN ('reconcile_required', 'requires_review') THEN NULL ELSE f.alert_pending_at END,
           updated_at = now()
      FROM unnest(p_merchants, p_findings, p_deltas) AS d (merchant_id, finding_id, delta)
     WHERE f.merchant_id = d.merchant_id AND f.id = d.finding_id AND d.delta <> 0;
$$;

CREATE FUNCTION billing.finding_subjects_deleted() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    PERFORM billing.shift_finding_subject_counts(array_agg(n.merchant_id), array_agg(n.finding_id), array_agg(n.delta))
    FROM (SELECT merchant_id, finding_id, -count(*)::integer AS delta FROM old_subjects WHERE cleared_at IS NULL GROUP BY 1, 2) n;
    RETURN NULL;
END;
$$;

CREATE FUNCTION billing.finding_subjects_inserted() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    PERFORM billing.shift_finding_subject_counts(array_agg(n.merchant_id), array_agg(n.finding_id), array_agg(n.delta))
    FROM (SELECT merchant_id, finding_id, count(*)::integer AS delta FROM new_subjects WHERE cleared_at IS NULL GROUP BY 1, 2) n;
    RETURN NULL;
END;
$$;

CREATE FUNCTION billing.finding_subjects_updated() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    PERFORM billing.shift_finding_subject_counts(array_agg(n.merchant_id), array_agg(n.finding_id), array_agg(n.delta))
    FROM (SELECT merchant_id, finding_id, sum(delta)::integer AS delta FROM (
              SELECT merchant_id, finding_id, 1 AS delta FROM new_subjects WHERE cleared_at IS NULL
              UNION ALL
              SELECT merchant_id, finding_id, -1 FROM old_subjects WHERE cleared_at IS NULL) x
          GROUP BY 1, 2) n;
    RETURN NULL;
END;
$$;

-- A parked read that kept failing waits behind its record on books.fee.unread
-- or books.payout.unread; the record clearing reads it again.
CREATE FUNCTION billing.requeue_stripe_fee_read() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    UPDATE billing.stripe_fee_reads SET due_at = now(), attempts = 0, last_error = NULL
     WHERE merchant_id = NEW.merchant_id AND psp_id::text = split_part(NEW.subject_key, '/', 1)
       AND ref = substr(NEW.subject_key, length(split_part(NEW.subject_key, '/', 1)) + 2) AND due_at = 'infinity';
    RETURN NULL;
END;
$$;

CREATE FUNCTION billing.requeue_stripe_payout_read() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    UPDATE billing.stripe_payout_reads SET due_at = now(), attempts = 0, last_error = NULL
     WHERE merchant_id = NEW.merchant_id AND psp_id::text = split_part(NEW.subject_key, '/', 1)
       AND payout_id = split_part(NEW.subject_key, '/', 2) AND due_at = 'infinity';
    RETURN NULL;
END;
$$;

CREATE TRIGGER finding_subjects_count_deleted AFTER DELETE ON billing.finding_subjects
    REFERENCING OLD TABLE AS old_subjects FOR EACH STATEMENT EXECUTE FUNCTION billing.finding_subjects_deleted();
CREATE TRIGGER finding_subjects_count_inserted AFTER INSERT ON billing.finding_subjects
    REFERENCING NEW TABLE AS new_subjects FOR EACH STATEMENT EXECUTE FUNCTION billing.finding_subjects_inserted();
CREATE TRIGGER finding_subjects_count_updated AFTER UPDATE ON billing.finding_subjects
    REFERENCING OLD TABLE AS old_subjects NEW TABLE AS new_subjects FOR EACH STATEMENT EXECUTE FUNCTION billing.finding_subjects_updated();
CREATE TRIGGER finding_subjects_requeue_stripe_fee_read AFTER UPDATE OF cleared_at ON billing.finding_subjects
    FOR EACH ROW WHEN (NEW.finding_type = 'books.fee.unread' AND OLD.cleared_at IS NULL AND NEW.cleared_at IS NOT NULL)
    EXECUTE FUNCTION billing.requeue_stripe_fee_read();
CREATE TRIGGER finding_subjects_requeue_stripe_payout_read AFTER UPDATE OF cleared_at ON billing.finding_subjects
    FOR EACH ROW WHEN (NEW.finding_type = 'books.payout.unread' AND OLD.cleared_at IS NULL AND NEW.cleared_at IS NOT NULL)
    EXECUTE FUNCTION billing.requeue_stripe_payout_read();

-- A finding that closes, by any path, clears the records it holds.
CREATE FUNCTION billing.clear_closed_finding_subjects() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    UPDATE billing.finding_subjects SET cleared_at = now(), updated_at = now()
     WHERE merchant_id = NEW.merchant_id AND finding_id = NEW.id AND cleared_at IS NULL;
    RETURN NULL;
END;
$$;

CREATE TRIGGER reconciliation_findings_clear_subjects AFTER UPDATE OF status ON billing.reconciliation_findings
    FOR EACH ROW WHEN (OLD.status IN ('reconcile_required', 'requires_review') AND NEW.status NOT IN ('reconcile_required', 'requires_review'))
    EXECUTE FUNCTION billing.clear_closed_finding_subjects();

-- ---------------------------------------------------------------------------
-- MRR
-- ---------------------------------------------------------------------------
-- MRR per seat: a calendar-month cadence, or a named one (monthly 720,
-- quarterly 2160, half-yearly 4320, yearly 8760 hours), divides by its
-- months; weekly (168 hours) counts 52 weeks over 12 months; any other window
-- scales by 730.485 hours, the average Gregorian month. Rounded once. A
-- provider price's cadence is the one its provider bills. A level beyond 10^15
-- native units (a billion dollars a month) is held there with a warning, so
-- no product overflows and sums stay in bigint below nine thousand such
-- levels.
CREATE FUNCTION billing.price_mrr(p billing.prices, p_seats integer) RETURNS bigint
LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE AS $$
DECLARE
    v_months integer := CASE WHEN p.provider_snapshot ? 'provider_billing_interval_months'
        THEN substring(p.provider_snapshot->>'provider_billing_interval_months' FROM '^[0-9]{1,4}$')::integer
        ELSE p.billing_interval_months END;
    v_hours integer := CASE WHEN p.provider_snapshot ? 'provider_billing_interval_hours'
        THEN substring(p.provider_snapshot->>'provider_billing_interval_hours' FROM '^[0-9]{1,9}$')::integer
        ELSE p.billing_interval_hours END;
    v_level numeric;
BEGIN
    IF COALESCE(v_months, 0) <= 0 THEN
        v_months := CASE v_hours WHEN 720 THEN 1 WHEN 2160 THEN 3 WHEN 4320 THEN 6 WHEN 8760 THEN 12 END;
    END IF;
    v_level := COALESCE(CASE
        WHEN v_months > 0 THEN round(p.amount::numeric / v_months)
        WHEN v_hours = 168 THEN round(p.amount::numeric * 52 / 12)
        WHEN v_hours > 0 THEN round(p.amount::numeric * 730.485 / v_hours)
    END, 0) * greatest(p_seats, 1);
    IF v_level > 1000000000000000 THEN
        RAISE WARNING 'MRR % of price % for % seats is held at 10^15', v_level, p.id, greatest(p_seats, 1);
        RETURN 1000000000000000;
    END IF;
    RETURN v_level;
END;
$$;
COMMENT ON FUNCTION billing.price_mrr(p billing.prices, p_seats integer) IS 'MRR of p_seats seats of a price: per seat its list amount divided by its calendar or named months (720, 2160, 4320, 8760 hours), times 52/12 weekly, or times 730.485 over other hours, rounded, then times the seats, held at 10^15 with a warning; 0 for a one-time price.';

-- A bill's MRR is what it paid over its cycle.
CREATE FUNCTION billing.line_mrr(p_amount bigint, p_seats integer, p_months integer, p_hours integer, p billing.prices) RETURNS bigint
LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE AS $$
DECLARE
    v billing.prices := p;
BEGIN
    v.amount := round(p_amount::numeric / greatest(p_seats, 1));
    IF COALESCE(p_months, 0) > 0 OR COALESCE(p_hours, 0) > 0 THEN
        v.billing_interval_months := NULLIF(p_months, 0);
        v.billing_interval_hours := NULLIF(p_hours, 0);
        v.provider_snapshot := v.provider_snapshot - 'provider_billing_interval_months' - 'provider_billing_interval_hours';
    END IF;
    RETURN billing.price_mrr(v, p_seats);
END;
$$;
COMMENT ON FUNCTION billing.line_mrr(p_amount bigint, p_seats integer, p_months integer, p_hours integer, p billing.prices) IS 'MRR of a bill line that paid p_amount for p_seats seats of price p: billing.price_mrr of p at that amount per seat, over the cycle the line states (p_months or p_hours), else p''s.';

-- A price's cycle as billing.cadence states it (its provider's stated
-- interval when it mirrors one).
CREATE FUNCTION billing.price_cadence(p billing.prices) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT billing.cadence(
    CASE WHEN p.provider_snapshot ? 'provider_billing_interval_months'
         THEN substring(p.provider_snapshot->>'provider_billing_interval_months' FROM '^[0-9]{1,4}$')::integer ELSE p.billing_interval_months END,
    CASE WHEN p.provider_snapshot ? 'provider_billing_interval_hours'
         THEN substring(p.provider_snapshot->>'provider_billing_interval_hours' FROM '^[0-9]{1,9}$')::integer ELSE p.billing_interval_hours END)
$$;

-- What a subscription adds to MRR at full level: its provider's terms when a
-- read stated them, else its price's for its seats.
CREATE FUNCTION billing.terms_mrr(s billing.subscriptions, p billing.prices) RETURNS bigint
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT CASE WHEN s.provider_amount IS NULL THEN billing.price_mrr(p, s.quantity)
            ELSE billing.line_mrr(s.provider_amount, COALESCE(s.quantity, 1), s.provider_interval_months, s.provider_interval_hours, p) END
$$;
COMMENT ON FUNCTION billing.terms_mrr(billing.subscriptions, billing.prices) IS 'A subscription''s full MRR: its provider''s stated terms (billing.line_mrr) when known, else its price''s (billing.price_mrr), in billing.terms_currency.';

CREATE FUNCTION billing.terms_currency(s billing.subscriptions, p billing.prices) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT COALESCE(s.provider_currency, p.currency)
$$;

-- Whether the provider charges the subscription other than its mapped price
-- says: another amount for its seats, currency or cycle.
CREATE FUNCTION billing.terms_differ(s billing.subscriptions, p billing.prices) RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT s.provider_amount IS NOT NULL AND (
       s.provider_currency <> p.currency
    OR s.provider_amount <> p.amount * greatest(COALESCE(s.quantity, 1), 1)
    OR billing.cadence(s.provider_interval_months, s.provider_interval_hours) IS DISTINCT FROM billing.price_cadence(p))
$$;
COMMENT ON FUNCTION billing.terms_differ(billing.subscriptions, billing.prices) IS 'Whether a read''s stated provider terms differ from the mapped price''s amount for the seats, currency or cycle: a possible misconfiguration for an operator (catalog.price.mismatch).';

-- Involuntary churn needs failure evidence: an end the provider gave no
-- reason for, or the source did not, is unknown.
CREATE FUNCTION billing.mrr_cancel_cause(p_cancel_type text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT CASE p_cancel_type
    WHEN 'user' THEN 'canceled'
    WHEN 'merchant' THEN 'merchant_canceled'
    WHEN 'chargeback' THEN 'chargeback'
    WHEN 'upgrade' THEN 'upgrade'
    WHEN 'expired' THEN 'expired'
    WHEN 'abandoned' THEN 'expired'
    ELSE 'unknown'
END
$$;
COMMENT ON FUNCTION billing.mrr_cancel_cause(p_cancel_type text) IS 'The MRR cause of a cancellation by its cancel_type: expired is a failed payment (dunning, a non-recoverable decline, a lapse, an abandoned first payment); unknown is an end no one recorded a reason for (a provider''s bare end, an import''s unknown).';

CREATE TABLE billing.subscription_mrr (
    merchant_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    product_id uuid NOT NULL,
    price_id uuid NOT NULL,
    mrr bigint NOT NULL CHECK (mrr >= 0),
    contributes boolean NOT NULL,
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
    dirty boolean NOT NULL GENERATED ALWAYS AS (mrr <> recorded_mrr OR currency <> recorded_currency
        OR product_id <> recorded_product_id OR price_id <> recorded_price_id OR ends_at IS DISTINCT FROM recorded_ends_at
        OR risk <> recorded_risk) STORED,
    PRIMARY KEY (merchant_id, subscription_id),
    CONSTRAINT subscription_mrr_subscription_id_fkey FOREIGN KEY (merchant_id, customer_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_mrr_contributes_check CHECK (contributes OR (mrr = 0 AND ends_at IS NULL)),
    CONSTRAINT subscription_mrr_risk_check CHECK (risk <@ ARRAY['past_due', 'needs_payment_method', 'unverified']::text[] AND (risk = '{}' OR mrr > 0)),
    CONSTRAINT subscription_mrr_recorded_risk_check CHECK (recorded_risk <@ ARRAY['past_due', 'needs_payment_method', 'unverified']::text[] AND (recorded_risk = '{}' OR recorded_mrr > 0)),
    CONSTRAINT subscription_mrr_risk_changed_at_check CHECK ((risk = '{}' AND recorded_risk = '{}') OR risk_changed_at IS NOT NULL)
);
COMMENT ON TABLE billing.subscription_mrr IS 'What each subscription adds to MRR, kept by trg_subscriptions_track_mrr for every writer: its provider''s stated terms (billing.terms_mrr), else its price''s MRR for its seats (billing.price_mrr), while it is live or canceled with its end ahead; a pending subscription, a trial, an ended one and one whose start no source recorded add 0. A cancellation at period end keeps its level and sets ends_at: its MRR is the level until then. The recorded_ columns are what the movements last counted; a row that differs (dirty) is settled at commit.';
COMMENT ON COLUMN billing.subscription_mrr.contributes IS 'The subscription counts toward MRR: its start known, live or canceled with its end ahead, and past any trial.';
COMMENT ON COLUMN billing.subscription_mrr.ends_at IS 'When a cancellation at period end takes the subscription out of MRR; NULL when none is scheduled. Nothing runs then: the scheduled movement written at the cancel counts from that instant.';
COMMENT ON COLUMN billing.subscription_mrr.changed_at IS 'The business instant of the change not yet recorded, or of the last one recorded: the writer''s updated_at.';
COMMENT ON COLUMN billing.subscription_mrr.cause IS 'Why the row last changed; the movement it settles into takes the cause of its largest change.';
COMMENT ON COLUMN billing.subscription_mrr.risk IS 'Why the subscription''s MRR is at risk now from its status: past_due, needs_payment_method and unverified (unconfirmed: awaiting its provider is none), in that order; empty when it is not at risk or adds no MRR. Canceled at its period end, it keeps them until its MRR ends. card_expiring and delinquent are read from state (billing.mrr_risk_now).';
COMMENT ON COLUMN billing.subscription_mrr.recorded_risk IS 'The reasons its open risk episodes record.';
COMMENT ON COLUMN billing.subscription_mrr.risk_changed_at IS 'The business instant of the latest change of its reasons.';
COMMENT ON COLUMN billing.subscription_mrr.recorded_ends_at IS 'The end the movements last counted.';

CREATE INDEX subscription_mrr_customer_id_idx ON billing.subscription_mrr (merchant_id, customer_id);
CREATE INDEX subscription_mrr_dirty_idx ON billing.subscription_mrr (merchant_id, customer_id)
    WHERE dirty;
CREATE INDEX subscription_mrr_ends_at_idx ON billing.subscription_mrr (merchant_id, ends_at)
    WHERE ends_at IS NOT NULL;

CREATE CONSTRAINT TRIGGER subscription_mrr_settle AFTER INSERT OR UPDATE ON billing.subscription_mrr DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION billing.settle_at_commit();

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
COMMENT ON TABLE billing.mrr_movements IS 'One change of a customer''s MRR in one currency: new (from none, never having paid for a subscription before, or a first MRR in this currency while another has MRR), reactivation (from none after MRR in it, or, with no MRR in any currency, after paying for an earlier subscription whatever its end), expansion, contraction, churn (to none; voluntary for a customer''s or merchant''s cancel) or correction (a prune or an undo). A subscription whose start no source recorded is in none until a read of its provider states it. Written at the commit of the transaction that made it, or at the instants of its subscriptions'' history when a read of their provider writes it (imported); a scheduled one (a cancellation at period end) is dated at the end and counts once that instant passes. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.mrr_movements.logo_delta IS '1 when the customer gains MRR from none, -1 when it loses all, 0 otherwise.';
COMMENT ON COLUMN billing.mrr_movements.cohort_at IS 'When the customer first had MRR in the currency in the record: its cohort.';
COMMENT ON COLUMN billing.mrr_movements.occurred_at IS 'The business instant of the change: its writer''s, or the end a cancellation at period end runs to.';
COMMENT ON COLUMN billing.mrr_movements.scheduled IS 'Dated at a period end decided earlier: a later settlement of the customer deletes and writes it again while its date is ahead.';
COMMENT ON COLUMN billing.mrr_movements.customer_logo_delta IS '1 when the customer gains MRR in a first currency, -1 when it loses it in its last, 0 otherwise: distinct customers.';
COMMENT ON COLUMN billing.mrr_movements.imported IS 'Written by an import from its subscriptions'' history: the next import of the customer writes its imported movements again with its own.';

CREATE INDEX mrr_movements_customer_id_idx ON billing.mrr_movements (merchant_id, customer_id, currency, occurred_at);
-- Reads by instant: index-only range scans of a merchant's facts.
CREATE INDEX mrr_movements_occurred_at_idx ON billing.mrr_movements (merchant_id, occurred_at)
    INCLUDE (currency, kind, delta, logo_delta, customer_logo_delta, customer_id, voluntary, cause, scheduled, id, mrr_before);
CREATE INDEX mrr_movements_cohort_at_idx ON billing.mrr_movements (merchant_id, cohort_at)
    INCLUDE (currency, occurred_at, delta, logo_delta, customer_id);

-- A movement is never rewritten. A scheduled one is deleted when a later
-- settlement writes the customer's ends again; an imported one when an import
-- writes the merchant's history again (openrails.mrr_history_merchant). An
-- unknown cause is no fact: a provider read may fill it in, once, and change
-- nothing else.
CREATE FUNCTION billing.guard_mrr_movement() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' AND (OLD.scheduled
        OR OLD.imported AND OLD.merchant_id::text = current_setting('openrails.mrr_history_merchant', true)) THEN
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
COMMENT ON TABLE billing.mrr_movement_lines IS 'Each subscription''s part of a movement, at its instant and in its currency: its product and price, its change of MRR and whether it began or stopped adding to it. A move to another product or currency leaves one and enters the other; at an equal MRR the lines stand alone (movement_id NULL). Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.mrr_movement_lines.imported IS 'A subscription''s change an import wrote: kept as written when a later import of the customer writes its history again.';

CREATE INDEX mrr_movement_lines_movement_id_idx ON billing.mrr_movement_lines (merchant_id, movement_id);
CREATE INDEX mrr_movement_lines_subscription_id_idx ON billing.mrr_movement_lines (merchant_id, subscription_id);
CREATE INDEX mrr_movement_lines_occurred_at_idx ON billing.mrr_movement_lines (merchant_id, occurred_at)
    INCLUDE (currency, product_id, delta, subscriber_delta, subscription_id, movement_id, cause, id, mrr_before, price_id);

CREATE FUNCTION billing.guard_mrr_movement_line() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' AND OLD.imported AND OLD.merchant_id::text = current_setting('openrails.mrr_history_merchant', true) THEN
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
    decided_at timestamptz,
    reversed_at timestamptz,
    first_seen_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_cancellations_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_cancellations_first_seen_check CHECK ((decided_at IS NULL) = (first_seen_at IS NOT NULL))
);
COMMENT ON TABLE billing.subscription_cancellations IS 'Each cancel decision: a subscription''s move into canceled, dated by its writer''s clock (updated_at), or as its source recorded it (an import; undated when it did not), and when a move out of canceled (a resume) took it back. Kept by trg_subscriptions_track_cancellations; reports count cancellations here. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.subscription_cancellations.decided_at IS 'When the cancel was decided; NULL when no source recorded it (first_seen_at then bounds it). Counted in the cancellations of a range only when dated.';
COMMENT ON COLUMN billing.subscription_cancellations.first_seen_at IS 'Set exactly when decided_at is NULL: the earliest evidence that the cancel had been decided (the as_of of the import that recorded it). Readers of whether it was decided by an instant take COALESCE(decided_at, first_seen_at).';

CREATE INDEX subscription_cancellations_decided_at_idx ON billing.subscription_cancellations (merchant_id, decided_at);
-- Readers of whether a cancel was decided by an instant read the bound.
CREATE INDEX subscription_cancellations_known_at_idx ON billing.subscription_cancellations (merchant_id, (COALESCE(decided_at, first_seen_at)));
CREATE UNIQUE INDEX subscription_cancellations_open_idx ON billing.subscription_cancellations (merchant_id, subscription_id) WHERE reversed_at IS NULL;

CREATE TRIGGER immutable_subscription_cancellations_delete BEFORE DELETE ON billing.subscription_cancellations
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.mrr_risk_cases (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    entry_reason text NOT NULL CHECK (entry_reason IN ('past_due', 'needs_payment_method', 'unverified', 'card_expiring', 'delinquent')),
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
COMMENT ON TABLE billing.mrr_risk_cases IS 'One stretch of a subscription''s MRR at risk for its status, from its first reason to its last: opened by its entry_reason, chaining reasons (mrr_risk_episodes), and closed recovered (healthy again while adding MRR), churned (its MRR ended while the case was open; voluntary for a customer''s or merchant''s cancel) or superseded (a prune, an upgrade or a change of currency). A cancel at period end closes it churned at the end, written at the cancel; a resume before then reopens it. card_expiring and delinquent cases end at their migration to state reads. The recovery rate is recovered MRR over recovered and churned. Retention: permanent, never pruned.';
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
    reason text NOT NULL CHECK (reason IN ('past_due', 'needs_payment_method', 'unverified', 'card_expiring', 'delinquent', 'any')),
    entered_at timestamptz NOT NULL,
    mrr_at_entry bigint NOT NULL CHECK (mrr_at_entry > 0),
    overdue_amount bigint CHECK (overdue_amount >= 0),
    left_at timestamptz,
    mrr_at_exit bigint CHECK (mrr_at_exit >= 0),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT mrr_risk_episodes_case_id_fkey FOREIGN KEY (merchant_id, case_id) REFERENCES billing.mrr_risk_cases (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT mrr_risk_episodes_left_check CHECK ((left_at IS NULL) = (mrr_at_exit IS NULL) AND (left_at IS NULL OR left_at >= entered_at)),
    CONSTRAINT mrr_risk_episodes_overdue_check CHECK (overdue_amount IS NULL OR reason = 'delinquent')
);
COMMENT ON TABLE billing.mrr_risk_episodes IS 'One reason a subscription''s MRR was at risk, from when it entered to when it left, at one amount: a change of the subscription''s MRR while at risk ends its episodes and begins them again at the new amount. Every case has an episode of reason any, its MRR at risk whatever its reasons. Retention: permanent, never pruned.';

CREATE UNIQUE INDEX mrr_risk_episodes_subscription_id_reason_key ON billing.mrr_risk_episodes (merchant_id, subscription_id, reason)
    WHERE left_at IS NULL;
CREATE INDEX mrr_risk_episodes_case_id_idx ON billing.mrr_risk_episodes (merchant_id, case_id);
CREATE INDEX mrr_risk_episodes_entered_at_idx ON billing.mrr_risk_episodes (merchant_id, entered_at)
    INCLUDE (currency, reason, mrr_at_entry, subscription_id);
CREATE INDEX mrr_risk_episodes_left_at_idx ON billing.mrr_risk_episodes (merchant_id, left_at)
    INCLUDE (currency, reason, mrr_at_entry, subscription_id) WHERE left_at IS NOT NULL;

CREATE TRIGGER immutable_mrr_risk_episodes_delete BEFORE DELETE ON billing.mrr_risk_episodes
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- Why a subscription adding p_level is at risk, in the order the reasons are
-- listed; p_prev is its reasons until now. The caller holds the subscription
-- row.
CREATE FUNCTION billing.subscription_risk(s billing.subscriptions, p_level bigint, p_prev text[]) RETURNS text[]
LANGUAGE sql IMMUTABLE SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
SELECT CASE
    WHEN p_level = 0 OR s.deleted_at IS NOT NULL THEN '{}'::text[]
    WHEN s.status = 'canceled' THEN p_prev
    ELSE array_remove(ARRAY[
        CASE WHEN s.status = 'past_due' THEN 'past_due' END,
        CASE WHEN s.status = 'awaiting_method' THEN 'needs_payment_method' END,
        CASE WHEN s.status = 'unverified' AND s.unverified_reason = 'unconfirmed' THEN 'unverified' END]::text[], NULL)
END
$$;
COMMENT ON FUNCTION billing.subscription_risk(s billing.subscriptions, p_level bigint, p_prev text[]) IS 'The reasons a subscription adding MRR is at risk, from its status: past_due, needs_payment_method (awaiting_method; a provider''s past due is past_due) and unverified when a read left it unconfirmed (awaiting its provider is not at risk). Canceled at its period end, it keeps p_prev.';

-- The MRR writers read by key: a subscription's row, a customer's rows, the
-- dirty rows. A session caches their plans, and one made while
-- subscription_mrr was small scans it whole, or reads every entry of the
-- merchant from an index, so each row of a bulk import read every
-- row written before it. These functions plan each read for the table as it
-- is, without sequential scans, and a subscription's row is looked up by its
-- customer too, so whichever index a plan takes is keyed: a write's work
-- grows with what it changed.
CREATE FUNCTION billing.refresh_subscription_mrr(s billing.subscriptions, p_at timestamptz, p_cause text) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' SET enable_seqscan TO off SET plan_cache_mode TO force_custom_plan AS $$
DECLARE
    v_price billing.prices;
    v_prev billing.subscription_mrr;
    v_level bigint := 0;
    v_live boolean := false;
    v_ends timestamptz;
    v_risk text[];
    v_currency text;
    v_product uuid;
    v_price_id uuid;
    v_contributes boolean;
BEGIN
    SELECT * INTO v_price FROM billing.prices WHERE merchant_id = s.merchant_id AND id = s.price_id;
    IF NOT FOUND THEN
        RETURN;
    END IF;
    SELECT * INTO v_prev FROM billing.subscription_mrr WHERE merchant_id = s.merchant_id AND customer_id = s.customer_id AND subscription_id = s.id;
    -- One whose start no source recorded adds nothing until a read of its
    -- provider states it.
    IF s.deleted_at IS NULL AND s.started_at IS NOT NULL THEN
        IF s.status = 'canceled' THEN
            -- A cancellation at period end contributes until it ends (an older
            -- one recorded no end); an end no source dated adds nothing until
            -- it is dated; a subscription replaced by its upgrade leaves at
            -- once.
            v_ends := COALESCE(s.ended_at, s.current_period_ends_at);
            v_live := s.cancel_type IS DISTINCT FROM 'upgrade' AND s.last_seen_at IS NULL AND COALESCE(v_ends > p_at, false);
        ELSE
            v_live := s.status IN ('active', 'past_due', 'awaiting_method', 'unverified');
        END IF;
        -- A trial contributes from its conversion: the first renewal of a
        -- price with a trial phase. Only a subscription known to be in its
        -- first period (or before any) is in its trial: one whose period
        -- start no source recorded was paid for.
        IF v_live AND v_price.trial_duration_hours IS NOT NULL
           AND (s.current_period_starts_at IS NULL AND s.current_period_ends_at IS NULL OR s.current_period_starts_at <= s.started_at) THEN
            v_live := false;
        END IF;
    END IF;
    IF v_live THEN
        v_level := billing.terms_mrr(s, v_price);
    ELSE
        v_ends := NULL;
    END IF;
    v_risk := billing.subscription_risk(s, v_level, COALESCE(v_prev.risk, '{}'));
    v_currency := billing.terms_currency(s, v_price);
    v_product := s.product_id;
    v_price_id := s.price_id;
    v_contributes := v_live;
    -- An end that has come is history: until the subscription adds MRR again
    -- its row keeps what it added and when that ended, which a settlement
    -- dated before the end writes again.
    IF NOT v_live AND v_prev.ends_at <= p_at AND s.last_seen_at IS NULL THEN
        v_currency := v_prev.currency;
        v_product := v_prev.product_id;
        v_price_id := v_prev.price_id;
        v_level := v_prev.mrr;
        v_ends := v_prev.ends_at;
        v_contributes := v_prev.contributes;
    END IF;
    IF v_prev.subscription_id IS NULL THEN
        INSERT INTO billing.subscription_mrr (merchant_id, subscription_id, customer_id, currency, product_id, price_id, mrr, contributes,
            ends_at, changed_at, cause, recorded_currency, recorded_product_id, recorded_price_id, recorded_mrr, recorded_ends_at,
            risk, recorded_risk, risk_changed_at)
        VALUES (s.merchant_id, s.id, s.customer_id, v_currency, v_product, v_price_id, v_level, v_contributes,
            v_ends, p_at, p_cause, v_currency, v_product, v_price_id, 0, NULL,
            v_risk, '{}', CASE WHEN v_risk <> '{}' THEN p_at END);
    ELSIF ROW(v_prev.currency, v_prev.product_id, v_prev.price_id, v_prev.mrr, v_prev.contributes, v_prev.ends_at, v_prev.risk)
          IS DISTINCT FROM ROW(v_currency, v_product, v_price_id, v_level, v_contributes, v_ends, v_risk) THEN
        UPDATE billing.subscription_mrr
           SET currency = v_currency, product_id = v_product, price_id = v_price_id, mrr = v_level, contributes = v_contributes,
               ends_at = v_ends, risk = v_risk,
               risk_changed_at = CASE WHEN v_prev.risk <> v_risk THEN greatest(p_at, v_prev.risk_changed_at) ELSE v_prev.risk_changed_at END,
               -- A change of what MRR counts, or of when it ends, is dated and
               -- explained by this one.
               changed_at = CASE WHEN ROW(v_prev.currency, v_prev.product_id, v_prev.price_id, v_prev.mrr, v_prev.ends_at)
                   IS DISTINCT FROM ROW(v_currency, v_product, v_price_id, v_level, v_ends) THEN p_at ELSE v_prev.changed_at END,
               cause = CASE WHEN ROW(v_prev.currency, v_prev.product_id, v_prev.price_id, v_prev.mrr, v_prev.ends_at)
                   IS DISTINCT FROM ROW(v_currency, v_product, v_price_id, v_level, v_ends) THEN p_cause ELSE v_prev.cause END
         WHERE merchant_id = s.merchant_id AND customer_id = s.customer_id AND subscription_id = s.id;
    END IF;
END;
$$;
COMMENT ON FUNCTION billing.refresh_subscription_mrr(s billing.subscriptions, p_at timestamptz, p_cause text) IS 'Recomputes one subscription''s subscription_mrr at p_at: its level, its end and its status reasons; one whose start no source recorded, and a canceled one whose end no source dated, add nothing; once a dated end has come, its level and end stay until it adds MRR again. A change makes the row dirty; billing.settle_mrr records it at commit.';

-- The lines a customer's changes in one currency make at p_at: each changed
-- subscription's MRR there before (as recorded) and after. A subscription
-- that moves to another product or currency leaves one and enters the other.
CREATE FUNCTION billing.pending_mrr_lines(p_merchant uuid, p_customer uuid, p_currency text, p_at timestamptz)
RETURNS TABLE(subscription_id uuid, product_id uuid, price_id uuid, mrr_before bigint, mrr_after bigint, cause text)
LANGUAGE sql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' SET enable_seqscan TO off SET plan_cache_mode TO force_custom_plan AS $$
SELECT m.subscription_id, x.product_id, x.price_id, x.mrr_before, x.mrr_after, m.cause
  FROM billing.subscription_mrr m
 CROSS JOIN LATERAL (SELECT
        CASE WHEN m.recorded_currency = p_currency AND (m.recorded_ends_at IS NULL OR m.recorded_ends_at > p_at) THEN m.recorded_mrr ELSE 0 END AS was,
        CASE WHEN m.currency = p_currency AND (m.ends_at IS NULL OR m.ends_at > p_at) THEN m.mrr ELSE 0 END AS now,
        (m.recorded_currency, m.recorded_product_id) = (m.currency, m.product_id) AS stays) e
 CROSS JOIN LATERAL (SELECT m.product_id, m.price_id, e.was, e.now WHERE e.stays
                     UNION ALL SELECT m.recorded_product_id, m.recorded_price_id, e.was, 0 WHERE NOT e.stays
                     UNION ALL SELECT m.product_id, m.price_id, 0, e.now WHERE NOT e.stays) x(product_id, price_id, mrr_before, mrr_after)
 WHERE m.merchant_id = p_merchant AND m.customer_id = p_customer AND m.dirty
   AND p_currency IN (m.currency, m.recorded_currency) AND x.mrr_before <> x.mrr_after
$$;

-- A customer paid before when a payment, a paid bill or an approved charge
-- says so.
CREATE FUNCTION billing.paid_before(p_merchant uuid, p_customer uuid, p_at timestamptz, p_moving uuid[]) RETURNS boolean
LANGUAGE sql STABLE SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
SELECT EXISTS (
    SELECT 1 FROM billing.subscriptions s
     WHERE s.merchant_id = p_merchant AND s.customer_id = p_customer AND s.deleted_at IS NULL
       AND COALESCE(s.started_at, s.first_seen_at) < p_at AND s.id <> ALL (p_moving)
       AND (EXISTS (SELECT 1 FROM billing.invoices b WHERE b.merchant_id = p_merchant AND b.subscription_id = s.id AND b.origin = 'subscription'
                       AND b.status = 'complete' AND b.total > 0)
            OR EXISTS (SELECT 1 FROM billing.invoices b WHERE b.merchant_id = p_merchant AND b.id = s.checkout_invoice_id
                       AND b.status = 'complete' AND b.total > 0)
            OR EXISTS (SELECT 1 FROM billing.payments y WHERE y.merchant_id = p_merchant AND y.subscription_id = s.id
                       AND y.status IN ('succeeded', 'refunded') AND y.amount > 0)
            OR EXISTS (SELECT 1 FROM billing.payment_attempts a WHERE a.merchant_id = p_merchant AND a.subscription_id = s.id AND a.outcome = 'approved'))
)
$$;
COMMENT ON FUNCTION billing.paid_before(uuid, uuid, timestamptz, uuid[]) IS 'Whether the customer paid for a subscription begun before p_at other than p_moving (a receipt or an approved charge): a movement from none is then a reactivation, not new.';
-- One customer's dirty rows: a movement per currency whose MRR changed, dated
-- at the latest change (never before a movement already recorded), with its
-- lines; then every end still ahead written again as a scheduled movement,
-- classified along the customer's timeline. Settlements of one customer take
-- turns on an advisory lock, which no other writer takes.
-- Settlements classify live changes alone: an import writes its history.
CREATE FUNCTION billing.settle_customer_mrr(p_merchant uuid, p_customer uuid) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' SET enable_seqscan TO off SET plan_cache_mode TO force_custom_plan AS $$
DECLARE
    v_at timestamptz;
    v_currency text;
    v_end record;
    v_total bigint;
    v_before bigint;
    v_after bigint;
    v_logo integer;
    v_active integer;
    v_first timestamptz;
    v_cause text;
    v_kind text;
    v_movement uuid;
BEGIN
    SELECT max(m.changed_at) INTO v_at FROM billing.subscription_mrr m
     WHERE m.merchant_id = p_merchant AND m.customer_id = p_customer AND m.dirty
       AND ROW(m.currency, m.product_id, m.price_id, m.mrr, m.ends_at)
           IS DISTINCT FROM ROW(m.recorded_currency, m.recorded_product_id, m.recorded_price_id, m.recorded_mrr, m.recorded_ends_at);
    IF v_at IS NULL THEN
        RETURN;
    END IF;
    -- Shared with the merchant's other settlements; an import's history
    -- write holds it alone (billing.record_mrr_history).
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('openrails.mrr:' || p_merchant::text, 0));
    PERFORM pg_advisory_xact_lock(hashtextextended('openrails.mrr:' || p_merchant::text || ':' || p_customer::text, 0));
    SELECT greatest(v_at, max(v.occurred_at)) INTO v_at FROM billing.mrr_movements v
     WHERE v.merchant_id = p_merchant AND v.customer_id = p_customer AND NOT v.scheduled;
    DELETE FROM billing.mrr_movement_lines l
     USING billing.mrr_movements v
     WHERE v.merchant_id = p_merchant AND v.customer_id = p_customer AND v.scheduled AND v.occurred_at > v_at
       AND l.merchant_id = p_merchant AND l.movement_id = v.id;
    DELETE FROM billing.mrr_movements v
     WHERE v.merchant_id = p_merchant AND v.customer_id = p_customer AND v.scheduled AND v.occurred_at > v_at;
    -- The customer's MRR at an instant is the sum of its movements dated by
    -- then, whatever order they were written in: its currencies with MRR at
    -- the change.
    SELECT count(*) FILTER (WHERE x.mrr > 0) INTO v_active
      FROM (SELECT sum(v.delta) AS mrr FROM billing.mrr_movements v
             WHERE v.merchant_id = p_merchant AND v.customer_id = p_customer AND v.occurred_at <= v_at
             GROUP BY v.currency) x;
    FOR v_currency IN
        SELECT DISTINCT c.currency FROM billing.subscription_mrr m
         CROSS JOIN LATERAL (VALUES (m.currency), (m.recorded_currency)) c(currency)
         WHERE m.merchant_id = p_merchant AND m.customer_id = p_customer AND m.dirty
         ORDER BY 1
    LOOP
        SELECT COALESCE(sum(l.mrr_after - l.mrr_before), 0) INTO v_total
          FROM billing.pending_mrr_lines(p_merchant, p_customer, v_currency, v_at) l;
        v_movement := NULL;
        IF v_total <> 0 THEN
            SELECT COALESCE(sum(v.delta), 0), min(v.cohort_at) INTO v_before, v_first FROM billing.mrr_movements v
             WHERE v.merchant_id = p_merchant AND v.customer_id = p_customer AND v.currency = v_currency AND v.occurred_at <= v_at;
            v_after := v_before + v_total;
            v_logo := (v_after > 0)::integer - (v_before > 0)::integer;
            -- An upgrade explains the whole movement; otherwise its largest
            -- change does.
            SELECT p.cause INTO v_cause
              FROM (SELECT l.subscription_id, l.cause, sum(l.mrr_after - l.mrr_before) AS net
                      FROM billing.pending_mrr_lines(p_merchant, p_customer, v_currency, v_at) l
                     GROUP BY l.subscription_id, l.cause) p
             WHERE p.net <> 0 ORDER BY (p.cause = 'upgrade') DESC, abs(p.net) DESC, p.subscription_id LIMIT 1;
            v_kind := CASE
                WHEN v_cause IN ('prune', 'undo') THEN 'correction'
                WHEN v_before = 0 THEN CASE
                    WHEN v_first IS NOT NULL THEN 'reactivation'
                    WHEN v_active > 0 THEN 'new'
                    WHEN billing.paid_before(p_merchant, p_customer, v_at,
                        ARRAY(SELECT l.subscription_id FROM billing.pending_mrr_lines(p_merchant, p_customer, v_currency, v_at) l)) THEN 'reactivation'
                    ELSE 'new' END
                WHEN v_after = 0 THEN 'churn'
                WHEN v_total > 0 THEN 'expansion'
                ELSE 'contraction'
            END;
            v_first := COALESCE(v_first, v_at);
            v_active := v_active + v_logo;
            INSERT INTO billing.mrr_movements (merchant_id, customer_id, currency, kind, delta, mrr_before, mrr_after, logo_delta,
                customer_logo_delta, cohort_at, cause, voluntary, occurred_at, scheduled, imported)
            VALUES (p_merchant, p_customer, v_currency, v_kind, v_total, v_before, v_after, v_logo,
                (v_active > 0)::integer - (v_active - v_logo > 0)::integer, v_first, v_cause,
                CASE WHEN v_kind = 'churn' THEN v_cause IN ('canceled', 'merchant_canceled') END, v_at, false, false)
            RETURNING id INTO v_movement;
        END IF;
        -- A move between products at an equal MRR is lines alone.
        INSERT INTO billing.mrr_movement_lines (merchant_id, movement_id, subscription_id, product_id, price_id, delta, mrr_before, mrr_after,
            subscriber_delta, cause, occurred_at, currency, imported)
        SELECT p_merchant, v_movement, l.subscription_id, l.product_id, l.price_id, l.mrr_after - l.mrr_before, l.mrr_before, l.mrr_after,
               (l.mrr_after > 0)::integer - (l.mrr_before > 0)::integer, l.cause, v_at, v_currency, false
          FROM billing.pending_mrr_lines(p_merchant, p_customer, v_currency, v_at) l;
    END LOOP;
    -- Each end still ahead, by when it comes: churn, or contraction when
    -- other MRR stays.
    FOR v_end IN
        SELECT m.currency, m.ends_at AS at, sum(m.mrr)::bigint AS level,
               (array_agg(billing.mrr_cancel_cause(s.cancel_type) ORDER BY m.mrr DESC, m.subscription_id))[1] AS cause
          FROM billing.subscription_mrr m
          JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
         WHERE m.merchant_id = p_merchant AND m.customer_id = p_customer AND m.mrr > 0 AND m.ends_at > v_at
         GROUP BY m.currency, m.ends_at
         ORDER BY m.ends_at, m.currency
    LOOP
        SELECT COALESCE(sum(v.delta), 0), min(v.cohort_at) INTO v_before, v_first FROM billing.mrr_movements v
         WHERE v.merchant_id = p_merchant AND v.customer_id = p_customer AND v.currency = v_end.currency AND v.occurred_at < v_end.at;
        v_after := v_before - v_end.level;
        v_logo := -(v_after = 0)::integer;
        v_kind := CASE WHEN v_after = 0 THEN 'churn' ELSE 'contraction' END;
        v_active := v_active + v_logo;
        INSERT INTO billing.mrr_movements (merchant_id, customer_id, currency, kind, delta, mrr_before, mrr_after, logo_delta,
            customer_logo_delta, cohort_at, cause, voluntary, occurred_at, scheduled, imported)
        VALUES (p_merchant, p_customer, v_end.currency, v_kind, -v_end.level, v_before, v_after, v_logo,
            (v_active > 0)::integer - (v_active - v_logo > 0)::integer, v_first, v_end.cause,
            CASE WHEN v_kind = 'churn' THEN v_end.cause IN ('canceled', 'merchant_canceled') END, v_end.at, true, false)
        RETURNING id INTO v_movement;
        INSERT INTO billing.mrr_movement_lines (merchant_id, movement_id, subscription_id, product_id, price_id, delta, mrr_before, mrr_after,
            subscriber_delta, cause, occurred_at, currency, imported)
        SELECT p_merchant, v_movement, m.subscription_id, m.product_id, m.price_id, -m.mrr, m.mrr, 0, -1,
               billing.mrr_cancel_cause(s.cancel_type), v_end.at, v_end.currency, false
          FROM billing.subscription_mrr m
          JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
         WHERE m.merchant_id = p_merchant AND m.customer_id = p_customer AND m.currency = v_end.currency
           AND m.ends_at = v_end.at AND m.mrr > 0;
    END LOOP;
END;
$$;
COMMENT ON FUNCTION billing.settle_customer_mrr(p_merchant uuid, p_customer uuid) IS 'Records one customer''s dirty subscription_mrr rows: per currency one mrr_movements row at the latest change, classified by the customer''s MRR there, with its lines (lines alone when products moved at an equal MRR); then deletes its scheduled movements after the change and writes one per currency and end still ahead.';

CREATE FUNCTION billing.settle_mrr(p_merchant uuid) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' SET enable_seqscan TO off SET plan_cache_mode TO force_custom_plan AS $$
DECLARE
    v_customer uuid;
    v_row record;
    v_case billing.mrr_risk_cases;
    v_at timestamptz;
    v_moved boolean;
    v_outcome text;
BEGIN
    FOR v_customer IN
        SELECT DISTINCT m.customer_id FROM billing.subscription_mrr m
         WHERE m.merchant_id = p_merchant AND m.dirty ORDER BY m.customer_id
    LOOP
        PERFORM billing.settle_customer_mrr(p_merchant, v_customer);
    END LOOP;
    -- At-risk MRR: a subscription whose reasons changed, or whose MRR, end or
    -- currency changed while at risk, opens, chains, splits or closes its
    -- case and episodes. Each case has an episode of reason any.
    FOR v_row IN
        SELECT m.*, s.status, s.cancel_type, s.deleted_at
          FROM billing.subscription_mrr m
          JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
         WHERE m.merchant_id = p_merchant AND m.dirty
           AND (m.risk <> m.recorded_risk OR m.recorded_risk <> '{}'
                AND ROW(m.currency, m.mrr, m.ends_at) IS DISTINCT FROM ROW(m.recorded_currency, m.recorded_mrr, m.recorded_ends_at))
         ORDER BY m.subscription_id
    LOOP
        v_moved := v_row.recorded_risk <> '{}' AND v_row.currency <> v_row.recorded_currency;
        -- Dated at the change of its reasons, else of its MRR.
        v_at := CASE WHEN v_row.risk <> v_row.recorded_risk THEN v_row.risk_changed_at ELSE v_row.changed_at END;
        -- Its case: open, or closed at an end still ahead, which a change
        -- before that end reopens.
        SELECT * INTO v_case FROM billing.mrr_risk_cases
         WHERE merchant_id = p_merchant AND subscription_id = v_row.subscription_id AND (closed_at IS NULL OR closed_at > v_at)
         ORDER BY opened_at DESC LIMIT 1;
        IF v_case.closed_at IS NOT NULL THEN
            UPDATE billing.mrr_risk_episodes SET left_at = NULL, mrr_at_exit = NULL
             WHERE merchant_id = p_merchant AND case_id = v_case.id AND left_at = v_case.closed_at;
            UPDATE billing.mrr_risk_cases SET closed_at = NULL, outcome = NULL, mrr_at_exit = NULL, voluntary = NULL
             WHERE merchant_id = p_merchant AND id = v_case.id;
        END IF;
        IF v_case.id IS NOT NULL THEN
            UPDATE billing.mrr_risk_episodes SET left_at = greatest(v_at, entered_at), mrr_at_exit = v_row.recorded_mrr
             WHERE merchant_id = p_merchant AND case_id = v_case.id AND left_at IS NULL AND reason <> 'any'
               AND (v_moved OR reason <> ALL(v_row.risk));
            IF v_moved OR v_row.risk = '{}' THEN
                -- Healthy again while adding MRR is recovered; MRR that ended
                -- churned; a prune, an upgrade or a new currency supersedes.
                v_outcome := CASE
                    WHEN v_moved OR v_row.deleted_at IS NOT NULL OR v_row.cancel_type = 'upgrade' THEN 'superseded'
                    WHEN v_row.mrr > 0 THEN 'recovered'
                    ELSE 'churned' END;
                UPDATE billing.mrr_risk_episodes SET left_at = greatest(v_at, entered_at), mrr_at_exit = v_row.recorded_mrr
                 WHERE merchant_id = p_merchant AND case_id = v_case.id AND left_at IS NULL;
                UPDATE billing.mrr_risk_cases
                   SET closed_at = greatest(v_at, opened_at), outcome = v_outcome,
                       mrr_at_exit = CASE WHEN v_outcome = 'recovered' THEN v_row.mrr ELSE v_row.recorded_mrr END,
                       voluntary = CASE WHEN v_outcome = 'churned' THEN COALESCE(v_row.cancel_type IN ('user', 'merchant'), false) END
                 WHERE merchant_id = p_merchant AND id = v_case.id;
                v_case := NULL;
            ELSIF v_row.mrr <> v_row.recorded_mrr THEN
                -- Its MRR changed while at risk: what stays at risk stays at
                -- the new amount.
                UPDATE billing.mrr_risk_episodes SET left_at = greatest(v_at, entered_at), mrr_at_exit = v_row.recorded_mrr
                 WHERE merchant_id = p_merchant AND case_id = v_case.id AND left_at IS NULL;
            END IF;
        END IF;
        IF v_row.risk <> '{}' THEN
            -- A case opens with the subscription's first reason.
            IF v_case.id IS NULL THEN
                INSERT INTO billing.mrr_risk_cases (merchant_id, subscription_id, customer_id, currency, entry_reason, opened_at, mrr_at_entry)
                VALUES (p_merchant, v_row.subscription_id, v_row.customer_id, v_row.currency, v_row.risk[1], v_at, v_row.mrr)
                RETURNING * INTO v_case;
            END IF;
            INSERT INTO billing.mrr_risk_episodes (merchant_id, case_id, subscription_id, currency, reason, entered_at, mrr_at_entry)
            SELECT p_merchant, v_case.id, v_row.subscription_id, v_row.currency, r.reason, v_at, v_row.mrr
              FROM unnest(v_row.risk || '{any}'::text[]) AS r(reason)
             WHERE NOT EXISTS (SELECT 1 FROM billing.mrr_risk_episodes e
                                WHERE e.merchant_id = p_merchant AND e.subscription_id = v_row.subscription_id AND e.reason = r.reason AND e.left_at IS NULL);
            -- Canceled at its period end, its MRR ends there at risk: the
            -- case closes churned at the end, and a change before it reopens.
            IF v_row.ends_at > v_at THEN
                UPDATE billing.mrr_risk_episodes SET left_at = v_row.ends_at, mrr_at_exit = v_row.mrr
                 WHERE merchant_id = p_merchant AND case_id = v_case.id AND left_at IS NULL;
                UPDATE billing.mrr_risk_cases
                   SET closed_at = v_row.ends_at, outcome = 'churned', mrr_at_exit = v_row.mrr,
                       voluntary = COALESCE(v_row.cancel_type IN ('user', 'merchant'), false)
                 WHERE merchant_id = p_merchant AND id = v_case.id;
            END IF;
        END IF;
    END LOOP;
    UPDATE billing.subscription_mrr
       SET recorded_currency = currency, recorded_product_id = product_id, recorded_price_id = price_id, recorded_mrr = mrr,
           recorded_ends_at = ends_at, recorded_risk = risk
     WHERE merchant_id = p_merchant AND dirty;
END;
$$;
COMMENT ON FUNCTION billing.settle_mrr(p_merchant uuid) IS 'Records the merchant''s dirty subscription_mrr rows: each customer''s movements (billing.settle_customer_mrr), then each subscription''s risk case and episodes.';

CREATE FUNCTION billing.subscriptions_track_mrr() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NEW.price_id IS NULL OR NEW.last_seen_at IS NOT NULL AND (TG_OP = 'INSERT' OR OLD.last_seen_at IS NOT NULL) OR TG_OP = 'UPDATE' AND ROW(OLD.status, OLD.price_id, OLD.product_id, OLD.quantity, OLD.ended_at,
            OLD.current_period_starts_at, OLD.current_period_ends_at, OLD.deleted_at, OLD.cancel_type, OLD.started_at, OLD.last_seen_at,
            OLD.provider_amount, OLD.provider_currency, OLD.provider_interval_months, OLD.provider_interval_hours)
        IS NOT DISTINCT FROM ROW(NEW.status, NEW.price_id, NEW.product_id, NEW.quantity, NEW.ended_at,
            NEW.current_period_starts_at, NEW.current_period_ends_at, NEW.deleted_at, NEW.cancel_type, NEW.started_at, NEW.last_seen_at,
            NEW.provider_amount, NEW.provider_currency, NEW.provider_interval_months, NEW.provider_interval_hours) THEN
        RETURN NULL;
    END IF;
    IF billing.billing_restore_active(NEW.merchant_id) THEN
        RETURN NULL;
    END IF;
    PERFORM billing.refresh_subscription_mrr(NEW, NEW.updated_at, CASE
        WHEN current_setting('openrails.mrr_cause', true) = 'undo' THEN 'undo'
        WHEN TG_OP = 'UPDATE' AND OLD.deleted_at IS DISTINCT FROM NEW.deleted_at THEN CASE WHEN NEW.deleted_at IS NULL THEN 'undo' ELSE 'prune' END
        WHEN NEW.status = 'canceled' THEN billing.mrr_cancel_cause(NEW.cancel_type)
        WHEN TG_OP = 'INSERT' OR OLD.started_at IS NULL THEN 'subscribed'
        WHEN OLD.price_id IS DISTINCT FROM NEW.price_id OR ROW(OLD.provider_amount, OLD.provider_currency, OLD.provider_interval_months, OLD.provider_interval_hours)
            IS DISTINCT FROM ROW(NEW.provider_amount, NEW.provider_currency, NEW.provider_interval_months, NEW.provider_interval_hours) THEN 'price_change'
        WHEN OLD.quantity IS DISTINCT FROM NEW.quantity THEN 'seat_change'
        WHEN OLD.status = 'canceled' THEN 'resumed'
        WHEN OLD.status = 'pending' THEN 'subscribed'
        ELSE 'renewed'
    END);
    RETURN NULL;
END;
$$;

CREATE TRIGGER trg_subscriptions_track_mrr AFTER INSERT OR UPDATE OF status, price_id, product_id, quantity, started_at, ended_at, current_period_starts_at,
    current_period_ends_at, deleted_at, cancel_type, last_seen_at, provider_amount, provider_currency, provider_interval_months, provider_interval_hours
    ON billing.subscriptions FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_track_mrr();

CREATE FUNCTION billing.subscriptions_track_cancellations() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN
        RETURN NULL;
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status = 'canceled' AND NEW.deleted_at IS NULL AND (NEW.canceled_at IS NOT NULL OR NEW.ended_at > NEW.updated_at) THEN
            INSERT INTO billing.subscription_cancellations (merchant_id, subscription_id, cancel_type, decided_at, first_seen_at)
            VALUES (NEW.merchant_id, NEW.id, NEW.cancel_type, NEW.canceled_at, CASE WHEN NEW.canceled_at IS NULL THEN NEW.updated_at END);
        END IF;
    ELSIF NEW.status = 'canceled' THEN
        INSERT INTO billing.subscription_cancellations (merchant_id, subscription_id, cancel_type, decided_at)
        VALUES (NEW.merchant_id, NEW.id, NEW.cancel_type, NEW.updated_at);
    ELSIF OLD.status = 'canceled' THEN
        UPDATE billing.subscription_cancellations SET reversed_at = NEW.updated_at
         WHERE merchant_id = NEW.merchant_id AND subscription_id = NEW.id AND reversed_at IS NULL;
    END IF;
    RETURN NULL;
END;
$$;
COMMENT ON FUNCTION billing.subscriptions_track_cancellations() IS 'Records a subscription''s move into canceled as a cancel decision dated by its updated_at, and a move out of canceled as that decision''s reversal. One inserted canceled records its decision at canceled_at, else undated (first_seen_at its updated_at) while its access runs past it; an ended one with no decision date records none.';

CREATE TRIGGER trg_subscriptions_track_cancellations AFTER UPDATE OF status ON billing.subscriptions
    FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status) EXECUTE FUNCTION billing.subscriptions_track_cancellations();
CREATE TRIGGER trg_subscriptions_track_inserted_cancellations AFTER INSERT ON billing.subscriptions
    FOR EACH ROW WHEN (NEW.status = 'canceled') EXECUTE FUNCTION billing.subscriptions_track_cancellations();

-- A read that makes an unverified subscription unconfirmed changes its risk.
CREATE FUNCTION billing.subscriptions_track_mrr_risk() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NEW.price_id IS NULL OR billing.billing_restore_active(NEW.merchant_id) THEN
        RETURN NULL;
    END IF;
    PERFORM billing.refresh_subscription_mrr(NEW, NEW.updated_at, 'renewed');
    RETURN NULL;
END;
$$;

CREATE TRIGGER subscriptions_track_mrr_risk AFTER UPDATE OF unverified_reason ON billing.subscriptions
    FOR EACH ROW WHEN (OLD.status = NEW.status AND OLD.unverified_reason IS DISTINCT FROM NEW.unverified_reason)
    EXECUTE FUNCTION billing.subscriptions_track_mrr_risk();

-- What is at risk now, from state: each subscription adding MRR at p_at,
-- with its status reasons, card_expiring (the card it charges expires by its
-- period end: an engine subscription's own card or its customer's default, an
-- NMI schedule's only when the subscription names it) and delinquent (its
-- customer, in its currency); since is when they began as far as state tells:
-- the delinquency's or the current period's start, else when its status
-- reasons last changed. Inlined into its callers: no SET clause.
CREATE FUNCTION billing.mrr_risk_now(p_merchant uuid, p_at timestamptz)
RETURNS TABLE(merchant_id uuid, subscription_id uuid, customer_id uuid, currency text, mrr bigint, reasons text[], since timestamptz)
LANGUAGE sql STABLE AS $$
SELECT m.merchant_id, m.subscription_id, m.customer_id, m.currency, m.mrr, r.reasons,
       COALESCE(least(CASE WHEN c.expiring THEN s.current_period_starts_at END, d.entered_at), m.risk_changed_at, s.started_at, s.first_seen_at)
  FROM billing.subscription_mrr m
  JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
  LEFT JOIN billing.money_settings ms ON ms.merchant_id = s.merchant_id AND ms.customer_id = s.customer_id AND ms.currency = m.currency
   AND s.collection_policy = 'engine' AND s.payment_method_id IS NULL AND s.rail IN ('nmi', 'stripe')
  LEFT JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
   AND pm.id = CASE WHEN s.collection_policy IN ('engine', 'nmi_schedule') THEN COALESCE(s.payment_method_id, ms.default_payment_method_id) END
  LEFT JOIN billing.customer_delinquency d ON d.merchant_id = m.merchant_id AND d.customer_id = m.customer_id AND d.currency = m.currency
   AND d.state = 'delinquent'
 CROSS JOIN LATERAL (SELECT (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at
                            AND NOT (s.status = 'unverified' AND s.collection_policy IN ('nmi_schedule', 'provider')) AS expiring) c
 CROSS JOIN LATERAL (SELECT m.risk || CASE WHEN c.expiring THEN '{card_expiring}'::text[] ELSE '{}'::text[] END
                            || CASE WHEN d.customer_id IS NOT NULL THEN '{delinquent}'::text[] ELSE '{}'::text[] END AS reasons) r
 WHERE m.merchant_id = p_merchant AND m.mrr > 0 AND (m.ends_at IS NULL OR m.ends_at > p_at) AND s.deleted_at IS NULL
   AND r.reasons <> '{}'
$$;
COMMENT ON FUNCTION billing.mrr_risk_now(p_merchant uuid, p_at timestamptz) IS 'The merchant''s subscriptions whose MRR is at risk at p_at, from state: status reasons (subscription_mrr.risk), card_expiring (the card expires by the renewal its period end dates; an unverified provider-run subscription''s period end is its source''s claim and dates none) and delinquent; since is when the state reasons began (the delinquency''s entered_at, the current period''s start for the card), else when the status reasons last changed.';

-- The scheduled changes a renewal will bill, priced now: the target's MRR
-- less the subscription's, from the renewal on or after the change's date.
-- Inlined into its callers: no SET clause.
CREATE FUNCTION billing.mrr_scheduled_changes(p_merchant uuid)
RETURNS TABLE(subscription_id uuid, customer_id uuid, currency text, effective_at timestamptz, amount bigint)
LANGUAGE sql STABLE AS $$
SELECT m.subscription_id, m.customer_id, m.currency, greatest(s.current_period_ends_at, c.effective_at), x.amount
  FROM billing.scheduled_changes c
  JOIN billing.subscription_mrr m ON m.merchant_id = c.merchant_id AND m.subscription_id = c.subscription_id
  JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id
  JOIN billing.prices p ON p.merchant_id = c.merchant_id AND p.id = c.price_id
 CROSS JOIN LATERAL (SELECT billing.price_mrr(p, COALESCE(c.quantity, s.quantity)) - m.mrr AS amount) x
 WHERE c.merchant_id = p_merchant AND c.status = 'scheduled' AND m.mrr > 0 AND m.ends_at IS NULL
   AND p.currency = m.currency AND x.amount <> 0
$$;
COMMENT ON FUNCTION billing.mrr_scheduled_changes(p_merchant uuid) IS 'The merchant''s scheduled changes that move MRR, priced at the read: amount is the target price''s MRR for its seats less the subscription''s, effective at the renewal on or after the change''s date.';

-- The session's working tables of an MRR history write, dropped at commit.
CREATE FUNCTION billing.mrr_history_tables() RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF to_regclass('pg_temp.mrr_history_input') IS NULL THEN
        CREATE TEMP TABLE mrr_history_input (
            merchant_id uuid NOT NULL, customer_id uuid NOT NULL, subscription_id uuid NOT NULL, cutoff timestamptz NOT NULL,
            currency text NOT NULL, product_id uuid NOT NULL, price_id uuid NOT NULL, mrr bigint NOT NULL, ends timestamptz) ON COMMIT DROP;
        CREATE TEMP TABLE mrr_history_lines (
            customer_id uuid NOT NULL, at timestamptz NOT NULL, subscription_id uuid NOT NULL, currency text NOT NULL, product_id uuid NOT NULL,
            price_id uuid NOT NULL, mrr_before bigint NOT NULL, mrr_after bigint NOT NULL, cause text NOT NULL) ON COMMIT DROP;
        CREATE TEMP TABLE mrr_history_movements (
            id uuid NOT NULL, customer_id uuid NOT NULL, currency text NOT NULL, at timestamptz NOT NULL, kind text NOT NULL, delta bigint NOT NULL,
            mrr_before bigint NOT NULL, mrr_after bigint NOT NULL, logo_delta integer NOT NULL, customer_logo_delta integer NOT NULL,
            cohort_at timestamptz NOT NULL, cause text NOT NULL, voluntary boolean) ON COMMIT DROP;
    END IF;
END;
$$;
COMMENT ON FUNCTION billing.mrr_history_tables() IS 'Creates the session''s working tables of billing.write_mrr_history (pg_temp.mrr_history_input, mrr_history_lines and mrr_history_movements), dropped at commit.';

-- The MRR history of the merchant's customers pg_temp.mrr_history_input
-- names, set-based. Each subscription it names adds from its start, priced
-- by the bills it paid (a change of price or seats dated at the bill's
-- period), to its end when that came by its cutoff (the instant its import
-- read) at ends, when its paid service ended; its last price is what it
-- added then (mrr, 0 when it had ended).
-- Lines earlier imports wrote of the customers' other subscriptions stay as
-- written. Each customer's imported movements are written again from all of
-- them, each classified by the customer's MRR then (the sum of its movements
-- dated by then, live ones included) as a settlement classifies; then every
-- end ahead of p_as_of again as a scheduled movement. Live movements stand.
-- It takes no lock: its caller holds the merchant's MRR or its tables.
CREATE FUNCTION billing.write_mrr_history(p_merchant uuid, p_as_of timestamptz) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' SET enable_seqscan TO off SET plan_cache_mode TO force_custom_plan AS $$
BEGIN
    ANALYZE mrr_history_input;
    DELETE FROM mrr_history_lines;
    DELETE FROM mrr_history_movements;

    -- The subscriptions named: their segments, each from the bill that began
    -- it, at what it paid.
    INSERT INTO mrr_history_lines (customer_id, at, subscription_id, currency, product_id, price_id, mrr_before, mrr_after, cause)
    WITH span AS (
        SELECT i.customer_id, i.subscription_id, i.cutoff, i.currency AS cut_currency, i.product_id AS cut_product, i.price_id AS cut_price, i.mrr AS cut_mrr,
               s.price_id AS sub_price, COALESCE(s.quantity, 1) AS sub_quantity, s.cancel_type,
               s.provider_amount AS terms_amount, s.provider_currency AS terms_currency, s.provider_interval_months AS terms_months,
               s.provider_interval_hours AS terms_hours,
               CASE WHEN p.trial_duration_hours IS NOT NULL THEN s.started_at + make_interval(hours => p.trial_duration_hours) ELSE s.started_at END AS starts,
               CASE WHEN i.mrr = 0 AND i.ends <= i.cutoff THEN i.ends END AS ends
          FROM mrr_history_input i
          JOIN billing.subscriptions s ON s.merchant_id = p_merchant AND s.id = i.subscription_id
          JOIN billing.prices p ON p.merchant_id = p_merchant AND p.id = s.price_id
         -- One whose start no source recorded is in no movement until a
         -- read of its provider states it.
         WHERE i.merchant_id = p_merchant AND s.started_at IS NOT NULL
    ),
    paid AS (
        -- Added MRR at its cutoff, or ended by then after it began.
        SELECT sp.*, CASE WHEN sp.cut_mrr > 0 THEN least(sp.starts, sp.cutoff) ELSE sp.starts END AS since
          FROM span sp
         WHERE sp.cut_mrr > 0 OR sp.ends > sp.starts
    ),
    bills AS (
        -- Each bill's MRR is its own: what it paid over the cycle its line
        -- states (else its price's), never its price's amount today.
        SELECT pd.subscription_id, inv.period_starts_at AS at, l.price_id, COALESCE(l.quantity, 1) AS quantity,
               billing.line_mrr(l.amount, COALESCE(l.quantity, 1), l.billing_interval_months, l.billing_interval_hours, pr) AS mrr,
               row_number() OVER (PARTITION BY pd.subscription_id ORDER BY inv.period_starts_at, inv.id) AS n
          FROM paid pd
          JOIN billing.invoices inv ON inv.merchant_id = p_merchant AND inv.subscription_id = pd.subscription_id AND inv.origin = 'subscription'
           AND inv.status = 'complete' AND inv.period_starts_at <= pd.cutoff AND (pd.ends IS NULL OR inv.period_starts_at < pd.ends)
         CROSS JOIN LATERAL (SELECT l.price_id, l.quantity, l.amount, l.billing_interval_months, l.billing_interval_hours FROM billing.invoice_lines l
                              WHERE l.merchant_id = p_merchant AND l.invoice_id = inv.id AND l.price_id IS NOT NULL
                              ORDER BY l.position LIMIT 1) l
          JOIN billing.prices pr ON pr.merchant_id = p_merchant AND pr.id = l.price_id
    ),
    terms AS (
        SELECT b.*, lag(b.price_id) OVER w AS prev_price, lag(b.quantity) OVER w AS prev_quantity, lag(b.mrr) OVER w AS prev_mrr
          FROM bills b WINDOW w AS (PARTITION BY b.subscription_id ORDER BY b.n)
    ),
    segment AS (
        -- From its start on its first bill's terms (its own without one),
        -- then at each bill that changed them; and, of one with bills that
        -- adds MRR at its cutoff, what it adds then from the cutoff, the
        -- earliest evidence of it where its bills paid otherwise.
        SELECT pd.subscription_id, pd.since AS at, 0 AS ord, COALESCE(t.price_id, pd.sub_price) AS price_id, COALESCE(t.quantity, pd.sub_quantity) AS quantity,
               t.mrr AS billed
          FROM paid pd LEFT JOIN terms t ON t.subscription_id = pd.subscription_id AND t.n = 1
        UNION ALL
        SELECT t.subscription_id, greatest(t.at, pd.since), t.n, t.price_id, t.quantity, t.mrr
          FROM terms t JOIN paid pd ON pd.subscription_id = t.subscription_id
         WHERE t.n > 1 AND (t.price_id, t.quantity, t.mrr) IS DISTINCT FROM (t.prev_price, t.prev_quantity, t.prev_mrr)
        UNION ALL
        SELECT pd.subscription_id, pd.cutoff, 2147483647, pd.cut_price, pd.sub_quantity, NULL::bigint
          FROM paid pd
         WHERE pd.cut_mrr > 0 AND EXISTS (SELECT 1 FROM bills b WHERE b.subscription_id = pd.subscription_id)
    ),
    valued AS (
        -- What each segment added: a bill what it paid, else its provider's
        -- stated terms on its own price, else its price's; the last, of one
        -- that added MRR at its cutoff, what it added then.
        SELECT pd.customer_id, g.subscription_id, g.at, g.ord,
               CASE WHEN g.last AND pd.cut_mrr > 0 THEN pd.cut_currency WHEN g.termed THEN pd.terms_currency ELSE pr.currency END AS currency,
               CASE WHEN g.last AND pd.cut_mrr > 0 THEN pd.cut_product ELSE pr.product_id END AS product_id,
               CASE WHEN g.last AND pd.cut_mrr > 0 THEN pd.cut_price ELSE g.price_id END AS price_id,
               CASE WHEN g.last AND pd.cut_mrr > 0 THEN pd.cut_mrr
                    WHEN g.termed THEN billing.line_mrr(pd.terms_amount, g.quantity, pd.terms_months, pd.terms_hours, pr)
                    ELSE COALESCE(g.billed, billing.price_mrr(pr, g.quantity)) END AS mrr,
               g.price_id AS billed_price, g.quantity
          FROM (SELECT g.*, row_number() OVER (PARTITION BY g.subscription_id ORDER BY g.at DESC, g.ord DESC) = 1 AS last,
                       g.billed IS NULL AND p.terms_amount IS NOT NULL AND g.price_id = p.sub_price AS termed
                  FROM segment g JOIN paid p ON p.subscription_id = g.subscription_id) g
          JOIN paid pd ON pd.subscription_id = g.subscription_id
          JOIN billing.prices pr ON pr.merchant_id = p_merchant AND pr.id = g.price_id
    ),
    step AS (
        SELECT v.*, lag(v.currency) OVER w AS prev_currency, lag(v.product_id) OVER w AS prev_product, lag(v.price_id) OVER w AS prev_price,
               lag(v.billed_price) OVER w AS prev_billed, lag(v.quantity) OVER w AS prev_quantity, lag(v.mrr) OVER w AS prev_mrr, row_number() OVER w AS n,
               count(*) OVER (PARTITION BY v.subscription_id) AS steps
          FROM valued v WINDOW w AS (PARTITION BY v.subscription_id ORDER BY v.at, v.ord)
    ),
    lines AS (
        -- Entering, changing, or leaving one product and entering another.
        SELECT s.customer_id, s.at, s.subscription_id, s.currency, s.product_id, s.price_id, 0::bigint AS mrr_before, s.mrr AS mrr_after, 'subscribed' AS cause
          FROM step s WHERE s.n = 1
        UNION ALL
        SELECT s.customer_id, s.at, s.subscription_id, s.currency, s.product_id, s.price_id, s.prev_mrr, s.mrr,
               CASE WHEN s.billed_price IS NOT DISTINCT FROM s.prev_billed AND s.quantity IS DISTINCT FROM s.prev_quantity THEN 'seat_change' ELSE 'price_change' END
          FROM step s WHERE s.n > 1 AND (s.currency, s.product_id) = (s.prev_currency, s.prev_product)
        UNION ALL
        SELECT s.customer_id, s.at, s.subscription_id, s.prev_currency, s.prev_product, s.prev_price, s.prev_mrr, 0, 'price_change'
          FROM step s WHERE s.n > 1 AND (s.currency, s.product_id) IS DISTINCT FROM (s.prev_currency, s.prev_product)
        UNION ALL
        SELECT s.customer_id, s.at, s.subscription_id, s.currency, s.product_id, s.price_id, 0, s.mrr, 'price_change'
          FROM step s WHERE s.n > 1 AND (s.currency, s.product_id) IS DISTINCT FROM (s.prev_currency, s.prev_product)
        UNION ALL
        -- Its end, from what its last segment added.
        SELECT s.customer_id, pd.ends, s.subscription_id, s.currency, s.product_id, s.price_id, s.mrr, 0, billing.mrr_cancel_cause(pd.cancel_type)
          FROM step s JOIN paid pd ON pd.subscription_id = s.subscription_id
         WHERE pd.ends IS NOT NULL AND s.n = s.steps
    )
    SELECT l.customer_id, l.at, l.subscription_id, l.currency, l.product_id, l.price_id, l.mrr_before, l.mrr_after, l.cause
      FROM lines l WHERE l.mrr_before <> l.mrr_after;

    -- What earlier imports wrote of the customers' other subscriptions.
    INSERT INTO mrr_history_lines (customer_id, at, subscription_id, currency, product_id, price_id, mrr_before, mrr_after, cause)
    SELECT s.customer_id, l.occurred_at, l.subscription_id, l.currency, l.product_id, l.price_id, l.mrr_before, l.mrr_after, l.cause
      FROM billing.subscriptions s
      JOIN billing.mrr_movement_lines l ON l.merchant_id = p_merchant AND l.subscription_id = s.id AND l.imported
     WHERE s.merchant_id = p_merchant AND s.customer_id IN (SELECT i.customer_id FROM mrr_history_input i WHERE i.merchant_id = p_merchant)
       AND NOT EXISTS (SELECT 1 FROM mrr_history_input i WHERE i.merchant_id = p_merchant AND i.subscription_id = s.id);
    ANALYZE mrr_history_lines;

    -- The customers' imported movements, and their ends ahead, go.
    PERFORM set_config('openrails.mrr_history_merchant', p_merchant::text, true);
    DELETE FROM billing.mrr_movement_lines l
     USING billing.mrr_movements v
     WHERE v.merchant_id = p_merchant AND v.customer_id IN (SELECT i.customer_id FROM mrr_history_input i WHERE i.merchant_id = p_merchant)
       AND (v.imported AND NOT v.scheduled OR v.scheduled AND v.occurred_at > p_as_of)
       AND l.merchant_id = p_merchant AND l.movement_id = v.id;
    DELETE FROM billing.mrr_movement_lines l
     USING billing.subscriptions s
     WHERE s.merchant_id = p_merchant AND s.customer_id IN (SELECT i.customer_id FROM mrr_history_input i WHERE i.merchant_id = p_merchant)
       AND l.merchant_id = p_merchant AND l.subscription_id = s.id AND l.movement_id IS NULL AND l.imported;
    DELETE FROM billing.mrr_movements v
     WHERE v.merchant_id = p_merchant AND v.customer_id IN (SELECT i.customer_id FROM mrr_history_input i WHERE i.merchant_id = p_merchant)
       AND (v.imported AND NOT v.scheduled OR v.scheduled AND v.occurred_at > p_as_of);
    PERFORM set_config('openrails.mrr_history_merchant', '', true);

    -- Per customer, instant and currency whose MRR changed, a movement
    -- classified by the customer's MRR then: its movements that stand dated
    -- by then and its history before. Counted across its currencies, the
    -- ones with MRR give its logo.
    INSERT INTO mrr_history_movements (id, customer_id, currency, at, kind, delta, mrr_before, mrr_after, logo_delta, customer_logo_delta, cohort_at, cause, voluntary)
    WITH history AS (
        SELECT h.customer_id, h.currency, h.at, sum(h.mrr_after - h.mrr_before)::bigint AS delta
          FROM mrr_history_lines h GROUP BY h.customer_id, h.currency, h.at
    ),
    stand AS (
        SELECT v.customer_id, v.currency, v.occurred_at AS at, sum(v.delta)::bigint AS delta, min(v.cohort_at) AS first
          FROM billing.mrr_movements v
         WHERE v.merchant_id = p_merchant AND v.customer_id IN (SELECT i.customer_id FROM mrr_history_input i WHERE i.merchant_id = p_merchant)
         GROUP BY v.customer_id, v.currency, v.occurred_at
    ),
    events AS (
        SELECT s.customer_id, s.currency, s.at, 0 AS ord, s.delta, s.first FROM stand s
        UNION ALL
        SELECT h.customer_id, h.currency, h.at, 1, h.delta, h.at FROM history h WHERE h.delta <> 0
    ),
    level AS (
        SELECT e.*, COALESCE(sum(e.delta) OVER earlier, 0)::bigint AS before, min(e.first) OVER earlier AS prior_first
          FROM events e
        WINDOW earlier AS (PARTITION BY e.customer_id, e.currency ORDER BY e.at, e.ord ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)
    ),
    logo AS (
        SELECT l.*, l.before + l.delta AS after, (l.before + l.delta > 0)::integer - (l.before > 0)::integer AS logo
          FROM level l
    ),
    active AS (
        SELECT g.*, sum(g.logo) OVER (PARTITION BY g.customer_id ORDER BY g.at, g.ord, g.currency ROWS UNBOUNDED PRECEDING) AS active,
               CASE WHEN g.before = 0 THEN CASE WHEN g.prior_first IS NULL THEN 'new' ELSE 'reactivation' END
                    WHEN g.after = 0 THEN 'churn'
                    WHEN g.delta > 0 THEN 'expansion'
                    ELSE 'contraction' END AS kind
          FROM logo g
    ),
    cause AS (
        -- An upgrade explains the whole movement; otherwise its largest
        -- change does.
        SELECT DISTINCT ON (p.customer_id, p.currency, p.at) p.customer_id, p.currency, p.at, p.cause
          FROM (SELECT h.customer_id, h.currency, h.at, h.subscription_id, h.cause, sum(h.mrr_after - h.mrr_before) AS net
                  FROM mrr_history_lines h GROUP BY h.customer_id, h.currency, h.at, h.subscription_id, h.cause) p
         WHERE p.net <> 0
         ORDER BY p.customer_id, p.currency, p.at, (p.cause = 'upgrade') DESC, abs(p.net) DESC, p.subscription_id
    ),
    moving AS (
        SELECT h.customer_id, h.currency, h.at, array_agg(h.subscription_id) AS subscriptions
          FROM mrr_history_lines h GROUP BY h.customer_id, h.currency, h.at
    )
    SELECT uuidv7(), a.customer_id, a.currency, a.at,
           CASE WHEN a.kind <> 'new' OR a.active - a.logo > 0 THEN a.kind
                WHEN billing.paid_before(p_merchant, a.customer_id, a.at, mv.subscriptions) THEN 'reactivation'
                ELSE 'new' END,
           a.delta, a.before, a.after, a.logo,
           (a.active > 0)::integer - (a.active - a.logo > 0)::integer, COALESCE(a.prior_first, a.at), c.cause,
           CASE WHEN a.kind = 'churn' THEN c.cause IN ('canceled', 'merchant_canceled') END
      FROM active a
      JOIN cause c ON c.customer_id = a.customer_id AND c.currency = a.currency AND c.at = a.at
      JOIN moving mv ON mv.customer_id = a.customer_id AND mv.currency = a.currency AND mv.at = a.at
     WHERE a.ord = 1
     ORDER BY a.at, a.customer_id, a.currency;
    INSERT INTO billing.mrr_movements (merchant_id, id, customer_id, currency, kind, delta, mrr_before, mrr_after, logo_delta,
        customer_logo_delta, cohort_at, cause, voluntary, occurred_at, scheduled, imported)
    SELECT p_merchant, m.id, m.customer_id, m.currency, m.kind, m.delta, m.mrr_before, m.mrr_after, m.logo_delta,
           m.customer_logo_delta, m.cohort_at, m.cause, m.voluntary, m.at, false, true
      FROM mrr_history_movements m ORDER BY m.id;
    -- A move between products at an equal MRR is lines alone.
    INSERT INTO billing.mrr_movement_lines (merchant_id, movement_id, subscription_id, product_id, price_id, delta, mrr_before, mrr_after,
        subscriber_delta, cause, occurred_at, currency, imported)
    SELECT p_merchant, m.id, h.subscription_id, h.product_id, h.price_id, h.mrr_after - h.mrr_before, h.mrr_before, h.mrr_after,
           (h.mrr_after > 0)::integer - (h.mrr_before > 0)::integer, h.cause, h.at, h.currency, true
      FROM mrr_history_lines h
      LEFT JOIN mrr_history_movements m ON m.customer_id = h.customer_id AND m.currency = h.currency AND m.at = h.at
     ORDER BY h.at, h.customer_id, h.currency, h.subscription_id;

    -- Each end ahead of p_as_of, by when it comes: churn, or contraction when
    -- other MRR stays.
    DELETE FROM mrr_history_movements;
    INSERT INTO mrr_history_movements (id, customer_id, currency, at, kind, delta, mrr_before, mrr_after, logo_delta, customer_logo_delta, cohort_at, cause, voluntary)
    WITH ends AS (
        SELECT m.customer_id, m.currency, m.ends_at AS at, sum(m.mrr)::bigint AS level,
               (array_agg(billing.mrr_cancel_cause(s.cancel_type) ORDER BY m.mrr DESC, m.subscription_id))[1] AS cause
          FROM billing.subscription_mrr m
          JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
         WHERE m.merchant_id = p_merchant AND m.customer_id IN (SELECT i.customer_id FROM mrr_history_input i WHERE i.merchant_id = p_merchant)
           AND m.mrr > 0 AND m.ends_at > p_as_of
         GROUP BY m.customer_id, m.currency, m.ends_at
    ),
    placed AS (
        -- The MRR before: its movements dated before the end, less the ends
        -- ahead of it.
        SELECT e.*, (x.mrr - COALESCE(sum(e.level) OVER earlier, 0))::bigint AS before, x.first
          FROM ends e
         CROSS JOIN LATERAL (SELECT COALESCE(sum(v.delta), 0) AS mrr, min(v.cohort_at) AS first FROM billing.mrr_movements v
                              WHERE v.merchant_id = p_merchant AND v.customer_id = e.customer_id AND v.currency = e.currency AND v.occurred_at < e.at) x
        WINDOW earlier AS (PARTITION BY e.customer_id, e.currency ORDER BY e.at ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)
    ),
    logo AS (
        SELECT p.*, p.before - p.level AS after, -(p.before - p.level = 0)::integer AS logo
          FROM placed p
    ),
    active AS (
        SELECT g.*, n.active + sum(g.logo) OVER (PARTITION BY g.customer_id ORDER BY g.at, g.currency ROWS UNBOUNDED PRECEDING) AS active
          FROM logo g
         CROSS JOIN LATERAL (SELECT count(*) FILTER (WHERE x.mrr > 0) AS active
                               FROM (SELECT sum(v.delta) AS mrr FROM billing.mrr_movements v
                                      WHERE v.merchant_id = p_merchant AND v.customer_id = g.customer_id AND v.occurred_at <= p_as_of
                                      GROUP BY v.currency) x) n
    )
    SELECT uuidv7(), a.customer_id, a.currency, a.at, CASE WHEN a.after = 0 THEN 'churn' ELSE 'contraction' END, -a.level, a.before, a.after, a.logo,
           (a.active > 0)::integer - (a.active - a.logo > 0)::integer, a.first, a.cause,
           CASE WHEN a.after = 0 THEN a.cause IN ('canceled', 'merchant_canceled') END
      FROM active a
     ORDER BY a.at, a.customer_id, a.currency;
    INSERT INTO billing.mrr_movements (merchant_id, id, customer_id, currency, kind, delta, mrr_before, mrr_after, logo_delta,
        customer_logo_delta, cohort_at, cause, voluntary, occurred_at, scheduled, imported)
    SELECT p_merchant, m.id, m.customer_id, m.currency, m.kind, m.delta, m.mrr_before, m.mrr_after, m.logo_delta,
           m.customer_logo_delta, m.cohort_at, m.cause, m.voluntary, m.at, true, false
      FROM mrr_history_movements m ORDER BY m.id;
    INSERT INTO billing.mrr_movement_lines (merchant_id, movement_id, subscription_id, product_id, price_id, delta, mrr_before, mrr_after,
        subscriber_delta, cause, occurred_at, currency, imported)
    SELECT p_merchant, m.id, r.subscription_id, r.product_id, r.price_id, -r.mrr, r.mrr, 0, -1,
           billing.mrr_cancel_cause(s.cancel_type), m.at, m.currency, false
      FROM mrr_history_movements m
      JOIN billing.subscription_mrr r ON r.merchant_id = p_merchant AND r.customer_id = m.customer_id AND r.currency = m.currency
       AND r.ends_at = m.at AND r.mrr > 0
      JOIN billing.subscriptions s ON s.merchant_id = p_merchant AND s.id = r.subscription_id
     ORDER BY m.id, r.subscription_id;
    DELETE FROM mrr_history_movements;
    DELETE FROM mrr_history_lines;
END;
$$;
COMMENT ON FUNCTION billing.write_mrr_history(p_merchant uuid, p_as_of timestamptz) IS 'Writes the imported MRR history of the merchant''s customers pg_temp.mrr_history_input names, set-based: their subscriptions from their start (one whose start no source recorded is in none), each bill at what it paid over its cycle (billing.line_mrr), to their end or what they added at their import (a level their bills did not pay dated at the cutoff), beside the lines earlier imports wrote; each movement classified by the customer''s MRR then, live movements included; then their ends ahead of p_as_of as scheduled movements. Takes no lock.';

-- The import's entry: the subscriptions it landed, at its evidence instant,
-- the ended ones (p_ended) to when their paid service ended (p_ends). Each
-- adds what its subscription_mrr row holds then; one an earlier import
-- already wrote keeps its history. Their rows are then recorded: the commit
-- settles nothing of them. One lock for the merchant, whatever the book's
-- size: an import writes its MRR alone, and settlements wait for it.
CREATE FUNCTION billing.record_mrr_history(p_merchant uuid, p_subscriptions uuid[], p_ended uuid[], p_ends timestamptz[], p_as_of timestamptz) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' SET enable_seqscan TO off SET plan_cache_mode TO force_custom_plan AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('openrails.mrr:' || p_merchant::text, 0));
    PERFORM billing.mrr_history_tables();
    DELETE FROM mrr_history_input;
    INSERT INTO mrr_history_input (merchant_id, customer_id, subscription_id, cutoff, currency, product_id, price_id, mrr, ends)
    SELECT m.merchant_id, m.customer_id, m.subscription_id, p_as_of, m.currency, m.product_id, m.price_id,
           CASE WHEN m.ends_at IS NULL OR m.ends_at > p_as_of THEN m.mrr ELSE 0 END, e.ends
      FROM billing.subscription_mrr m
      LEFT JOIN unnest(p_ended, p_ends) AS e(subscription_id, ends) ON e.subscription_id = m.subscription_id
     WHERE m.merchant_id = p_merchant AND m.subscription_id = ANY(p_subscriptions)
       AND NOT EXISTS (SELECT 1 FROM billing.mrr_movement_lines l WHERE l.merchant_id = p_merchant AND l.subscription_id = m.subscription_id AND l.imported);
    PERFORM billing.write_mrr_history(p_merchant, p_as_of);
    UPDATE billing.subscription_mrr m
       SET recorded_currency = m.currency, recorded_product_id = m.product_id, recorded_price_id = m.price_id,
           recorded_mrr = m.mrr, recorded_ends_at = m.ends_at
      FROM mrr_history_input i
     WHERE m.merchant_id = p_merchant AND m.customer_id = i.customer_id AND m.subscription_id = i.subscription_id
       AND ROW(m.recorded_currency, m.recorded_product_id, m.recorded_price_id, m.recorded_mrr, m.recorded_ends_at)
           IS DISTINCT FROM ROW(m.currency, m.product_id, m.price_id, m.mrr, m.ends_at);
    DELETE FROM mrr_history_input;
END;
$$;
COMMENT ON FUNCTION billing.record_mrr_history(p_merchant uuid, p_subscriptions uuid[], p_ended uuid[], p_ends timestamptz[], p_as_of timestamptz) IS 'Records the MRR history of the subscriptions an import landed, as of its evidence instant p_as_of, the ended ones (p_ended) to when their paid service ended (p_ends), under one lock for the merchant: their customers'' history written again (billing.write_mrr_history), then the subscriptions'' rows recorded so the commit settles nothing of them. A subscription an earlier import wrote keeps its history.';

-- A subscription whose start or price became known writes its MRR history
-- again from its start.
CREATE FUNCTION billing.restate_mrr_history(p_merchant uuid, p_subscriptions uuid[], p_as_of timestamptz) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' SET enable_seqscan TO off SET plan_cache_mode TO force_custom_plan AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('openrails.mrr:' || p_merchant::text, 0));
    PERFORM billing.mrr_history_tables();
    DELETE FROM mrr_history_input;
    -- Its history runs to its first live change, at what it added then (a
    -- scheduled end whose instant has passed is one: it stands, and the
    -- history must not end it again); without one, to p_as_of, at what it
    -- adds now.
    INSERT INTO mrr_history_input (merchant_id, customer_id, subscription_id, cutoff, currency, product_id, price_id, mrr, ends)
    SELECT m.merchant_id, m.customer_id, m.subscription_id, COALESCE(l.occurred_at, p_as_of),
           COALESCE(l.currency, m.currency), COALESCE(l.product_id, m.product_id), COALESCE(l.price_id, m.price_id),
           CASE WHEN l.subscription_id IS NOT NULL THEN l.mrr_before WHEN m.ends_at IS NULL OR m.ends_at > p_as_of THEN m.mrr ELSE 0 END,
           CASE WHEN s.status = 'canceled' THEN s.ended_at END
      FROM billing.subscription_mrr m
      JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
      LEFT JOIN LATERAL (
          SELECT x.subscription_id, x.occurred_at, x.currency, x.product_id, x.price_id, x.mrr_before
            FROM billing.mrr_movement_lines x
           WHERE x.merchant_id = p_merchant AND x.subscription_id = m.subscription_id AND NOT x.imported
             AND NOT EXISTS (SELECT 1 FROM billing.mrr_movements v WHERE v.merchant_id = p_merchant AND v.id = x.movement_id AND v.scheduled
                              AND v.occurred_at > p_as_of)
           ORDER BY x.occurred_at, (x.mrr_before > 0) DESC, x.id
           LIMIT 1) l ON true
     WHERE m.merchant_id = p_merchant AND m.subscription_id = ANY(p_subscriptions);
    PERFORM billing.write_mrr_history(p_merchant, p_as_of);
    UPDATE billing.subscription_mrr m
       SET recorded_currency = m.currency, recorded_product_id = m.product_id, recorded_price_id = m.price_id,
           recorded_mrr = m.mrr, recorded_ends_at = m.ends_at
      FROM mrr_history_input i
     WHERE m.merchant_id = p_merchant AND m.customer_id = i.customer_id AND m.subscription_id = i.subscription_id
       AND ROW(m.recorded_currency, m.recorded_product_id, m.recorded_price_id, m.recorded_mrr, m.recorded_ends_at)
           IS DISTINCT FROM ROW(m.currency, m.product_id, m.price_id, m.mrr, m.ends_at);
    DELETE FROM mrr_history_input;
END;
$$;
COMMENT ON FUNCTION billing.restate_mrr_history(p_merchant uuid, p_subscriptions uuid[], p_as_of timestamptz) IS 'Writes the MRR history of subscriptions whose start or price became known again from their start, under the merchant''s MRR lock: each to its first live change at what it added then, else to p_as_of at what it adds now (billing.write_mrr_history); their rows are then recorded, so the commit settles nothing of them. Live movements stand.';
