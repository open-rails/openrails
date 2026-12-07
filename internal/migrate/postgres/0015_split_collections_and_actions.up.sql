-- Split billing.provider_intents into two focused tables:
--   1. billing.actions: the durable side-effect outbox (provider writes and local actions).
--   2. billing.payment_collections: interactive customer checkout/invoice collections and direct card charges.
--
-- Hard cut: zero legacy provider_intents data migration.

-- ---------------------------------------------------------------------------
-- Durable action outbox
-- ---------------------------------------------------------------------------

CREATE TABLE billing.actions (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    rail text NOT NULL,
    intent_type text NOT NULL,
    subscription_id uuid,
    payment_id uuid,
    price_id uuid,
    payment_method_id uuid,
    customer_id uuid,
    invoice_id uuid,
    amount bigint CHECK (amount >= 0),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    payload jsonb,
    idempotency_key text NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    status text NOT NULL CHECK (status IN ('pending', 'in_flight', 'succeeded', 'unknown_needs_verify', 'failed_retryable', 'failed_terminal', 'superseded', 'discarded', 'expired')),
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL,
    lease_expires_at timestamptz,
    origin text NOT NULL CHECK (origin IN ('user', 'admin', 'system', 'provider')),
    origin_reason text,
    actor text,
    last_failure_reason text,
    expires_at timestamptz,
    result_evidence jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    executed_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    psp_id uuid,
    custodian_id uuid,
    subject text CHECK (subject <> ''),
    credential text CHECK (credential <> ''),
    destructive_action_id uuid,
    sent_attempt integer CHECK (sent_attempt >= 1),
    approved_at timestamptz,
    approved_by text CHECK (approved_by <> ''),
    approval_reason text CHECK (octet_length(approval_reason) BETWEEN 1 AND 1024),
    canceled_at timestamptz,
    canceled_by text CHECK (canceled_by <> ''),
    cancel_reason text CHECK (octet_length(cancel_reason) BETWEEN 1 AND 1024),
    admitted_at timestamptz,
    blocked_by uuid,
    claim_token integer NOT NULL DEFAULT 0,
    irreversible boolean NOT NULL GENERATED ALWAYS AS (
        intent_type IN (
            'method_delete',
            'nmi_vault_discard',
            'provider_cancel',
            'refund'
        )
    ) STORED,
    category text NOT NULL GENERATED ALWAYS AS (
        CASE
            WHEN intent_type IN ('subscription_collection', 'manual_rebill', 'invoice_collection', 'solana_pull', 'nmi_sale', 'initial_membership') THEN 'charge'
            WHEN intent_type IN ('subscription_end', 'period_end_cancel') THEN 'end'
            WHEN intent_type = 'reconcile_apply' THEN 'reconcile'
            ELSE 'provider_write'
        END
    ) STORED,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT actions_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT actions_invoice_id_fkey FOREIGN KEY (merchant_id, invoice_id) REFERENCES billing.invoices (merchant_id, id) ON DELETE SET NULL (invoice_id),
    CONSTRAINT actions_custodian_id_fkey FOREIGN KEY (merchant_id, custodian_id) REFERENCES billing.custodians (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT actions_destructive_action_fkey FOREIGN KEY (merchant_id, destructive_action_id) REFERENCES billing.destructive_actions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT actions_payment_id_fkey FOREIGN KEY (merchant_id, payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE SET NULL (payment_id),
    CONSTRAINT actions_payment_method_id_fkey FOREIGN KEY (merchant_id, payment_method_id) REFERENCES billing.payment_methods (merchant_id, id) ON DELETE SET NULL (payment_method_id),
    CONSTRAINT actions_price_id_fkey FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE SET NULL (price_id),
    CONSTRAINT actions_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT actions_subscription_id_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE SET NULL (subscription_id),
    CONSTRAINT actions_executed_check CHECK (status <> 'succeeded' OR executed_at IS NOT NULL),
    CONSTRAINT actions_addressed_check CHECK (
        (rail = 'local' AND psp_id IS NULL AND custodian_id IS NULL)
        OR (rail <> 'local' AND (psp_id IS NOT NULL OR custodian_id IS NOT NULL))
    ),
    CONSTRAINT actions_approval_check CHECK ((approved_at IS NULL) = (approved_by IS NULL) AND (approved_at IS NULL) = (approval_reason IS NULL) AND (approved_at IS NULL OR origin = 'system')),
    CONSTRAINT actions_cancel_check CHECK ((canceled_at IS NULL) = (canceled_by IS NULL) AND (canceled_at IS NULL) = (cancel_reason IS NULL)),
    CONSTRAINT actions_blocked_check CHECK (blocked_by IS NULL OR status = 'pending')
);

COMMENT ON TABLE billing.actions IS 'Durable side-effect outbox of operations OpenRails runs against a PSP, card vault, or locally (charge, refund, cancel, update a card, end a subscription, apply reconciliation), each written before it is tried, run once per idempotency key and tracked to a verified result. Retention: finished operations that only instructed a provider (cancel, update, archive, vault, token, account updater) are deleted 25 months (761 days) after they last changed; an operation that moved or refused money, enrolled a membership or erased a card is permanent.';
COMMENT ON COLUMN billing.actions.intent_type IS 'Registry key of the type''s executor, verifier, relevance and backoff.';
COMMENT ON COLUMN billing.actions.idempotency_key IS 'The logical action: a re-enqueue refreshes a pending one, revives a superseded or expired one, and leaves any other (including discarded).';
COMMENT ON COLUMN billing.actions.lease_expires_at IS 'An in_flight action, claimed in a commit before its provider call, becomes unknown_needs_verify past its lease; a provider read settles it before any retry.';
COMMENT ON COLUMN billing.actions.claim_token IS 'The fencing token of the claim that holds it: every claim, and every recovery of a lapsed one, increments it, and an outcome is written only by the claim whose token it still carries.';
COMMENT ON COLUMN billing.actions.executed_at IS 'When OpenRails recorded confirmation that the action took effect.';
COMMENT ON COLUMN billing.actions.origin IS 'user and admin actions run under limited writes; system actions need full.';
COMMENT ON COLUMN billing.actions.actor IS 'The invoker of a user or admin action; keys the per-invoker destructive rate ceiling.';
COMMENT ON COLUMN billing.actions.last_failure_reason IS 'Why the latest attempt did not succeed.';
COMMENT ON COLUMN billing.actions.expires_at IS 'Past it an action that has not reached its provider expires instead of firing stale; NULL leaves relevance to the type.';
COMMENT ON COLUMN billing.actions.result_evidence IS 'How the terminal status was established. Success slims it to the provider''s pointers and an operator''s resolution unless its handler keeps it.';
COMMENT ON COLUMN billing.actions.custodian_id IS 'Set for a custodian-addressed action (the batch account updater, hosted-vault deletes).';
COMMENT ON COLUMN billing.actions.subject IS 'Whose authority produced a user or admin action.';
COMMENT ON COLUMN billing.actions.credential IS 'How the subject proved itself, as kind:id (session:…, api_key:…).';
COMMENT ON COLUMN billing.actions.destructive_action_id IS 'The admitted command; follow-ups reuse its authority without spending another unit.';
COMMENT ON COLUMN billing.actions.admitted_at IS 'When the destructive-action breaker admitted the customer''s own card removal this action is, on the application''s clock: the breaker counts the removal by it.';
COMMENT ON COLUMN billing.actions.sent_attempt IS 'The attempt the destructive-volume breaker last admitted; an in_flight action counts against it only while this is its current attempt.';
COMMENT ON COLUMN billing.actions.approved_at IS 'When a person approved this system action; it then runs as that person''s request.';
COMMENT ON COLUMN billing.actions.approval_reason IS 'Why the approver approved it. A revive, or a re-enqueue that changes its terms, clears the approval.';
COMMENT ON COLUMN billing.actions.canceled_at IS 'When a person last canceled or discarded it before it ran; a revive keeps it, with canceled_by and cancel_reason.';
COMMENT ON COLUMN billing.actions.payment_id IS 'The payment it concerns (for example the payment a refund reverses).';
COMMENT ON COLUMN billing.actions.customer_id IS 'Optional customer context reference for the action.';
COMMENT ON COLUMN billing.actions.invoice_id IS 'Optional invoice context reference for the action (not live-locked here).';
COMMENT ON COLUMN billing.actions.payment_method_id IS 'Optional payment method context reference for the action.';
COMMENT ON COLUMN billing.actions.amount IS 'Optional amount context in native units of currency.';
COMMENT ON COLUMN billing.actions.blocked_by IS 'The holding incident the action waits on (a merchant control, a breaker trip, a PSP''s credentials...), the merchant''s or the deployment''s: it has no next attempt of its own until the incident closes and wakes it.';
COMMENT ON COLUMN billing.actions.irreversible IS 'Whether the action is an irreversible provider write counted by the destructive-action breaker (intents.IsIrreversibleIntentType).';
COMMENT ON COLUMN billing.actions.category IS 'Derived operator-facing category of the action: charge, end, reconcile, or provider_write.';

CREATE INDEX actions_actor_created_at_intent_type_idx ON billing.actions (actor, created_at, intent_type)
    WHERE origin IN ('user', 'admin');
CREATE INDEX actions_custodian_method_delete_idx ON billing.actions (merchant_id, custodian_id, ((payload -> 'instrument'::text) ->> 'rail_method_ref'::text))
    WHERE intent_type = 'method_delete' AND custodian_id IS NOT NULL;
CREATE INDEX actions_destructive_action_idx ON billing.actions (merchant_id, destructive_action_id)
    WHERE destructive_action_id IS NOT NULL;
CREATE UNIQUE INDEX actions_idempotency_key_key ON billing.actions (merchant_id, idempotency_key);
CREATE INDEX actions_native_vault_delete_idx ON billing.actions (merchant_id, psp_id, (payload ->> 'rail_customer_ref'::text))
    WHERE intent_type = 'method_delete' AND psp_id IS NOT NULL;
CREATE INDEX actions_next_attempt_at_idx ON billing.actions (next_attempt_at)
    WHERE status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify');
CREATE UNIQUE INDEX actions_obligation_unreleased_key ON billing.actions (merchant_id, subscription_id, (payload ->> 'order_reference'::text))
    WHERE intent_type IN ('subscription_collection', 'manual_rebill') AND status NOT IN ('failed_terminal', 'superseded', 'discarded', 'expired');
CREATE UNIQUE INDEX actions_open_subscription_collection_key ON billing.actions (merchant_id, subscription_id)
    WHERE intent_type = 'subscription_collection' AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE UNIQUE INDEX actions_open_payment_source_update_key ON billing.actions (merchant_id, subscription_id)
    WHERE intent_type = 'nmi_payment_source_update' AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE INDEX actions_invoice_id_idx ON billing.actions (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL;
CREATE INDEX actions_customer_id_idx ON billing.actions (merchant_id, customer_id)
    WHERE customer_id IS NOT NULL;
CREATE INDEX actions_payment_id_idx ON billing.actions (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX actions_origin_created_at_intent_type_idx ON billing.actions (merchant_id, origin, created_at, intent_type);
CREATE INDEX actions_irreversible_idx ON billing.actions (updated_at, merchant_id)
    WHERE destructive_action_id IS NULL AND irreversible;
CREATE INDEX actions_ccbill_refund_target_idx ON billing.actions (merchant_id, (ltrim(payload ->> 'provider_target', '0')))
    WHERE intent_type = 'refund' AND rail = 'ccbill';
CREATE INDEX actions_admitted_idx ON billing.actions (admitted_at, merchant_id)
    WHERE admitted_at IS NOT NULL;
CREATE INDEX actions_blocked_by_idx ON billing.actions (blocked_by, merchant_id, id)
    WHERE blocked_by IS NOT NULL;
CREATE INDEX actions_psp_id_idx ON billing.actions (merchant_id, psp_id)
    WHERE psp_id IS NOT NULL;
CREATE INDEX actions_in_flight_psp_idx ON billing.actions (merchant_id, psp_id)
    WHERE status = 'in_flight' AND psp_id IS NOT NULL;
CREATE UNIQUE INDEX actions_subscription_collection_slot_key ON billing.actions (merchant_id, subscription_id, (payload ->> 'previous_period_end'::text), (payload ->> 'attempt'::text))
    WHERE intent_type = 'subscription_collection';
CREATE INDEX actions_subscription_id_idx ON billing.actions (merchant_id, subscription_id)
    WHERE subscription_id IS NOT NULL;
CREATE UNIQUE INDEX actions_subscription_id_open_manual_rebill_key ON billing.actions (merchant_id, subscription_id)
    WHERE intent_type = 'manual_rebill' AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE UNIQUE INDEX actions_subscription_id_tier_change_subscription_key ON billing.actions (merchant_id, subscription_id)
    WHERE intent_type IN ('tier_change', 'initial_membership') AND subscription_id IS NOT NULL AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');
CREATE INDEX actions_updated_at_idx ON billing.actions (merchant_id, updated_at)
    WHERE status IN ('succeeded', 'failed_terminal', 'superseded', 'discarded', 'expired') AND intent_type IN ('provider_cancel', 'stripe_resume_subscription', 'nmi_payment_source_update', 'nmi_schedule_pause', 'nmi_card_vault', 'account_updater');
CREATE INDEX actions_merchant_updated_at_idx ON billing.actions (merchant_id, updated_at DESC);
CREATE INDEX actions_live_stuck_idx ON billing.actions (merchant_id, (CASE WHEN status = 'pending' AND last_failure_reason IS NULL THEN next_attempt_at ELSE created_at END))
    WHERE status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify');

-- ---------------------------------------------------------------------------
-- Payment collections
-- ---------------------------------------------------------------------------

CREATE TABLE billing.payment_collections (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    rail text NOT NULL,
    collection_type text NOT NULL CHECK (collection_type IN ('stripe_checkout', 'ccbill_flexform', 'solana_pay', 'card_charge')),
    psp_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    invoice_id uuid,
    checkout_session_id uuid,
    action_id uuid,
    payment_id uuid,
    amount bigint NOT NULL CHECK (amount >= 0),
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    reference text CHECK (reference <> ''),
    transaction_id text CHECK (transaction_id <> ''),
    status text NOT NULL CHECK (status IN ('requires_action', 'processing', 'succeeded', 'failed_terminal', 'expired')),
    rail_state jsonb,
    last_failure_reason text,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz,
    bound_at timestamptz NOT NULL DEFAULT now(),
    executed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT payment_collections_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT,
    CONSTRAINT payment_collections_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id),
    CONSTRAINT payment_collections_invoice_id_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id),
    CONSTRAINT payment_collections_checkout_session_id_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id),
    CONSTRAINT payment_collections_action_id_fkey FOREIGN KEY (merchant_id, action_id) REFERENCES billing.actions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT payment_collections_payment_id_fkey FOREIGN KEY (merchant_id, payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE SET NULL (payment_id),
    CONSTRAINT payment_collections_payable_check CHECK (num_nonnulls(invoice_id, checkout_session_id) = 1),
    CONSTRAINT payment_collections_executed_check CHECK (status <> 'succeeded' OR executed_at IS NOT NULL),
    CONSTRAINT payment_collections_waiting_check CHECK (status <> 'requires_action' OR expires_at IS NOT NULL),
    CONSTRAINT payment_collections_card_charge_check CHECK (action_id IS NULL OR collection_type = 'card_charge')
);

COMMENT ON TABLE billing.payment_collections IS 'Interactive customer payment collections (Stripe Checkout, CCBill FlexForm, Solana Pay) and live collection locks for direct card charges paying one invoice or checkout session; each invoice or checkout session has at most one live collection. Retention: a Stripe Checkout page or Solana Pay collection that expired with nothing paid is deleted 90 days after expires_at (a CCBill FlexForm link never expires, so its collection stays); all other collections are permanent.';
COMMENT ON COLUMN billing.payment_collections.collection_type IS 'Hosted page, wallet, or direct charge kind: stripe_checkout, ccbill_flexform, solana_pay, or card_charge.';
COMMENT ON COLUMN billing.payment_collections.action_id IS 'For direct card charges and action-backed collections, the billing.actions row executing the charge.';
COMMENT ON COLUMN billing.payment_collections.payment_id IS 'The payment that settled this collection.';
COMMENT ON COLUMN billing.payment_collections.amount IS 'What the collection collects, in native units of currency, frozen when written.';
COMMENT ON COLUMN billing.payment_collections.reference IS 'A Solana Pay collection''s reference, which the buyer''s transfer carries.';
COMMENT ON COLUMN billing.payment_collections.transaction_id IS 'The provider transaction that settled the collection.';
COMMENT ON COLUMN billing.payment_collections.rail_state IS 'A payment page or wallet collection''s state: its return URL, the page and its URL, a FlexForm''s terms, a Solana quote and payer. A watched Solana Pay collection also holds its watch: until watch_ends_at (7 days past its deadline, so late and second transfers are seen) the poller reads its reference''s history at next_attempt_at, from where it stopped (seen_until, scan_stack, scan_below), and offers the wallet one transaction at a time (built_transaction, built_valid_height); the watch keys are dropped when it ends.';
COMMENT ON COLUMN billing.payment_collections.bound_at IS 'When it became its invoice''s or checkout session''s collection, on the application''s clock: a payment in progress holds what it buys for a while from it.';

CREATE UNIQUE INDEX payment_collections_invoice_live_key ON billing.payment_collections (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL AND status IN ('requires_action', 'processing');
CREATE UNIQUE INDEX payment_collections_checkout_session_live_key ON billing.payment_collections (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL AND status IN ('requires_action', 'processing');
CREATE INDEX payment_collections_invoice_id_idx ON billing.payment_collections (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL;
CREATE INDEX payment_collections_checkout_session_id_idx ON billing.payment_collections (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;
CREATE INDEX payment_collections_customer_unsettled_idx ON billing.payment_collections (merchant_id, customer_id, bound_at)
    WHERE status IN ('requires_action', 'processing');
CREATE INDEX payment_collections_waiting_idx ON billing.payment_collections (merchant_id, expires_at)
    WHERE status = 'requires_action';
CREATE INDEX payment_collections_solana_watch_idx ON billing.payment_collections (next_attempt_at)
    WHERE collection_type = 'solana_pay' AND rail_state ? 'watch_ends_at';
CREATE INDEX payment_collections_abandoned_idx ON billing.payment_collections (merchant_id, expires_at)
    WHERE status = 'expired' AND collection_type IN ('stripe_checkout', 'solana_pay') AND payment_id IS NULL AND transaction_id IS NULL;
CREATE INDEX payment_collections_payment_id_idx ON billing.payment_collections (merchant_id, payment_id)
    WHERE payment_id IS NOT NULL;
CREATE INDEX payment_collections_action_id_idx ON billing.payment_collections (merchant_id, action_id)
    WHERE action_id IS NOT NULL;
CREATE UNIQUE INDEX payment_collections_psp_id_reference_key ON billing.payment_collections (merchant_id, psp_id, reference)
    WHERE reference IS NOT NULL;
CREATE UNIQUE INDEX payment_collections_psp_id_transaction_id_key ON billing.payment_collections (merchant_id, psp_id, transaction_id)
    WHERE transaction_id IS NOT NULL;
CREATE UNIQUE INDEX payment_collections_solana_transaction_id_key ON billing.payment_collections (transaction_id)
    WHERE rail = 'solana' AND transaction_id IS NOT NULL;
CREATE INDEX payment_collections_merchant_updated_at_idx ON billing.payment_collections (merchant_id, updated_at DESC);

-- ---------------------------------------------------------------------------
-- Re-point foreign keys and drop legacy billing.provider_intents
-- ---------------------------------------------------------------------------

ALTER TABLE billing.invoices DROP CONSTRAINT invoices_operation_id_fkey;
ALTER TABLE billing.invoices RENAME COLUMN operation_id TO collection_id;
ALTER TABLE billing.invoices ADD CONSTRAINT invoices_collection_id_fkey
    FOREIGN KEY (merchant_id, collection_id) REFERENCES billing.payment_collections (merchant_id, id) ON DELETE SET NULL (collection_id) DEFERRABLE INITIALLY DEFERRED;
COMMENT ON COLUMN billing.invoices.collection_id IS 'The collection last started for the invoice.';

ALTER TABLE billing.checkout_sessions DROP CONSTRAINT checkout_sessions_operation_id_fkey;
ALTER TABLE billing.checkout_sessions DROP CONSTRAINT checkout_sessions_draft_check;
DROP INDEX billing.checkout_sessions_expired_idx;
ALTER TABLE billing.checkout_sessions RENAME COLUMN operation_id TO collection_id;
ALTER TABLE billing.checkout_sessions ADD CONSTRAINT checkout_sessions_draft_check CHECK (
    (status = 'draft') = (draft_lines IS NOT NULL)
    AND (status = 'draft') = (currency IS NULL)
    AND (status = 'draft') = (subtotal IS NULL)
    AND (status = 'draft') = (discount_amount IS NULL)
    AND (status = 'draft') = (total IS NULL)
    AND (status = 'draft' OR (total = subtotal - discount_amount AND draft_discount_code IS NULL))
    AND (status <> 'draft' OR (origin = 'customer' AND idempotency_key IS NULL AND lines_digest IS NULL
        AND collection_id IS NULL AND payment_id IS NULL AND pay_url_secret_hash IS NULL AND purchase_number IS NULL
        AND discount_id IS NULL AND discount_code_id IS NULL))
);
CREATE INDEX checkout_sessions_expired_idx ON billing.checkout_sessions (merchant_id, expired_at)
    WHERE status = 'expired' AND payment_id IS NULL AND collection_id IS NULL;
ALTER TABLE billing.checkout_sessions ADD CONSTRAINT checkout_sessions_collection_id_fkey
    FOREIGN KEY (merchant_id, collection_id) REFERENCES billing.payment_collections (merchant_id, id) ON DELETE SET NULL (collection_id) DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE billing.payment_attempts DROP CONSTRAINT payment_attempts_provider_intent_id_fkey;
DROP INDEX billing.payment_attempts_provider_intent_id_step_key;
ALTER TABLE billing.payment_attempts RENAME COLUMN provider_intent_id TO action_id;
ALTER TABLE billing.payment_attempts ADD CONSTRAINT payment_attempts_action_id_fkey
    FOREIGN KEY (merchant_id, action_id) REFERENCES billing.actions (merchant_id, id) ON DELETE SET NULL (action_id);
CREATE UNIQUE INDEX payment_attempts_action_id_step_key ON billing.payment_attempts (merchant_id, action_id, step)
    WHERE action_id IS NOT NULL;

DROP TABLE billing.provider_intents;
