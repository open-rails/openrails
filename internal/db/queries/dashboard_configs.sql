-- billing.dashboard_configs: per-merchant dashboard widget layout. An explicit
-- merchant_id scopes every statement to the request's merchant.

-- name: GetDashboardConfig :one
SELECT merchant_id, layout, updated_at, updated_by
FROM billing.dashboard_configs

WHERE dashboard_configs.merchant_id = sqlc.arg(merchant_id)::uuid
LIMIT 1;

-- name: UpsertDashboardConfig :one
INSERT INTO billing.dashboard_configs (merchant_id, layout, updated_by)
VALUES ($1, $2, $3)
ON CONFLICT (merchant_id)
DO UPDATE SET layout = EXCLUDED.layout, updated_by = EXCLUDED.updated_by, updated_at = now()
RETURNING merchant_id, layout, updated_at, updated_by;

-- name: GetDashboardProfile :one
-- What the merchant's data shows it sells: subscriptions, card payments,
-- metered usage, purchased wallet grants, checkouts and more than one
-- recurring plan (a product's recurring price key; its revisions are one
-- plan, and a provider's price on another of its product's terms is that
-- one's plan, as the metrics' planPrices reads it). Decides the default
-- dashboard.
SELECT EXISTS (SELECT 1 FROM billing.subscriptions WHERE subscriptions.merchant_id = sqlc.arg(merchant_id)::uuid)::boolean AS has_subscriptions,
    EXISTS (SELECT 1 FROM billing.payments WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND payments.rail IN ('nmi', 'ccbill', 'stripe'))::boolean AS has_card_payments,
    (EXISTS (SELECT 1 FROM billing.usage_accounts WHERE usage_accounts.merchant_id = sqlc.arg(merchant_id)::uuid AND usage_accounts.post_due_at IS NOT NULL)
     OR EXISTS (SELECT 1 FROM billing.invoices WHERE invoices.merchant_id = sqlc.arg(merchant_id)::uuid AND invoices.origin = 'usage' AND invoices.reopens_payment_id IS NULL)
     OR EXISTS (SELECT 1 FROM billing.invoices WHERE invoices.merchant_id = sqlc.arg(merchant_id)::uuid AND invoices.origin = 'usage' AND invoices.reopens_payment_id IS NOT NULL))::boolean AS has_usage,
    EXISTS (SELECT 1 FROM billing.credit_grants WHERE credit_grants.merchant_id = sqlc.arg(merchant_id)::uuid AND funding_source IN ('purchase', 'recurring'))::boolean AS has_credits,
    EXISTS (SELECT 1 FROM billing.checkout_sessions WHERE checkout_sessions.merchant_id = sqlc.arg(merchant_id)::uuid AND status <> 'draft')::boolean AS has_checkouts,
    ((SELECT count(DISTINCT (p.product_id, r.key)) FROM billing.prices p
        CROSS JOIN LATERAL (SELECT o.key FROM billing.prices o
          WHERE o.merchant_id = p.merchant_id AND o.product_id = p.product_id
            AND (o.id = p.id OR p.provider_owned AND NOT o.provider_owned AND o.currency = p.currency AND o.amount = p.amount
              AND o.billing_interval_hours IS NOT DISTINCT FROM p.billing_interval_hours
              AND o.billing_interval_months IS NOT DISTINCT FROM p.billing_interval_months
              AND o.quantity IS NOT DISTINCT FROM p.quantity)
          ORDER BY o.provider_owned, o.key, o.revision LIMIT 1) r
      WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.deleted_at IS NULL
        AND (p.billing_interval_hours IS NOT NULL OR p.billing_interval_months IS NOT NULL)) > 1)::boolean AS has_plans;

-- name: ListDashboardProducts :many
-- The products a dashboard's product picker offers: each the merchant has
-- priced and not deleted, with its tier group.
SELECT p.id, p.display_name, p.archived, p.tier_group
FROM billing.products p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM billing.prices pr WHERE pr.merchant_id = p.merchant_id AND pr.product_id = p.id)
ORDER BY p.archived, p.display_name, p.id;
