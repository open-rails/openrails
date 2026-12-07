-- Failed usage is no longer billed: its posted positions and the key of its
-- invoice line go. Lines it already posted stay, as every invoice line does.
DROP TABLE billing.failed_usage_totals;
DROP INDEX billing.invoice_lines_failed_usage_key;
COMMENT ON COLUMN billing.invoice_lines.source IS 'A usage line''s kind: metered:<meter>, running_charge, chargeback, units:<unit> (a merchant''s units bought on account) or price_drop (a fall credited to earlier invoices: positive on the draft it leaves, negative on each issued invoice it comes off); NULL on a priced line. Metered and price_drop lines are signed.';
COMMENT ON TABLE billing.usage_line_postings IS 'What each write added to a usage invoice line (a posting, a reopened chargeback), at its instant: the line''s amount is their sum. Revenue and the receivable read usage by these, each part in its own month. Retention: deleted with their invoice line.';
