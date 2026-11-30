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
-- metered usage, purchased credit lots, checkouts and more than one
-- recurring plan (a product's recurring price key; its revisions are one
-- plan). Decides the default dashboard.
SELECT EXISTS (SELECT 1 FROM billing.subscriptions WHERE subscriptions.merchant_id = sqlc.arg(merchant_id)::uuid)::boolean AS has_subscriptions,
    EXISTS (SELECT 1 FROM billing.payments WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND payments.rail IN ('nmi', 'ccbill', 'stripe'))::boolean AS has_card_payments,
    (EXISTS (SELECT 1 FROM billing.usage_pending WHERE usage_pending.merchant_id = sqlc.arg(merchant_id)::uuid)
     OR EXISTS (SELECT 1 FROM billing.usage_receipts WHERE usage_receipts.merchant_id = sqlc.arg(merchant_id)::uuid))::boolean AS has_usage,
    EXISTS (SELECT 1 FROM billing.credit_grants WHERE credit_grants.merchant_id = sqlc.arg(merchant_id)::uuid AND funding_source IN ('purchase', 'recurring'))::boolean AS has_credits,
    EXISTS (SELECT 1 FROM billing.invoices WHERE invoices.merchant_id = sqlc.arg(merchant_id)::uuid AND purchase_number IS NOT NULL)::boolean AS has_checkouts,
    ((SELECT count(DISTINCT (prices.product_id, prices.key)) FROM billing.prices WHERE prices.merchant_id = sqlc.arg(merchant_id)::uuid AND prices.deleted_at IS NULL
        AND (prices.billing_interval_hours IS NOT NULL OR prices.billing_interval_months IS NOT NULL)) > 1)::boolean AS has_plans;

-- name: ListDashboardProducts :many
-- The products a dashboard's product picker offers: each the merchant has
-- priced and not deleted, those on sale first, then the archived, by name.
SELECT p.id, p.display_name, p.archived
FROM billing.products p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM billing.prices pr WHERE pr.merchant_id = p.merchant_id AND pr.product_id = p.id)
ORDER BY p.archived, p.display_name, p.id;
