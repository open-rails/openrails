ALTER TABLE billing.credit_grants
    ADD COLUMN applicable_product_ids uuid[] CHECK (
        applicable_product_ids IS NULL
        OR (COALESCE(array_ndims(applicable_product_ids), 1) = 1
            AND cardinality(applicable_product_ids) BETWEEN 1 AND 100
            AND array_position(applicable_product_ids, NULL::uuid) IS NULL)
    ),
    ADD COLUMN applicable_meter_keys text[] CHECK (
        applicable_meter_keys IS NULL
        OR (COALESCE(array_ndims(applicable_meter_keys), 1) = 1
            AND cardinality(applicable_meter_keys) BETWEEN 1 AND 100
            AND array_position(applicable_meter_keys, NULL::text) IS NULL
            AND array_position(applicable_meter_keys, ''::text) IS NULL
            AND array_position(applicable_meter_keys, 'rated-spend'::text) IS NULL)
    ),
    ADD COLUMN applicable_origins text[] CHECK (
        applicable_origins IS NULL
        OR (COALESCE(array_ndims(applicable_origins), 1) = 1
            AND cardinality(applicable_origins) BETWEEN 1 AND 4
            AND array_position(applicable_origins, NULL::text) IS NULL
            AND applicable_origins <@ ARRAY['checkout', 'merchant', 'subscription', 'usage']::text[])
    ),
    ADD CONSTRAINT credit_grants_scope_coherence_check CHECK (
        applicable_meter_keys IS NULL
        OR applicable_origins IS NULL
        OR 'usage' = ANY(applicable_origins)
    );

COMMENT ON COLUMN billing.credit_grants.applicable_product_ids IS 'Optional product IDs this grant may pay; NULL applies to any product.';
COMMENT ON COLUMN billing.credit_grants.applicable_meter_keys IS 'Optional meter keys this grant may pay on usage charges; NULL applies to any meter.';
COMMENT ON COLUMN billing.credit_grants.applicable_origins IS 'Optional invoice origins this grant may pay (checkout, merchant, subscription, usage); NULL applies to any origin.';

DROP INDEX billing.credit_grants_live_idx;
CREATE INDEX credit_grants_live_idx ON billing.credit_grants (
    merchant_id,
    customer_id,
    currency,
    priority,
    ((applicable_product_ids IS NOT NULL OR applicable_meter_keys IS NOT NULL OR applicable_origins IS NOT NULL)) DESC,
    expires_at ASC NULLS LAST,
    created_at,
    id
) WHERE remaining > 0;
COMMENT ON INDEX billing.credit_grants_live_idx IS 'Grants with an amount left, in spending order (scoped before unrestricted within a priority), for spending and expiry.';

CREATE INDEX credit_grants_applicable_product_ids_idx
    ON billing.credit_grants USING gin (applicable_product_ids)
    WHERE applicable_product_ids IS NOT NULL;
COMMENT ON INDEX billing.credit_grants_applicable_product_ids_idx IS 'Products referenced by scoped credit grants, for product deletion checks.';
