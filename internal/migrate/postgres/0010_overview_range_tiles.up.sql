-- MRR movements no longer have a recorded dimension: a saved widget filtering
-- by it reads without the filter.
UPDATE billing.dashboard_configs c
SET layout = n.layout, updated_at = now()
FROM (
    SELECT c.merchant_id, jsonb_agg(CASE
            WHEN w.widget #> '{query,filters}' ? 'recorded'
                THEN jsonb_set(w.widget, '{query,filters}', CASE WHEN (w.widget #> '{query,filters}') - 'recorded' = '{}'::jsonb THEN 'null'::jsonb
                    ELSE (w.widget #> '{query,filters}') - 'recorded' END)
            ELSE w.widget END ORDER BY w.position) AS layout
    FROM billing.dashboard_configs c
    CROSS JOIN LATERAL jsonb_array_elements(c.layout) WITH ORDINALITY AS w(widget, position)
    WHERE jsonb_typeof(c.layout) = 'array'
      AND EXISTS (SELECT 1 FROM jsonb_array_elements(c.layout) x WHERE jsonb_typeof(x #> '{query,filters}') = 'object' AND x #> '{query,filters}' ? 'recorded')
    GROUP BY c.merchant_id
) n
WHERE c.merchant_id = n.merchant_id;

-- A saved overview nobody customised takes the tiles over the page's range:
-- each unedited default tile of a fixed window (its title and fixed range the
-- old default's) becomes the new one in its place, and the new and
-- reactivated customers by day go below the members charts, everything
-- under them moving down. A layout is the default's when no one added a
-- widget (no widget-… id) and its new customers tile is the old default's;
-- any other is left as saved.
WITH derived AS (
    SELECT c.merchant_id
    FROM billing.dashboard_configs c
    WHERE jsonb_typeof(c.layout) = 'array'
      AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(c.layout) w
                       WHERE w ->> 'id' LIKE 'widget-%' OR w ->> 'id' = 'customers-gained-by-day')
      AND EXISTS (SELECT 1 FROM jsonb_array_elements(c.layout) w
                   WHERE w ->> 'id' = 'kpi-new-customers' AND w ->> 'title' = 'New customers, last 24 h')
), tiles(id, title, widget) AS (VALUES
    ('kpi-expected-renewals', 'Expected renewal revenue, next 30 days', '{"id": "kpi-expected-renewals", "title": "Expected renewal revenue", "viz": "forecast",
        "query": {"measures": ["expected_renewal_revenue", "renewals_due", "scheduled_renewal_loss", "expected_renewal_loss", "expected_cancel_rate", "expected_rebill_rate", "expected_involuntary_rate"],
            "by": [], "grain": "", "range": {"next": "30d"}, "filters": null, "order": [], "limit": null, "compare": ""}, "fixed_range": false}'::jsonb),
    ('kpi-members', 'Members now', '{"id": "kpi-members", "title": "Members", "viz": "kpi",
        "query": {"measures": ["members"], "by": [], "grain": "", "range": {"last": "30d"}, "filters": null, "order": [], "limit": null, "compare": "previous_period"}, "fixed_range": false}'),
    ('kpi-new-customers', 'New customers, last 24 h', '{"id": "kpi-new-customers", "title": "New customers", "viz": "kpi",
        "query": {"measures": ["subscriber_movements"], "by": [], "grain": "", "range": {"last": "30d"}, "filters": {"movement": ["new"]}, "order": [], "limit": null, "compare": "previous_period"}, "fixed_range": false}'),
    ('kpi-reactivated-customers', 'Reactivated customers, last 24 h', '{"id": "kpi-reactivated-customers", "title": "Reactivated customers", "viz": "kpi",
        "query": {"measures": ["subscriber_movements"], "by": [], "grain": "", "range": {"last": "30d"}, "filters": {"movement": ["reactivation"]}, "order": [], "limit": null, "compare": "previous_period"}, "fixed_range": false}'),
    ('kpi-voluntary-churn', 'Voluntary churn, 30 days', '{"id": "kpi-voluntary-churn", "title": "Voluntary churn", "viz": "kpi",
        "query": {"measures": ["subscriber_churn_rate"], "by": [], "grain": "", "range": {"last": "30d"}, "filters": {"churn_type": ["voluntary"]}, "order": [], "limit": null, "compare": "previous_period"}, "fixed_range": false}'),
    ('kpi-involuntary-churn', 'Involuntary churn, 30 days', '{"id": "kpi-involuntary-churn", "title": "Involuntary churn", "viz": "kpi",
        "query": {"measures": ["subscriber_churn_rate"], "by": [], "grain": "", "range": {"last": "30d"}, "filters": {"churn_type": ["involuntary"]}, "order": [], "limit": null, "compare": "previous_period"}, "fixed_range": false}'),
    ('kpi-members-at-risk', 'Members at risk', '{"id": "kpi-members-at-risk", "title": "Members at risk", "viz": "kpi",
        "query": {"measures": ["members"], "by": [], "grain": "", "range": {"last": "30d"}, "filters": {"member_state": ["at_risk"]}, "order": [], "limit": null, "compare": "previous_period"}, "fixed_range": false}')
), bottom AS (
    SELECT c.merchant_id, max((w #>> '{grid,y}')::int + (w #>> '{grid,h}')::int) AS y
    FROM billing.dashboard_configs c
    JOIN derived d ON d.merchant_id = c.merchant_id
    CROSS JOIN LATERAL jsonb_array_elements(c.layout) AS w
    WHERE w ->> 'id' IN ('members-today', 'members-by-day')
    GROUP BY c.merchant_id
)
UPDATE billing.dashboard_configs c
SET layout = n.layout, updated_at = now()
FROM (
    SELECT c.merchant_id, jsonb_agg(x.widget ORDER BY w.position, x.part) AS layout
    FROM billing.dashboard_configs c
    JOIN derived d ON d.merchant_id = c.merchant_id
    LEFT JOIN bottom b ON b.merchant_id = c.merchant_id
    CROSS JOIN LATERAL jsonb_array_elements(c.layout) WITH ORDINALITY AS w(widget, position)
    LEFT JOIN tiles t ON t.id = w.widget ->> 'id' AND t.title = w.widget ->> 'title' AND (w.widget ->> 'fixed_range')::boolean
    CROSS JOIN LATERAL (
        SELECT 1 AS part, CASE
                WHEN t.id IS NOT NULL THEN jsonb_set(t.widget, '{grid}', w.widget -> 'grid')
                WHEN (w.widget #>> '{grid,y}')::int >= b.y THEN jsonb_set(w.widget, '{grid,y}', to_jsonb((w.widget #>> '{grid,y}')::int + 6))
                ELSE w.widget END AS widget
        UNION ALL
        SELECT 2, jsonb_build_object('id', 'customers-gained-by-day', 'title', 'New and reactivated customers by day', 'viz', 'bar',
                'query', '{"measures": ["subscriber_movements"], "by": ["time", "movement"], "grain": "day", "range": {"last": "30d"},
                    "filters": {"movement": ["new", "reactivation"]}, "order": [], "limit": null, "compare": ""}'::jsonb,
                'grid', jsonb_build_object('x', 0, 'y', b.y, 'w', 12, 'h', 6), 'fixed_range', false)
         WHERE w.widget ->> 'id' = 'members-by-day' AND b.y IS NOT NULL
    ) x
    GROUP BY c.merchant_id
) n
WHERE c.merchant_id = n.merchant_id;
