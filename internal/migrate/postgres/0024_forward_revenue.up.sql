-- Committed MRR joins each cancel decision to its subscription's movement
-- lines, and churn per PSP reads each line's subscription, movement and
-- cause: the lines' instant index covers them, so every read of the lines
-- stays one index-only range scan.
DROP INDEX billing.mrr_movement_lines_occurred_at_idx;
CREATE INDEX mrr_movement_lines_occurred_at_idx ON billing.mrr_movement_lines (merchant_id, occurred_at)
    INCLUDE (currency, product_id, delta, subscriber_delta, subscription_id, movement_id, cause, id);

-- A saved dashboard nobody customised takes the overview's new top row: the
-- expected renewal revenue first, voluntary and involuntary churn for the one
-- churn rate, no MRR tile. A layout is the default's when no one added a
-- widget (no widget-… id) and its MRR and churn tiles, first and unedited,
-- are the default's; any other layout is left as saved. Tiles take the
-- default's slots in their order, four to a row of three units, the forecast
-- two; what lay below them moves by the change in their height.
WITH derived AS (
    SELECT c.merchant_id
    FROM billing.dashboard_configs c
    WHERE jsonb_typeof(c.layout) = 'array'
      AND c.layout -> 0 ->> 'id' = 'kpi-mrr'
      AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(c.layout) w
                       WHERE w ->> 'id' LIKE 'widget-%' OR w ->> 'id' = 'kpi-expected-renewals')
      AND EXISTS (SELECT 1 FROM jsonb_array_elements(c.layout) w
                   WHERE w ->> 'id' = 'kpi-mrr' AND w ->> 'title' = 'MRR' AND w ->> 'viz' = 'kpi' AND NOT (w ->> 'fixed_range')::boolean
                     AND jsonb_strip_nulls(w -> 'query') = '{"measures": ["mrr"], "grain": "", "range": {"last": "30d"}, "compare": "previous_period"}')
      AND EXISTS (SELECT 1 FROM jsonb_array_elements(c.layout) w
                   WHERE w ->> 'id' = 'kpi-churn-rate' AND w ->> 'title' = 'Churn rate' AND w ->> 'viz' = 'kpi' AND NOT (w ->> 'fixed_range')::boolean
                     AND jsonb_strip_nulls(w -> 'query') = '{"measures": ["subscriber_churn_rate"], "grain": "", "range": {"last": "30d"}, "compare": "previous_period"}')
), widgets AS (
    SELECT c.merchant_id, w.position, r.part, r.widget, r.widget ->> 'id' LIKE 'kpi-%' AS tile,
           CASE r.widget ->> 'id' WHEN 'kpi-expected-renewals' THEN 2 ELSE 1 END AS slots
    FROM billing.dashboard_configs c
    JOIN derived d ON d.merchant_id = c.merchant_id
    CROSS JOIN LATERAL jsonb_array_elements(c.layout) WITH ORDINALITY AS w(widget, position)
    CROSS JOIN LATERAL (
        SELECT 1 AS part, '{"id": "kpi-expected-renewals", "title": "Expected renewal revenue, next 30 days", "viz": "forecast",
            "query": {"measures": ["expected_renewal_revenue", "mrr", "cmrr", "renewals_due", "expected_cancel_rate", "expected_rebill_rate"],
                "by": null, "grain": "", "range": {"next": "30d"}, "filters": null, "order": null, "limit": null, "compare": ""},
            "grid": {"x": 0, "y": 0, "w": 6, "h": 3}, "fixed_range": true}'::jsonb AS widget
         WHERE w.widget ->> 'id' = 'kpi-mrr'
        UNION ALL
        SELECT 1, '{"id": "kpi-voluntary-churn", "title": "Voluntary churn", "viz": "kpi",
            "query": {"measures": ["subscriber_churn_rate"], "by": null, "grain": "", "range": {"last": "30d"}, "filters": {"churn_type": ["voluntary"]},
                "order": null, "limit": null, "compare": "previous_period"},
            "grid": {"x": 0, "y": 0, "w": 3, "h": 3}, "fixed_range": false}'::jsonb
         WHERE w.widget ->> 'id' = 'kpi-churn-rate'
        UNION ALL
        SELECT 2, '{"id": "kpi-involuntary-churn", "title": "Involuntary churn", "viz": "kpi",
            "query": {"measures": ["subscriber_churn_rate"], "by": null, "grain": "", "range": {"last": "30d"}, "filters": {"churn_type": ["involuntary"]},
                "order": null, "limit": null, "compare": "previous_period"},
            "grid": {"x": 0, "y": 0, "w": 3, "h": 3}, "fixed_range": false}'::jsonb
         WHERE w.widget ->> 'id' = 'kpi-churn-rate'
        UNION ALL
        SELECT 1, w.widget WHERE w.widget ->> 'id' NOT IN ('kpi-mrr', 'kpi-churn-rate')
    ) r
), placed AS (
    SELECT x.*, COALESCE(sum(x.slots) FILTER (WHERE x.tile) OVER (PARTITION BY x.merchant_id ORDER BY x.position, x.part
               ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING), 0)::int AS start
    FROM widgets x
), bounds AS (
    SELECT d.merchant_id,
           (SELECT max((w #>> '{grid,y}')::int + (w #>> '{grid,h}')::int) FROM billing.dashboard_configs c, jsonb_array_elements(c.layout) w
             WHERE c.merchant_id = d.merchant_id AND w ->> 'id' LIKE 'kpi-%') AS old_bottom,
           (SELECT (ceil(sum(x.slots) / 4.0) * 3)::int FROM widgets x WHERE x.merchant_id = d.merchant_id AND x.tile) AS new_bottom
    FROM derived d
)
UPDATE billing.dashboard_configs c
SET layout = n.layout, updated_at = now()
FROM (
    SELECT p.merchant_id, jsonb_agg(CASE
            WHEN p.tile THEN jsonb_set(p.widget, '{grid}', jsonb_build_object('x', (p.start % 4) * 3, 'y', (p.start / 4) * 3, 'w', p.slots * 3, 'h', 3))
            WHEN (p.widget #>> '{grid,y}')::int >= b.old_bottom
                THEN jsonb_set(p.widget, '{grid,y}', to_jsonb((p.widget #>> '{grid,y}')::int + b.new_bottom - b.old_bottom))
            ELSE p.widget END ORDER BY p.position, p.part) AS layout
    FROM placed p
    JOIN bounds b ON b.merchant_id = p.merchant_id
    GROUP BY p.merchant_id
) n
WHERE c.merchant_id = n.merchant_id;
