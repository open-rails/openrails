-- name: CreateCapturedPaymentMethod :execrows
INSERT INTO billing.payment_methods
(id,merchant_id,customer_id,rail,custodian,card_vault_id,charge_via,status,setup_ref,capture,billing_details,vault_environment,created_at,updated_at)
SELECT sqlc.arg(id)::uuid,sqlc.arg(merchant_id)::uuid,sqlc.arg(customer_id)::uuid,sqlc.arg(rail)::text,sqlc.arg(custodian)::text,sqlc.arg(card_vault_id)::uuid,'pan_proxy','requires_action',sqlc.arg(setup_ref)::text,sqlc.arg(capture)::jsonb,sqlc.narg(billing_details)::jsonb,c.environment,sqlc.arg(now)::timestamptz,sqlc.arg(now)::timestamptz
FROM billing.card_vaults c
WHERE c.merchant_id=sqlc.arg(merchant_id)::uuid AND c.id=sqlc.arg(card_vault_id)::uuid
ON CONFLICT (merchant_id,id) DO NOTHING;

-- name: GetCapturedPaymentMethodForUpdate :one
SELECT * FROM billing.payment_methods
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid AND capture IS NOT NULL
FOR UPDATE;

-- name: GetCapturedInstrument :one
SELECT * FROM billing.payment_methods
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND card_vault_id=sqlc.arg(card_vault_id)::uuid
AND rail_customer_ref=sqlc.arg(vendor_customer_id)::text AND rail_method_ref=sqlc.arg(vendor_method_id)::text
AND custodian=sqlc.arg(custodian)::text AND psp_id IS NULL;

-- name: CompleteCapturedPaymentMethod :execrows
-- The pending resource becomes the instrument, or points at the same customer's
-- already stored instrument. Replaying never reactivates a removed card.
UPDATE billing.payment_methods SET
    status=CASE WHEN sqlc.narg(replacement)::uuid IS NULL THEN 'active' ELSE 'replaced' END,
    replaced_by_id=sqlc.narg(replacement)::uuid, setup_ref=NULL, capture=sqlc.arg(capture)::jsonb,
    rail_customer_ref=CASE WHEN sqlc.narg(replacement)::uuid IS NULL THEN sqlc.arg(vendor_customer_id)::text ELSE NULL END,
    rail_method_ref=CASE WHEN sqlc.narg(replacement)::uuid IS NULL THEN sqlc.arg(vendor_method_id)::text ELSE NULL END,
    card_brand=sqlc.narg(card_brand)::text,card_last4=sqlc.narg(card_last4)::text,
    card_exp_month=sqlc.narg(card_exp_month)::smallint,card_exp_year=sqlc.narg(card_exp_year)::smallint,
    retention_due_at=CASE
        WHEN sqlc.narg(replacement)::uuid IS NULL
         AND custodian <> 'stripe'
         AND sqlc.narg(card_exp_month)::smallint BETWEEN 1 AND 12
         AND sqlc.narg(card_exp_year)::smallint BETWEEN 2000 AND 2199
        THEN (make_date(sqlc.narg(card_exp_year)::smallint, sqlc.narg(card_exp_month)::smallint, 1) + interval '14 months') AT TIME ZONE 'UTC'
        ELSE NULL
    END,
    updated_at=sqlc.arg(now)::timestamptz
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid AND status='requires_action';

-- name: ExpireCapturedPaymentMethod :execrows
UPDATE billing.payment_methods
SET status='removed',setup_ref=NULL,
    capture=capture-'secret_ciphertext',
    erasure_operation_id=NULL,
    erased_at=COALESCE(erased_at,sqlc.arg(now)::timestamptz),
    erased_by=COALESCE(erased_by,'provider'),
    erasure_reason=COALESCE(erasure_reason,'provider_detached'),
    updated_at=sqlc.arg(now)::timestamptz
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid
AND status='requires_action' AND capture IS NOT NULL
AND (capture->>'expires_at')::timestamptz<=sqlc.arg(now)::timestamptz;

-- name: CountInvalidPaymentMethodCaptureReferences :one
SELECT count(*) FROM billing.payment_methods pm
WHERE pm.merchant_id=sqlc.arg(merchant_id)::uuid AND pm.capture IS NOT NULL
AND (
 NOT EXISTS(SELECT 1 FROM billing.card_vaults c WHERE c.merchant_id=pm.merchant_id AND c.id::text=pm.capture->>'custodian_id' AND c.kind=pm.custodian AND c.account_id=pm.capture->>'account_id')
 OR EXISTS(SELECT 1 FROM billing.payment_methods target WHERE target.merchant_id=pm.merchant_id AND target.customer_id<>pm.customer_id AND target.id::text=pm.capture->>'payment_method_id')
);
