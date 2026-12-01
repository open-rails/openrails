-- A provider-run subscription's MRR is what its provider charges: the terms a
-- read of the provider states (amount, currency, cycle), else its mapped
-- catalog price. Terms that differ from that price are an operator's
-- finding (catalog.price.mismatch), never a silent correction.

ALTER TABLE billing.subscriptions
    ADD COLUMN provider_amount bigint,
    ADD COLUMN provider_currency text,
    ADD COLUMN provider_interval_months integer,
    ADD COLUMN provider_interval_hours integer,
    ADD CONSTRAINT subscriptions_provider_terms_check CHECK (CASE
        WHEN provider_amount IS NULL THEN provider_currency IS NULL AND provider_interval_months IS NULL AND provider_interval_hours IS NULL
        ELSE provider_amount >= 0 AND provider_currency IS NOT NULL AND (provider_interval_months IS NULL) <> (provider_interval_hours IS NULL)
             AND COALESCE(provider_interval_months BETWEEN 1 AND 1200, true) AND COALESCE(provider_interval_hours > 0, true) END);
COMMENT ON COLUMN billing.subscriptions.provider_amount IS 'What the provider charges each cycle for all its seats, in provider_currency''s native units, as a read of the provider states it; NULL when no read stated terms (its price then values it). Set with provider_currency and one interval.';
COMMENT ON COLUMN billing.subscriptions.provider_currency IS 'The currency of provider_amount.';
COMMENT ON COLUMN billing.subscriptions.provider_interval_months IS 'The provider''s cycle in calendar months; exactly one of the two intervals is set with provider_amount.';
COMMENT ON COLUMN billing.subscriptions.provider_interval_hours IS 'The provider''s cycle in hours (a day count times 24).';

COMMENT ON TABLE billing.subscription_mrr IS 'What each subscription adds to MRR, kept by trg_subscriptions_track_mrr for every writer: its provider''s stated terms (billing.terms_mrr), else its price''s MRR for its seats (billing.price_mrr), while it is live or canceled with its end ahead; a pending subscription, a trial and an ended one add 0. A cancellation at period end keeps its level and sets ends_at: its MRR is the level until then. The recorded_ columns are what the movements last counted; a row that differs (dirty) is settled at commit.';

-- A cycle as one comparable value: calendar months, the named hour cadences
-- as their months (as billing.price_mrr counts them), else hours.
CREATE FUNCTION billing.cadence(p_months integer, p_hours integer) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT CASE WHEN p_months > 0 THEN p_months || 'M'
            WHEN p_hours IN (720, 2160, 4320, 8760) THEN (CASE p_hours WHEN 720 THEN 1 WHEN 2160 THEN 3 WHEN 4320 THEN 6 ELSE 12 END) || 'M'
            WHEN p_hours > 0 THEN p_hours || 'H' END
$$;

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

CREATE OR REPLACE FUNCTION billing.subscriptions_track_mrr() RETURNS trigger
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
        WHEN TG_OP = 'INSERT' AND NEW.started_at IS NULL THEN 'opening'
        WHEN TG_OP = 'INSERT' THEN 'subscribed'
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
DROP TRIGGER trg_subscriptions_track_mrr ON billing.subscriptions;
CREATE TRIGGER trg_subscriptions_track_mrr AFTER INSERT OR UPDATE OF status, price_id, product_id, quantity, started_at, ended_at, current_period_starts_at,
    current_period_ends_at, deleted_at, cancel_type, last_seen_at, provider_amount, provider_currency, provider_interval_months, provider_interval_hours
    ON billing.subscriptions FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_track_mrr();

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
        -- first period (or before any) is in its trial: one whose start or
        -- period start no source recorded was paid for.
        IF v_live AND v_price.trial_duration_hours IS NOT NULL AND s.started_at IS NOT NULL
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

CREATE OR REPLACE FUNCTION billing.write_mrr_history(p_merchant uuid, p_as_of timestamptz) RETURNS void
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
               s.price_id AS sub_price, COALESCE(s.quantity, 1) AS sub_quantity, s.cancel_type, s.started_at IS NULL AS opening,
               s.provider_amount AS terms_amount, s.provider_currency AS terms_currency, s.provider_interval_months AS terms_months,
               s.provider_interval_hours AS terms_hours,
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
        -- Entering (opening where its start is unknown), changing, or
        -- leaving one product and entering another.
        SELECT s.customer_id, s.at, s.subscription_id, s.currency, s.product_id, s.price_id, 0::bigint AS mrr_before, s.mrr AS mrr_after,
               CASE WHEN pd.opening THEN 'opening' ELSE 'subscribed' END AS cause
          FROM step s JOIN paid pd ON pd.subscription_id = s.subscription_id WHERE s.n = 1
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
           CASE WHEN c.cause = 'opening' THEN 'opening'
                WHEN a.kind <> 'new' OR a.active - a.logo > 0 THEN a.kind
                WHEN billing.paid_before(p_merchant, a.customer_id, a.at, mv.subscriptions) THEN 'reactivation'
                ELSE 'new' END,
           a.delta, a.before, a.after, a.logo,
           (a.active > 0)::integer - (a.active - a.logo > 0)::integer, COALESCE(a.prior_first, a.at), c.cause,
           CASE WHEN a.kind = 'churn' AND c.cause <> 'opening' THEN c.cause IN ('canceled', 'merchant_canceled') END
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
