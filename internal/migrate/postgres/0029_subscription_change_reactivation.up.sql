-- A provider's reactivation of a subscription OpenRails held live is a change
-- of kind reactivation, its decision naming the provider's notice, so a cancel
-- dated before it waits for the provider's read. A held cancel's kind and
-- reason ride on the status row that makes the subscription unverified.

ALTER TABLE billing.subscription_changes DROP CONSTRAINT subscription_changes_kind_check;
ALTER TABLE billing.subscription_changes ADD CONSTRAINT subscription_changes_kind_check
    CHECK (kind IN ('status', 'card_selection', 'default_card', 'access', 'price', 'renewal_missed', 'terms', 'price_migration_blocked', 'pending_change', 'item_added', 'item_updated', 'item_removed', 'reactivation'));

ALTER TABLE billing.subscription_changes ADD CONSTRAINT subscription_changes_reactivation_check
    CHECK (kind <> 'reactivation' OR decision IS NOT NULL);

COMMENT ON COLUMN billing.subscription_changes.cancel_type IS 'The subscription''s cancel_type at transition time (meaningful for to_status=canceled); on a move to unverified by a held provider cancel notice (decision notice_disputed), the kind that notice stated, with its reason in reason, kept for the end the provider''s read confirms.';
