-- NRR and GRR cap a unit's loss in a period at its MRR when the period
-- began: the facts' instant indexes cover mrr_before, so those reads stay
-- index-only.
DROP INDEX billing.mrr_movements_occurred_at_idx;
CREATE INDEX mrr_movements_occurred_at_idx ON billing.mrr_movements (merchant_id, occurred_at)
    INCLUDE (currency, kind, delta, logo_delta, customer_logo_delta, customer_id, voluntary, cause, scheduled, id, mrr_before);
DROP INDEX billing.mrr_movement_lines_occurred_at_idx;
CREATE INDEX mrr_movement_lines_occurred_at_idx ON billing.mrr_movement_lines (merchant_id, occurred_at)
    INCLUDE (currency, product_id, delta, subscriber_delta, subscription_id, movement_id, cause, id, mrr_before);
