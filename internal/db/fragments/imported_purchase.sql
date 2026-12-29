-- params: alias=pa
{{- /*
Whether a free-grant row is a one-off purchase a billing book declared
(billingimport's grantKey): the customer paid for it. A remainder a paid pass
moved (moved:<the grant it was split off>) is what its first grant was.
*/ -}}
({{ .alias }}.source_type = 'grant' AND {{ .alias }}.grant_reason = 'import' AND EXISTS (
    WITH RECURSIVE origin(source_id) AS (
        SELECT {{ .alias }}.source_id
        UNION
        SELECT earlier.source_id
        FROM origin
        JOIN billing.product_access earlier
          ON earlier.merchant_id = {{ .alias }}.merchant_id AND earlier.customer_id = {{ .alias }}.customer_id
         AND origin.source_id = 'moved:eg_' || earlier.id::text
    )
    SELECT 1 FROM origin WHERE starts_with(origin.source_id, 'import:purchase:')
))
