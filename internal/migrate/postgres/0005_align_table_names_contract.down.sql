-- Rollback internal PostgreSQL table and column name alignments.

-- 5. billing.customer_contacts -> billing.notifier_contacts.
ALTER INDEX billing.customer_contacts_user_name_idx RENAME TO notifier_contacts_user_name_idx;
ALTER INDEX billing.customer_contacts_email_idx RENAME TO notifier_contacts_email_idx;
ALTER TABLE billing.customer_contacts RENAME CONSTRAINT customer_contacts_user_name_check TO notifier_contacts_user_name_check;
ALTER TABLE billing.customer_contacts RENAME CONSTRAINT customer_contacts_email_check TO notifier_contacts_email_check;
ALTER TABLE billing.customer_contacts RENAME CONSTRAINT customer_contacts_display_name_check TO notifier_contacts_display_name_check;
ALTER TABLE billing.customer_contacts RENAME CONSTRAINT customer_contacts_customer_id_fkey TO notifier_contacts_customer_id_fkey;
ALTER TABLE billing.customer_contacts RENAME CONSTRAINT customer_contacts_merchant_id_fkey TO notifier_contacts_merchant_id_fkey;
ALTER TABLE billing.customer_contacts RENAME CONSTRAINT customer_contacts_pkey TO notifier_contacts_pkey;
ALTER TABLE billing.customer_contacts RENAME TO notifier_contacts;

COMMENT ON TABLE billing.notifier_contacts IS 'The built-in notifier''s contact for a customer: what the merchant''s import or the customer''s verified sign-in reported, for the customers no live directory names. An erased contact is a row with no values, dated by its erasure.';
COMMENT ON INDEX billing.notifier_contacts_user_name_idx IS 'Notifier contacts by lowercased username within a merchant, for LandBookContacts collision checks.';

-- 4. billing.allowance_charge_checkpoints -> billing.charge_checkpoints.
ALTER TABLE billing.allowance_charge_checkpoints RENAME CONSTRAINT allowance_charge_checkpoints_windows_check TO charge_checkpoints_windows_check;
ALTER TABLE billing.allowance_charge_checkpoints RENAME CONSTRAINT allowance_charge_checkpoints_excess_check TO charge_checkpoints_excess_check;
ALTER TABLE billing.allowance_charge_checkpoints RENAME CONSTRAINT allowance_charge_checkpoints_meter_key_fkey TO charge_checkpoints_meter_key_fkey;
ALTER TABLE billing.allowance_charge_checkpoints RENAME CONSTRAINT allowance_charge_checkpoints_customer_id_fkey TO charge_checkpoints_customer_id_fkey;
ALTER TABLE billing.allowance_charge_checkpoints RENAME CONSTRAINT allowance_charge_checkpoints_merchant_id_fkey TO charge_checkpoints_merchant_id_fkey;
ALTER TABLE billing.allowance_charge_checkpoints RENAME CONSTRAINT allowance_charge_checkpoints_pkey TO charge_checkpoints_pkey;
ALTER TABLE billing.allowance_charge_checkpoints RENAME TO charge_checkpoints;

COMMENT ON TABLE billing.charge_checkpoints IS 'Where a customer''s meter that allowances with overage charge include stood at checkpoint_at, a midnight older than the ingest window, so no usage before it still arrives: billing walks the meter''s charged usage from it, not from the start. The fold job moves it forward, at most daily, never back.';

-- 3. billing.usage_sessions -> billing.running_charges & billing.invoice_lines.usage_session_id -> running_charge_id.
ALTER INDEX billing.invoice_lines_usage_session_key RENAME TO invoice_lines_running_charge_key;
ALTER INDEX billing.invoice_lines_usage_session_id_idx RENAME TO invoice_lines_running_charge_id_idx;
ALTER TABLE billing.invoice_lines RENAME CONSTRAINT invoice_lines_usage_session_id_fkey TO invoice_lines_running_charge_id_fkey;
ALTER TABLE billing.invoice_lines RENAME COLUMN usage_session_id TO running_charge_id;

ALTER TRIGGER immutable_usage_session_facts ON billing.usage_sessions RENAME TO immutable_running_charge_facts;
ALTER INDEX billing.usage_sessions_unposted_idx RENAME TO running_charges_unposted_idx;
ALTER INDEX billing.usage_sessions_customer_id_currency_idx RENAME TO running_charges_customer_id_currency_idx;
ALTER INDEX billing.usage_sessions_active_idx RENAME TO running_charges_active_idx;
ALTER TABLE billing.usage_sessions RENAME CONSTRAINT usage_sessions_stopped_at_check TO running_charges_stopped_at_check;
ALTER TABLE billing.usage_sessions RENAME CONSTRAINT usage_sessions_resource_check TO running_charges_resource_check;
ALTER TABLE billing.usage_sessions RENAME CONSTRAINT usage_sessions_reference_check TO running_charges_reference_check;
ALTER TABLE billing.usage_sessions RENAME CONSTRAINT usage_sessions_rate_per_hour_check TO running_charges_rate_per_hour_check;
ALTER TABLE billing.usage_sessions RENAME CONSTRAINT usage_sessions_posted_check TO running_charges_posted_check;
ALTER TABLE billing.usage_sessions RENAME CONSTRAINT usage_sessions_overdraft_amount_check TO running_charges_overdraft_amount_check;
ALTER TABLE billing.usage_sessions RENAME CONSTRAINT usage_sessions_currency_check TO running_charges_currency_check;
ALTER TABLE billing.usage_sessions RENAME CONSTRAINT usage_sessions_reference_key TO running_charges_reference_key;
ALTER TABLE billing.usage_sessions RENAME CONSTRAINT usage_sessions_customer_id_fkey TO running_charges_customer_id_fkey;
ALTER TABLE billing.usage_sessions RENAME CONSTRAINT usage_sessions_merchant_id_fkey TO running_charges_merchant_id_fkey;
ALTER TABLE billing.usage_sessions RENAME CONSTRAINT usage_sessions_pkey TO running_charges_pkey;
ALTER TABLE billing.usage_sessions RENAME TO running_charges;

COMMENT ON TABLE billing.running_charges IS 'Charges billed by the hour while something runs (a host''s resource), at rate_per_hour from start until stopped; postings move what accrued to the balance. Retention: permanent, never pruned.';

-- 2d. billing.credit_notes.credit_grant_id -> wallet_grant_id.
ALTER INDEX billing.credit_notes_credit_grant_idx RENAME TO credit_notes_wallet_grant_idx;
ALTER TABLE billing.credit_notes RENAME CONSTRAINT credit_notes_credit_grant_fkey TO credit_notes_wallet_grant_fkey;
ALTER TABLE billing.credit_notes RENAME CONSTRAINT credit_notes_credit_grant_check TO credit_notes_wallet_grant_check;
ALTER TABLE billing.credit_notes RENAME COLUMN credit_grant_id TO wallet_grant_id;

COMMENT ON COLUMN billing.credit_notes.credit_amount IS 'Portion of total credited to the customer''s wallet balance via wallet_grant_id.';

-- 2c. billing.credit_transactions -> billing.wallet_transactions.
ALTER TRIGGER immutable_credit_transactions_truncate ON billing.credit_transactions RENAME TO immutable_wallet_transactions_truncate;
ALTER TRIGGER immutable_credit_transactions ON billing.credit_transactions RENAME TO immutable_wallet_transactions;
ALTER INDEX billing.credit_transactions_payment_id_idx RENAME TO wallet_transactions_payment_id_idx;
ALTER INDEX billing.credit_transactions_once_key RENAME TO wallet_transactions_once_key;
ALTER INDEX billing.credit_transactions_occurred_at_idx RENAME TO wallet_transactions_occurred_at_idx;
ALTER INDEX billing.credit_transactions_invoice_id_idx RENAME TO wallet_transactions_invoice_id_idx;
ALTER INDEX billing.credit_transactions_grant_once_key RENAME TO wallet_transactions_grant_once_key;
ALTER INDEX billing.credit_transactions_grant_id_idx RENAME TO wallet_transactions_grant_id_idx;
ALTER INDEX billing.credit_transactions_customer_id_created_at_idx RENAME TO wallet_transactions_customer_id_created_at_idx;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_type_check TO wallet_transactions_type_check;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_source_id_check TO wallet_transactions_source_id_check;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_source_check TO wallet_transactions_source_check;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_resource_check TO wallet_transactions_resource_check;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_operation_check TO wallet_transactions_operation_check;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_invoker_check TO wallet_transactions_invoker_check;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_ending_balance_check TO wallet_transactions_ending_balance_check;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_currency_check TO wallet_transactions_currency_check;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_payment_id_fkey TO wallet_transactions_payment_id_fkey;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_invoice_id_fkey TO wallet_transactions_invoice_id_fkey;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_grant_id_fkey TO wallet_transactions_grant_id_fkey;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_customer_id_fkey TO wallet_transactions_customer_id_fkey;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_merchant_id_fkey TO wallet_transactions_merchant_id_fkey;
ALTER TABLE billing.credit_transactions RENAME CONSTRAINT credit_transactions_pkey TO wallet_transactions_pkey;
ALTER TABLE billing.credit_transactions RENAME TO wallet_transactions;

COMMENT ON TABLE billing.wallet_transactions IS 'Every change to a customer''s wallet, single-entry and append-only: amount moves the wallet''s balance and the grant it names, and ending_balance is the wallet''s balance after it. Never updated: a reversal is a new row. What a customer owes is not here: it is its usage invoices and their payments (receivables). Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.wallet_transactions.ending_balance IS 'The wallet''s balance after this transaction, written under the customer''s lock: the next one starts from it.';
COMMENT ON INDEX billing.wallet_transactions_once_key IS 'Each movement happens once at its key: balance.Post inserts ON CONFLICT DO NOTHING and moves the grant and wallet only when it inserted. grant_id is part of it (one spend leg per grant drawn).';

-- 2b. billing.credit_grants -> billing.wallet_grants.
ALTER TRIGGER immutable_credit_grants_truncate ON billing.credit_grants RENAME TO immutable_wallet_grants_truncate;
ALTER TRIGGER guard_credit_grant_facts ON billing.credit_grants RENAME TO guard_wallet_grant_facts;
ALTER FUNCTION billing.guard_credit_grant_facts() RENAME TO guard_wallet_grant_facts;
CREATE OR REPLACE FUNCTION billing.guard_wallet_grant_facts() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR (to_jsonb(NEW) - ARRAY['remaining', 'emptied_at', 'voided_at']) IS DISTINCT FROM (to_jsonb(OLD) - ARRAY['remaining', 'emptied_at', 'voided_at'])
       OR NEW.remaining > OLD.remaining
       OR OLD.emptied_at IS NOT NULL AND NEW.emptied_at IS DISTINCT FROM OLD.emptied_at
       OR OLD.voided_at IS NOT NULL AND NEW.voided_at IS DISTINCT FROM OLD.voided_at THEN
        RAISE EXCEPTION 'wallet grant facts are immutable and its remaining amount only falls' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
ALTER INDEX billing.credit_grants_usage_reversal_idx RENAME TO wallet_grants_usage_reversal_idx;
ALTER INDEX billing.credit_grants_unit_scale_idx RENAME TO wallet_grants_unit_scale_idx;
ALTER INDEX billing.credit_grants_product_id_idx RENAME TO wallet_grants_product_id_idx;
ALTER INDEX billing.credit_grants_payment_id_key RENAME TO wallet_grants_payment_id_key;
ALTER INDEX billing.credit_grants_open_idx RENAME TO wallet_grants_open_idx;
ALTER INDEX billing.credit_grants_live_idx RENAME TO wallet_grants_live_idx;
ALTER INDEX billing.credit_grants_expiry_due_idx RENAME TO wallet_grants_expiry_due_idx;
ALTER INDEX billing.credit_grants_customer_id_source_id_key RENAME TO wallet_grants_customer_id_source_id_key;
ALTER INDEX billing.credit_grants_customer_id_created_at_idx RENAME TO wallet_grants_customer_id_created_at_idx;
ALTER INDEX billing.credit_grants_created_at_idx RENAME TO wallet_grants_created_at_idx;
ALTER INDEX billing.credit_grants_allowance_idx RENAME TO wallet_grants_allowance_idx;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_valid_window_check TO wallet_grants_valid_window_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_unit_scale_check TO wallet_grants_unit_scale_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_source_id_check TO wallet_grants_source_id_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_source_check TO wallet_grants_source_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_remaining_check TO wallet_grants_remaining_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_priority_check TO wallet_grants_priority_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_paid_currency_registry_check TO wallet_grants_paid_currency_registry_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_paid_currency_check TO wallet_grants_paid_currency_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_paid_check TO wallet_grants_paid_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_paid_amount_check TO wallet_grants_paid_amount_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_invoker_check TO wallet_grants_invoker_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_funding_source_check TO wallet_grants_funding_source_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_funding_check TO wallet_grants_funding_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_emptied_check TO wallet_grants_emptied_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_description_check TO wallet_grants_description_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_currency_check TO wallet_grants_currency_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_amount_check TO wallet_grants_amount_check;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_product_id_fkey TO wallet_grants_product_id_fkey;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_payment_id_fkey TO wallet_grants_payment_id_fkey;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_invoice_line_id_fkey TO wallet_grants_invoice_line_id_fkey;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_customer_id_currency_id_key TO wallet_grants_customer_id_currency_id_key;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_customer_id_fkey TO wallet_grants_customer_id_fkey;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_merchant_id_fkey TO wallet_grants_merchant_id_fkey;
ALTER TABLE billing.credit_grants RENAME CONSTRAINT credit_grants_pkey TO wallet_grants_pkey;
ALTER TABLE billing.credit_grants RENAME TO wallet_grants;

COMMENT ON TABLE billing.wallet_grants IS 'Wallet grants: credit in a currency or the merchant''s unit added to a customer''s wallet (bought, given, imported, issued by an allowance or usage given back), each with its own expiry. Spending takes the lowest priority first, then the soonest expiry (none last), then the oldest. Its amount moves only by wallet_transactions naming it. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.wallet_grants.currency IS 'The wallet the grant is in: a registry currency, or a merchant-defined unit.';
COMMENT ON COLUMN billing.wallet_grants.remaining IS 'What is left: amount plus the wallet transactions naming the grant. Only ever falls, moved by balance.Post with each transaction.';

-- 2a. billing.credit_balances -> billing.wallets.
ALTER TRIGGER immutable_credit_balances_truncate ON billing.credit_balances RENAME TO immutable_wallets_truncate;
ALTER TRIGGER guard_credit_balance ON billing.credit_balances RENAME TO guard_wallet;
ALTER FUNCTION billing.guard_credit_balance() RENAME TO guard_wallet;
CREATE OR REPLACE FUNCTION billing.guard_wallet() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR (NEW.merchant_id, NEW.customer_id, NEW.currency) IS DISTINCT FROM (OLD.merchant_id, OLD.customer_id, OLD.currency)
       OR OLD.opened_at IS NOT NULL AND NEW.opened_at IS DISTINCT FROM OLD.opened_at THEN
        RAISE EXCEPTION 'wallet facts in % cannot be rewritten', TG_TABLE_NAME USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
ALTER TABLE billing.credit_balances RENAME CONSTRAINT credit_balances_overdraft_check TO wallets_overdraft_check;
ALTER TABLE billing.credit_balances RENAME CONSTRAINT credit_balances_opened_check TO wallets_opened_check;
ALTER TABLE billing.credit_balances RENAME CONSTRAINT credit_balances_currency_check TO wallets_currency_check;
ALTER TABLE billing.credit_balances RENAME CONSTRAINT credit_balances_balance_check TO wallets_balance_check;
ALTER TABLE billing.credit_balances RENAME CONSTRAINT credit_balances_customer_id_fkey TO wallets_customer_id_fkey;
ALTER TABLE billing.credit_balances RENAME CONSTRAINT credit_balances_merchant_id_fkey TO wallets_merchant_id_fkey;
ALTER TABLE billing.credit_balances RENAME CONSTRAINT credit_balances_pkey TO wallets_pkey;
ALTER TABLE billing.credit_balances RENAME TO wallets;

COMMENT ON TABLE billing.wallets IS 'A customer''s credit in one currency or one of the merchant''s units, read in one row on the admission path: what its grants hold, a unit''s overdraft, when it opened and its low-balance alerts. Credit is a closed-loop offset against the merchant''s own invoices, never withdrawn or transferred; what a customer owes is receivables''. Its first movement opens it.';
COMMENT ON COLUMN billing.wallets.balance IS 'Its grants'' remaining amounts: the ending_balance of its latest wallet_transactions row. Moved only by balance.Post with each transaction.';

-- 2e. Restore billing.check_billing_restore_balances.
CREATE OR REPLACE FUNCTION billing.check_billing_restore_balances(p_merchant uuid) RETURNS void
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF p_merchant IS DISTINCT FROM billing.current_merchant_id() THEN
        RAISE EXCEPTION 'billing restore merchant mismatch' USING ERRCODE = '42501';
    END IF;
    IF EXISTS (SELECT 1 FROM billing.wallet_grants g
            LEFT JOIN (SELECT grant_id, sum(amount) AS amount FROM billing.wallet_transactions
                WHERE merchant_id = p_merchant GROUP BY grant_id) x ON x.grant_id = g.id
            WHERE g.merchant_id = p_merchant AND g.remaining <> COALESCE(x.amount, 0))
       OR EXISTS (SELECT 1 FROM (SELECT * FROM billing.wallets WHERE merchant_id = p_merchant) w
            FULL JOIN (SELECT customer_id, currency, sum(amount) AS amount,
                    (array_agg(ending_balance ORDER BY created_at DESC, id DESC))[1] AS ending
                FROM billing.wallet_transactions WHERE merchant_id = p_merchant GROUP BY customer_id, currency) x
              ON x.customer_id = w.customer_id AND x.currency = w.currency
            WHERE w.customer_id IS NULL OR COALESCE(x.amount, 0) <> w.balance OR COALESCE(x.ending, 0) <> w.balance)
       OR EXISTS (SELECT 1 FROM (SELECT * FROM billing.receivables WHERE merchant_id = p_merchant) r
            FULL JOIN (SELECT customer_id, currency, sum(total - amount_paid) AS due FROM billing.invoices
                WHERE merchant_id = p_merchant AND origin = 'usage' AND status IN ('draft', 'open', 'uncollectible')
                GROUP BY customer_id, currency) i
              ON i.customer_id = r.customer_id AND i.currency = r.currency
            WHERE COALESCE(i.due, 0) <> COALESCE(r.amount_due, 0))
       OR EXISTS (SELECT 1 FROM billing.invoice_lines l
            JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id AND i.origin = 'usage'
            LEFT JOIN (SELECT line_id, sum(amount) AS amount FROM billing.usage_line_postings
                WHERE merchant_id = p_merchant GROUP BY line_id) p ON p.line_id = l.id
            WHERE l.merchant_id = p_merchant AND l.amount <> COALESCE(p.amount, 0)) THEN
        RAISE EXCEPTION 'billing restore balance integrity mismatch' USING ERRCODE = '23514';
    END IF;
END;
$$;

-- 1. billing.card_vaults -> billing.custodians.
ALTER INDEX billing.card_vaults_kind_environment_account_id_key RENAME TO custodians_kind_environment_account_id_key;
ALTER INDEX billing.card_vaults_key_key RENAME TO custodians_key_key;
ALTER TABLE billing.card_vaults RENAME CONSTRAINT card_vaults_nonempty_check TO custodians_nonempty_check;
ALTER TABLE billing.card_vaults RENAME CONSTRAINT card_vaults_kind_check TO custodians_kind_check;
ALTER TABLE billing.card_vaults RENAME CONSTRAINT card_vaults_environment_check TO custodians_environment_check;
ALTER TABLE billing.card_vaults RENAME CONSTRAINT card_vaults_binding_check TO custodians_binding_check;
ALTER TABLE billing.card_vaults RENAME CONSTRAINT card_vaults_psp_id_kind_fkey TO custodians_psp_id_kind_fkey;
ALTER TABLE billing.card_vaults RENAME CONSTRAINT card_vaults_id_psp_id_key TO custodians_id_psp_id_key;
ALTER TABLE billing.card_vaults RENAME CONSTRAINT card_vaults_id_kind_key TO custodians_id_kind_key;
ALTER TABLE billing.card_vaults RENAME CONSTRAINT card_vaults_psp_id_key TO custodians_psp_id_key;
ALTER TABLE billing.card_vaults RENAME CONSTRAINT card_vaults_merchant_id_fkey TO custodians_merchant_id_fkey;
ALTER TABLE billing.card_vaults RENAME CONSTRAINT card_vaults_pkey TO custodians_pkey;
ALTER TABLE billing.card_vaults RENAME TO custodians;

COMMENT ON TABLE billing.custodians IS 'Card vaults, one row per vault account; every saved card names one. A PSP''s own vault (NMI''s customer vault, a Stripe account''s customers) is created with its PSP and bound to it: only that PSP charges its cards. A neutral vault (Basis Theory, Hyperswitch, the merchant''s partition of the platform vault) is declared by key and its cards can be charged by any of the merchant''s PSPs it reaches. A vault account belongs to one merchant only; settings and credentials stay in the merchant''s configuration.';
COMMENT ON COLUMN billing.custodians.key IS 'Manifest key (merchants.<slug>.custodians.<key>) that PSP entries reference; NULL for a PSP''s own vault.';
