-- An import lands what a provider cannot state and is keyed by its source
-- ids, so a host may post its book again until it switches over: each run
-- creates what is new and fills in what the book owns, and never changes a
-- fact a read of the provider established. Every database of this release is
-- rebuilt and imported again: no rows are carried over.

-- When a read of the provider last settled the subscription. It moves no row
-- version: it is no change of the subscription.
ALTER TABLE billing.subscriptions ADD COLUMN provider_read_at timestamptz,
    DROP CONSTRAINT subscriptions_first_seen_check;
COMMENT ON COLUMN billing.subscriptions.provider_read_at IS 'When a read of its provider last settled the subscription: a webhook''s or verification''s converge, a pull''s decision or an approved proposal. Set, an import no longer changes its end; NULL, none has (an imported row awaiting its first read).';
COMMENT ON COLUMN billing.subscriptions.started_at IS 'When it began; NULL when no source recorded it yet (an imported row awaiting its provider''s read).';

CREATE OR REPLACE FUNCTION billing.subscriptions_row_version() RETURNS trigger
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

CREATE OR REPLACE FUNCTION billing.subscriptions_track_unverified() RETURNS trigger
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

-- What only one source's gaps needed: a provider read states it now.
ALTER TABLE billing.reconciliation_findings DROP CONSTRAINT reconciliation_findings_pull_id_fkey;
DROP TABLE billing.psp_import_basis, billing.psp_import_mappings, billing.psp_import_records, billing.psp_imports,
    billing.access_report_lines, billing.access_reports, billing.provider_charge_attributions,
    billing.subscription_end_claims, billing.subscription_paid_through_claims;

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

CREATE INDEX imports_created_at_id_idx ON billing.imports (merchant_id, created_at DESC, id DESC);
CREATE INDEX imports_psp_id_idx ON billing.imports (merchant_id, psp_id, created_at DESC, id DESC) WHERE psp_id IS NOT NULL;
CREATE UNIQUE INDEX imports_in_flight_key ON billing.imports (merchant_id, psp_id)
    WHERE status IN ('pulling', 'applying');
CREATE UNIQUE INDEX imports_book_key ON billing.imports (merchant_id) WHERE kind = 'book';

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

CREATE INDEX import_records_import_kind_idx ON billing.import_records (merchant_id, import_id, kind, id);
CREATE INDEX import_records_import_state_idx ON billing.import_records (merchant_id, import_id, state, kind, id);
CREATE INDEX import_records_object_id_idx ON billing.import_records (merchant_id, object_id) WHERE object_id IS NOT NULL;
-- An import finding's cause counts its subscriptions on one PSP.
CREATE INDEX import_records_cause_idx ON billing.import_records (merchant_id, psp_id, state, reason)
    WHERE kind = 'subscription' AND state IN ('unresolved', 'conflict');

-- A subscription a book named only by one of its charges is read to find its
-- schedule.
ALTER TABLE billing.psp_reads DROP CONSTRAINT psp_reads_reason_check,
    ADD CONSTRAINT psp_reads_reason_check CHECK (reason IN ('import', 'resolve_schedule'));
COMMENT ON TABLE billing.psp_reads IS 'A subscription waiting for a read of its PSP, by reason: import is one an import landed, whose unknown price, start and end and whose history (charges, declines, refunds, its card) its provider gives; resolve_schedule is one a book named only by one of its charges, whose schedule the read finds. One job per PSP reads the due rows in its rail''s batches and deletes the rows its read settles; a read that fails is due again later. Derived from subscriptions; deleted when read.';

-- A finding names the import that raised it.
ALTER TABLE billing.reconciliation_findings RENAME COLUMN pull_id TO import_id;
-- The pulls those findings named are gone with psp_imports.
UPDATE billing.reconciliation_findings SET import_id = NULL WHERE import_id IS NOT NULL;
-- Nothing raises or resolves the old import findings any more.
DELETE FROM billing.reconciliation_findings WHERE finding_type LIKE 'life.import.%';
-- An import's findings are one per cause, keyed by its PSP.
ALTER TABLE billing.reconciliation_findings DROP CONSTRAINT reconciliation_findings_scope_check,
    ADD CONSTRAINT reconciliation_findings_scope_check CHECK (
        (finding_type IN ('catalog.price.unmapped', 'life.subscription.unattributed') AND rail IS NOT NULL AND psp_id IS NOT NULL)
        OR (finding_type NOT LIKE 'catalog.%' AND finding_type <> 'life.subscription.unattributed' AND (
            (rail IS NULL AND psp_id IS NULL)
            OR (finding_type LIKE 'pull.%' AND rail IS NOT NULL AND psp_id IS NOT NULL)
            OR (finding_type LIKE 'life.disputes.%' AND rail IS NOT NULL AND psp_id IS NOT NULL)
            OR (finding_type LIKE 'import.subscription.%' AND rail IS NOT NULL AND psp_id IS NOT NULL))));
ALTER TABLE billing.reconciliation_findings DROP CONSTRAINT reconciliation_findings_pull_id_check,
    DROP CONSTRAINT reconciliation_findings_type_check,
    ADD CONSTRAINT reconciliation_findings_type_check CHECK (finding_type ~ '^(pull|derive|life|consistency|notify|catalog|books|mrr|import)\.[a-z0-9_]+(\.[a-z0-9_]+)?$'),
    ADD CONSTRAINT reconciliation_findings_import_id_fkey FOREIGN KEY (merchant_id, import_id) REFERENCES billing.imports (merchant_id, id) ON DELETE SET NULL (import_id),
    ADD CONSTRAINT reconciliation_findings_import_id_check CHECK (import_id IS NULL OR finding_type LIKE 'import.%');
ALTER INDEX billing.reconciliation_findings_pull_id_idx RENAME TO reconciliation_findings_import_id_idx;
COMMENT ON COLUMN billing.reconciliation_findings.import_id IS 'The import whose record an import.* finding names. NULL for any other finding, or once the import is deleted.';

-- A customer paid before when a payment, a paid bill or an approved charge
-- says so; a book reports no attempts.
CREATE OR REPLACE FUNCTION billing.paid_before(p_merchant uuid, p_customer uuid, p_at timestamptz, p_moving uuid[]) RETURNS boolean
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

-- A book reports no attempts and no amount-less sales: nothing reads what the
-- old ones held.
DROP TABLE billing.reported_attempts, billing.unpriced_purchases;
