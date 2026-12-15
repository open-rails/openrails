CREATE INDEX invoices_paid_subscription_id_idx
    ON billing.invoices (merchant_id, subscription_id)
    WHERE status = 'paid' AND subscription_id IS NOT NULL;

CREATE INDEX subscription_changes_product_supersede_idx
    ON billing.subscription_changes (merchant_id, subscription_id, occurred_at)
    INCLUDE (to_price_id)
    WHERE kind IN ('price', 'item_updated');
