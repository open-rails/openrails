-- params: as_of suspend_during_dunning=sqlc.arg(suspend_during_dunning)::boolean suspend_when_held=sqlc.arg(suspend_when_held)::boolean mode=point holders=false
{{- if and (ne .mode "point") (ne .mode "interval") }}{{ fail "mode must be point or interval" }}{{ end -}}
{{- if and (ne .holders "false") (ne .holders "true") }}{{ fail "holders must be true or false" }}{{ end -}}
{{- /*
Every access reader's subscription-item window: the inputs to
billing.project_sub_item_windows and the split of engine grace at recorded
dunning-policy changes, yielding d(w_start, w_end) per item of s/si/pr.
mode=point answers at as_of (as Check does); mode=interval keeps every window
up to as_of, capped where a refund revoked access (tenure).
holders=true is for readers scanning many candidates: it fences the projection
and reads the latest paid line from the invoice_lines index first.
*/ -}}
{{- define "latest_paid_invoice" }}
{{- if eq .holders "true" }}
        FROM billing.invoice_lines l
        JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.customer_id = l.customer_id AND o.id = l.invoice_id
        WHERE l.merchant_id = s.merchant_id AND l.customer_id = s.customer_id
{{- else }}
        FROM billing.invoices o
        JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
        WHERE o.merchant_id = s.merchant_id AND o.customer_id = s.customer_id
{{- end }}
          AND o.status = 'paid' AND l.source IS NULL AND l.product_id = si.product_id AND l.amount >= 0
          AND COALESCE(o.subscription_id, l.subscription_id) = s.id
        ORDER BY COALESCE(l.service_ends_at, o.period_ends_at, o.completed_at, o.created_at) DESC, o.created_at DESC, o.id DESC
        LIMIT 1
{{- end -}}
CROSS JOIN LATERAL (
    SELECT s.collection_policy = 'engine' AND s.status = 'ended'
           AND s.current_period_ends_at IS NOT NULL AND s.current_period_ends_at < s.ended_at
           AND EXISTS (
               SELECT 1 FROM billing.subscription_changes sc
               WHERE sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id AND sc.kind = 'status'
                 AND sc.from_status = 'past_due' AND sc.to_status = 'ended'
                 AND sc.from_current_period_ends_at = s.current_period_ends_at
                 AND sc.occurred_at >= s.current_period_ends_at
           ) AS was_past_due
    OFFSET 0
) closed_case
{{- if eq .holders "true" }}
CROSS JOIN LATERAL (
    SELECT proj.w_start, proj.w_end
    FROM billing.project_sub_item_windows(
{{- else }}
CROSS JOIN LATERAL billing.project_sub_item_windows(
{{- end }}
    CASE WHEN closed_case.was_past_due THEN 'past_due' ELSE s.status END,
    s.collection_policy, s.cancel_at_period_end,
    CASE WHEN NOT closed_case.was_past_due THEN s.canceled_at END,
    s.end_reason, s.ended_at, s.provider_read_at, NULL::timestamptz,
    si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
    s.calendar_anchor_at, si.is_primary,
    s.current_period_starts_at, s.current_period_ends_at, s.started_at, s.created_at,
    pr.billing_interval_months, pr.billing_interval_hours,
    s.book_access_as_of, s.book_access_keeps_grace,
    NULL::timestamptz, NULL::timestamptz,
    (s.collection_policy = 'engine' AND s.status = 'active' AND {{ .suspend_when_held }} AND EXISTS (
        SELECT 1 FROM billing.actions a
        WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
          AND a.intent_type = 'subscription_collection'
          AND a.status IN ('in_flight', 'unknown_needs_verify')
          AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
    )),
{{- if eq .mode "interval" }}
    false,
{{- else }}
    COALESCE((
        SELECT EXISTS (
            SELECT 1 FROM billing.payments rp
            WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
              AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
              AND rp.deleted_at IS NULL AND rp.access_revoked_at <= {{ .as_of }}
        )
        {{- template "latest_paid_invoice" . }}
    ), false),
{{- end }}
    (s.collection_policy <> 'engine' AND {{ .suspend_during_dunning }}),
    {{ .suspend_when_held }},
    {{ .as_of }}
{{- if eq .holders "true" }}
    ) proj
    OFFSET 0
) {{ if eq .mode "interval" }}proj{{ else }}raw{{ end }}
{{- else }}
) {{ if eq .mode "interval" }}proj{{ else }}raw{{ end }}
{{- end }}
{{- if eq .mode "interval" }}
CROSS JOIN LATERAL (
    -- Fence so access_revoked_at is evaluated once per item.
    SELECT proj.w_start,
           proj.w_end,
           (
               SELECT (
                   SELECT min(rp.access_revoked_at) FROM billing.payments rp
                   WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                     AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                     AND rp.deleted_at IS NULL AND rp.access_revoked_at IS NOT NULL
               )
               {{- template "latest_paid_invoice" . }}
           ) AS access_revoked_at
    OFFSET 0
) raw
{{- end }}
CROSS JOIN LATERAL (
    -- Engine grace is split at recorded policy changes.
    SELECT raw.w_start,
           LEAST(raw.w_end, s.grace_cutoff_at,
                 CASE WHEN s.collection_policy = 'engine' AND s.status = 'past_due'
                            AND raw.w_end = 'infinity'::timestamptz THEN s.current_period_ends_at END{{ if eq .mode "interval" }}, raw.access_revoked_at{{ end }}) AS w_end
    WHERE raw.w_end IS NOT NULL AND NOT closed_case.was_past_due
    UNION ALL
    SELECT GREATEST(raw.w_start, s.current_period_ends_at, span.starts_at),
           LEAST(raw.w_end, s.grace_cutoff_at, s.canceled_at, s.ended_at, span.ends_at{{ if eq .mode "interval" }}, raw.access_revoked_at{{ end }})
    FROM (
        SELECT starts_at, lead(starts_at) OVER (ORDER BY starts_at, id) AS ends_at, suspend
        FROM (
            SELECT id, occurred_at AS starts_at,
                   COALESCE(changes->'fields'->'dunning_policy'->'after'->>'access_during_dunning' = 'suspend', false) AS suspend
            FROM billing.merchant_config_changes
            WHERE merchant_id = s.merchant_id AND object_type = 'merchant' AND object_id = s.merchant_id::text
              AND (action IN ('create', 'delete') OR changes->'fields' ? 'dunning_policy')
            UNION ALL
            -- Use the caller's policy before the first recorded document.
            SELECT NULL::uuid, '-infinity'::timestamptz, {{ .suspend_during_dunning }}
        ) policy
    ) span
    WHERE s.collection_policy = 'engine' AND (s.status = 'past_due' OR closed_case.was_past_due)
      AND raw.w_start IS NOT NULL AND raw.w_end = 'infinity'::timestamptz AND NOT span.suspend
{{- if eq .mode "point" }}
      AND (span.ends_at IS NULL OR span.ends_at > {{ .as_of }})
{{- end }}
) d
