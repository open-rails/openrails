-- A database imported before 0008 kept its placeholders: 0008 moved them
-- into the bounds, its MRR history still books those starts as new, and its
-- access windows still open at derived period starts. This restates them
-- from the evidence, per merchant; running it again changes nothing.
CREATE FUNCTION billing.restate_unknown_starts(p_merchant uuid) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    v_subscriptions uuid[];
BEGIN
    -- A start no source recorded: bounded by its earliest evidence, a paid
    -- bill of it, its cancel or end, else when OpenRails recorded it
    -- unknown. A paid-through and the cycle before it are no evidence.
    UPDATE billing.subscriptions s SET first_seen_at = e.at
      FROM (SELECT x.id, LEAST(
                (SELECT min(b.period_starts_at) FROM billing.invoices b
                  WHERE b.merchant_id = x.merchant_id AND b.subscription_id = x.id AND b.origin = 'subscription' AND b.status = 'complete'),
                x.canceled_at, x.ended_at, x.last_seen_at,
                COALESCE((SELECT min(f.created_at) FROM billing.reconciliation_findings f
                           WHERE f.merchant_id = x.merchant_id AND f.finding_type = 'life.import.start_unknown'
                             AND f.subject_key = 'subscription:' || x.id::text), x.first_seen_at)) AS at
              FROM billing.subscriptions x
             WHERE x.merchant_id = p_merchant AND x.started_at IS NULL) e
     WHERE s.merchant_id = p_merchant AND s.id = e.id AND s.first_seen_at IS DISTINCT FROM e.at;

    -- An end no source dated: bounded by its latest evidence, a paid bill of
    -- it, its cancel, else when it is known to exist from.
    UPDATE billing.subscriptions s SET last_seen_at = e.at
      FROM (SELECT x.id, GREATEST(
                (SELECT max(b.period_starts_at) FROM billing.invoices b
                  WHERE b.merchant_id = x.merchant_id AND b.subscription_id = x.id AND b.origin = 'subscription' AND b.status = 'complete'),
                x.canceled_at, COALESCE(x.started_at, x.first_seen_at)) AS at
              FROM billing.subscriptions x
             WHERE x.merchant_id = p_merchant AND x.last_seen_at IS NOT NULL) e
     WHERE s.merchant_id = p_merchant AND s.id = e.id AND e.at IS NOT NULL AND s.last_seen_at IS DISTINCT FROM e.at;

    -- A current period whose start no source recorded: its grant held a
    -- derived start. It becomes unknown, held from when it was recorded,
    -- and its window opens there.
    ALTER TABLE billing.grants DISABLE TRIGGER immutable_grants;
    UPDATE billing.grants g SET starts_at = NULL, first_seen_at = g.created_at
      FROM billing.subscriptions s
     WHERE s.merchant_id = p_merchant AND s.current_period_starts_at IS NULL AND s.current_period_ends_at IS NOT NULL
       AND g.merchant_id = p_merchant AND g.customer_id = s.customer_id AND g.kind = 'access' AND g.event = 'grant'
       AND g.source_type = 'subscription' AND g.source_id = s.id::text
       AND g.starts_at IS NOT NULL AND g.ends_at = s.current_period_ends_at AND g.created_at < g.ends_at;
    ALTER TABLE billing.grants ENABLE TRIGGER immutable_grants;
    UPDATE billing.product_access pa SET starts_at = g.first_seen_at, updated_at = now()
      FROM billing.grants g
     WHERE pa.merchant_id = p_merchant AND pa.deleted_at IS NULL
       AND g.merchant_id = p_merchant AND g.customer_id = pa.customer_id AND g.id = pa.grant_id
       AND g.starts_at IS NULL AND pa.starts_at < g.first_seen_at
       AND (pa.ends_at IS NULL OR g.first_seen_at < pa.ends_at);

    -- Their MRR opens at the bound, never new.
    SELECT array_agg(s.id ORDER BY s.id) INTO v_subscriptions
      FROM billing.subscriptions s
     WHERE s.merchant_id = p_merchant AND s.started_at IS NULL AND s.price_id IS NOT NULL AND s.deleted_at IS NULL;
    IF v_subscriptions IS NOT NULL THEN
        PERFORM billing.restate_mrr_history(p_merchant, v_subscriptions, now());
    END IF;
END;
$$;
COMMENT ON FUNCTION billing.restate_unknown_starts(p_merchant uuid) IS 'Restates one merchant''s unknown starts and ends from the evidence: first_seen_at and last_seen_at recomputed, a current period''s derived grant start made unknown (its window opening when it was recorded), and the MRR history of every subscription of unknown start written again so it opens at its bound. Idempotent.';

SELECT billing.restate_unknown_starts(m.id) FROM billing.merchants m ORDER BY m.id;
