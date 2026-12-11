-- Owner decision (2026-12-11): keep billing.payment_attempts and
-- billing.subscription_changes permanently (never pruned), and tighten
-- completed operational billing.actions and abandoned unpaid
-- billing.checkout_sessions retention to 90 days.

DROP TRIGGER retained_subscription_changes ON billing.subscription_changes;
DROP TRIGGER immutable_subscription_changes ON billing.subscription_changes;
CREATE TRIGGER immutable_subscription_changes BEFORE DELETE OR UPDATE ON billing.subscription_changes
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_subscription_changes_truncate BEFORE TRUNCATE ON billing.subscription_changes
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

DROP FUNCTION billing.guard_retention_delete();

DROP INDEX billing.subscription_changes_occurred_at_idx;

COMMENT ON TABLE billing.payment_attempts IS 'Every authorization a PSP answered (card checks, first charges, renewals, retries), approved or declined, with its response codes; never the card number or CVV. Retention: permanent, never pruned.';

COMMENT ON TABLE billing.subscription_changes IS 'Append-only subscription change log, written by internal/subscriptionlog in the writer''s transaction: status and paid-period transitions (kind status; from_status NULL = row creation), a change of the card it renews on (kind card_selection: its own card; default_card: the customer''s default it follows), price changes (kind price; price_migration_id the migration that moved it), and a provider read''s shortening of access a book supplied (kind access: from_grace_ends_at the book''s end, NULL when open-ended; to_grace_ends_at the read''s), an NMI renewal decided missed (kind renewal_missed: from_current_period_ends_at its due, decision why; once per due), a price migration''s move that cannot be made (kind price_migration_blocked: price_migration_id the migration, from_price_id the price it stays on, decision why; once per migration), new provider terms (kind terms, written with them by observed.AcceptTerms: the from_ columns are the terms they replaced, in force until to_due_at, the first due of the new ones), and a pending change set or cleared (kind pending_change, written with it: decision scheduled, canceled or applied; a set one''s from_price_id, to_price_id, to_quantity and to_due_at are the subscription''s pending_ columns, reason a staff member''s). Before/after values are snapshots, not charging instructions. Retention: permanent, never pruned.';

COMMENT ON TABLE billing.actions IS 'Durable side-effect outbox of external operations OpenRails runs against a PSP or card vault (charge, refund, cancel, update a card), each written before it is tried, run once per idempotency key and tracked to a verified result. Retention: finished operational actions that did not move or refuse money, enroll a membership, confirm a recurring mandate, erase a saved card, register a checkout origin, or act as a durable migration/suppression guard (cancel, update, vault, vault discard, account updater, price migration release) are deleted 90 days after they last changed; all other actions are permanent.';

COMMENT ON TABLE billing.checkout_sessions IS 'A purchase in progress: a draft the customer edits (their cart, one per customer, priced on every read), then frozen terms once they start to pay. Settlement makes a paid invoice. Retention: a draft is deleted 30 days after its last change (expires_at); an expired session with no collection or payment is deleted 90 days after expiry; all other sessions are permanent.';
