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

-- name: CustomerMessageLocale :one
-- The customer's BCP-47 language tag as OpenRails observed it on checkout:
-- from the fact's subscription's checkout session, else its invoice's, else
-- the customer's most recent checkout session that recorded one. '' for none.
SELECT COALESCE(
    (SELECT cs.language FROM billing.subscriptions s
     JOIN billing.checkout_sessions cs ON cs.merchant_id = s.merchant_id AND cs.id = s.checkout_session_id
     WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.narg(subscription_id)::uuid AND cs.language IS NOT NULL),
    (SELECT cs.language FROM billing.checkout_sessions cs
     WHERE cs.merchant_id = sqlc.arg(merchant_id)::uuid AND cs.invoice_id = sqlc.narg(invoice_id)::uuid AND cs.language IS NOT NULL
     LIMIT 1),
    (SELECT cs.language FROM billing.checkout_sessions cs
     WHERE cs.merchant_id = sqlc.arg(merchant_id)::uuid AND cs.customer_id = sqlc.arg(customer_id)::uuid AND cs.language IS NOT NULL
     ORDER BY cs.created_at DESC, cs.id DESC
     LIMIT 1),
    ''
)::text AS locale;

-- name: CustomerMessageBrand :one
-- The originating site brand key recorded for a customer notice: from the
-- fact's subscription's checkout session, else its invoice's checkout session
-- or metadata, else the customer's most recent checkout session that recorded
-- one. '' falls back to the merchant slug.
SELECT COALESCE(
    (SELECT cs.brand FROM billing.subscriptions s
     JOIN billing.checkout_sessions cs ON cs.merchant_id = s.merchant_id AND cs.id = s.checkout_session_id
     WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.narg(subscription_id)::uuid AND cs.brand IS NOT NULL),
    (SELECT COALESCE(cs.brand, NULLIF(btrim(i.metadata->>'brand'), ''))
     FROM billing.invoices i
     LEFT JOIN billing.checkout_sessions cs ON cs.merchant_id = i.merchant_id AND cs.id = i.checkout_session_id
     WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.id = sqlc.narg(invoice_id)::uuid
       AND (cs.brand IS NOT NULL OR NULLIF(btrim(i.metadata->>'brand'), '') IS NOT NULL)),
    (SELECT cs.brand FROM billing.checkout_sessions cs
     WHERE cs.merchant_id = sqlc.arg(merchant_id)::uuid AND cs.invoice_id = sqlc.narg(invoice_id)::uuid AND cs.brand IS NOT NULL
     LIMIT 1),
    (SELECT cs.brand FROM billing.checkout_sessions cs
     WHERE cs.merchant_id = sqlc.arg(merchant_id)::uuid AND cs.customer_id = sqlc.arg(customer_id)::uuid AND cs.brand IS NOT NULL
     ORDER BY cs.created_at DESC, cs.id DESC
     LIMIT 1),
    ''
)::text AS brand;
