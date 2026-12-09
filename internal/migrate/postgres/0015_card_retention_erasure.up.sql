-- Add explicit vault erasure tracking, retention due scheduling, and vault
-- environment pinning to billing.payment_methods, and create
-- billing.retired_credentials for superseded custodian handles awaiting
-- scheduled erasure.

ALTER TABLE billing.payment_methods
    ADD COLUMN erasure_operation_id uuid,
    ADD COLUMN erased_at timestamptz,
    ADD COLUMN erased_by text CHECK (erased_by IN ('customer', 'staff', 'retention', 'provider', 'purge')),
    ADD COLUMN erasure_reason text CHECK (erasure_reason IN ('owner_request', 'closed', 'compromised', 'expired', 'merchant_purge', 'provider_detached')),
    ADD COLUMN retention_due_at timestamptz,
    ADD COLUMN vault_environment text CHECK (vault_environment IN ('live', 'test', 'sandbox'));

COMMENT ON COLUMN billing.payment_methods.erasure_operation_id IS 'In-flight method_delete action fencing this card while its vault erasure is unresolved; cleared when erasure completes or the action ends without succeeding.';
COMMENT ON COLUMN billing.payment_methods.erased_at IS 'When the card''s credential was confirmed erased from its vault (or reported detached/gone by the provider); NULL while the vault may still hold it.';
COMMENT ON COLUMN billing.payment_methods.erased_by IS 'Who initiated the confirmed erasure: customer, staff, retention, provider, or purge.';
COMMENT ON COLUMN billing.payment_methods.erasure_reason IS 'Why the credential was erased: owner_request, closed, compromised, expired, merchant_purge, or provider_detached.';
COMMENT ON COLUMN billing.payment_methods.retention_due_at IS 'Earliest instant this unerased card becomes eligible for automated retention evaluation; NULL when not scheduled.';
COMMENT ON COLUMN billing.payment_methods.vault_environment IS 'The vault account''s environment (live, test, sandbox) when the card was vaulted; NMI erasure refuses when the active PSP environment differs.';

-- Backfill vault_environment from each card's vault or owning PSP.
UPDATE billing.payment_methods pm
SET vault_environment = COALESCE(c.environment, p.environment)
FROM billing.card_vaults c
LEFT JOIN billing.psps p ON p.merchant_id = c.merchant_id AND p.id = c.psp_id
WHERE c.merchant_id = pm.merchant_id
  AND c.id = pm.card_vault_id
  AND pm.vault_environment IS NULL;

-- Backfill confirmed erasures from succeeded method_delete actions.
UPDATE billing.payment_methods pm
SET erased_at = COALESCE(a.executed_at, a.updated_at),
    erased_by = CASE a.origin
        WHEN 'user' THEN 'customer'
        WHEN 'admin' THEN 'staff'
        ELSE 'retention'
    END,
    erasure_reason = 'owner_request',
    erasure_operation_id = NULL
FROM billing.actions a
WHERE a.merchant_id = pm.merchant_id
  AND a.intent_type = 'method_delete'
  AND a.idempotency_key = 'payment_method_delete:' || pm.id::text
  AND a.status = 'succeeded'
  AND pm.erased_at IS NULL;

-- Backfill in-flight erasure fences from unresolved method_delete actions.
UPDATE billing.payment_methods pm
SET erasure_operation_id = a.id
FROM billing.actions a
WHERE a.merchant_id = pm.merchant_id
  AND a.intent_type = 'method_delete'
  AND a.idempotency_key = 'payment_method_delete:' || pm.id::text
  AND a.status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify')
  AND pm.erased_at IS NULL;

-- Backfill provider-detached/abandoned removed rows that have no method_delete action.
UPDATE billing.payment_methods pm
SET erased_at = pm.updated_at,
    erased_by = 'provider',
    erasure_reason = 'provider_detached',
    erasure_operation_id = NULL
WHERE pm.status = 'removed'
  AND pm.erased_at IS NULL
  AND pm.erasure_operation_id IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.actions a
      WHERE a.merchant_id = pm.merchant_id
        AND a.intent_type = 'method_delete'
        AND a.idempotency_key = 'payment_method_delete:' || pm.id::text
  );

ALTER TABLE billing.payment_methods
    ADD CONSTRAINT payment_methods_erasure_state_check CHECK (
        (erased_at IS NULL AND erased_by IS NULL AND erasure_reason IS NULL)
        OR (erased_at IS NOT NULL AND erased_by IS NOT NULL AND erasure_reason IS NOT NULL AND erasure_operation_id IS NULL)
    );

CREATE INDEX payment_methods_retention_due_idx
    ON billing.payment_methods (retention_due_at, merchant_id, id)
    WHERE erased_at IS NULL AND erasure_operation_id IS NULL AND retention_due_at IS NOT NULL;

COMMENT ON INDEX billing.payment_methods_retention_due_idx IS 'Cross-merchant due-work index for unerased, unfenced cards scheduled for retention evaluation.';

CREATE TABLE billing.retired_credentials (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    custodian text NOT NULL CHECK (custodian IN ('nmi', 'stripe', 'basis_theory', 'hyperswitch', 'platform')),
    card_vault_id uuid NOT NULL,
    psp_id uuid,
    payment_method_id uuid,
    rail_customer_ref text CHECK (rail_customer_ref <> ''),
    rail_method_ref text CHECK (rail_method_ref <> ''),
    vault_environment text CHECK (vault_environment IN ('live', 'test', 'sandbox')),
    reason text NOT NULL CHECK (reason IN ('rotation', 'custody_remap')),
    retired_at timestamptz NOT NULL DEFAULT now(),
    retention_due_at timestamptz NOT NULL,
    erasure_operation_id uuid,
    erased_at timestamptz,
    erased_by text CHECK (erased_by IN ('staff', 'retention', 'provider', 'purge')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT retired_credentials_card_vault_id_custodian_fkey FOREIGN KEY (merchant_id, card_vault_id, custodian) REFERENCES billing.card_vaults (merchant_id, id, kind) ON DELETE RESTRICT,
    CONSTRAINT retired_credentials_card_vault_id_psp_id_fkey FOREIGN KEY (merchant_id, card_vault_id, psp_id) REFERENCES billing.card_vaults (merchant_id, id, psp_id) ON DELETE RESTRICT,
    CONSTRAINT retired_credentials_psp_id_fkey FOREIGN KEY (merchant_id, psp_id) REFERENCES billing.psps (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT retired_credentials_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id) ON DELETE SET NULL (payment_method_id),
    CONSTRAINT retired_credentials_handle_check CHECK (rail_customer_ref IS NOT NULL OR rail_method_ref IS NOT NULL),
    CONSTRAINT retired_credentials_psp_vault_check CHECK ((psp_id IS NOT NULL) = (custodian IN ('nmi', 'stripe'))),
    CONSTRAINT retired_credentials_erasure_check CHECK (
        (erased_at IS NULL AND erased_by IS NULL)
        OR (erased_at IS NOT NULL AND erased_by IS NOT NULL AND erasure_operation_id IS NULL)
    )
);

COMMENT ON TABLE billing.retired_credentials IS 'Superseded custodian or vault handles left behind by card rotations or custody remaps, tracked until their scheduled retention erasure completes.';
COMMENT ON COLUMN billing.retired_credentials.custodian IS 'The vault kind holding this retired credential.';
COMMENT ON COLUMN billing.retired_credentials.card_vault_id IS 'The card vault row owning this retired credential.';
COMMENT ON COLUMN billing.retired_credentials.psp_id IS 'The PSP whose own vault holds the retired handle; NULL for neutral vaults.';
COMMENT ON COLUMN billing.retired_credentials.payment_method_id IS 'The payment_methods row whose rotation or remap retired this handle, if still present.';
COMMENT ON COLUMN billing.retired_credentials.rail_customer_ref IS 'Retired NMI customer_vault_id or vendor customer reference.';
COMMENT ON COLUMN billing.retired_credentials.rail_method_ref IS 'Retired NMI billing_id, Basis Theory/platform token ID, or HyperSwitch method ID.';
COMMENT ON COLUMN billing.retired_credentials.vault_environment IS 'The vault environment (live, test, sandbox) when the credential was retired.';
COMMENT ON COLUMN billing.retired_credentials.reason IS 'How the credential became superseded: rotation or custody_remap.';
COMMENT ON COLUMN billing.retired_credentials.retired_at IS 'When the credential was superseded.';
COMMENT ON COLUMN billing.retired_credentials.retention_due_at IS 'When the superseded credential becomes due for retention erasure.';
COMMENT ON COLUMN billing.retired_credentials.erasure_operation_id IS 'In-flight action fencing this retired credential while erasure is unresolved.';
COMMENT ON COLUMN billing.retired_credentials.erased_at IS 'When the retired credential was confirmed erased from its vault; NULL until then.';
COMMENT ON COLUMN billing.retired_credentials.erased_by IS 'Who erased the retired credential: staff, retention, provider, or purge.';

CREATE UNIQUE INDEX retired_credentials_handle_key
    ON billing.retired_credentials (merchant_id, card_vault_id, rail_customer_ref, rail_method_ref) NULLS NOT DISTINCT;

CREATE INDEX retired_credentials_retention_due_idx
    ON billing.retired_credentials (retention_due_at, merchant_id, id)
    WHERE erased_at IS NULL AND erasure_operation_id IS NULL;

COMMENT ON INDEX billing.retired_credentials_retention_due_idx IS 'Cross-merchant due-work index for unerased superseded credentials awaiting retention erasure.';
