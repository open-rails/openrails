-- Consolidated query-plan indexes for hot pagination, metrics, reconciliation,
-- import, retention, and contact-lookup queries.

-- Customer listing and member-customer keyset pagination (newest first).
CREATE INDEX customers_created_at_id_idx ON billing.customers (merchant_id, created_at DESC, id DESC);
COMMENT ON INDEX billing.customers_created_at_id_idx IS 'A merchant''s customers newest first, for keyset pagination in ListCustomers and ListMemberCustomers.';

-- Merchant-wide renewal-window scans without a subscription_id filter
-- (metrics rebill_cycles and ListRenewals).
CREATE INDEX payment_attempts_merchant_renewal_due_at_idx ON billing.payment_attempts (merchant_id, renewal_due_at, subscription_id)
    WHERE renewal_due_at IS NOT NULL;
COMMENT ON INDEX billing.payment_attempts_merchant_renewal_due_at_idx IS 'A merchant''s renewal attempts by due instant, covering subscription_id for rebill cycle windows.';

CREATE INDEX subscription_changes_renewal_missed_due_idx ON billing.subscription_changes (merchant_id, from_current_period_ends_at, subscription_id)
    WHERE kind = 'renewal_missed';
COMMENT ON INDEX billing.subscription_changes_renewal_missed_due_idx IS 'A merchant''s recorded missed renewals by due instant, covering subscription_id for rebill cycle windows.';

CREATE INDEX subscription_changes_unverified_status_idx ON billing.subscription_changes (merchant_id, subscription_id)
    WHERE kind = 'status' AND to_status = 'unverified';
COMMENT ON INDEX billing.subscription_changes_unverified_status_idx IS 'Subscriptions ever recorded as unverified, for unconfirmed MRR snapshots.';

-- Per-PSP payment freshness checks and revenue reversal/overpayment lookups.
CREATE INDEX payments_psp_occurred_at_idx ON billing.payments (merchant_id, psp_id, occurred_at)
    WHERE psp_id IS NOT NULL AND deleted_at IS NULL;
COMMENT ON INDEX billing.payments_psp_occurred_at_idx IS 'Live payments of one PSP by occurred_at, for metrics freshness held-PSP checks.';

CREATE INDEX payments_overpayment_of_idx ON billing.payments (merchant_id, (metadata ->> 'overpayment_of'))
    WHERE refund_reason = 'overpayment' AND deleted_at IS NULL;
COMMENT ON INDEX billing.payments_overpayment_of_idx IS 'Live overpayment refunds keyed by the payment they returned excess for.';

CREATE INDEX payments_reverses_payment_id_idx ON billing.payments (merchant_id, (metadata ->> 'reverses_payment_id'))
    WHERE reversal_kind = 'dispute_reversal';
COMMENT ON INDEX billing.payments_reverses_payment_id_idx IS 'Won-dispute reversals keyed by the chargeback payment they reverse.';

CREATE INDEX payments_dispute_reversal_receivable_change_at_idx ON billing.payments (merchant_id, receivable_change_at)
    WHERE reversal_kind = 'dispute_reversal' AND receivable_change_at IS NOT NULL;
COMMENT ON INDEX billing.payments_dispute_reversal_receivable_change_at_idx IS 'Won-dispute reversals by receivable settlement time, for usage revenue and receivable windows.';

-- Voided usage invoice write-offs by void timestamp.
CREATE INDEX invoices_usage_voided_at_idx ON billing.invoices (merchant_id, voided_at)
    WHERE origin = 'usage' AND status = 'void';
COMMENT ON INDEX billing.invoices_usage_voided_at_idx IS 'Voided usage invoices by voided_at, for revenue write-off and receivable movement windows.';

-- Imported MRR level check per subscription for book-reconstructed freshness.
CREATE INDEX mrr_log_imported_level_subscription_idx ON billing.mrr_log (merchant_id, subscription_id)
    WHERE kind = 'level' AND imported IS TRUE;
COMMENT ON INDEX billing.mrr_log_imported_level_subscription_idx IS 'Imported MRR level rows by subscription, for book-through freshness checks.';

-- Import record progress, roster apply batching, erasure, and price reference checks.
DROP INDEX billing.import_records_psp_read_idx;
CREATE INDEX import_records_psp_read_idx ON billing.import_records (merchant_id, psp_id, object_id)
    INCLUDE (state, updated_at)
    WHERE kind = 'subscription' AND state IN ('awaiting_schedule', 'awaiting_read', 'read', 'unresolved');
COMMENT ON INDEX billing.import_records_psp_read_idx IS 'Imported subscriptions awaiting or settled by a provider read, ordered by object_id and covering state and updated_at for sort-free ProviderReadProgress.';

CREATE INDEX import_records_import_customer_idx ON billing.import_records (merchant_id, import_id, customer_id, kind, id)
    WHERE customer_id IS NOT NULL;
COMMENT ON INDEX billing.import_records_import_customer_idx IS 'Linked and landed records of an import by customer, for batched roster apply.';

CREATE INDEX import_records_customer_id_idx ON billing.import_records (merchant_id, customer_id)
    WHERE customer_id IS NOT NULL;
COMMENT ON INDEX billing.import_records_customer_id_idx IS 'Imported records linked to a customer, for customer contact erasure.';

CREATE INDEX import_records_manual_customer_id_idx ON billing.import_records (merchant_id, manual_customer_id)
    WHERE manual_customer_id IS NOT NULL;
COMMENT ON INDEX billing.import_records_manual_customer_id_idx IS 'Imported records manually linked to a customer, for customer contact erasure.';

CREATE INDEX import_records_unmatched_idx ON billing.import_records (merchant_id, id)
    WHERE customer_id IS NULL AND manual_customer_id IS NULL;
COMMENT ON INDEX billing.import_records_unmatched_idx IS 'Unmatched import records by merchant, for email-matched erasure discovery and scrubbing.';

CREATE INDEX import_records_manual_price_id_idx ON billing.import_records (merchant_id, manual_price_id)
    WHERE manual_price_id IS NOT NULL;
COMMENT ON INDEX billing.import_records_manual_price_id_idx IS 'Imported subscription records with a manually chosen price, for price-reference checks.';

-- Action listing ordered newest first.
CREATE INDEX actions_merchant_created_at_id_idx ON billing.actions (merchant_id, created_at DESC, id);
COMMENT ON INDEX billing.actions_merchant_created_at_id_idx IS 'A merchant''s actions newest first, for ListProviderIntents.';

-- All-status checkout-session lookup on discount_redemptions for retention sweeps.
CREATE INDEX discount_redemptions_checkout_session_idx ON billing.discount_redemptions (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;
COMMENT ON INDEX billing.discount_redemptions_checkout_session_idx IS 'Discount redemptions of any status by checkout session, for expired-checkout retention sweeps.';

-- Unblocked and preparatory PSP read queue probes; replace the redundant 4-column
-- psp_reads_due_idx with a narrow (merchant_id, psp_id) index so due_at updates
-- during DeferPSPReads/ExpeditePSPReads avoid duplicate write amplification.
DROP INDEX billing.psp_reads_due_idx;
CREATE INDEX psp_reads_psp_id_idx ON billing.psp_reads (merchant_id, psp_id);
COMMENT ON INDEX billing.psp_reads_psp_id_idx IS 'Queued reads of one PSP, for per-PSP counts and foreign-key enforcement without indexing due_at on blocked rows.';

CREATE INDEX psp_reads_unblocked_due_idx ON billing.psp_reads (merchant_id, psp_id, due_at, subscription_id)
    WHERE blocked_by IS NULL;
COMMENT ON INDEX billing.psp_reads_unblocked_due_idx IS 'Unblocked queued PSP reads by due instant, skipping reads parked on a holding incident.';

CREATE INDEX psp_reads_preparatory_due_idx ON billing.psp_reads (merchant_id, psp_id, due_at)
    WHERE reasons <> '{unverified}'::text[];
COMMENT ON INDEX billing.psp_reads_preparatory_due_idx IS 'Queued preparatory PSP reads (excluding verification-only rows) by due instant.';

-- Case-insensitive username uniqueness lookup during book contact landing.
CREATE INDEX notifier_contacts_user_name_idx ON billing.notifier_contacts (merchant_id, lower(user_name))
    WHERE user_name IS NOT NULL;
COMMENT ON INDEX billing.notifier_contacts_user_name_idx IS 'Notifier contacts by lowercased username within a merchant, for LandBookContacts collision checks.';
