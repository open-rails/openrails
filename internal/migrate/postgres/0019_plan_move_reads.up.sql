-- The plan measures read each line's price by instant: the lines' read by
-- occurred_at covers it, so it stays an index-only range scan.
DROP INDEX billing.mrr_movement_lines_occurred_at_idx;
CREATE INDEX mrr_movement_lines_occurred_at_idx ON billing.mrr_movement_lines (merchant_id, occurred_at)
    INCLUDE (currency, product_id, delta, subscriber_delta, subscription_id, movement_id, cause, id, mrr_before, price_id);
