-- A customer's MRR from none (in every currency) is new only when it never
-- paid for an earlier subscription; otherwise it is a reactivation, whether
-- or not that subscription's end is known. Nothing about the earlier
-- subscription is decided: its end stays unknown and moves nothing. A first
-- MRR in one currency while another has MRR stays new.

-- Whether the customer paid for a subscription begun before p_at, other
-- than p_moving: a receipt, an approved charge, or the approved checkout its
-- source recorded at its start on its PSP (a checkout names no subscription).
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
            OR EXISTS (SELECT 1 FROM billing.payment_attempts a WHERE a.merchant_id = p_merchant AND a.subscription_id = s.id AND a.outcome = 'approved')
            OR EXISTS (SELECT 1 FROM billing.reported_attempts r WHERE r.merchant_id = p_merchant AND r.subscription_id = s.id AND r.outcome = 'approved')
            OR EXISTS (SELECT 1 FROM billing.reported_attempts r WHERE r.merchant_id = p_merchant AND r.kind = 'checkout' AND r.reported_at = s.started_at
                       AND r.customer_id = s.customer_id AND r.psp_id = s.psp_id AND r.outcome = 'approved'))
)
$$;
COMMENT ON FUNCTION billing.paid_before(uuid, uuid, timestamptz, uuid[]) IS 'Whether the customer paid for a subscription begun before p_at other than p_moving (a receipt, an approved charge, or the approved checkout its source recorded at its start): a movement from none is then a reactivation, not new.';

COMMENT ON TABLE billing.mrr_movements IS 'One change of a customer''s MRR in one currency: new (from none, never having paid for a subscription before, or a first MRR in this currency while another has MRR), reactivation (from none after MRR in it, or, with no MRR in any currency, after paying for an earlier subscription whatever its end), expansion, contraction, churn (to none; voluntary for a customer''s or merchant''s cancel), correction (a prune or an undo) or opening (MRR of a subscription whose start no source recorded, from its earliest evidence: the record opens there, the business did not change). Written at the commit of the transaction that made it, or by an import at the instants of its subscriptions'' history (imported); a scheduled one (a cancellation at period end) is dated at the end and counts once that instant passes. Retention: permanent, never pruned.';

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
        -- What each segment added: a bill what it paid, else its price's;
        -- the last, of one that added MRR at its cutoff, what it added then.
        SELECT pd.customer_id, g.subscription_id, g.at, g.ord,
               CASE WHEN g.last AND pd.cut_mrr > 0 THEN pd.cut_currency ELSE pr.currency END AS currency,
               CASE WHEN g.last AND pd.cut_mrr > 0 THEN pd.cut_product ELSE pr.product_id END AS product_id,
               CASE WHEN g.last AND pd.cut_mrr > 0 THEN pd.cut_price ELSE g.price_id END AS price_id,
               CASE WHEN g.last AND pd.cut_mrr > 0 THEN pd.cut_mrr ELSE COALESCE(g.billed, billing.price_mrr(pr, g.quantity)) END AS mrr,
               g.price_id AS billed_price, g.quantity
          FROM (SELECT g.*, row_number() OVER (PARTITION BY g.subscription_id ORDER BY g.at DESC, g.ord DESC) = 1 AS last FROM segment g) g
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
