-- The row lock and the reads that guard a change to a saved card's
-- custody.

-- name: LockPaymentMethodForCustodyRemap :one
-- Take the row lock first so a concurrent charge site reading the same
-- instrument cannot straddle a change to its custody.
SELECT * FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: CountInFlightChargeIntentsForPaymentMethod :one
-- In-flight or unknown_needs_verify intents of subscriptions charging this
-- method: no charge may straddle a custody change. Both states clear on their
-- own, so a non-zero count means retry later, not failure.
SELECT count(*)::bigint FROM billing.actions ri
JOIN billing.subscriptions s ON s.merchant_id = ri.merchant_id AND s.id = ri.subscription_id
LEFT JOIN billing.customers cu ON cu.merchant_id = s.merchant_id AND cu.id = s.customer_id AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.card_subscription
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND ri.merchant_id = sqlc.arg(merchant_id)::uuid
  AND COALESCE(s.payment_method_id, cu.default_payment_method_id) = sqlc.arg(payment_method_id)::uuid
  AND s.deleted_at IS NULL
  AND ri.status = ANY (ARRAY['in_flight'::text, 'unknown_needs_verify'::text]);

-- name: CountUnresolvedOperationsNamingPaymentMethod :one
-- Unresolved intents whose column or frozen payload names this method, with or
-- without a subscription (an invoice collection or account updater has none).
-- They are judged against the custody they froze, so a custody change or
-- erasure waits for them.
SELECT count(*)::bigint FROM billing.actions ri
WHERE ri.merchant_id = sqlc.arg(merchant_id)::uuid
  AND ri.status = ANY (ARRAY['pending'::text, 'in_flight'::text, 'failed_retryable'::text, 'unknown_needs_verify'::text])
  AND (ri.payment_method_id = sqlc.arg(payment_method_id)::uuid
       OR (CASE WHEN ri.intent_type='initial_membership' THEN ri.payload->'terms'->>'payment_method_id' ELSE ri.payload->>'payment_method_id' END) = sqlc.arg(payment_method_id)::uuid::text
       OR (ri.intent_type = 'nmi_payment_source_update'
           AND sqlc.arg(payment_method_id)::uuid::text IN (ri.payload->>'new_payment_method_id', ri.payload->>'old_payment_method_id')));

-- name: CountUnresolvedProviderStopsForPaymentMethod :one
-- Unresolved provider_cancel actions for subscriptions paid by this card
-- (directly or as the customer's followed default), including canceled ones
-- whose provider schedule stop has not yet succeeded.
SELECT count(*)::bigint FROM billing.actions a
JOIN billing.subscriptions s ON s.merchant_id = a.merchant_id AND s.id = a.subscription_id
LEFT JOIN billing.customers cu ON cu.merchant_id = s.merchant_id AND cu.id = s.customer_id
    AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.card_subscription
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid
  AND a.intent_type = 'provider_cancel'
  AND a.status = ANY (ARRAY['pending'::text, 'in_flight'::text, 'failed_retryable'::text, 'unknown_needs_verify'::text])
  AND s.deleted_at IS NULL
  AND COALESCE(s.payment_method_id, cu.default_payment_method_id) = sqlc.arg(payment_method_id)::uuid;

-- name: CountOpenPayablesForPaymentMethod :one
-- Open/processing invoices or open checkout sessions naming this card.
SELECT (
    (SELECT count(*) FROM billing.invoices i
     WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
       AND i.payment_method_id = sqlc.arg(payment_method_id)::uuid
       AND i.status = 'open'
       AND i.payment_status IN ('processing', 'requires_action'))
    +
    (SELECT count(*) FROM billing.checkout_sessions cs
     WHERE cs.merchant_id = sqlc.arg(merchant_id)::uuid
       AND cs.payment_method_id = sqlc.arg(payment_method_id)::uuid
       AND cs.status = 'open')
)::bigint;

-- name: CountUnresolvedRefundsForPaymentMethod :one
-- Unresolved refund actions or pending refund rows referencing a charge made on
-- this card.
SELECT (
    (SELECT count(*) FROM billing.actions a
     JOIN billing.payments p ON p.merchant_id = a.merchant_id AND p.id = a.payment_id
     WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid
       AND a.intent_type = 'refund'
       AND a.status = ANY (ARRAY['pending'::text, 'in_flight'::text, 'failed_retryable'::text, 'unknown_needs_verify'::text])
       AND p.payment_method_id = sqlc.arg(payment_method_id)::uuid)
    +
    (SELECT count(*) FROM billing.payments r
     JOIN billing.payments orig ON orig.merchant_id = r.merchant_id AND orig.id = r.refunded_payment_id
     WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid
       AND r.reversal_kind = 'refund'
       AND r.status = 'pending'
       AND r.deleted_at IS NULL
       AND orig.payment_method_id = sqlc.arg(payment_method_id)::uuid)
)::bigint;

-- name: CountLiveRecurringOrUnscheduledMandatesForPaymentMethod :one
-- Active or awaiting-reconsent recurring or unscheduled mandates on this card.
SELECT count(*)::bigint FROM billing.mandates m
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid
  AND m.payment_method_id = sqlc.arg(payment_method_id)::uuid
  AND m.kind IN ('recurring', 'unscheduled')
  AND m.status IN ('active', 'requires_reconsent');

-- name: IsCustomerDefaultPaymentMethod :one
SELECT EXISTS (
    SELECT 1 FROM billing.customers c
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
      AND c.default_payment_method_id = sqlc.arg(payment_method_id)::uuid
);

-- name: GetPaymentMethodForCustodianToken :one
-- The instrument a custodian token addresses.
SELECT * FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND card_vault_id = sqlc.arg(card_vault_id)::uuid
  AND rail_method_ref = sqlc.arg(rail_method_ref)::text
LIMIT 1;
