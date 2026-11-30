-- A cycle a host's reported attempts make of a subscription with no terms
-- has no amount: it counts in the outcome rates only.
ALTER TABLE billing.rebill_cycles ALTER COLUMN amount DROP NOT NULL;
COMMENT ON COLUMN billing.rebill_cycles.amount IS 'What the cycle bills. NULL on a cycle a host''s reported attempts make of a subscription with no price or accepted schedule: a run of its attempts closed by an approval or its end, due_at its first attempt, counted in the outcome rates only, never in revenue or MRR and not listed among the renewals.';
