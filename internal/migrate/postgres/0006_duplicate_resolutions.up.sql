-- Prepaid fiat credit offset on checkout sessions, NMI schedule takeover
-- action tracking, and durable duplicate-billing credit resolutions.

-- 1. Track prepaid fiat credit balance applied to a checkout session without
--    mutating its immutable total.
ALTER TABLE billing.checkout_sessions
    ADD COLUMN credited_amount bigint NOT NULL DEFAULT 0,
    ADD CONSTRAINT checkout_sessions_credited_amount_check CHECK (
        credited_amount >= 0
        AND (
            (total IS NULL AND credited_amount = 0)
            OR (total IS NOT NULL AND credited_amount <= total)
        )
    );

COMMENT ON COLUMN billing.checkout_sessions.credited_amount IS 'Prepaid fiat credit balance applied to this checkout session, reducing amount due without mutating its immutable total.';

-- 2. Include nmi_schedule_takeover in billing.actions.irreversible and ensure
--    at most one live takeover action exists per subscription.
ALTER TABLE billing.actions
    ALTER COLUMN irreversible SET EXPRESSION AS (
        intent_type IN (
            'method_delete',
            'nmi_schedule_takeover',
            'nmi_vault_discard',
            'provider_cancel',
            'refund'
        )
    );

CREATE UNIQUE INDEX actions_open_nmi_schedule_takeover_key
    ON billing.actions (merchant_id, subscription_id)
    WHERE intent_type = 'nmi_schedule_takeover'
      AND subscription_id IS NOT NULL
      AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');

-- 3. Durable record of duplicate-billing credit resolutions and any subsequent
--    operator-approved cash refund conversions.
-- Allow operator-triggered nmi_schedule -> engine takeover (only after the NMI
-- provider schedule is deleted and rail_subscription_id is cleared) while
-- keeping all other collection_policy transitions strictly immutable.
CREATE OR REPLACE FUNCTION billing.preserve_subscription_collection_policy() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'billing', 'pg_catalog' AS $$
BEGIN
 IF NEW.collection_policy IS DISTINCT FROM OLD.collection_policy THEN
  IF OLD.collection_policy = 'nmi_schedule'
     AND NEW.collection_policy = 'engine'
     AND OLD.rail = 'nmi'
     AND NEW.rail = 'nmi'
     AND NEW.rail_subscription_id IS NULL THEN
   RETURN NEW;
  END IF;
  RAISE EXCEPTION 'subscription collection policy is immutable' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END;
$$;

CREATE TABLE billing.duplicate_resolutions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    incident_id uuid,
    customer_id uuid NOT NULL,
    kept_subscription_id uuid NOT NULL,
    duplicate_subscription_id uuid NOT NULL,
    credit_grant_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    credit_amount bigint NOT NULL CHECK (credit_amount > 0),
    refunded_amount bigint NOT NULL DEFAULT 0 CHECK (refunded_amount >= 0 AND refunded_amount <= credit_amount),
    status text NOT NULL CHECK (status IN ('credited', 'partially_refunded', 'refunded')),
    created_at timestamptz NOT NULL DEFAULT now(),
    refunded_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT duplicate_resolutions_incident_dup_key UNIQUE (merchant_id, incident_id, duplicate_subscription_id),
    CONSTRAINT duplicate_resolutions_dup_sub_key UNIQUE (merchant_id, duplicate_subscription_id),
    CONSTRAINT duplicate_resolutions_incident_fkey FOREIGN KEY (merchant_id, incident_id) REFERENCES billing.incidents (merchant_id, id) ON DELETE SET NULL (incident_id),
    CONSTRAINT duplicate_resolutions_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT duplicate_resolutions_kept_sub_fkey FOREIGN KEY (merchant_id, kept_subscription_id) REFERENCES billing.subscriptions (merchant_id, id),
    CONSTRAINT duplicate_resolutions_dup_sub_fkey FOREIGN KEY (merchant_id, duplicate_subscription_id) REFERENCES billing.subscriptions (merchant_id, id),
    CONSTRAINT duplicate_resolutions_credit_grant_fkey FOREIGN KEY (merchant_id, credit_grant_id) REFERENCES billing.credit_grants (merchant_id, id),
    CONSTRAINT duplicate_resolutions_refund_state_check CHECK (
        (status = 'credited' AND refunded_amount = 0 AND refunded_at IS NULL)
        OR (status IN ('partially_refunded', 'refunded') AND refunded_amount > 0 AND refunded_at IS NOT NULL)
    )
);

COMMENT ON TABLE billing.duplicate_resolutions IS 'Duplicate-billing credit resolutions linking a stopped duplicate subscription, the kept subscription, and the prepaid fiat credit grant issued to the customer, tracking cash refund conversions. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.duplicate_resolutions.incident_id IS 'The drift.duplicate_billing incident item resolved; cleared if the resolved incident is pruned or omitted on merchant archive restore.';
COMMENT ON COLUMN billing.duplicate_resolutions.customer_id IS 'Customer receiving the prepaid credit grant (kept subscription customer, including cross-account email duplicates).';
COMMENT ON COLUMN billing.duplicate_resolutions.credit_amount IS 'Total overlap overpayment credit issued in native units of currency.';
COMMENT ON COLUMN billing.duplicate_resolutions.refunded_amount IS 'Cumulative native-unit amount debited from credit_grant_id and converted into cash refunds.';
COMMENT ON COLUMN billing.duplicate_resolutions.status IS 'Resolution state: credited, partially_refunded, or refunded.';

CREATE INDEX duplicate_resolutions_merchant_created_idx
    ON billing.duplicate_resolutions (merchant_id, created_at DESC, id DESC);
CREATE INDEX duplicate_resolutions_customer_idx
    ON billing.duplicate_resolutions (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX duplicate_resolutions_incident_idx
    ON billing.duplicate_resolutions (merchant_id, incident_id)
    WHERE incident_id IS NOT NULL;
CREATE INDEX duplicate_resolutions_kept_sub_idx
    ON billing.duplicate_resolutions (merchant_id, kept_subscription_id);
CREATE INDEX duplicate_resolutions_credit_grant_idx
    ON billing.duplicate_resolutions (merchant_id, credit_grant_id);
