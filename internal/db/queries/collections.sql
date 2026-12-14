-- billing.payment_collections: interactive payment pages and wallets that pay
-- one invoice or checkout session. Direct card-charge collections live on
-- billing.actions (collection_bound_at). Settlement writes the money facts on
-- interactive collections; the action runner never touches this table.

-- name: GetCollection :one
SELECT * FROM billing.payment_collections
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: LockCheckoutCollection :one
SELECT * FROM billing.payment_collections
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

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

-- name: BindActionCollection :execrows
-- Makes an action written in this transaction the direct collection of an
-- invoice or checkout session, from now; the partial live-collection index on
-- billing.actions refuses a second live action on the same payable, and the
-- NOT EXISTS guard refuses binding while a live interactive collection holds
-- the same payable. Binding it again to the same payable with the same terms
-- changes nothing.
UPDATE billing.actions
SET customer_id = COALESCE(customer_id, sqlc.arg(customer_id)::uuid),
    invoice_id = COALESCE(invoice_id, sqlc.narg(invoice_id)::uuid),
    checkout_session_id = COALESCE(checkout_session_id, sqlc.narg(checkout_session_id)::uuid),
    amount = COALESCE(amount, sqlc.arg(amount)::bigint),
    currency = COALESCE(currency, sqlc.arg(currency)::text),
    collection_bound_at = COALESCE(collection_bound_at, sqlc.arg(now)::timestamptz),
    updated_at = CASE WHEN collection_bound_at IS NULL THEN sqlc.arg(now)::timestamptz ELSE updated_at END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND psp_id IS NOT NULL
  AND (
      (
          collection_bound_at IS NULL
          AND (customer_id IS NULL OR customer_id = sqlc.arg(customer_id)::uuid)
          AND (invoice_id IS NULL OR invoice_id IS NOT DISTINCT FROM sqlc.narg(invoice_id)::uuid)
          AND (checkout_session_id IS NULL OR checkout_session_id IS NOT DISTINCT FROM sqlc.narg(checkout_session_id)::uuid)
          AND (amount IS NULL OR amount = sqlc.arg(amount)::bigint)
          AND (currency IS NULL OR currency = sqlc.arg(currency)::text)
          AND NOT EXISTS (
              SELECT 1 FROM billing.payment_collections pc
              WHERE pc.merchant_id = billing.actions.merchant_id
                AND pc.status = 'requires_action'
                AND (
                    (sqlc.narg(invoice_id)::uuid IS NOT NULL AND pc.invoice_id = sqlc.narg(invoice_id)::uuid)
                    OR (sqlc.narg(checkout_session_id)::uuid IS NOT NULL AND pc.checkout_session_id = sqlc.narg(checkout_session_id)::uuid)
                )
          )
      )
      OR (
          collection_bound_at IS NOT NULL
          AND customer_id = sqlc.arg(customer_id)::uuid
          AND invoice_id IS NOT DISTINCT FROM sqlc.narg(invoice_id)::uuid
          AND checkout_session_id IS NOT DISTINCT FROM sqlc.narg(checkout_session_id)::uuid
          AND amount = sqlc.arg(amount)::bigint
          AND currency = sqlc.arg(currency)::text
      )
  );

-- name: SetActionPaymentID :execrows
-- Records the settled payment on a direct charge action (write-once).
UPDATE billing.actions
SET payment_id = sqlc.arg(payment_id)::uuid,
    updated_at = COALESCE(sqlc.narg(now)::timestamptz, now())
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND payment_id IS NULL;

-- name: MergeCollectionRailState :execrows
-- A waiting collection's page or wallet state, as its provider opened it.
UPDATE billing.payment_collections
SET rail_state = COALESCE(rail_state, '{}'::jsonb) || sqlc.arg(rail_state)::jsonb, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'requires_action';

-- name: CloseCollection :execrows
-- Ends an interactive collection waiting on its customer without money:
-- failed_terminal (declined, or its page lapsed) or expired.
UPDATE billing.payment_collections
SET status = sqlc.arg(status)::text, last_failure_reason = sqlc.narg(reason)::text, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'requires_action' AND sqlc.arg(status)::text IN ('failed_terminal', 'expired');

-- name: SettleCollection :execrows
-- Money moved for an interactive collection: it names its payment and
-- transaction. A waiting page or wallet succeeds, as does a closed hosted page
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
  AND status IN ('requires_action', 'failed_terminal', 'expired');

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
-- Collections on a Stripe Checkout page past their deadline, a
-- bounded batch, oldest first: each is asked of Stripe before it closes.
SELECT * FROM billing.payment_collections
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'requires_action' AND collection_type = 'stripe_checkout'
  AND expires_at < sqlc.arg(now)::timestamptz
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
SELECT psp_id::uuid AS psp_id, count(*)::int AS failed FROM (
    SELECT psp_id FROM billing.payment_collections
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid
      AND status = 'failed_terminal'
    UNION ALL
    SELECT psp_id FROM billing.actions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid
      AND collection_bound_at IS NOT NULL AND status = 'failed_terminal' AND psp_id IS NOT NULL
) failed
GROUP BY psp_id;

-- name: CountCheckoutSessionFailedCollectionsByPSP :many
-- A checkout session's failed collections, by the PSP each went through.
SELECT psp_id::uuid AS psp_id, count(*)::int AS failed FROM (
    SELECT psp_id FROM billing.payment_collections
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
      AND status = 'failed_terminal'
    UNION ALL
    SELECT psp_id FROM billing.actions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
      AND collection_bound_at IS NOT NULL AND status = 'failed_terminal' AND psp_id IS NOT NULL
) failed
GROUP BY psp_id;
