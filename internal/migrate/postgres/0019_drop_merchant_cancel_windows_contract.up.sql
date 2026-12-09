-- Drop the local-only convergence cancellation cap window table and remove
-- retired pull.cancellation.capped incident rows.

DELETE FROM billing.incidents
WHERE type = 'pull.cancellation.capped';

DROP TABLE billing.merchant_cancel_windows;
