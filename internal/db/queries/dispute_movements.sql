-- name: ConfirmStripeMovementIdentity :execrows
-- A Stripe read can prove the provider reference of a cash row already
-- linked by the case. Keep the booked row and its immutable principal.
UPDATE billing.payments p SET
    transaction_id = sqlc.arg(transaction_id)::text,
    occurred_at = sqlc.arg(occurred_at)::timestamptz,
    chargeback_payment_id = sqlc.narg(chargeback_payment_id)::uuid,
    metadata = CASE WHEN p.reversal_kind = 'chargeback' THEN
        COALESCE(p.metadata, '{}'::jsonb) || jsonb_build_object('stripe_dispute_id', sqlc.arg(dispute_ref)::text)
        ELSE p.metadata END
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(id)::uuid
  AND p.rail = 'stripe' AND p.reversal_kind IN ('chargeback', 'dispute_reversal')
  AND p.status = 'succeeded' AND p.deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.payments other
      WHERE other.merchant_id = p.merchant_id AND other.psp_id = p.psp_id
        AND other.transaction_id = sqlc.arg(transaction_id)::text AND other.id <> p.id
  );

-- name: SubscriptionHasControllingStripeDispute :one
SELECT EXISTS (
    SELECT 1 FROM billing.disputes d
    JOIN billing.payments sale ON sale.merchant_id = d.merchant_id AND sale.id = d.payment_id
    WHERE d.merchant_id = sqlc.arg(merchant_id)::uuid AND d.rail = 'stripe'
      AND d.kind <> 'fraud_warning' AND sale.deleted_at IS NULL
      AND (sale.subscription_id = sqlc.arg(subscription_id)::uuid OR EXISTS (
          SELECT 1 FROM billing.invoice_lines l
          WHERE l.merchant_id = sale.merchant_id AND l.invoice_id = sale.invoice_id
            AND l.subscription_id = sqlc.arg(subscription_id)::uuid))
      AND (d.status = 'open' OR (d.kind = 'chargeback' AND (
          d.status IN ('lost', 'unreported') OR d.reversal_payment_id IS NULL OR EXISTS (
              SELECT 1 FROM billing.payments debit
              WHERE debit.merchant_id = sale.merchant_id AND debit.refunded_payment_id = sale.id
                AND debit.reversal_kind = 'chargeback' AND debit.status = 'succeeded' AND debit.deleted_at IS NULL
                AND (debit.id = d.reversal_payment_id OR debit.metadata ->> 'stripe_dispute_id' = d.provider_ref)
                AND -debit.amount > COALESCE((
                    SELECT SUM(credit.amount) FROM billing.payments credit
                    WHERE credit.merchant_id = debit.merchant_id AND credit.chargeback_payment_id = debit.id
                      AND credit.status = 'succeeded' AND credit.deleted_at IS NULL
                ), 0)
          )
      )))
)::boolean;
