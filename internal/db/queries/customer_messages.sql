-- name: CustomerMessageOnTestPSP :one
-- Whether the fact's PSP, payment, invoice or subscription is on a PSP that
-- moves no real money.
SELECT EXISTS (
    SELECT 1 FROM billing.psps p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND NOT p.live
      AND p.id IN (
        SELECT pm.psp_id FROM billing.payments pm WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = sqlc.narg(payment_id)::uuid
        UNION ALL
        SELECT o.psp_id FROM billing.invoices o WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid AND o.id = sqlc.narg(invoice_id)::uuid
        UNION ALL
        SELECT s.psp_id FROM billing.subscriptions s WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.narg(subscription_id)::uuid
        UNION ALL
        SELECT sqlc.narg(psp_id)::uuid
      )
)::boolean AS test_environment;

-- name: CustomerMessageCard :one
-- The last four digits of the card a customer message is about: its
-- payment's when it names one, else its subscription's own card, else the
-- customer's default card. '' for none.
SELECT COALESCE(CASE WHEN sqlc.narg(payment_id)::uuid IS NOT NULL THEN
    (SELECT p.card_last4 FROM billing.payments p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.narg(payment_id)::uuid)
ELSE COALESCE(
    (SELECT m.card_last4 FROM billing.subscriptions s
     JOIN billing.payment_methods m ON m.merchant_id = s.merchant_id AND m.id = s.payment_method_id
     WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.narg(subscription_id)::uuid),
    (SELECT m.card_last4 FROM billing.customers c
     JOIN billing.payment_methods m ON m.merchant_id = c.merchant_id AND m.id = c.default_payment_method_id
     WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(customer_id)::uuid))
END, '')::text AS card_last4;
