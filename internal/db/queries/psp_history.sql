-- name: ListPSPVaultCustomers :many
-- The customers holding each named vault at the PSP: through its customer
-- object there, a card stored on it, or a unique provider_schedules ->
-- subscriptions link (covering secondary vaults on multi-vault customers).
SELECT c.remote_customer_ref::text AS vault, c.customer_id
FROM billing.psp_customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.psp_id = sqlc.arg(psp_id)::uuid AND c.remote_customer_ref = ANY(sqlc.arg(vaults)::text[])
UNION
SELECT m.rail_customer_ref::text, m.customer_id
FROM billing.payment_methods m
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.psp_id = sqlc.arg(psp_id)::uuid AND m.rail_customer_ref = ANY(sqlc.arg(vaults)::text[])
UNION
SELECT ps.remote_customer_ref::text AS vault, min(s.customer_id::text)::uuid AS customer_id
FROM billing.provider_schedules ps
JOIN billing.subscriptions s
  ON s.merchant_id = ps.merchant_id
 AND s.psp_id = ps.psp_id
 AND s.rail_subscription_key = ps.rail_subscription_key
WHERE ps.merchant_id = sqlc.arg(merchant_id)::uuid
  AND ps.psp_id = sqlc.arg(psp_id)::uuid
  AND ps.remote_customer_ref = ANY(sqlc.arg(vaults)::text[])
  AND s.deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.psp_customers c
      WHERE c.merchant_id = ps.merchant_id AND c.psp_id = ps.psp_id AND c.remote_customer_ref = ps.remote_customer_ref
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.payment_methods m
      WHERE m.merchant_id = ps.merchant_id AND m.psp_id = ps.psp_id AND m.rail_customer_ref = ps.remote_customer_ref
  )
GROUP BY ps.remote_customer_ref
HAVING count(DISTINCT s.customer_id) = 1;

-- name: ResolveProviderScheduleVaultCustomer :one
-- The single non-deleted customer owning ref on psp through
-- billing.provider_schedules -> billing.subscriptions; no row when 0 or 2+
-- distinct customers match.
SELECT min(s.customer_id::text)::uuid AS customer_id
FROM billing.provider_schedules ps
JOIN billing.subscriptions s
  ON s.merchant_id = ps.merchant_id
 AND s.psp_id = ps.psp_id
 AND s.rail_subscription_key = ps.rail_subscription_key
WHERE ps.merchant_id = sqlc.arg(merchant_id)::uuid
  AND ps.psp_id = sqlc.arg(psp_id)::uuid
  AND ps.remote_customer_ref = sqlc.arg(ref)::text
  AND s.deleted_at IS NULL
GROUP BY ps.remote_customer_ref
HAVING count(DISTINCT s.customer_id) = 1;

-- name: ListCustomerPSPSubscriptions :many
-- The named customers' subscriptions at the PSP, ended ones included, with
-- recurring terms/price metadata and earliest recorded charge evidence for
-- Day-0 standalone sale attribution.
SELECT s.id,
       s.customer_id,
       s.rail_subscription_id,
       s.status,
       s.cancel_type,
       s.started_at,
       s.ended_at,
       s.terms_amount,
       s.terms_currency,
       s.terms_cadence_hours,
       s.terms_cadence_months,
       pr.amount AS price_amount,
       pr.currency AS price_currency,
       CASE
           WHEN pr.provider_snapshot ? 'provider_billing_interval_hours' THEN
               CASE WHEN pr.provider_snapshot ->> 'provider_billing_interval_hours' ~ '^[1-9][0-9]*$'
                    THEN (pr.provider_snapshot ->> 'provider_billing_interval_hours')::integer END
           ELSE pr.billing_interval_hours
       END AS price_cadence_hours,
       CASE
           WHEN pr.provider_snapshot ? 'provider_billing_interval_months' THEN
               CASE WHEN pr.provider_snapshot ->> 'provider_billing_interval_months' ~ '^[1-9][0-9]*$'
                    THEN (pr.provider_snapshot ->> 'provider_billing_interval_months')::integer END
           ELSE pr.billing_interval_months
       END AS price_cadence_months,
       COALESCE(pm.earliest_payment_at, '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS earliest_payment_at,
       COALESCE(pm.has_day0_sale, false)::boolean AS has_day0_sale
FROM billing.subscriptions s
LEFT JOIN billing.prices pr
  ON pr.merchant_id = s.merchant_id
 AND pr.id = s.price_id
LEFT JOIN LATERAL (
    SELECT min(pay.occurred_at) AS earliest_payment_at,
           bool_or(pay.metadata ->> 'nmi_attribution' = 'day0_standalone_sale')::boolean AS has_day0_sale
    FROM billing.payments pay
    WHERE pay.merchant_id = s.merchant_id
      AND pay.subscription_id = s.id
      AND pay.deleted_at IS NULL
      AND pay.reversal_kind IS NULL
      AND pay.amount > 0
) pm ON true
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND s.deleted_at IS NULL
ORDER BY s.id;

-- name: ListPSPSubscriptionsByRailID :many
-- The PSP's subscriptions of the named provider ids.
SELECT id, rail_subscription_id::text AS rail_subscription_id
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND rail_subscription_id = ANY(sqlc.arg(rail_ids)::text[])
  AND deleted_at IS NULL;

-- name: ListRecordedPSPTransactions :many
-- Which of the named provider transactions the PSP's payments already record.
SELECT DISTINCT transaction_id
FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND transaction_id = ANY(sqlc.arg(transaction_ids)::text[])
  AND deleted_at IS NULL;
