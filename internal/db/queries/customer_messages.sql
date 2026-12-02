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
