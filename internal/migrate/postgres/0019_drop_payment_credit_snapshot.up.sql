-- Nothing wrote the payment's credit snapshot; the lot keeps its invoice line's promise.
ALTER TABLE billing.payments DROP COLUMN credit_grant_snapshot;
