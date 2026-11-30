-- A chargeback can name its customer without a charge it can be booked
-- against: a CCBill chargeback whose subscription is known but whose amount
-- no recorded charge holds. A charge still implies its customer.

ALTER TABLE billing.disputes DROP CONSTRAINT disputes_payment_check,
    ADD CONSTRAINT disputes_payment_check CHECK (payment_id IS NULL OR customer_id IS NOT NULL);
COMMENT ON COLUMN billing.disputes.payment_id IS 'The disputed charge; NULL when the rail''s report matched no single charge (customer_id is then the customer the report named, or NULL when it named none).';
