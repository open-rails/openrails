-- At-risk MRR asks whether the card a subscription bills has an approved
-- charge since it expired: read it as a range of attempted_at. The new index
-- replaces the one without it.

CREATE INDEX payment_attempts_payment_method_id_attempted_at_idx ON billing.payment_attempts (merchant_id, payment_method_id, attempted_at)
    WHERE payment_method_id IS NOT NULL;
DROP INDEX billing.payment_attempts_payment_method_id_idx;
