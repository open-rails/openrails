-- A history restated after a scheduled end has passed (a provider's start
-- or a later book filling a start or price) ran past that end and ended the
-- subscription a second time, driving the customer's level below none. A
-- passed scheduled end is a fact: the history runs to it, as to a live change.
CREATE OR REPLACE FUNCTION billing.restate_mrr_history(p_merchant uuid, p_subscriptions uuid[], p_as_of timestamptz) RETURNS void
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
