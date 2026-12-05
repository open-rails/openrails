-- billing.provider_intents as collections: the operations that pay one
-- invoice or checkout session. The runner moves an operation it executes;
-- settlement writes the money facts on any collection and moves only the
-- statuses the runner does not own.

-- name: GetCollection :one
SELECT * FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND num_nonnulls(invoice_id, checkout_session_id) = 1;

-- name: CreateCollection :exec
-- A payment page or wallet collection: it waits on its customer from the
-- start, until expires_at. The runner never claims it.
INSERT INTO billing.provider_intents (
    id, merchant_id, rail, intent_type, idempotency_key, status, next_attempt_at, origin, origin_reason, actor,
    psp_id, customer_id, invoice_id, checkout_session_id, amount, currency, reference, expires_at, rail_state,
    bound_at, created_at, updated_at
) VALUES (
    sqlc.arg(id)::uuid, sqlc.arg(merchant_id)::uuid, sqlc.arg(rail)::text, sqlc.arg(intent_type)::text,
    sqlc.arg(intent_type)::text || ':' || sqlc.arg(id)::uuid::text, 'requires_action', sqlc.arg(now)::timestamptz,
    'user', 'purchase payment', sqlc.arg(customer_id)::uuid::text,
    sqlc.arg(psp_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.narg(invoice_id)::uuid, sqlc.narg(checkout_session_id)::uuid,
    sqlc.arg(amount)::bigint, sqlc.arg(currency)::text, sqlc.narg(reference)::text, sqlc.arg(expires_at)::timestamptz,
    sqlc.narg(rail_state)::jsonb, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
);

-- name: BindCollection :execrows
-- Makes an operation written in this transaction the collection of an
-- invoice or checkout session, from now; the live-collection index refuses a
-- second live one. Binding it again to the same payable changes nothing.
UPDATE billing.provider_intents
SET customer_id = sqlc.arg(customer_id)::uuid, invoice_id = sqlc.narg(invoice_id)::uuid,
    checkout_session_id = sqlc.narg(checkout_session_id)::uuid, amount = sqlc.arg(amount)::bigint,
    currency = sqlc.arg(currency)::text, bound_at = COALESCE(bound_at, sqlc.arg(now)::timestamptz),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND (num_nonnulls(invoice_id, checkout_session_id) = 0
       OR (customer_id = sqlc.arg(customer_id)::uuid AND invoice_id IS NOT DISTINCT FROM sqlc.narg(invoice_id)::uuid
           AND checkout_session_id IS NOT DISTINCT FROM sqlc.narg(checkout_session_id)::uuid
           AND amount = sqlc.arg(amount)::bigint AND currency = sqlc.arg(currency)::text));

-- name: MergeCollectionRailState :execrows
-- A waiting collection's page or wallet state, as its provider opened it.
UPDATE billing.provider_intents
SET rail_state = COALESCE(rail_state, '{}'::jsonb) || sqlc.arg(rail_state)::jsonb, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'requires_action';

-- name: CloseCollection :execrows
-- Ends a collection waiting on its customer without money: failed_terminal
-- (declined, or its page lapsed) or expired. The runner closes its own.
UPDATE billing.provider_intents
SET status = sqlc.arg(status)::text, last_failure_reason = sqlc.narg(reason)::text, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'requires_action' AND sqlc.arg(status)::text IN ('failed_terminal', 'expired');

-- name: SettleCollection :execrows
-- Money moved for a collection: it names its payment and transaction. A
-- waiting page succeeds, as does a closed one money proves paid late; a run
-- status is left to the runner's completion in this transaction. A settled
-- collection keeps its first payment.
UPDATE billing.provider_intents
SET payment_id = sqlc.arg(payment_id)::uuid,
    transaction_id = COALESCE(sqlc.narg(transaction_id)::text, transaction_id),
    status = CASE WHEN status = 'requires_action'
                    OR (status IN ('failed_terminal', 'expired') AND intent_type IN ('stripe_checkout', 'ccbill_flexform', 'solana_pay'))
                  THEN 'succeeded' ELSE status END,
    executed_at = CASE WHEN status = 'requires_action'
                         OR (status IN ('failed_terminal', 'expired') AND intent_type IN ('stripe_checkout', 'ccbill_flexform', 'solana_pay'))
                       THEN sqlc.arg(now)::timestamptz ELSE executed_at END,
    last_failure_reason = CASE WHEN status IN ('requires_action', 'failed_terminal', 'expired')
                                AND intent_type IN ('stripe_checkout', 'ccbill_flexform', 'solana_pay')
                               THEN NULL ELSE last_failure_reason END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND num_nonnulls(invoice_id, checkout_session_id) = 1
  AND status <> 'succeeded' AND payment_id IS NULL;

-- name: ExpireWaitingCollections :execrows
-- Invoice collections still waiting on their customer past their deadline, a
-- bounded batch. A checkout session's expire with it; a Stripe page closes only
-- on Stripe's word (ListLapsedStripePages).
UPDATE billing.provider_intents
SET status = 'expired', last_failure_reason = 'the customer did not pay before it expired', updated_at = sqlc.arg(now)::timestamptz
WHERE status = 'requires_action'
  AND ctid IN (
    SELECT w.ctid FROM billing.provider_intents w
    WHERE w.merchant_id = sqlc.arg(merchant_id)::uuid
      AND w.status = 'requires_action' AND w.expires_at < sqlc.arg(now)::timestamptz AND w.checkout_session_id IS NULL
      AND w.intent_type <> 'stripe_checkout'
    LIMIT sqlc.arg(row_limit)::int
);

-- name: ListLapsedStripePages :many
-- Invoice collections on a Stripe Checkout page past their deadline, a
-- bounded batch, oldest first: each is asked of Stripe before it closes.
SELECT * FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'requires_action' AND intent_type = 'stripe_checkout'
  AND expires_at < sqlc.arg(now)::timestamptz AND checkout_session_id IS NULL
ORDER BY expires_at, id
LIMIT sqlc.arg(row_limit)::int;

-- name: ExtendWaitingCollection :execrows
-- A page whose payment its provider is still processing waits until
-- expires_at, when it is asked again.
UPDATE billing.provider_intents
SET expires_at = sqlc.arg(expires_at)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'requires_action';

-- name: BindSolanaCollection :execrows
UPDATE billing.provider_intents SET
    reference = sqlc.arg(reference),
    rail_state = COALESCE(rail_state, '{}'::jsonb) || sqlc.arg(rail_state)::jsonb,
    updated_at = sqlc.arg(updated_at)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND intent_type = 'solana_pay'
  AND status = 'requires_action'
  AND (reference IS NULL OR reference = sqlc.arg(reference))
  AND (COALESCE(rail_state ->> 'payer', '') = '' OR rail_state ->> 'payer' = sqlc.arg(payer)::text);

-- name: SaveSolanaSubscriptionPDA :execrows
-- Only the wallet bound to the live reference can prepare its subscription.
UPDATE billing.provider_intents
SET rail_state = jsonb_set(rail_state, '{subscription_pda}', to_jsonb(sqlc.arg(subscription_pda)::text)),
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND intent_type = 'solana_pay' AND status = 'requires_action'
  AND reference = sqlc.arg(reference)::text
  AND rail_state ->> 'subscriber_wallet' = sqlc.arg(wallet)::text
  AND (rail_state ->> 'subscription_pda' IS NULL OR rail_state ->> 'subscription_pda' = sqlc.arg(subscription_pda)::text);

-- Binds a verified landed Solana transaction to the one collection it
-- settles. Zero rows: the collection is already settled by another
-- transaction. A unique violation (provider_intents_solana_transaction_id_key):
-- the transaction already settles another collection.
-- name: ClaimSolanaCollectionSignature :execrows
UPDATE billing.provider_intents SET transaction_id = sqlc.arg(signature)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND rail = 'solana' AND num_nonnulls(invoice_id, checkout_session_id) = 1
  AND (transaction_id IS NULL OR transaction_id = sqlc.arg(signature)::text);

-- name: GetCardCaptureAccountsForShare :one
-- Recheck the PSP and custodian identities after vendor metadata readback,
-- inside only the short local attachment transaction.
SELECT sqlc.embed(p),sqlc.embed(c) FROM billing.psps p
JOIN billing.custodians c ON c.merchant_id=p.merchant_id AND c.id=sqlc.arg(custodian_id)::uuid
WHERE p.merchant_id=sqlc.arg(merchant_id)::uuid AND p.id=sqlc.arg(psp_id)::uuid
FOR SHARE OF p,c;

-- name: CountInvoiceFailedCollectionsByPSP :many
-- An invoice's failed collections, by the PSP each went through.
SELECT psp_id::uuid AS psp_id, count(*)::int AS failed FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid
  AND status = 'failed_terminal'
GROUP BY psp_id;

-- name: CountCheckoutSessionFailedCollectionsByPSP :many
-- A checkout session's failed collections, by the PSP each went through.
SELECT psp_id::uuid AS psp_id, count(*)::int AS failed FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
  AND status = 'failed_terminal'
GROUP BY psp_id;
