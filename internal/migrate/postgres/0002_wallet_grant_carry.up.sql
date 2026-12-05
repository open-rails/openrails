-- A credit allowance's carry is a grant of its own, all of it carried over:
-- carried_amount may equal amount.
ALTER TABLE billing.wallet_grants
    DROP CONSTRAINT wallet_grants_carried_check,
    ADD CONSTRAINT wallet_grants_carried_check CHECK (carried_amount IS NULL OR carried_amount <= amount AND funding_source = 'grant' AND paid_amount = 0);
