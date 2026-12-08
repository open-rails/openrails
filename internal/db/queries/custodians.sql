-- billing.card_vaults: merchant-scoped card vaults. A neutral vault is one
-- merchant-owned account with a vault vendor, configured by its custodian
-- document; a PSP's own vault is bound to that PSP.

-- name: RegisterCustodian :one
-- Records a custodian document's identity. An identity another merchant owns
-- answers no row.
INSERT INTO billing.card_vaults (merchant_id, key, kind, environment, account_id)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(key)::text, lower(sqlc.arg(kind)::text), sqlc.arg(environment)::text, sqlc.arg(account_id)::text)
ON CONFLICT (kind, environment, account_id) DO UPDATE SET key = billing.card_vaults.key
WHERE billing.card_vaults.merchant_id = EXCLUDED.merchant_id
RETURNING *;

-- name: GetCustodian :one
SELECT * FROM billing.card_vaults
WHERE card_vaults.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1;

-- name: GetCustodianByKey :one
SELECT * FROM billing.card_vaults
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND lower(key) = lower(sqlc.arg(key)::text)
LIMIT 1;

-- name: ListCustodiansForMerchant :many
-- The merchant's neutral vaults, those it declares by key.
SELECT * FROM billing.card_vaults
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id IS NULL
ORDER BY kind, key, id;

-- name: EnsurePSPVault :exec
-- An NMI or Stripe PSP's own card vault is a custodian bound to it, created
-- with it.
INSERT INTO billing.card_vaults (merchant_id, psp_id, kind)
SELECT p.merchant_id, p.id, p.rail FROM billing.psps p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(psp_id)::uuid AND p.rail IN ('nmi', 'stripe')
ON CONFLICT (merchant_id, psp_id) DO NOTHING;

-- CROSS-MERCHANT: a custodian's own instrument events carry its tenant id and
-- no merchant context. This resolves the CUSTODIAN, never "the" PSP: one
-- custodian may back several.
-- name: ResolveCustodianOwnerByIdentity :one
SELECT id, merchant_id, key, kind, environment, account_id
FROM billing.card_vaults
WHERE kind = lower(sqlc.arg(kind)::text)
  AND environment = COALESCE(sqlc.narg(environment)::text, 'live')
  AND account_id = sqlc.arg(account_id)::text;

-- name: ListActiveCardVaultUsage :many
-- Active vaulted cards and distinct customers per card vault for a merchant.
-- card_vault_id names every vault (external, hosted platform, or PSP-bound);
-- psp_id is set for NMI/Stripe PSPs' own built-in vaults and NULL otherwise.
SELECT pm.card_vault_id,
       pm.psp_id,
       COUNT(*)::bigint AS payment_methods_count,
       COUNT(DISTINCT pm.customer_id)::bigint AS unique_customers_count
FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pm.status = 'active'
GROUP BY pm.card_vault_id, pm.psp_id
ORDER BY pm.card_vault_id;
