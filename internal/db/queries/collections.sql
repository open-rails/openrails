-- billing.payment_collections: interactive payment pages, wallets, and direct
-- card-charge locks that pay one invoice or checkout session. Settlement writes
-- the money facts on any collection; the action runner never touches this table.

-- name: GetCollection :one
SELECT * FROM billing.payment_collections
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: CreateCollection :exec
-- A payment page or wallet collection: it waits on its customer from the
-- start, until expires_at.
INSERT INTO billing.payment_collections (
    id, merchant_id, rail, collection_type, status, next_attempt_at,
    psp_id, customer_id, invoice_id, checkout_session_id, amount, currency, reference, expires_at, rail_state,
    bound_at, created_at, updated_at
) VALUES (
    sqlc.arg(id)::uuid, sqlc.arg(merchant_id)::uuid, sqlc.arg(rail)::text, sqlc.arg(collection_type)::text,
    'requires_action', sqlc.arg(now)::timestamptz,
    sqlc.arg(psp_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.narg(invoice_id)::uuid, sqlc.narg(checkout_session_id)::uuid,
    sqlc.arg(amount)::bigint, sqlc.arg(currency)::text, sqlc.narg(reference)::text, sqlc.arg(expires_at)::timestamptz,
    sqlc.narg(rail_state)::jsonb, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
);

-- name: BindCollection :execrows
-- Makes an action written in this transaction the collection of an invoice or
-- checkout session, from now; the live-collection index refuses a second live
-- one. Binding it again to the same payable changes nothing.
INSERT INTO billing.payment_collections (
    id, merchant_id, rail, collection_type, psp_id, customer_id, invoice_id, checkout_session_id,
    action_id, amount, currency, status, bound_at, created_at, updated_at
)
SELECT a.id, a.merchant_id, a.rail, 'card_charge', a.psp_id,
       sqlc.arg(customer_id)::uuid, sqlc.narg(invoice_id)::uuid, sqlc.narg(checkout_session_id)::uuid,
       a.id, sqlc.arg(amount)::bigint, sqlc.arg(currency)::text, 'processing',
       sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
FROM billing.actions a
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.id = sqlc.arg(id)::uuid
  AND a.psp_id IS NOT NULL
ON CONFLICT (merchant_id, id) DO UPDATE SET
    updated_at = billing.payment_collections.updated_at
WHERE billing.payment_collections.customer_id = sqlc.arg(customer_id)::uuid
  AND billing.payment_collections.invoice_id IS NOT DISTINCT FROM sqlc.narg(invoice_id)::uuid
  AND billing.payment_collections.checkout_session_id IS NOT DISTINCT FROM sqlc.narg(checkout_session_id)::uuid
  AND billing.payment_collections.amount = sqlc.arg(amount)::bigint
  AND billing.payment_collections.currency = sqlc.arg(currency)::text;

-- name: MergeCollectionRailState :execrows
-- A waiting collection's page or wallet state, as its provider opened it.
UPDATE billing.payment_collections
SET rail_state = COALESCE(rail_state, '{}'::jsonb) || sqlc.arg(rail_state)::jsonb, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'requires_action';

-- name: CloseCollection :execrows
-- Ends a collection waiting on its customer without money: failed_terminal
-- (declined, or its page lapsed) or expired. Direct card charges close when
-- their action terminates (CloseActionCollection).
UPDATE billing.payment_collections
SET status = sqlc.arg(status)::text, last_failure_reason = sqlc.narg(reason)::text, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'requires_action' AND sqlc.arg(status)::text IN ('failed_terminal', 'expired');

-- name: CloseActionCollection :execrows
-- Ends a direct card-charge collection whose backing action terminated without
-- settling money, releasing the live-collection lock on its payable.
UPDATE billing.payment_collections
SET status = CASE WHEN sqlc.arg(status)::text = 'failed_terminal' THEN 'failed_terminal' ELSE 'expired' END,
    last_failure_reason = sqlc.narg(reason)::text,
    updated_at = COALESCE(sqlc.narg(now)::timestamptz, NOW())
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND action_id = sqlc.arg(action_id)::uuid
  AND status = 'processing';

-- name: SettleCollection :execrows
-- Money moved for a collection: it names its payment and transaction. A
-- waiting page or processing card charge succeeds, as does a closed hosted page
-- or wallet collection money proves paid late. A settled collection keeps its
-- first payment.
UPDATE billing.payment_collections
SET payment_id = sqlc.arg(payment_id)::uuid,
    transaction_id = COALESCE(sqlc.narg(transaction_id)::text, transaction_id),
    status = 'succeeded',
    executed_at = sqlc.arg(now)::timestamptz,
    last_failure_reason = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status <> 'succeeded' AND payment_id IS NULL
  AND (status IN ('requires_action', 'processing')
       OR (status IN ('failed_terminal', 'expired') AND collection_type IN ('stripe_checkout', 'ccbill_flexform', 'solana_pay')));

-- name: ExpireWaitingCollections :execrows
-- Invoice collections still waiting on their customer past their deadline, a
-- bounded batch. A checkout session's expire with it; a Stripe page closes only
-- on Stripe's word (ListLapsedStripePages), and a Solana Pay collection only on
-- chain evidence (a fresh quote or the poller's finished read).
UPDATE billing.payment_collections
SET status = 'expired', last_failure_reason = 'the customer did not pay before it expired', updated_at = sqlc.arg(now)::timestamptz
WHERE status = 'requires_action'
  AND ctid IN (
    SELECT w.ctid FROM billing.payment_collections w
    WHERE w.merchant_id = sqlc.arg(merchant_id)::uuid
      AND w.status = 'requires_action' AND w.expires_at < sqlc.arg(now)::timestamptz AND w.checkout_session_id IS NULL
      AND w.collection_type NOT IN ('stripe_checkout', 'solana_pay')
    LIMIT sqlc.arg(row_limit)::int
);

-- name: ListLapsedStripePages :many
-- Invoice collections on a Stripe Checkout page past their deadline, a
-- bounded batch, oldest first: each is asked of Stripe before it closes.
SELECT * FROM billing.payment_collections
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'requires_action' AND collection_type = 'stripe_checkout'
  AND expires_at < sqlc.arg(now)::timestamptz AND checkout_session_id IS NULL
ORDER BY expires_at, id
LIMIT sqlc.arg(row_limit)::int;

-- name: ExtendWaitingCollection :execrows
-- A page whose payment its provider is still processing waits until
-- expires_at, when it is asked again.
UPDATE billing.payment_collections
SET expires_at = sqlc.arg(expires_at)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'requires_action';

-- name: BindSolanaCollection :execrows
UPDATE billing.payment_collections SET
    reference = sqlc.arg(reference),
    rail_state = COALESCE(rail_state, '{}'::jsonb) || sqlc.arg(rail_state)::jsonb,
    updated_at = sqlc.arg(updated_at)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND collection_type = 'solana_pay'
  AND status = 'requires_action'
  AND (reference IS NULL OR reference = sqlc.arg(reference))
  AND (COALESCE(rail_state ->> 'payer', '') = '' OR rail_state ->> 'payer' = sqlc.arg(payer)::text);

-- name: SaveSolanaSubscriptionPDA :execrows
-- Only the wallet bound to the live reference can prepare its subscription.
UPDATE billing.payment_collections
SET rail_state = jsonb_set(rail_state, '{subscription_pda}', to_jsonb(sqlc.arg(subscription_pda)::text)),
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND collection_type = 'solana_pay' AND status = 'requires_action'
  AND reference = sqlc.arg(reference)::text
  AND rail_state ->> 'subscriber_wallet' = sqlc.arg(wallet)::text
  AND (rail_state ->> 'subscription_pda' IS NULL OR rail_state ->> 'subscription_pda' = sqlc.arg(subscription_pda)::text);

-- Binds a verified landed Solana transaction to the one collection it
-- settles. Zero rows: the collection is already settled by another
-- transaction. A unique violation (payment_collections_solana_transaction_id_key):
-- the transaction already settles another collection.
-- name: ClaimSolanaCollectionSignature :execrows
UPDATE billing.payment_collections SET transaction_id = sqlc.arg(signature)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND rail = 'solana'
  AND (transaction_id IS NULL OR transaction_id = sqlc.arg(signature)::text);

-- name: GetCardCaptureAccountsForShare :one
-- Recheck the PSP and custodian identities after vendor metadata readback,
-- inside only the short local attachment transaction.
SELECT sqlc.embed(p),sqlc.embed(c) FROM billing.psps p
JOIN billing.card_vaults c ON c.merchant_id=p.merchant_id AND c.id=sqlc.arg(card_vault_id)::uuid
WHERE p.merchant_id=sqlc.arg(merchant_id)::uuid AND p.id=sqlc.arg(psp_id)::uuid
FOR SHARE OF p,c;

-- name: CountInvoiceFailedCollectionsByPSP :many
-- An invoice's failed collections, by the PSP each went through.
SELECT psp_id::uuid AS psp_id, count(*)::int AS failed FROM billing.payment_collections
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid
  AND status = 'failed_terminal'
GROUP BY psp_id;

-- name: CountCheckoutSessionFailedCollectionsByPSP :many
-- A checkout session's failed collections, by the PSP each went through.
SELECT psp_id::uuid AS psp_id, count(*)::int AS failed FROM billing.payment_collections
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
  AND status = 'failed_terminal'
GROUP BY psp_id;
