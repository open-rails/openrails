-- billing.payment_methods.

-- name: CreatePaymentMethod :one
-- A card is saved into one vault: card_vault_id names a neutral vault, else
-- psp_id the PSP whose own vault holds it. Its custodian and psp_id are that
-- vault's kind and PSP; no row is written when the merchant has no such vault.
-- A new method is active, or requires_action while setup_ref awaits the
-- customer.
INSERT INTO billing.payment_methods (
    id, merchant_id, customer_id, rail, rail_customer_ref, rail_method_ref,
    card_brand, card_last4, card_exp_month, card_exp_year,
    billing_details, created_at, updated_at, psp_id,
    custodian, card_vault_id, fingerprint, network_token_id, network_token_status,
    network_token_par, network_transaction_id, charge_via, status, setup_ref, sync_status,
    vault_environment, retention_due_at
)
SELECT
    sqlc.arg(id)::uuid, c.merchant_id, sqlc.arg(customer_id)::uuid, sqlc.arg(rail)::text, NULLIF(sqlc.arg(rail_customer_ref)::text, ''), NULLIF(sqlc.arg(rail_method_ref)::text, ''),
    sqlc.narg(card_brand)::text, sqlc.narg(card_last4)::text, sqlc.narg(card_exp_month)::smallint, sqlc.narg(card_exp_year)::smallint,
    sqlc.narg(billing_details)::jsonb,
    COALESCE(NULLIF(sqlc.arg(created_at)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),
    COALESCE(NULLIF(sqlc.arg(updated_at)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),
    c.psp_id, c.kind, c.id,
    NULLIF(sqlc.arg(fingerprint)::text, ''), NULLIF(sqlc.arg(network_token_id)::text, ''),
    NULLIF(sqlc.arg(network_token_status)::text, ''), NULLIF(sqlc.arg(network_token_par)::text, ''),
    NULLIF(sqlc.narg(network_transaction_id)::text, ''),
    COALESCE(NULLIF(sqlc.arg(charge_via)::text, ''), 'pan_proxy'),
    CASE WHEN sqlc.narg(setup_ref)::text IS NULL THEN 'active' ELSE 'requires_action' END, sqlc.narg(setup_ref)::text,
    COALESCE(NULLIF(sqlc.arg(sync_status)::text, ''), 'verified'),
    COALESCE(NULLIF(sqlc.narg(vault_environment)::text, ''), c.environment, p.environment),
    CASE
        WHEN c.kind <> 'stripe'
         AND sqlc.narg(card_exp_month)::smallint BETWEEN 1 AND 12
         AND sqlc.narg(card_exp_year)::smallint BETWEEN 2000 AND 2199
        THEN (make_date(sqlc.narg(card_exp_year)::smallint, sqlc.narg(card_exp_month)::smallint, 1) + interval '14 months') AT TIME ZONE 'UTC'
        ELSE NULL
    END
FROM billing.card_vaults c
LEFT JOIN billing.psps p ON p.merchant_id = c.merchant_id AND p.id = c.psp_id
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (c.id = sqlc.narg(card_vault_id)::uuid
       OR (sqlc.narg(card_vault_id)::uuid IS NULL AND c.psp_id = sqlc.narg(psp_id)::uuid))
RETURNING custodian, card_vault_id, created_at, vault_environment;

-- name: GetPSPVault :one
-- The custodian a PSP's own vault is.
SELECT * FROM billing.card_vaults
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: GetPaymentMethodByID :one
SELECT * FROM billing.payment_methods WHERE payment_methods.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1;

-- name: GetPaymentMethodForShare :one
-- An operation freezing the instrument reads it under a shared lock, which
-- conflicts with the custody remap's FOR UPDATE: a remap either commits first
-- (the operation freezes the new custody) or waits for the operation to
-- commit and then sees it pinning the instrument.
SELECT * FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
FOR SHARE;

-- name: ListPaymentMethodsByIDs :many
SELECT * FROM billing.payment_methods WHERE payment_methods.merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]);

-- name: GetCollectionCustodianAccountsForShare :one
-- Existing obligations retain the saved card's explicit custody/account, even
-- after an archive or a new default custodian. Do not re-route to p.card_vault_id.
SELECT sqlc.embed(p), sqlc.embed(c)
FROM billing.psps p
JOIN billing.card_vaults c ON c.merchant_id = p.merchant_id
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.id = sqlc.arg(psp_id)::uuid
  AND c.id = sqlc.arg(card_vault_id)::uuid
FOR SHARE OF p, c;

-- name: ListPaymentMethodsByCustomer :many
-- A customer's unerased cards (active, closed, or awaiting erasure confirmation).
SELECT * FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pm.customer_id = sqlc.arg(customer_id)::uuid
  AND pm.erased_at IS NULL
  AND (pm.status IN ('active', 'closed') OR pm.erasure_operation_id IS NOT NULL)
ORDER BY pm.created_at DESC, pm.id DESC;

-- name: ListPaymentMethodsByCustomerPage :many
-- One page of a customer's unerased methods, newest first, after a (created_at, id)
-- cursor.
SELECT * FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pm.customer_id = sqlc.arg(customer_id)::uuid
  AND pm.erased_at IS NULL
  AND (pm.status IN ('active', 'closed') OR pm.erasure_operation_id IS NOT NULL)
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (pm.created_at, pm.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY pm.created_at DESC, pm.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListAllPaymentMethodsByCustomerPage :many
-- One page of all a customer's methods for admin views, including erased rows,
-- newest first, after a (created_at, id) cursor.
SELECT * FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pm.customer_id = sqlc.arg(customer_id)::uuid
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (pm.created_at, pm.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY pm.created_at DESC, pm.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: GetPaymentMethodByRailMethodRefForPSP :one
-- Provider webhook folds must bind the instrument to the exact account whose
-- credentials verified the event: a card in that PSP's own vault. The same
-- merchant may run multiple accounts on one rail, so a rail-only lookup is
-- not sufficient for provider truth.
SELECT * FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pm.rail = sqlc.arg(rail)
  AND pm.psp_id = sqlc.arg(psp_id)::uuid
  AND pm.rail_method_ref = sqlc.arg(rail_method_ref)::text
LIMIT 1;

-- name: LockStripePaymentState :exec
-- Serialize Stripe payment-method/default convergence across workers and
-- instances for one merchant, PSP, and provider customer.
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(lock_key)::text, 0));

-- Verified Stripe setup/provider readback can complete a historical mirror
-- missing its customer reference. It cannot rename an existing binding.
-- name: BindMissingStripeCustomerReference :execrows
UPDATE billing.payment_methods
SET rail_customer_ref=sqlc.arg(rail_customer_ref)::text, updated_at=sqlc.arg(now)::timestamptz
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid
 AND customer_id=sqlc.arg(customer_id)::uuid AND psp_id=sqlc.arg(psp_id)::uuid
 AND rail='stripe' AND rail_method_ref=sqlc.arg(rail_method_ref)::text
 AND rail_customer_ref IS NULL;

-- name: ListCustomerPaymentMethodsByIDs :many
SELECT * FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
  AND customer_id = sqlc.arg(customer_id)::uuid
ORDER BY created_at DESC, id DESC;

-- name: ListPaymentMethodsByCustomerRails :many
SELECT * FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.customer_id = $1
  AND pm.rail = ANY(sqlc.arg(rails)::text[])
  AND pm.erased_at IS NULL
ORDER BY pm.created_at DESC;

-- name: CountPaymentMethodForUser :one
SELECT count(*) FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = $1 AND pm.customer_id = $2;

-- name: ListLatestChargeByPaymentMethodIDs :many
-- Derived health: each payment method's most recent charge attempt,
-- approved or not.
SELECT DISTINCT ON (a.payment_method_id)
    a.payment_method_id, a.attempted_at, a.outcome
FROM billing.payment_attempts a
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.payment_method_id = ANY(sqlc.arg(ids)::uuid[]) AND a.kind <> 'verify'
ORDER BY a.payment_method_id, a.attempted_at DESC, a.id DESC;

-- name: GetPaymentMethodByFingerprint :one
-- Dedup lookup: an intent whose fingerprint matches a stored card's current
-- number reuses that card instead of minting a duplicate. Scoped by the
-- custodian, which issues the fingerprint and holds the card, and by the
-- customer: one customer's charge never reuses another's card or agreement.
SELECT * FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)
  AND pm.customer_id = sqlc.arg(customer_id)::uuid
  AND pm.card_vault_id = sqlc.arg(card_vault_id)::uuid
  AND pm.status = 'active'
  AND pm.fingerprint = sqlc.arg(fingerprint)::text
ORDER BY pm.created_at
LIMIT 1;

-- name: ListVaultPaymentMethods :many
-- The stored cards on one NMI vault of one PSP, excluding any with an in-flight
-- erasure.
SELECT * FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.psp_id = sqlc.arg(psp_id)::uuid AND pm.rail = 'nmi'
  AND pm.rail_customer_ref = sqlc.arg(rail_customer_ref)::text
  AND pm.erasure_operation_id IS NULL
ORDER BY pm.created_at, pm.id;

-- name: GetPaymentMethodForUpdate :one
SELECT * FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: GetPaymentMethodByPSPRefs :one
-- A card in the PSP's own vault by the payment_methods_card_vault_instrument_key
-- identity: an empty ref is the stored NULL, which the key treats as a value.
-- OR, unlike IS NOT DISTINCT FROM, keeps each ref an index condition.
SELECT id, customer_id, rail, erased_at, erasure_operation_id FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND (rail_customer_ref = NULLIF(sqlc.arg(rail_customer_ref)::text, '') OR (rail_customer_ref IS NULL AND sqlc.arg(rail_customer_ref)::text = ''))
  AND (rail_method_ref = NULLIF(sqlc.arg(rail_method_ref)::text, '') OR (rail_method_ref IS NULL AND sqlc.arg(rail_method_ref)::text = ''));

-- name: CustomerHasVaultedPaymentMethod :one
SELECT EXISTS (
    SELECT 1 FROM billing.payment_methods
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND status = 'active'
);

-- name: SetPaymentMethodBillingDetails :execrows
-- The billing details the customer edited on a live card.
UPDATE billing.payment_methods SET billing_details = sqlc.narg(billing_details)::jsonb, updated_at = sqlc.arg(updated_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'active';

-- name: CompletePaymentMethodSetup :execrows
-- The customer completed the bank's authentication: the card is saved.
UPDATE billing.payment_methods SET status = 'active', setup_ref = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'requires_action' AND capture IS NULL;

-- name: AbandonPaymentMethodSetup :execrows
-- The bank refused the card, or its authentication was never completed.
UPDATE billing.payment_methods
SET status = 'removed', setup_ref = NULL, capture = capture - 'secret_ciphertext',
    erasure_operation_id = NULL,
    erased_at = COALESCE(erased_at, sqlc.arg(now)::timestamptz),
    erased_by = COALESCE(erased_by, 'provider'),
    erasure_reason = COALESCE(erasure_reason, 'provider_detached'),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'requires_action';

-- name: AbandonStalePaymentMethodSetups :execrows
-- Card saves that waited for the customer past the cutoff are removed.
UPDATE billing.payment_methods
SET status = 'removed', setup_ref = NULL, capture = capture - 'secret_ciphertext',
    erasure_operation_id = NULL,
    erased_at = COALESCE(erased_at, sqlc.arg(now)::timestamptz),
    erased_by = COALESCE(erased_by, 'provider'),
    erasure_reason = COALESCE(erasure_reason, 'provider_detached'),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'requires_action' AND (created_at < sqlc.arg(before)::timestamptz OR (capture->>'expires_at')::timestamptz <= sqlc.arg(now)::timestamptz);

-- name: ListStaleSetupMerchants :many
-- The sweep's work queue: merchants with a card save waiting past the cutoff,
-- in id order after a cursor.
SELECT DISTINCT merchant_id FROM billing.payment_methods
WHERE status = 'requires_action' AND (created_at < sqlc.arg(before)::timestamptz OR (capture->>'expires_at')::timestamptz <= sqlc.arg(now)::timestamptz)
  AND merchant_id > sqlc.arg(after_merchant_id)::uuid
ORDER BY merchant_id
LIMIT sqlc.arg(merchant_limit)::int;

-- name: SetPaymentMethodCard :execrows
-- The one write of a method's card, holder handles and standing, under the
-- caller's row lock; each write is a new version.
UPDATE billing.payment_methods SET
    rail_customer_ref = sqlc.narg(rail_customer_ref)::text,
    rail_method_ref = sqlc.narg(rail_method_ref)::text,
    card_brand = sqlc.narg(card_brand)::text,
    card_last4 = sqlc.narg(card_last4)::text,
    card_exp_month = sqlc.narg(card_exp_month)::smallint,
    card_exp_year = sqlc.narg(card_exp_year)::smallint,
    fingerprint = sqlc.narg(fingerprint)::text,
    network_token_id = sqlc.narg(network_token_id)::text,
    network_token_status = sqlc.narg(network_token_status)::text,
    network_token_par = sqlc.narg(network_token_par)::text,
    status = sqlc.arg(status)::text,
    contact_cardholder_at = sqlc.narg(contact_cardholder_at)::timestamptz,
    card_changed_at = sqlc.narg(card_changed_at)::timestamptz,
    card_change_source = sqlc.narg(card_change_source)::text,
    retention_due_at = sqlc.narg(retention_due_at)::timestamptz,
    version = version + 1,
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: ListPaymentMethodsByCustodianRef :many
-- The methods a custodian token names, live or not.
SELECT id FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND card_vault_id = sqlc.arg(card_vault_id)::uuid
  AND rail_method_ref = sqlc.arg(rail_method_ref)::text
ORDER BY created_at, id;

-- name: ListPaymentMethodsByNetworkToken :many
-- The methods a custodian's network token stands in for.
SELECT id FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND card_vault_id = sqlc.arg(card_vault_id)::uuid
  AND network_token_id = sqlc.arg(network_token_id)::text
ORDER BY created_at, id;

-- name: RemoveStripePaymentMethodByRef :one
-- A Stripe detach is irreversible provider truth: the exact PSP-held method
-- is removed and stamped erased, its row kept as evidence.
UPDATE billing.payment_methods
SET status = CASE WHEN status = 'active' THEN 'removed' ELSE status END,
    erasure_operation_id = NULL,
    erased_at = COALESCE(erased_at, sqlc.arg(now)::timestamptz),
    erased_by = COALESCE(erased_by, 'provider'),
    erasure_reason = COALESCE(erasure_reason, 'provider_detached'),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND rail = 'stripe'
  AND psp_id = sqlc.arg(psp_id)::uuid AND rail_method_ref = sqlc.arg(rail_method_ref)::text
  AND (status = 'active' OR erased_at IS NULL)
RETURNING id;

-- name: ListVaultOwners :many
-- The customers holding live cards in one vault of the PSP; adoption needs
-- exactly one.
SELECT DISTINCT customer_id FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail_customer_ref = sqlc.arg(vault)::text AND status <> 'removed'
ORDER BY customer_id
LIMIT 2;

-- name: ListVaultPaymentMethodsByRefs :many
-- Stored cards on the named NMI vaults of one PSP, excluding any with an
-- in-flight erasure.
SELECT * FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pm.psp_id = sqlc.arg(psp_id)::uuid
  AND pm.rail = 'nmi'
  AND pm.rail_customer_ref = ANY(sqlc.arg(rail_customer_refs)::text[])
  AND pm.erasure_operation_id IS NULL
ORDER BY pm.created_at, pm.id;

-- name: ListCustomerPSPVaults :many
-- Distinct non-removed, unerased vault references held by each named customer
-- on one PSP across psp_customers and payment_methods.
SELECT v.customer_id::uuid AS customer_id, v.vault::text AS vault
FROM (
    SELECT c.customer_id, c.remote_customer_ref::text AS vault
    FROM billing.psp_customers c
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
      AND c.psp_id = sqlc.arg(psp_id)::uuid
      AND c.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
    UNION
    SELECT m.customer_id, m.rail_customer_ref::text AS vault
    FROM billing.payment_methods m
    WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid
      AND m.psp_id = sqlc.arg(psp_id)::uuid
      AND m.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND m.rail_customer_ref IS NOT NULL
      AND m.status <> 'removed'
      AND m.erased_at IS NULL
      AND m.erasure_operation_id IS NULL
) v
ORDER BY v.customer_id, v.vault;

-- name: MarkPaymentMethodUnverified :execrows
-- Flags a stored payment method as dirty so the next provider read re-pulls
-- its vault state from the PSP.
UPDATE billing.payment_methods
SET sync_status = 'unverified',
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND sync_status <> 'unverified';

-- name: MarkPaymentMethodVerified :execrows
-- Records that a provider read confirmed this payment method at its PSP.
UPDATE billing.payment_methods
SET sync_status = 'verified',
    sync_checked_at = sqlc.arg(checked_at)::timestamptz,
    updated_at = sqlc.arg(checked_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: MarkPaymentMethodUnconfirmed :execrows
-- Records that a provider read ran for this payment method but the vault was
-- missing, ambiguous, or failed to confirm.
UPDATE billing.payment_methods
SET sync_status = 'unconfirmed',
    sync_checked_at = sqlc.arg(checked_at)::timestamptz,
    updated_at = sqlc.arg(checked_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: SetPaymentMethodNetworkTransactionID :execrows
-- Records the scheme network transaction ID from this card's first approved
-- customer-initiated charge. Write-once: later charges never overwrite it.
UPDATE billing.payment_methods
SET network_transaction_id = sqlc.arg(network_transaction_id)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND network_transaction_id IS NULL;

-- name: ListUnverifiedPaymentMethods :many
-- Dirty payment methods (unverified or unconfirmed) for a merchant's PSP,
-- oldest-updated first, backed by payment_methods_unverified_idx.
SELECT * FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND sync_status <> 'verified'
  AND status <> 'removed'
  AND erased_at IS NULL
ORDER BY updated_at ASC, id ASC
LIMIT sqlc.arg(row_limit)::int;
