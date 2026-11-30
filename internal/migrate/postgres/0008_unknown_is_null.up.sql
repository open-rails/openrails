-- What no source recorded is NULL, never a placeholder date. The evidence
-- that bounds it is its own column: first_seen_at (it had begun by then) and
-- last_seen_at (it was live until at least then).

-- The MRR trigger and the marker trigger name the markers: they go first.
DROP TRIGGER trg_subscriptions_track_mrr ON billing.subscriptions;
DROP TRIGGER trg_subscriptions_unknowns_stated ON billing.subscriptions;
DROP FUNCTION billing.subscriptions_unknowns_stated();

ALTER TABLE billing.subscriptions ALTER COLUMN started_at DROP NOT NULL,
    ADD COLUMN first_seen_at timestamptz,
    ADD COLUMN last_seen_at timestamptz;

-- Each placeholder moves into its bound, or goes: a derived period start is
-- no evidence (a first period's start is the subscription's own).
UPDATE billing.subscriptions SET current_period_starts_at = NULL, lifecycle_rev = lifecycle_rev + 1
 WHERE NOT period_start_known AND current_period_starts_at IS NOT NULL
   AND NOT (start_known AND current_period_starts_at = started_at);
UPDATE billing.subscriptions SET last_seen_at = ended_at, ended_at = NULL, lifecycle_rev = lifecycle_rev + 1
 WHERE NOT end_known;
UPDATE billing.subscriptions SET first_seen_at = started_at, started_at = NULL
 WHERE NOT start_known;

DROP INDEX billing.subscriptions_unknown_terms_idx;
ALTER TABLE billing.subscriptions DROP COLUMN start_known, DROP COLUMN period_start_known, DROP COLUMN end_known,
    ADD CONSTRAINT subscriptions_first_seen_check CHECK ((started_at IS NULL) = (first_seen_at IS NOT NULL)),
    ADD CONSTRAINT subscriptions_last_seen_check CHECK (last_seen_at IS NULL OR status = 'canceled' AND ended_at IS NULL);
COMMENT ON COLUMN billing.subscriptions.started_at IS 'When it began; NULL when no source recorded it (first_seen_at then bounds it). Its provider''s record or a later book fills it in.';
COMMENT ON COLUMN billing.subscriptions.first_seen_at IS 'Set exactly when started_at is NULL: the earliest evidence OpenRails holds that it had begun (a recorded charge of it, its cancel decision, its end, else its import''s as_of). Readers of when it is known to exist take COALESCE(started_at, first_seen_at); nothing reads it as the start. Its MRR opens there.';
COMMENT ON COLUMN billing.subscriptions.current_period_starts_at IS 'When the current period began; NULL with current_period_ends_at set when no source recorded it (an import knows the paid-through, not the paid cycle''s start). Its cycle is its price''s.';
COMMENT ON COLUMN billing.subscriptions.ended_at IS 'When it ended or ends; NULL on a canceled row whose source recorded that it ended, not when (last_seen_at then bounds it).';
COMMENT ON COLUMN billing.subscriptions.last_seen_at IS 'Set exactly when a canceled row''s end is unknown: the latest evidence OpenRails holds that it was live (a charge attempt of it, its cancel decision, else when it was first seen). It grants nothing and adds no MRR or churn until its provider''s record or a later book dates the end.';

-- The subscriptions still waiting for their price or start, by PSP.
CREATE INDEX subscriptions_unknown_terms_idx ON billing.subscriptions (merchant_id, psp_id, started_at)
    WHERE deleted_at IS NULL AND (price_id IS NULL OR started_at IS NULL);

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
CREATE TRIGGER trg_subscriptions_bounds_stated BEFORE UPDATE OF started_at, ended_at, status ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_bounds_stated();

-- An unknown start is opening MRR, never new: a movement of its own kind,
-- dated at its evidence, outside new MRR and subscriber gains.
ALTER TABLE billing.mrr_movements DROP CONSTRAINT mrr_movements_kind_check,
    ADD CONSTRAINT mrr_movements_kind_check CHECK (kind IN ('new', 'expansion', 'contraction', 'churn', 'reactivation', 'correction', 'opening')),
    DROP CONSTRAINT mrr_movements_cause_check,
    ADD CONSTRAINT mrr_movements_cause_check CHECK (cause IN ('subscribed', 'resumed', 'renewed', 'price_change', 'seat_change', 'canceled', 'merchant_canceled', 'expired', 'chargeback', 'upgrade', 'prune', 'undo', 'unknown', 'opening'));
ALTER TABLE billing.mrr_movement_lines DROP CONSTRAINT mrr_movement_lines_cause_check,
    ADD CONSTRAINT mrr_movement_lines_cause_check CHECK (cause IN ('subscribed', 'resumed', 'renewed', 'price_change', 'seat_change', 'canceled', 'merchant_canceled', 'expired', 'chargeback', 'upgrade', 'prune', 'undo', 'unknown', 'opening'));
ALTER TABLE billing.subscription_mrr DROP CONSTRAINT subscription_mrr_cause_check,
    ADD CONSTRAINT subscription_mrr_cause_check CHECK (cause IN ('subscribed', 'resumed', 'renewed', 'price_change', 'seat_change', 'canceled', 'merchant_canceled', 'expired', 'chargeback', 'upgrade', 'prune', 'undo', 'unknown', 'opening'));
COMMENT ON TABLE billing.mrr_movements IS 'One change of a customer''s MRR in one currency: new (first MRR), reactivation (MRR again after none), expansion, contraction, churn (to none; voluntary for a customer''s or merchant''s cancel), correction (a prune or an undo) or opening (MRR of a subscription whose start no source recorded, from its earliest evidence: the record opens there, the business did not change). Written at the commit of the transaction that made it, or by an import at the instants of its subscriptions'' history (imported); a scheduled one (a cancellation at period end) is dated at the end and counts once that instant passes. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.mrr_movements.cohort_at IS 'When the customer first had MRR in the currency in the record: its cohort, unknown when its movements include an opening.';

CREATE OR REPLACE FUNCTION billing.refresh_subscription_mrr(s billing.subscriptions, p_at timestamptz, p_cause text) RETURNS void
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
    IF s.deleted_at IS NULL THEN
        IF s.status = 'canceled' THEN
            -- A cancellation at period end contributes until it ends (an older
            -- one recorded no end); a subscription replaced by its upgrade
            -- leaves at once.
            v_ends := COALESCE(s.ended_at, s.current_period_ends_at);
            v_live := s.cancel_type IS DISTINCT FROM 'upgrade' AND COALESCE(v_ends > p_at, false);
        ELSE
            v_live := s.status IN ('active', 'past_due', 'awaiting_method', 'unverified');
        END IF;
        -- A trial contributes from its conversion: the first renewal of a
        -- price with a trial phase. Only a subscription known to be in its
        -- first period (or before any) is in its trial: one whose start or
        -- period start no source recorded was paid for.
        IF v_live AND v_price.trial_duration_hours IS NOT NULL AND s.started_at IS NOT NULL
           AND (s.current_period_starts_at IS NULL AND s.current_period_ends_at IS NULL OR s.current_period_starts_at <= s.started_at) THEN
            v_live := false;
        END IF;
    END IF;
    IF v_live THEN
        v_level := billing.price_mrr(v_price, s.quantity);
    ELSE
        v_ends := NULL;
    END IF;
    v_risk := billing.subscription_risk(s, v_level, COALESCE(v_prev.risk, '{}'));
    v_currency := v_price.currency;
    v_product := s.product_id;
    v_price_id := s.price_id;
    v_contributes := v_live;
    -- An end that has come is history: until the subscription adds MRR again
    -- its row keeps what it added and when that ended, which a settlement
    -- dated before the end writes again.
    IF NOT v_live AND v_prev.ends_at <= p_at THEN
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

CREATE OR REPLACE FUNCTION billing.subscriptions_track_mrr() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NEW.price_id IS NULL OR NEW.last_seen_at IS NOT NULL OR TG_OP = 'UPDATE' AND ROW(OLD.status, OLD.price_id, OLD.product_id, OLD.quantity, OLD.ended_at,
            OLD.current_period_starts_at, OLD.current_period_ends_at, OLD.deleted_at, OLD.cancel_type, OLD.started_at, OLD.last_seen_at)
        IS NOT DISTINCT FROM ROW(NEW.status, NEW.price_id, NEW.product_id, NEW.quantity, NEW.ended_at,
            NEW.current_period_starts_at, NEW.current_period_ends_at, NEW.deleted_at, NEW.cancel_type, NEW.started_at, NEW.last_seen_at) THEN
        RETURN NULL;
    END IF;
    IF billing.billing_restore_active(NEW.merchant_id) THEN
        RETURN NULL;
    END IF;
    PERFORM billing.refresh_subscription_mrr(NEW, NEW.updated_at, CASE
        WHEN current_setting('openrails.mrr_cause', true) = 'undo' THEN 'undo'
        WHEN TG_OP = 'UPDATE' AND OLD.deleted_at IS DISTINCT FROM NEW.deleted_at THEN CASE WHEN NEW.deleted_at IS NULL THEN 'undo' ELSE 'prune' END
        WHEN NEW.status = 'canceled' THEN billing.mrr_cancel_cause(NEW.cancel_type)
        WHEN TG_OP = 'INSERT' AND NEW.started_at IS NULL THEN 'opening'
        WHEN TG_OP = 'INSERT' THEN 'subscribed'
        WHEN OLD.price_id IS DISTINCT FROM NEW.price_id THEN 'price_change'
        WHEN OLD.quantity IS DISTINCT FROM NEW.quantity THEN 'seat_change'
        WHEN OLD.status = 'canceled' THEN 'resumed'
        WHEN OLD.status = 'pending' THEN 'subscribed'
        ELSE 'renewed'
    END);
    RETURN NULL;
END;
$$;

CREATE TRIGGER trg_subscriptions_track_mrr AFTER INSERT OR UPDATE OF status, price_id, product_id, quantity, started_at, ended_at, current_period_starts_at, current_period_ends_at, deleted_at, cancel_type, last_seen_at ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_track_mrr();

CREATE OR REPLACE FUNCTION billing.settle_customer_mrr(p_merchant uuid, p_customer uuid) RETURNS void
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
                WHEN v_cause = 'opening' THEN 'opening'
                WHEN v_before = 0 THEN CASE WHEN v_first IS NULL THEN 'new' ELSE 'reactivation' END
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

CREATE OR REPLACE FUNCTION billing.mrr_risk_now(p_merchant uuid, p_at timestamptz)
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
 CROSS JOIN LATERAL (SELECT (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at AS expiring) c
 CROSS JOIN LATERAL (SELECT m.risk || CASE WHEN c.expiring THEN '{card_expiring}'::text[] ELSE '{}'::text[] END
                            || CASE WHEN d.customer_id IS NOT NULL THEN '{delinquent}'::text[] ELSE '{}'::text[] END AS reasons) r
 WHERE m.merchant_id = p_merchant AND m.mrr > 0 AND (m.ends_at IS NULL OR m.ends_at > p_at) AND s.deleted_at IS NULL
   AND r.reasons <> '{}'
$$;

CREATE OR REPLACE FUNCTION billing.write_mrr_history(p_merchant uuid, p_as_of timestamptz) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' SET enable_seqscan TO off SET plan_cache_mode TO force_custom_plan AS $$
BEGIN
    ANALYZE mrr_history_input;
    DELETE FROM mrr_history_lines;
    DELETE FROM mrr_history_movements;

    -- The subscriptions named: their segments, each from the bill that began
    -- it, on what it then billed.
    INSERT INTO mrr_history_lines (customer_id, at, subscription_id, currency, product_id, price_id, mrr_before, mrr_after, cause)
    WITH span AS (
        SELECT i.customer_id, i.subscription_id, i.cutoff, i.currency AS cut_currency, i.product_id AS cut_product, i.price_id AS cut_price, i.mrr AS cut_mrr,
               s.price_id AS sub_price, COALESCE(s.quantity, 1) AS sub_quantity, s.cancel_type, s.started_at IS NULL AS opening,
               -- A start no source recorded opens at the earliest evidence:
               -- its first paid bill, else its first_seen_at. No trial.
               CASE WHEN s.started_at IS NULL THEN least(s.first_seen_at,
                        (SELECT min(b.period_starts_at) FROM billing.invoices b WHERE b.merchant_id = p_merchant AND b.subscription_id = s.id
                            AND b.origin = 'subscription' AND b.status = 'complete'))
                    WHEN p.trial_duration_hours IS NOT NULL THEN s.started_at + make_interval(hours => p.trial_duration_hours) ELSE s.started_at END AS starts,
               CASE WHEN i.mrr = 0 AND i.ends <= i.cutoff THEN i.ends END AS ends
          FROM mrr_history_input i
          JOIN billing.subscriptions s ON s.merchant_id = p_merchant AND s.id = i.subscription_id
          JOIN billing.prices p ON p.merchant_id = p_merchant AND p.id = s.price_id
         WHERE i.merchant_id = p_merchant
    ),
    paid AS (
        -- Added MRR at its cutoff, or ended by then after it began.
        SELECT sp.*, CASE WHEN sp.cut_mrr > 0 THEN least(sp.starts, sp.cutoff) ELSE sp.starts END AS since
          FROM span sp
         WHERE sp.cut_mrr > 0 OR sp.ends > sp.starts
    ),
    bills AS (
        SELECT pd.subscription_id, inv.period_starts_at AS at, l.price_id, COALESCE(l.quantity, 1) AS quantity,
               row_number() OVER (PARTITION BY pd.subscription_id ORDER BY inv.period_starts_at, inv.id) AS n
          FROM paid pd
          JOIN billing.invoices inv ON inv.merchant_id = p_merchant AND inv.subscription_id = pd.subscription_id AND inv.origin = 'subscription'
           AND inv.status = 'complete' AND inv.period_starts_at <= pd.cutoff AND (pd.ends IS NULL OR inv.period_starts_at < pd.ends)
         CROSS JOIN LATERAL (SELECT l.price_id, l.quantity FROM billing.invoice_lines l
                              WHERE l.merchant_id = p_merchant AND l.invoice_id = inv.id AND l.price_id IS NOT NULL
                              ORDER BY l.position LIMIT 1) l
    ),
    terms AS (
        SELECT b.*, lag(b.price_id) OVER w AS prev_price, lag(b.quantity) OVER w AS prev_quantity
          FROM bills b WINDOW w AS (PARTITION BY b.subscription_id ORDER BY b.n)
    ),
    segment AS (
        -- From its start on its first bill's terms (its own without one),
        -- then at each bill that changed them.
        SELECT pd.subscription_id, pd.since AS at, 0 AS ord, COALESCE(t.price_id, pd.sub_price) AS price_id, COALESCE(t.quantity, pd.sub_quantity) AS quantity
          FROM paid pd LEFT JOIN terms t ON t.subscription_id = pd.subscription_id AND t.n = 1
        UNION ALL
        SELECT t.subscription_id, greatest(t.at, pd.since), t.n, t.price_id, t.quantity
          FROM terms t JOIN paid pd ON pd.subscription_id = t.subscription_id
         WHERE t.n > 1 AND (t.price_id, t.quantity) IS DISTINCT FROM (t.prev_price, t.prev_quantity)
    ),
    valued AS (
        -- What each segment added; the last, of one that added MRR at its
        -- cutoff, is what it added then.
        SELECT pd.customer_id, g.subscription_id, g.at, g.ord,
               CASE WHEN g.last AND pd.cut_mrr > 0 THEN pd.cut_currency ELSE pr.currency END AS currency,
               CASE WHEN g.last AND pd.cut_mrr > 0 THEN pd.cut_product ELSE pr.product_id END AS product_id,
               CASE WHEN g.last AND pd.cut_mrr > 0 THEN pd.cut_price ELSE g.price_id END AS price_id,
               CASE WHEN g.last AND pd.cut_mrr > 0 THEN pd.cut_mrr ELSE billing.price_mrr(pr, g.quantity) END AS mrr,
               g.price_id AS billed_price
          FROM (SELECT g.*, row_number() OVER (PARTITION BY g.subscription_id ORDER BY g.at DESC, g.ord DESC) = 1 AS last FROM segment g) g
          JOIN paid pd ON pd.subscription_id = g.subscription_id
          JOIN billing.prices pr ON pr.merchant_id = p_merchant AND pr.id = g.price_id
    ),
    step AS (
        SELECT v.*, lag(v.currency) OVER w AS prev_currency, lag(v.product_id) OVER w AS prev_product, lag(v.price_id) OVER w AS prev_price,
               lag(v.billed_price) OVER w AS prev_billed, lag(v.mrr) OVER w AS prev_mrr, row_number() OVER w AS n,
               count(*) OVER (PARTITION BY v.subscription_id) AS steps
          FROM valued v WINDOW w AS (PARTITION BY v.subscription_id ORDER BY v.at, v.ord)
    ),
    lines AS (
        -- Entering (opening where its start is unknown), changing, or
        -- leaving one product and entering another.
        SELECT s.customer_id, s.at, s.subscription_id, s.currency, s.product_id, s.price_id, 0::bigint AS mrr_before, s.mrr AS mrr_after,
               CASE WHEN pd.opening THEN 'opening' ELSE 'subscribed' END AS cause
          FROM step s JOIN paid pd ON pd.subscription_id = s.subscription_id WHERE s.n = 1
        UNION ALL
        SELECT s.customer_id, s.at, s.subscription_id, s.currency, s.product_id, s.price_id, s.prev_mrr, s.mrr,
               CASE WHEN s.billed_price IS DISTINCT FROM s.prev_billed THEN 'price_change' ELSE 'seat_change' END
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
    )
    SELECT uuidv7(), a.customer_id, a.currency, a.at, CASE WHEN c.cause = 'opening' THEN 'opening' ELSE a.kind END, a.delta, a.before, a.after, a.logo,
           (a.active > 0)::integer - (a.active - a.logo > 0)::integer, COALESCE(a.prior_first, a.at), c.cause,
           CASE WHEN a.kind = 'churn' AND c.cause <> 'opening' THEN c.cause IN ('canceled', 'merchant_canceled') END
      FROM active a
      JOIN cause c ON c.customer_id = a.customer_id AND c.currency = a.currency AND c.at = a.at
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

-- An imported comp or a period whose start no source recorded: starts_at
-- NULL, first_seen_at the evidence. Termination events keep their instant.
ALTER TABLE billing.grants ALTER COLUMN starts_at DROP NOT NULL,
    ADD COLUMN first_seen_at timestamptz;
ALTER TABLE billing.grants DISABLE TRIGGER immutable_grants;
UPDATE billing.grants SET first_seen_at = starts_at, starts_at = NULL WHERE NOT start_known;
ALTER TABLE billing.grants ENABLE TRIGGER immutable_grants;
ALTER TABLE billing.grants DROP COLUMN start_known,
    ADD CONSTRAINT grants_first_seen_check CHECK (CASE WHEN event = 'grant' THEN (starts_at IS NULL) = (first_seen_at IS NOT NULL)
        ELSE starts_at IS NOT NULL AND first_seen_at IS NULL END),
    DROP CONSTRAINT grants_valid_window_check,
    ADD CONSTRAINT grants_valid_window_check CHECK (ends_at IS NULL OR COALESCE(starts_at, first_seen_at) < ends_at);
COMMENT ON COLUMN billing.grants.starts_at IS 'A grant''s start, NULL when no source recorded it (first_seen_at then bounds it); a revoke, expire or supersede event''s valid-time instant.';
COMMENT ON COLUMN billing.grants.first_seen_at IS 'Set exactly when a grant''s start is unknown: the earliest evidence it was held (an imported comp''s first as_of, a period''s import as_of). Its window is known held from there; nothing reads it as the start.';
DROP INDEX billing.grants_access_once_key;
CREATE UNIQUE INDEX grants_access_once_key ON billing.grants (merchant_id, customer_id, product_id, source_type, source_id, starts_at) NULLS NOT DISTINCT
    WHERE kind = 'access' AND event = 'grant' AND source_type <> 'grace' AND import_root_id IS NULL;

COMMENT ON COLUMN billing.product_access.starts_at IS 'When the window is known held from: its grant''s start, or for a grant whose start no source recorded, its grant''s first_seen_at. Readers of the start itself read the grant.';
