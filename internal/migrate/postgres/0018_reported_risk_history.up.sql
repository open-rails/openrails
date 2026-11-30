-- At-risk MRR's history from every renewal a host reported declined, not
-- only the latest: a run of declines is a case of its own (entry_reason
-- renewal_declined), derived from the attempts and the subscription's MRR
-- lines, beside the status cases. renewal_declines is gone.

-- Every table it changes, locked at once in the order writers take them (a
-- subscription, its MRR row, its cases), so it waits for running
-- transactions rather than deadlocking with one; past 10 s it gives up,
-- nothing applied, and runs again at the next start. Dropping a trigger
-- needs subscriptions exclusively, so nothing lighter would hold.
SELECT set_config('lock_timeout', '10s', true);
LOCK TABLE billing.subscriptions, billing.subscription_mrr, billing.renewal_declines, billing.mrr_risk_cases, billing.mrr_risk_episodes
    IN ACCESS EXCLUSIVE MODE;

ALTER TABLE billing.mrr_risk_cases DROP CONSTRAINT mrr_risk_cases_outcome_check;
ALTER TABLE billing.mrr_risk_cases ADD CONSTRAINT mrr_risk_cases_outcome_check CHECK (outcome IN ('recovered', 'churned', 'superseded', 'unknown'));
COMMENT ON TABLE billing.mrr_risk_cases IS 'One stretch of a subscription''s MRR at risk, from its first reason to its last: opened by its entry_reason, chaining reasons (mrr_risk_episodes), and closed recovered (healthy again while adding MRR), churned (its MRR ended while the case was open; voluntary for a customer''s or merchant''s cancel), superseded (a prune, an upgrade or a change of currency) or unknown (where a reported case''s evidence ends). A status case follows the subscription''s status (settle_mrr): a cancel at period end closes it churned at the end, written at the cancel; a resume before then reopens it. card_expiring and delinquent cases end at their migration to state reads. A reported case (entry_reason renewal_declined, write_reported_risk) is a run of renewal attempts its host reported failed, with no approval between them, while the subscription added MRR (its movement lines) and no status case was open: opened at its first failure, closed recovered at the next approval (reported, or its provider''s), churned where its MRR ended, superseded where a status case opened, open while the subscription is live and its last attempt is at its current renewal, else unknown at its last attempt: known open only as far as an attempt shows it live and unpaid, never extended to now or closed at a date no evidence gives. Display only: no dunning, message or access reads it. One case per subscription is open at a time. The recovery rate is recovered MRR over recovered and churned. Retention: permanent, never pruned.';
CREATE INDEX mrr_risk_cases_subscription_id_idx ON billing.mrr_risk_cases (merchant_id, subscription_id, opened_at);

-- The status reasons alone are the subscription's own again.
CREATE OR REPLACE FUNCTION billing.subscription_risk(s billing.subscriptions, p_level bigint, p_prev text[]) RETURNS text[]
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

-- Dropped from both sides, nothing is left to settle.
ALTER TABLE billing.subscription_mrr DROP CONSTRAINT subscription_mrr_risk_check, DROP CONSTRAINT subscription_mrr_recorded_risk_check,
    DISABLE TRIGGER subscription_mrr_settle;
UPDATE billing.subscription_mrr SET risk = array_remove(risk, 'renewal_declined'), recorded_risk = array_remove(recorded_risk, 'renewal_declined')
 WHERE 'renewal_declined' = ANY(risk) OR 'renewal_declined' = ANY(recorded_risk);
ALTER TABLE billing.subscription_mrr ENABLE TRIGGER subscription_mrr_settle,
    ADD CONSTRAINT subscription_mrr_risk_check
    CHECK (risk <@ ARRAY['past_due', 'needs_payment_method', 'unverified']::text[] AND (risk = '{}' OR mrr > 0)),
    ADD CONSTRAINT subscription_mrr_recorded_risk_check
    CHECK (recorded_risk <@ ARRAY['past_due', 'needs_payment_method', 'unverified']::text[] AND (recorded_risk = '{}' OR recorded_mrr > 0));

DROP TRIGGER trg_subscriptions_settle_renewal_declines ON billing.subscriptions;
DROP FUNCTION billing.subscriptions_settle_renewal_declines();
DROP TABLE billing.renewal_declines;
DROP FUNCTION billing.renewal_declines_track_mrr();

-- A status case taking over closes the reported one open at p_at, superseded.
CREATE FUNCTION billing.supersede_reported_risk(p_merchant uuid, p_subscription uuid, p_at timestamptz) RETURNS void
LANGUAGE sql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
UPDATE billing.mrr_risk_episodes e SET left_at = greatest(p_at, e.entered_at), mrr_at_exit = e.mrr_at_entry
  FROM billing.mrr_risk_cases c
 WHERE c.merchant_id = p_merchant AND c.subscription_id = p_subscription AND c.entry_reason = 'renewal_declined'
   AND (c.closed_at IS NULL OR c.closed_at > p_at) AND e.merchant_id = c.merchant_id AND e.case_id = c.id;
UPDATE billing.mrr_risk_cases SET closed_at = greatest(p_at, opened_at), outcome = 'superseded', mrr_at_exit = mrr_at_entry, voluntary = NULL
 WHERE merchant_id = p_merchant AND subscription_id = p_subscription AND entry_reason = 'renewal_declined'
   AND (closed_at IS NULL OR closed_at > p_at);
$$;

-- One reported case as derived: the case opened at p_opened in p_currency at
-- p_entry, written or brought to the close given, with its episodes.
CREATE FUNCTION billing.put_reported_risk(p_sub billing.subscriptions, p_currency text, p_opened timestamptz, p_entry bigint,
    p_closed timestamptz, p_outcome text, p_exit bigint, p_voluntary boolean) RETURNS uuid
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    v_case billing.mrr_risk_cases;
BEGIN
    SELECT * INTO v_case FROM billing.mrr_risk_cases
     WHERE merchant_id = p_sub.merchant_id AND subscription_id = p_sub.id AND entry_reason = 'renewal_declined'
       AND opened_at = p_opened AND currency = p_currency AND mrr_at_entry = p_entry
     ORDER BY id LIMIT 1;
    IF v_case.id IS NULL THEN
        INSERT INTO billing.mrr_risk_cases (merchant_id, subscription_id, customer_id, currency, entry_reason, opened_at, mrr_at_entry,
            closed_at, outcome, mrr_at_exit, voluntary)
        VALUES (p_sub.merchant_id, p_sub.id, p_sub.customer_id, p_currency, 'renewal_declined', p_opened, p_entry,
            p_closed, p_outcome, p_exit, p_voluntary)
        RETURNING * INTO v_case;
        INSERT INTO billing.mrr_risk_episodes (merchant_id, case_id, subscription_id, currency, reason, entered_at, mrr_at_entry, left_at, mrr_at_exit)
        SELECT p_sub.merchant_id, v_case.id, p_sub.id, p_currency, r.reason, p_opened, p_entry, p_closed, p_exit
          FROM unnest('{renewal_declined,any}'::text[]) AS r(reason);
    ELSIF ROW(v_case.closed_at, v_case.outcome, v_case.mrr_at_exit, v_case.voluntary) IS DISTINCT FROM ROW(p_closed, p_outcome, p_exit, p_voluntary) THEN
        UPDATE billing.mrr_risk_cases SET closed_at = p_closed, outcome = p_outcome, mrr_at_exit = p_exit, voluntary = p_voluntary
         WHERE merchant_id = v_case.merchant_id AND id = v_case.id;
        UPDATE billing.mrr_risk_episodes SET left_at = p_closed, mrr_at_exit = p_exit
         WHERE merchant_id = v_case.merchant_id AND case_id = v_case.id;
    END IF;
    RETURN v_case.id;
END;
$$;

-- The subscriptions' reported cases, derived again from their evidence (see
-- the comment). Its host's reports and its provider's attempts at its cycles
-- are one record, so a provider's record replacing a report moves nothing.
CREATE FUNCTION billing.write_reported_risk(p_merchant uuid, p_subscriptions uuid[]) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    v_sub billing.subscriptions;
    v_from timestamptz;
    v_ev record;
    v_ids uuid[];
    v_state int;
    v_cur text;
    v_lvl bigint;
    v_start timestamptz;
    v_run_cur text;
    v_entry bigint;
    v_last timestamptz;
    v_out text;
    v_closed timestamptz;
    v_exit bigint;
    v_vol boolean;
BEGIN
    FOR v_sub IN SELECT * FROM billing.subscriptions WHERE merchant_id = p_merchant AND id = ANY(p_subscriptions) ORDER BY id LOOP
        CONTINUE WHEN NOT EXISTS (SELECT 1 FROM billing.reported_attempts r WHERE r.merchant_id = p_merchant AND r.subscription_id = v_sub.id AND r.kind = 'renewal')
            AND NOT EXISTS (SELECT 1 FROM billing.mrr_risk_cases k WHERE k.merchant_id = p_merchant AND k.subscription_id = v_sub.id AND k.entry_reason = 'renewal_declined');
        -- The earliest attempt kept: cases opened before it stand as written.
        SELECT min(a.at) INTO v_from FROM (
            SELECT min(r.reported_at) AS at FROM billing.reported_attempts r
             WHERE r.merchant_id = p_merchant AND r.subscription_id = v_sub.id AND r.kind = 'renewal'
            UNION ALL
            SELECT min(pa.attempted_at) FROM billing.rebill_cycles c
              JOIN billing.payment_attempts pa ON pa.merchant_id = c.merchant_id AND pa.cycle_id = c.id
             WHERE c.merchant_id = p_merchant AND c.subscription_id = v_sub.id) a;
        CONTINUE WHEN v_from IS NULL;
        v_ids := '{}'; v_state := 0; v_cur := NULL; v_lvl := 0; v_start := NULL;
        -- In time order: a status case closing (0), its MRR after each instant
        -- by currency (1), a status case opening (2), the case open where the
        -- attempts kept begin (3), a failed attempt (4), an approval (5).
        FOR v_ev IN
            SELECT x.at, x.kind, x.currency, x.amount, x.cause FROM (
                SELECT k.closed_at AS at, 0 AS kind, NULL::text AS currency, NULL::bigint AS amount, NULL::text AS cause
                  FROM billing.mrr_risk_cases k
                 WHERE k.merchant_id = p_merchant AND k.subscription_id = v_sub.id AND k.entry_reason <> 'renewal_declined' AND k.closed_at > k.opened_at
                UNION ALL
                SELECT k.opened_at, 2, NULL, NULL, NULL FROM billing.mrr_risk_cases k
                 WHERE k.merchant_id = p_merchant AND k.subscription_id = v_sub.id AND k.entry_reason <> 'renewal_declined'
                   AND k.closed_at IS DISTINCT FROM k.opened_at
                UNION ALL
                SELECT l.occurred_at, 1, l.currency, (sum(sum(l.delta)) OVER (PARTITION BY l.currency ORDER BY l.occurred_at))::bigint,
                       (array_agg(l.cause ORDER BY l.delta, l.id) FILTER (WHERE l.delta < 0))[1]
                  FROM billing.mrr_movement_lines l
                 WHERE l.merchant_id = p_merchant AND l.subscription_id = v_sub.id
                 GROUP BY l.occurred_at, l.currency
                UNION ALL
                (SELECT k.opened_at, 3, k.currency, k.mrr_at_entry, NULL FROM billing.mrr_risk_cases k
                  WHERE k.merchant_id = p_merchant AND k.subscription_id = v_sub.id AND k.entry_reason = 'renewal_declined'
                    AND k.opened_at < v_from AND (k.closed_at IS NULL OR k.closed_at >= v_from)
                  ORDER BY k.opened_at DESC LIMIT 1)
                UNION ALL
                SELECT r.reported_at, CASE WHEN r.outcome = 'approved' THEN 5 ELSE 4 END, NULL, NULL, NULL
                  FROM billing.reported_attempts r
                 WHERE r.merchant_id = p_merchant AND r.subscription_id = v_sub.id AND r.kind = 'renewal'
                UNION ALL
                SELECT pa.attempted_at, CASE WHEN pa.outcome = 'approved' THEN 5 ELSE 4 END, NULL, NULL, NULL
                  FROM billing.rebill_cycles c
                  JOIN billing.payment_attempts pa ON pa.merchant_id = c.merchant_id AND pa.cycle_id = c.id
                 WHERE c.merchant_id = p_merchant AND c.subscription_id = v_sub.id
            ) x
            ORDER BY x.at, x.kind, x.amount DESC NULLS LAST
        LOOP
            v_out := NULL;
            CASE v_ev.kind
            WHEN 0 THEN
                v_state := v_state - 1;
            WHEN 1 THEN
                -- Its MRR ended: churned, unless a prune, an undo, an upgrade
                -- or a move of currency ended it.
                IF v_start IS NOT NULL AND v_ev.currency = v_run_cur AND v_ev.amount <= 0 THEN
                    v_out := CASE WHEN v_ev.cause IN ('prune', 'undo', 'upgrade') OR v_cur IS DISTINCT FROM v_run_cur THEN 'superseded' ELSE 'churned' END;
                    v_closed := v_ev.at;
                    v_exit := CASE WHEN v_out = 'churned' THEN v_lvl ELSE v_entry END;
                    v_vol := CASE WHEN v_out = 'churned' THEN COALESCE(v_ev.cause IN ('canceled', 'merchant_canceled'), false) END;
                END IF;
                IF v_ev.amount > 0 THEN
                    v_cur := v_ev.currency; v_lvl := v_ev.amount;
                ELSIF v_ev.currency = v_cur THEN
                    v_cur := NULL; v_lvl := 0;
                END IF;
            WHEN 2 THEN
                v_state := v_state + 1;
                IF v_start IS NOT NULL THEN
                    v_out := 'superseded'; v_closed := v_ev.at; v_exit := v_entry; v_vol := NULL;
                END IF;
            WHEN 3 THEN
                v_start := v_ev.at; v_run_cur := v_ev.currency; v_entry := v_ev.amount; v_last := v_ev.at;
            WHEN 4 THEN
                IF v_start IS NOT NULL THEN
                    v_last := v_ev.at;
                ELSIF v_state = 0 AND v_lvl > 0 THEN
                    v_start := v_ev.at; v_run_cur := v_cur; v_entry := v_lvl; v_last := v_ev.at;
                END IF;
            WHEN 5 THEN
                IF v_start IS NOT NULL THEN
                    v_out := 'recovered'; v_closed := v_ev.at; v_vol := NULL;
                    v_exit := CASE WHEN v_cur = v_run_cur THEN v_lvl ELSE v_entry END;
                END IF;
            END CASE;
            IF v_out IS NOT NULL THEN
                v_ids := v_ids || billing.put_reported_risk(v_sub, v_run_cur, v_start, v_entry, v_closed, v_out, v_exit, v_vol);
                v_start := NULL;
            END IF;
        END LOOP;
        -- A run its attempts leave open: superseded by a prune, churned at a
        -- dated end its MRR lines do not show yet, open while the subscription
        -- is live with its last attempt at its current renewal, else unknown
        -- at its last attempt.
        IF v_start IS NOT NULL THEN
            v_exit := CASE WHEN v_cur = v_run_cur AND v_lvl > 0 THEN v_lvl ELSE v_entry END;
            v_vol := NULL;
            IF v_sub.deleted_at IS NOT NULL THEN
                v_out := 'superseded'; v_closed := greatest(v_sub.deleted_at, v_start); v_exit := v_entry;
            ELSIF v_sub.status = 'canceled' AND v_sub.ended_at IS NOT NULL THEN
                v_out := 'churned'; v_closed := greatest(v_sub.ended_at, v_start); v_vol := COALESCE(v_sub.cancel_type IN ('user', 'merchant'), false);
            ELSIF v_sub.status <> 'canceled' AND v_lvl > 0 AND v_cur = v_run_cur AND v_last >= v_sub.current_period_ends_at - interval '1 day' THEN
                v_out := NULL; v_closed := NULL; v_exit := NULL;
            ELSE
                v_out := 'unknown'; v_closed := v_last; v_exit := v_entry;
            END IF;
        END IF;
        -- A case no longer derived is superseded at its opening.
        UPDATE billing.mrr_risk_episodes e SET left_at = c.opened_at, mrr_at_exit = c.mrr_at_entry
          FROM billing.mrr_risk_cases c
         WHERE c.merchant_id = p_merchant AND c.subscription_id = v_sub.id AND c.entry_reason = 'renewal_declined' AND c.opened_at >= v_from
           AND c.id <> ALL(v_ids) AND (c.outcome IS DISTINCT FROM 'superseded' OR c.closed_at <> c.opened_at)
           AND NOT (v_start IS NOT NULL AND c.opened_at = v_start AND c.currency = v_run_cur AND c.mrr_at_entry = v_entry)
           AND e.merchant_id = c.merchant_id AND e.case_id = c.id;
        UPDATE billing.mrr_risk_cases c SET closed_at = c.opened_at, outcome = 'superseded', mrr_at_exit = c.mrr_at_entry, voluntary = NULL
         WHERE c.merchant_id = p_merchant AND c.subscription_id = v_sub.id AND c.entry_reason = 'renewal_declined' AND c.opened_at >= v_from
           AND c.id <> ALL(v_ids) AND (c.outcome IS DISTINCT FROM 'superseded' OR c.closed_at <> c.opened_at)
           AND NOT (v_start IS NOT NULL AND c.opened_at = v_start AND c.currency = v_run_cur AND c.mrr_at_entry = v_entry);
        IF v_start IS NOT NULL THEN
            PERFORM billing.put_reported_risk(v_sub, v_run_cur, v_start, v_entry, v_closed, v_out, v_exit, v_vol);
        END IF;
    END LOOP;
END;
$$;
COMMENT ON FUNCTION billing.write_reported_risk(p_merchant uuid, p_subscriptions uuid[]) IS 'Derives the subscriptions'' reported cases (entry_reason renewal_declined) again from the renewal attempts their host reported, with their provider''s attempts at their cycles, their MRR lines and their status cases: a run of failed attempts with no approval between them, opened at its first failure while the subscription adds MRR and no status case is open. It closes recovered at the next approval; churned where its MRR ends (superseded by a prune, an undo, an upgrade or a move of currency); superseded where a status case opens; open while the subscription is live and its last attempt is at its current renewal; otherwise unknown at its last attempt, where its evidence ends. A case opened before the earliest attempt kept stands; a later one no longer derived is superseded at its opening. Display only.';

-- A change of what ends a run derives the subscription's again.
CREATE FUNCTION billing.subscriptions_track_reported_risk() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NOT billing.billing_restore_active(NEW.merchant_id) THEN
        PERFORM billing.write_reported_risk(NEW.merchant_id, ARRAY[NEW.id]);
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER trg_subscriptions_track_reported_risk AFTER UPDATE OF status, current_period_ends_at, ended_at, deleted_at ON billing.subscriptions
    FOR EACH ROW WHEN (ROW(OLD.status, OLD.current_period_ends_at, OLD.ended_at, OLD.deleted_at) IS DISTINCT FROM ROW(NEW.status, NEW.current_period_ends_at, NEW.ended_at, NEW.deleted_at))
    EXECUTE FUNCTION billing.subscriptions_track_reported_risk();

-- A status case is found among the status cases, and takes over from a
-- reported one.
CREATE OR REPLACE FUNCTION billing.settle_mrr(p_merchant uuid) RETURNS void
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
        -- Its status case: open, or closed at an end still ahead, which a
        -- change before that end reopens.
        SELECT * INTO v_case FROM billing.mrr_risk_cases
         WHERE merchant_id = p_merchant AND subscription_id = v_row.subscription_id AND entry_reason <> 'renewal_declined'
           AND (closed_at IS NULL OR closed_at > v_at)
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
            -- A case opens with the subscription's first reason, taking over
            -- from a run of renewal declines its host reported.
            IF v_case.id IS NULL THEN
                PERFORM billing.supersede_reported_risk(p_merchant, v_row.subscription_id, v_at);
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

-- Now: a reported case open at p_at is at risk for renewal_declined.
CREATE OR REPLACE FUNCTION billing.mrr_risk_now(p_merchant uuid, p_at timestamptz)
RETURNS TABLE(merchant_id uuid, subscription_id uuid, customer_id uuid, currency text, mrr bigint, reasons text[], since timestamptz)
LANGUAGE sql STABLE AS $$
SELECT m.merchant_id, m.subscription_id, m.customer_id, m.currency, m.mrr, r.reasons,
       COALESCE(least(CASE WHEN c.expiring THEN s.current_period_starts_at END, d.entered_at, rc.opened_at), m.risk_changed_at, s.started_at, s.first_seen_at)
  FROM billing.subscription_mrr m
  JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
  LEFT JOIN billing.money_settings ms ON ms.merchant_id = s.merchant_id AND ms.customer_id = s.customer_id AND ms.currency = m.currency
   AND s.collection_policy = 'engine' AND s.payment_method_id IS NULL AND s.rail IN ('nmi', 'stripe')
  LEFT JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
   AND pm.id = CASE WHEN s.collection_policy IN ('engine', 'nmi_schedule') THEN COALESCE(s.payment_method_id, ms.default_payment_method_id) END
  LEFT JOIN billing.customer_delinquency d ON d.merchant_id = m.merchant_id AND d.customer_id = m.customer_id AND d.currency = m.currency
   AND d.state = 'delinquent'
  LEFT JOIN billing.mrr_risk_cases rc ON rc.merchant_id = m.merchant_id AND rc.subscription_id = m.subscription_id
   AND rc.entry_reason = 'renewal_declined' AND rc.opened_at <= p_at AND (rc.closed_at IS NULL OR rc.closed_at > p_at)
 CROSS JOIN LATERAL (SELECT (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at
                            AND NOT (s.status = 'unverified' AND s.collection_policy IN ('nmi_schedule', 'provider')) AS expiring) c
 CROSS JOIN LATERAL (SELECT m.risk || CASE WHEN c.expiring THEN '{card_expiring}'::text[] ELSE '{}'::text[] END
                            || CASE WHEN rc.id IS NOT NULL THEN '{renewal_declined}'::text[] ELSE '{}'::text[] END
                            || CASE WHEN d.customer_id IS NOT NULL THEN '{delinquent}'::text[] ELSE '{}'::text[] END AS reasons) r
 WHERE m.merchant_id = p_merchant AND m.mrr > 0 AND (m.ends_at IS NULL OR m.ends_at > p_at) AND s.deleted_at IS NULL
   AND r.reasons <> '{}'
$$;
COMMENT ON FUNCTION billing.mrr_risk_now(p_merchant uuid, p_at timestamptz) IS 'The merchant''s subscriptions whose MRR is at risk at p_at, from state: status reasons (subscription_mrr.risk), renewal_declined (a reported case open at p_at), card_expiring (the card expires by the renewal its period end dates; an unverified provider-run subscription''s period end is its source''s claim and dates none) and delinquent; since is when the state reasons began (the delinquency''s entered_at, the current period''s start for the card, the reported case''s opening), else when the status reasons last changed.';

-- Every subscription's reported cases, derived once; the status cases that
-- renewal_declines opened are reported cases now, kept where derived again.
DO $$
DECLARE
    v record;
BEGIN
    FOR v IN SELECT x.merchant_id, array_agg(x.subscription_id) AS subs FROM (
                 SELECT r.merchant_id, r.subscription_id FROM billing.reported_attempts r WHERE r.kind = 'renewal'
                 UNION
                 SELECT c.merchant_id, c.subscription_id FROM billing.mrr_risk_cases c WHERE c.entry_reason = 'renewal_declined') x
              GROUP BY x.merchant_id LOOP
        PERFORM billing.write_reported_risk(v.merchant_id, v.subs);
    END LOOP;
END;
$$;

-- The restore guard no longer lists renewal_declines.
CREATE OR REPLACE FUNCTION billing.guard_billing_restore_receipt() RETURNS trigger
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
                  'psp_refresh_watermarks',
                  'psps',
                  'rebill_cycles',
                  'reconciliation_findings',
                  'reported_attempts',
                  'reconciliation_state',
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
