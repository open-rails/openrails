-- A saved overview's churn tiles draw what their churn is made of each day:
-- the voluntary tile the customers' and the merchant's cancel decisions on
-- the day they were made (a resumed one on none), the involuntary tile the
-- customers whose MRR ended for a failed payment. A tile is the default's
-- when its title and filter are and it draws no chart of its own; any other
-- is left as saved.
UPDATE billing.dashboard_configs c
SET layout = n.layout, updated_at = now()
FROM (
    SELECT c.merchant_id, jsonb_agg(CASE
            WHEN w.widget ->> 'id' = 'kpi-voluntary-churn' AND w.widget ->> 'title' = 'Voluntary churn' AND w.widget ->> 'viz' = 'kpi'
                 AND w.widget #> '{query,filters}' = '{"churn_type": ["voluntary"]}' AND jsonb_typeof(w.widget -> 'chart') IS DISTINCT FROM 'object'
                THEN w.widget || '{"chart": {"measures": ["cancellations"], "filters": {"cancel_type": ["user", "merchant"], "reversed": ["false"]}, "label": "Cancellations each day"}}'::jsonb
            WHEN w.widget ->> 'id' = 'kpi-involuntary-churn' AND w.widget ->> 'title' = 'Involuntary churn' AND w.widget ->> 'viz' = 'kpi'
                 AND w.widget #> '{query,filters}' = '{"churn_type": ["involuntary"]}' AND jsonb_typeof(w.widget -> 'chart') IS DISTINCT FROM 'object'
                THEN w.widget || '{"chart": {"measures": ["subscribers_lost"], "filters": {"churn_type": ["involuntary"]}, "label": "Ended for failed payment each day"}}'::jsonb
            ELSE w.widget END ORDER BY w.position) AS layout
    FROM billing.dashboard_configs c
    CROSS JOIN LATERAL jsonb_array_elements(c.layout) WITH ORDINALITY AS w(widget, position)
    WHERE jsonb_typeof(c.layout) = 'array'
    GROUP BY c.merchant_id
) n
WHERE c.merchant_id = n.merchant_id AND c.layout IS DISTINCT FROM n.layout;
