-- First-class prepaid and postpaid commits (MARCs), installment schedules, and
-- lossless credit grant rollover transactions.

-- ---------------------------------------------------------------------------
-- billing.commits
-- ---------------------------------------------------------------------------

CREATE TABLE billing.commits (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    kind text NOT NULL CHECK (kind IN ('prepaid', 'postpaid')),
    status text NOT NULL CHECK (status IN ('scheduled', 'active', 'completed', 'canceled')),
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    credit_currency text CHECK (credit_currency ~ '^[A-Z0-9]{3,12}$'),
    total_amount bigint NOT NULL CHECK (total_amount > 0),
    credit_amount bigint CHECK (credit_amount > 0),
    grant_on text CHECK (grant_on IN ('paid', 'invoiced')),
    grant_priority smallint CHECK (grant_priority BETWEEN 0 AND 255),
    rollover_cap bigint CHECK (rollover_cap >= 0),
    rollover_duration_days integer CHECK (rollover_duration_days > 0),
    applicable_product_ids uuid[] CHECK (
        applicable_product_ids IS NULL
        OR (COALESCE(array_ndims(applicable_product_ids), 1) = 1
            AND cardinality(applicable_product_ids) BETWEEN 1 AND 100
            AND array_position(applicable_product_ids, NULL::uuid) IS NULL)
    ),
    applicable_meter_keys text[] CHECK (
        applicable_meter_keys IS NULL
        OR (COALESCE(array_ndims(applicable_meter_keys), 1) = 1
            AND cardinality(applicable_meter_keys) BETWEEN 1 AND 100
            AND array_position(applicable_meter_keys, NULL::text) IS NULL
            AND array_position(applicable_meter_keys, ''::text) IS NULL
            AND array_position(applicable_meter_keys, 'rated-spend'::text) IS NULL)
    ),
    applicable_origins text[] CHECK (
        applicable_origins IS NULL
        OR (COALESCE(array_ndims(applicable_origins), 1) = 1
            AND cardinality(applicable_origins) BETWEEN 1 AND 4
            AND array_position(applicable_origins, NULL::text) IS NULL
            AND applicable_origins <@ ARRAY['checkout', 'merchant', 'subscription', 'usage']::text[])
    ),
    collection_method text NOT NULL CHECK (collection_method IN ('charge_automatically', 'send_invoice')),
    net_terms_days integer NOT NULL CHECK (net_terms_days >= 0),
    starts_at timestamptz NOT NULL,
    ends_at timestamptz NOT NULL,
    canceled_at timestamptz,
    cancel_reason text,
    memo text CHECK (memo <> ''),
    idempotency_key text CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    request_digest bytea CHECK (octet_length(request_digest) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT commits_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT commits_prepaid_credit_currency_check CHECK ((kind = 'prepaid') = (credit_currency IS NOT NULL)),
    CONSTRAINT commits_prepaid_credit_amount_check CHECK ((kind = 'prepaid') = (credit_amount IS NOT NULL)),
    CONSTRAINT commits_prepaid_grant_on_check CHECK ((kind = 'prepaid') = (grant_on IS NOT NULL)),
    CONSTRAINT commits_prepaid_grant_priority_check CHECK ((kind = 'prepaid') = (grant_priority IS NOT NULL)),
    CONSTRAINT commits_rollover_prepaid_check CHECK (rollover_cap IS NULL OR kind = 'prepaid'),
    CONSTRAINT commits_rollover_duration_check CHECK ((COALESCE(rollover_cap, 0) > 0) = (rollover_duration_days IS NOT NULL)),
    CONSTRAINT commits_scope_coherence_check CHECK (
        applicable_meter_keys IS NULL
        OR applicable_origins IS NULL
        OR 'usage' = ANY(applicable_origins)
    ),
    CONSTRAINT commits_window_check CHECK (ends_at > starts_at),
    CONSTRAINT commits_canceled_check CHECK ((status = 'canceled') = (canceled_at IS NOT NULL)),
    CONSTRAINT commits_cancel_reason_check CHECK (cancel_reason IS NULL OR (cancel_reason <> '' AND canceled_at IS NOT NULL)),
    CONSTRAINT commits_idempotency_pair_check CHECK ((idempotency_key IS NULL) = (request_digest IS NULL))
);

COMMENT ON TABLE billing.commits IS 'First-class prepaid credit and postpaid minimum spend commitments (MARCs) with installment schedules, rollover caps, and applicability scopes. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.commits.kind IS 'prepaid (invoices tranches that mint scoped credit grants) or postpaid (minimum spend commitment evaluated at each period end with shortfall true-up invoices).';
COMMENT ON COLUMN billing.commits.status IS 'scheduled (no installment processed yet), active (at least one installment invoiced/granted), completed (every installment terminal), or canceled.';
COMMENT ON COLUMN billing.commits.currency IS 'Billing invoice currency in native units.';
COMMENT ON COLUMN billing.commits.credit_currency IS 'Prepaid grant balance currency or merchant unit; NULL on postpaid commits.';
COMMENT ON COLUMN billing.commits.total_amount IS 'Total committed invoice amount across all installments in currency native units.';
COMMENT ON COLUMN billing.commits.credit_amount IS 'Total prepaid credit face value granted across all installments in credit_currency native units; NULL on postpaid commits.';
COMMENT ON COLUMN billing.commits.grant_on IS 'When prepaid credit grants are minted: paid (upon invoice payment settlement, default) or invoiced (immediately when the installment invoice is finalized).';
COMMENT ON COLUMN billing.commits.grant_priority IS 'Spending priority (0 to 255, lowest first) propagated onto minted prepaid credit grants; NULL on postpaid commits.';
COMMENT ON COLUMN billing.commits.rollover_cap IS 'Optional maximum unused credit rolled over into a successor grant at tranche expiry; NULL or 0 disables rollover.';
COMMENT ON COLUMN billing.commits.rollover_duration_days IS 'Days a rolled-over credit grant remains spendable after its predecessor expires; required iff rollover_cap > 0.';
COMMENT ON COLUMN billing.commits.applicable_product_ids IS 'Optional product IDs limiting minted prepaid grants and qualifying postpaid spend; NULL applies to any product.';
COMMENT ON COLUMN billing.commits.applicable_meter_keys IS 'Optional meter keys limiting minted prepaid grants and qualifying postpaid spend; NULL applies to any meter.';
COMMENT ON COLUMN billing.commits.applicable_origins IS 'Optional invoice origins limiting minted prepaid grants; NULL applies to any origin.';

CREATE UNIQUE INDEX commits_idempotency_key
    ON billing.commits (merchant_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;
COMMENT ON INDEX billing.commits_idempotency_key IS 'At most one commit per merchant and idempotency key.';

CREATE INDEX commits_customer_idx
    ON billing.commits (merchant_id, customer_id, created_at DESC, id DESC);

CREATE INDEX commits_applicable_product_ids_idx
    ON billing.commits USING gin (applicable_product_ids)
    WHERE applicable_product_ids IS NOT NULL;

-- ---------------------------------------------------------------------------
-- billing.commit_installments
-- ---------------------------------------------------------------------------

CREATE TABLE billing.commit_installments (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    commit_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    sequence integer NOT NULL CHECK (sequence >= 1),
    period_starts_at timestamptz NOT NULL,
    period_ends_at timestamptz NOT NULL,
    due_at timestamptz NOT NULL,
    invoice_amount bigint NOT NULL CHECK (invoice_amount > 0),
    credit_amount bigint CHECK (credit_amount > 0),
    grant_expires_at timestamptz,
    rollover_cap bigint CHECK (rollover_cap >= 0),
    rollover_duration_days integer CHECK (rollover_duration_days > 0),
    status text NOT NULL CHECK (status IN ('scheduled', 'invoiced', 'granted', 'completed', 'canceled')),
    invoice_id uuid,
    credit_grant_id uuid,
    rollover_grant_id uuid,
    qualified_spend bigint CHECK (qualified_spend >= 0),
    shortfall_amount bigint CHECK (shortfall_amount >= 0),
    processed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT commit_installments_sequence_key UNIQUE (merchant_id, commit_id, sequence),
    CONSTRAINT commit_installments_commit_fkey FOREIGN KEY (merchant_id, commit_id) REFERENCES billing.commits (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT commit_installments_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT commit_installments_invoice_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT commit_installments_credit_grant_fkey FOREIGN KEY (merchant_id, credit_grant_id) REFERENCES billing.credit_grants (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT commit_installments_rollover_grant_fkey FOREIGN KEY (merchant_id, rollover_grant_id) REFERENCES billing.credit_grants (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT commit_installments_period_check CHECK (period_ends_at > period_starts_at),
    CONSTRAINT commit_installments_grant_expires_check CHECK (grant_expires_at IS NULL OR grant_expires_at > period_starts_at),
    CONSTRAINT commit_installments_rollover_duration_check CHECK ((COALESCE(rollover_cap, 0) > 0) = (rollover_duration_days IS NOT NULL)),
    CONSTRAINT commit_installments_rollover_grant_check CHECK (rollover_grant_id IS NULL OR credit_grant_id IS NOT NULL)
);

COMMENT ON TABLE billing.commit_installments IS 'Scheduled and settled tranches of prepaid and postpaid commits, linking each installment to its invoice, minted credit grant, rollover grant, and postpaid shortfall evaluation. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.commit_installments.sequence IS '1-based tranche index within its commit.';
COMMENT ON COLUMN billing.commit_installments.due_at IS 'When the billing pass processes this installment (period start for prepaid tranches, period end for postpaid shortfall evaluation).';
COMMENT ON COLUMN billing.commit_installments.invoice_amount IS 'Committed amount for this installment in the parent commit''s currency.';
COMMENT ON COLUMN billing.commit_installments.credit_amount IS 'Face value of the prepaid credit grant minted for this tranche; NULL on postpaid commits.';
COMMENT ON COLUMN billing.commit_installments.grant_expires_at IS 'Expiry instant of the minted prepaid credit grant; NULL when non-expiring or postpaid.';
COMMENT ON COLUMN billing.commit_installments.qualified_spend IS 'Postpaid qualifying usage spend evaluated over [period_starts_at, period_ends_at); NULL on prepaid commits or before evaluation.';
COMMENT ON COLUMN billing.commit_installments.shortfall_amount IS 'Postpaid shortfall max(invoice_amount - qualified_spend, 0) billed via a true-up invoice; NULL on prepaid commits or before evaluation.';

CREATE INDEX commit_installments_due_idx
    ON billing.commit_installments (due_at, merchant_id, id)
    WHERE status = 'scheduled';
COMMENT ON INDEX billing.commit_installments_due_idx IS 'Scheduled commit installments due for invoicing or shortfall evaluation.';

CREATE INDEX commit_installments_invoice_idx
    ON billing.commit_installments (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL;

CREATE INDEX commit_installments_grant_idx
    ON billing.commit_installments (merchant_id, credit_grant_id)
    WHERE credit_grant_id IS NOT NULL;

-- ---------------------------------------------------------------------------
-- billing.credit_transactions: allow rollover debits (at most once per grant)
-- ---------------------------------------------------------------------------

ALTER TABLE billing.credit_transactions
    DROP CONSTRAINT credit_transactions_type_check,
    ADD CONSTRAINT credit_transactions_type_check CHECK (
        type = 'deposit' AND amount > 0
        OR type = 'spend' AND amount <> 0
        OR type IN ('expire', 'refund', 'rollover') AND amount < 0
    );

COMMENT ON COLUMN billing.credit_transactions.type IS 'deposit (a grant''s amount added); spend (drawn from a grant, naming the invoice it paid, a usage invoice''s posting or what it owed; positive: usage given back as a new grant); expire (a grant''s rest lapsed); refund (live amounts a settled refund, chargeback or voided commit invoice withdrew); rollover (unused balance carried forward into a successor grant at tranche expiry without recognizing breakage).';

CREATE UNIQUE INDEX credit_transactions_grant_rollover_once_key
    ON billing.credit_transactions (merchant_id, grant_id)
    WHERE type = 'rollover';
COMMENT ON INDEX billing.credit_transactions_grant_rollover_once_key IS 'At most one rollover debit per credit grant.';
