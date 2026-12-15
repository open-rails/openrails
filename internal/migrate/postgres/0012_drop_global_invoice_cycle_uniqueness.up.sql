-- Distinct provider receipts can cover the same subscription service period.
-- Hybrid billing already checks for a billed period under the subscription lock.
DROP INDEX billing.invoice_lines_consolidated_sub_period_key;
