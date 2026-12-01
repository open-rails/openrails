-- A finding is an incident: one cause, keyed by (merchant, finding_type,
-- psp_id, cause_key), the records it affects in finding_subjects, and an
-- episode per opening. It closes with its last record and clears its records
-- when it closes (triggers); its episode alerts once (alert_pending_at, sent
-- by the alert sweep after its digest window); a person acknowledges an
-- episode or snoozes it until a time. Any finding may name its PSP.

-- Types no longer raised; and the unresolved schedules, which the next pass
-- over each PSP's schedules raises again, now on their PSP.
DELETE FROM billing.reconciliation_findings
 WHERE finding_type IN ('catalog.price.mismatch', 'pull.renewal.skipped', 'life.schedule.unresolved');

-- Ignoring silenced a subject for good; only a dismissed proposal stays
-- dismissed now. An ignored issue is closed, and opens again if seen again.
UPDATE billing.reconciliation_findings SET status = 'fixed', updated_at = now()
 WHERE status = 'ignored' AND finding_type NOT LIKE 'pull.%';

ALTER TABLE billing.reconciliation_findings RENAME COLUMN subject_key TO cause_key;
ALTER INDEX billing.reconciliation_findings_finding_type_psp_id_subject_key_key RENAME TO reconciliation_findings_finding_type_psp_id_cause_key_key;
ALTER TABLE billing.reconciliation_findings
    DROP CONSTRAINT reconciliation_findings_scope_check,
    DROP CONSTRAINT reconciliation_findings_type_check,
    ADD COLUMN episode integer NOT NULL DEFAULT 1,
    ADD COLUMN opened_at timestamptz NOT NULL DEFAULT now(),
    ADD COLUMN previous_resolved_at timestamptz,
    ADD COLUMN subject_count integer NOT NULL DEFAULT 0,
    ADD COLUMN alert_pending_at timestamptz,
    ADD COLUMN notified_episode integer,
    ADD COLUMN acknowledged_episode integer,
    ADD COLUMN acknowledged_at timestamptz,
    ADD COLUMN acknowledged_by text,
    ADD COLUMN snoozed_until timestamptz,
    ADD COLUMN snoozed_episode integer,
    ADD COLUMN snoozed_severity text,
    ADD COLUMN snoozed_by text,
    ADD COLUMN last_subject_key text,
    ADD CONSTRAINT reconciliation_findings_type_check CHECK (finding_type ~ '^(pull|derive|life|consistency|notify|catalog|books|mrr|card|import)\.[a-z0-9_]+(\.[a-z0-9_]+)?$'),
    ADD CONSTRAINT reconciliation_findings_psp_check CHECK ((rail IS NULL) = (psp_id IS NULL)),
    ADD CONSTRAINT reconciliation_findings_ignored_check CHECK (status <> 'ignored' OR finding_type LIKE 'pull.%'),
    ADD CONSTRAINT reconciliation_findings_episode_check CHECK (episode >= 1 AND subject_count >= 0),
    ADD CONSTRAINT reconciliation_findings_acknowledged_check CHECK ((acknowledged_episode IS NULL) = (acknowledged_at IS NULL) AND (acknowledged_at IS NULL) = (acknowledged_by IS NULL)),
    ADD CONSTRAINT reconciliation_findings_snoozed_check CHECK ((snoozed_episode IS NULL) = (snoozed_by IS NULL) AND (snoozed_severity IS NULL) = (snoozed_episode IS NULL)
        AND (snoozed_severity IS NULL OR snoozed_severity IN ('critical', 'high', 'medium', 'low'))),
    ADD CONSTRAINT reconciliation_findings_acknowledged_by_check CHECK (acknowledged_by <> ''),
    ADD CONSTRAINT reconciliation_findings_snoozed_by_check CHECK (snoozed_by <> ''),
    ADD CONSTRAINT reconciliation_findings_last_subject_key_check CHECK (last_subject_key <> '');
CREATE UNIQUE INDEX reconciliation_findings_id_finding_type_key ON billing.reconciliation_findings (merchant_id, id, finding_type);
CREATE INDEX reconciliation_findings_alert_pending_idx ON billing.reconciliation_findings (alert_pending_at)
    WHERE alert_pending_at IS NOT NULL;
CREATE INDEX reconciliation_findings_open_idx ON billing.reconciliation_findings (merchant_id, finding_type, psp_id)
    WHERE status IN ('reconcile_required', 'requires_review');

COMMENT ON TABLE billing.reconciliation_findings IS 'Findings: one incident per cause, keyed by (merchant, finding_type, psp_id, cause_key), with the records it affects in finding_subjects. internal/findings registers each type (severity, class issue/info/proposal, cause, resolver, alert). Statuses: reconcile_required and requires_review (open), auto_fixed, fixed, ignored (a dismissed or foreign proposal only). A finding closes when its last record clears, and clears its records when it closes. Retention: resolved findings are deleted 12 months (366 days) after they were resolved and last seen.';
COMMENT ON COLUMN billing.reconciliation_findings.psp_id IS 'The PSP the cause is on, when it is on one; part of the identity. A pull.* finding names the PSP whose read raised it: absence can be proven only by a complete read of this PSP.';
COMMENT ON COLUMN billing.reconciliation_findings.cause_key IS 'What one finding stands for within (merchant, finding_type, psp_id): empty for one finding per type and PSP, else the named cause (a plan, a price, an import) or, for a finding of one record, the record.';
COMMENT ON COLUMN billing.reconciliation_findings.resolved_by IS 'Authenticated admin identity stamped on manual resolution (approve or resolve via the findings queue, or a proposal''s approve or dismiss); NULL for automatic resolutions.';
COMMENT ON COLUMN billing.reconciliation_findings.operator_notes IS 'Operator-entered notes attached when a finding is resolved manually, and the failures of an approve.';
COMMENT ON COLUMN billing.reconciliation_findings.notified_at IS 'When the finding last alerted.';
COMMENT ON COLUMN billing.reconciliation_findings.notified_severity IS 'The severity notified_episode alerted (or was claimed) at; a graver one alerts again.';
COMMENT ON COLUMN billing.reconciliation_findings.episode IS 'The finding''s episode: 1 when first opened, one more each time it opens again after closing.';
COMMENT ON COLUMN billing.reconciliation_findings.opened_at IS 'When the current episode opened.';
COMMENT ON COLUMN billing.reconciliation_findings.previous_resolved_at IS 'When the previous episode closed; an episode opening soon after one that alerted is a flap (findings.Spec.Hold).';
COMMENT ON COLUMN billing.reconciliation_findings.subject_count IS 'Open records the finding holds in finding_subjects, kept by trigger; the finding closes when the last clears.';
COMMENT ON COLUMN billing.reconciliation_findings.alert_pending_at IS 'When this episode''s alert became pending: it opened or came to need a person (or a snooze ends). The sweep sends it after the digest window; NULL when none is pending.';
COMMENT ON COLUMN billing.reconciliation_findings.notified_episode IS 'The episode last alerted (or claimed silently); the episode is alerted while it equals episode.';
COMMENT ON COLUMN billing.reconciliation_findings.acknowledged_episode IS 'The episode a person acknowledged; acknowledged while it equals episode.';
COMMENT ON COLUMN billing.reconciliation_findings.last_subject_key IS 'The record the finding last saw.';
COMMENT ON COLUMN billing.reconciliation_findings.snoozed_until IS 'A snooze hides the episode snoozed_episode from the bell and the queue until snoozed_until, unless it grows graver than snoozed_severity.';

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

-- Existing findings become incidents: each row's subject is a record of the
-- finding its cause now names, and the rows of one cause merge into the
-- newest open one (else the newest).
DO $collapse$
BEGIN
    CREATE TEMP TABLE finding_causes ON COMMIT DROP AS
    SELECT f.merchant_id, f.id, f.cause_key AS subject_key,
           CASE
               WHEN f.finding_type LIKE 'pull.%' OR f.finding_type LIKE 'import.%' OR f.finding_type IN (
                    'card.account_updater.unauthorized', 'catalog.price.unmapped', 'consistency.dangling_billing_policy', 'consistency.dormant_usage',
                    'consistency.merchant_config.accounting_timezone', 'consistency.merchant_config.not_served', 'consistency.merchant_config.undeclared_account',
                    'life.catalog.conflicts', 'life.customer_action_rate.exceeded', 'life.customer.messages_sender_refused', 'life.decline.unmapped',
                    'life.destructive.hold', 'life.destructive_rate.tripped', 'life.destructive_rate.warning', 'life.disputes.response_waiting',
                    'life.disputes.threshold', 'life.dunning.funnel', 'life.payment_page.unreachable', 'life.payments.new_card_decline_spike',
                    'life.payments.rebill_failure_spike', 'life.payments.system_errors', 'life.price_migration.blocked', 'life.price_migration.stopped',
                    'life.provider_intent.held_bulk', 'life.renewal.held', 'life.solana.cranker_low_gas', 'life.subscription.price_mismatch',
                    'life.unverified.backlog', 'life.webhooks.silent') THEN f.cause_key
               WHEN f.finding_type IN ('books.payment.pruned', 'books.subscription.pruned') THEN COALESCE(f.evidence->>'run_id', 'run')
               WHEN f.finding_type = 'books.sign_breach' THEN split_part(f.cause_key, '/', 1) || '/' || split_part(f.cause_key, '/', 2)
               WHEN f.finding_type = 'life.subscription.unattributed' THEN COALESCE(f.evidence->>'reason', 'customer_unlinked')
               ELSE ''
           END AS cause
    FROM billing.reconciliation_findings f;

    CREATE TEMP TABLE finding_survivors ON COMMIT DROP AS
    SELECT f.merchant_id, f.id, c.cause,
           first_value(f.id) OVER (PARTITION BY f.merchant_id, f.finding_type, f.psp_id, c.cause
               ORDER BY (f.status IN ('reconcile_required', 'requires_review')) DESC, f.last_seen_at DESC, f.id DESC) AS survivor,
           bool_or(f.status = 'requires_review') OVER (PARTITION BY f.merchant_id, f.finding_type, f.psp_id, c.cause) AS needs_review
    FROM billing.reconciliation_findings f
    JOIN finding_causes c ON c.merchant_id = f.merchant_id AND c.id = f.id;

    INSERT INTO billing.finding_subjects (merchant_id, finding_id, finding_type, subject_key, last_seen_at, cleared_at, evidence, created_at, updated_at)
    SELECT DISTINCT ON (f.merchant_id, s.survivor, c.subject_key)
           f.merchant_id, s.survivor, f.finding_type, c.subject_key, f.last_seen_at,
           CASE WHEN f.status NOT IN ('reconcile_required', 'requires_review') THEN COALESCE(f.resolved_at, f.updated_at) END,
           f.evidence, f.created_at, f.updated_at
    FROM billing.reconciliation_findings f
    JOIN finding_causes c ON c.merchant_id = f.merchant_id AND c.id = f.id
    JOIN finding_survivors s ON s.merchant_id = f.merchant_id AND s.id = f.id
    WHERE c.subject_key <> '' AND f.finding_type NOT IN ('import.subscription.unreadable', 'import.subscription.conflict')
    ORDER BY f.merchant_id, s.survivor, c.subject_key, f.last_seen_at DESC;

    -- An import cause's records are the subscriptions whose import records
    -- hold its state and reason.
    INSERT INTO billing.finding_subjects (merchant_id, finding_id, finding_type, subject_key, last_seen_at, evidence)
    SELECT f.merchant_id, f.id, f.finding_type, 'subscription:' || r.object_id::text, f.last_seen_at,
           jsonb_build_object('reason', r.reason)
    FROM billing.reconciliation_findings f
    JOIN billing.import_records r ON r.merchant_id = f.merchant_id AND r.psp_id = f.psp_id AND r.kind = 'subscription'
         AND r.object_id IS NOT NULL AND r.state = f.evidence->>'state' AND r.reason = f.evidence->>'reason'
    WHERE f.finding_type IN ('import.subscription.unreadable', 'import.subscription.conflict')
      AND f.status IN ('reconcile_required', 'requires_review')
    ON CONFLICT DO NOTHING;

    DELETE FROM billing.reconciliation_findings f
     USING finding_survivors s
     WHERE f.merchant_id = s.merchant_id AND f.id = s.id AND s.survivor <> s.id;

    UPDATE billing.reconciliation_findings f
       SET cause_key = s.cause,
           status = CASE WHEN f.status = 'reconcile_required' AND s.needs_review THEN 'requires_review' ELSE f.status END,
           opened_at = f.created_at,
           notified_episode = CASE WHEN f.notified_at IS NOT NULL THEN 1 END,
           last_subject_key = NULLIF((SELECT fs.subject_key FROM billing.finding_subjects fs
                                       WHERE fs.merchant_id = f.merchant_id AND fs.finding_id = f.id
                                       ORDER BY fs.last_seen_at DESC, fs.subject_key LIMIT 1), ''),
           subject_count = (SELECT count(*) FROM billing.finding_subjects fs
                             WHERE fs.merchant_id = f.merchant_id AND fs.finding_id = f.id AND fs.cleared_at IS NULL)
      FROM finding_survivors s
     WHERE s.merchant_id = f.merchant_id AND s.id = f.id;

    -- A finding left with no open record is over.
    UPDATE billing.reconciliation_findings
       SET status = 'fixed', resolution = 'auto_vanished', resolved_at = now(), updated_at = now()
     WHERE status IN ('reconcile_required', 'requires_review') AND subject_count = 0;
END;
$collapse$;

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

CREATE FUNCTION billing.finding_subjects_deleted() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    PERFORM billing.shift_finding_subject_counts(array_agg(n.merchant_id), array_agg(n.finding_id), array_agg(n.delta))
    FROM (SELECT merchant_id, finding_id, -count(*)::integer AS delta FROM old_subjects WHERE cleared_at IS NULL GROUP BY 1, 2) n;
    RETURN NULL;
END;
$$;

CREATE TRIGGER finding_subjects_count_inserted AFTER INSERT ON billing.finding_subjects
    REFERENCING NEW TABLE AS new_subjects FOR EACH STATEMENT EXECUTE FUNCTION billing.finding_subjects_inserted();
CREATE TRIGGER finding_subjects_count_updated AFTER UPDATE ON billing.finding_subjects
    REFERENCING OLD TABLE AS old_subjects NEW TABLE AS new_subjects FOR EACH STATEMENT EXECUTE FUNCTION billing.finding_subjects_updated();
CREATE TRIGGER finding_subjects_count_deleted AFTER DELETE ON billing.finding_subjects
    REFERENCING OLD TABLE AS old_subjects FOR EACH STATEMENT EXECUTE FUNCTION billing.finding_subjects_deleted();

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

-- A parked read that kept failing waits behind its record on books.fee.unread
-- or books.payout.unread; the record clearing reads it again.
DROP TRIGGER reconciliation_findings_requeue_stripe_fee_read ON billing.reconciliation_findings;
DROP TRIGGER reconciliation_findings_requeue_stripe_payout_read ON billing.reconciliation_findings;

CREATE OR REPLACE FUNCTION billing.requeue_stripe_fee_read() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    UPDATE billing.stripe_fee_reads SET due_at = now(), attempts = 0, last_error = NULL
     WHERE merchant_id = NEW.merchant_id AND psp_id::text = split_part(NEW.subject_key, '/', 1)
       AND ref = substr(NEW.subject_key, length(split_part(NEW.subject_key, '/', 1)) + 2) AND due_at = 'infinity';
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION billing.requeue_stripe_payout_read() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    UPDATE billing.stripe_payout_reads SET due_at = now(), attempts = 0, last_error = NULL
     WHERE merchant_id = NEW.merchant_id AND psp_id::text = split_part(NEW.subject_key, '/', 1)
       AND payout_id = split_part(NEW.subject_key, '/', 2) AND due_at = 'infinity';
    RETURN NULL;
END;
$$;

CREATE TRIGGER finding_subjects_requeue_stripe_fee_read AFTER UPDATE OF cleared_at ON billing.finding_subjects
    FOR EACH ROW WHEN (NEW.finding_type = 'books.fee.unread' AND OLD.cleared_at IS NULL AND NEW.cleared_at IS NOT NULL)
    EXECUTE FUNCTION billing.requeue_stripe_fee_read();
CREATE TRIGGER finding_subjects_requeue_stripe_payout_read AFTER UPDATE OF cleared_at ON billing.finding_subjects
    FOR EACH ROW WHEN (NEW.finding_type = 'books.payout.unread' AND OLD.cleared_at IS NULL AND NEW.cleared_at IS NOT NULL)
    EXECUTE FUNCTION billing.requeue_stripe_payout_read();

-- A park that closes as its subscription lands clears the subscription from
-- the findings that held it.
CREATE OR REPLACE FUNCTION billing.close_landed_park() RETURNS trigger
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

-- A sign breach is one finding per account type and currency; a customer's
-- account is a record of it.
CREATE OR REPLACE FUNCTION billing.record_sign_breach(p_merchant uuid, p_account_type text, p_currency text, p_customer uuid, p_credits bigint, p_debits bigint) RETURNS void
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

-- A paid credit lot needs its general-ledger issue, unless its books.credit
-- .unapplied finding names it.
CREATE OR REPLACE FUNCTION billing.credit_grants_require_books() RETURNS trigger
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
