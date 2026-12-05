-- Credit may be a real currency as well as a merchant's unit: a closed-loop,
-- non-withdrawable offset against the merchant's own invoices. What a unit's
-- grants cannot pay is an overdraft its next grants settle; no unit is bought
-- on account and no usage is forgiven.

-- Forgiveness is gone: a database whose invoices forgave usage keeps a
-- total its lines no longer explain, so it is refused for the operator.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM billing.invoice_lines WHERE forgiven <> 0) THEN
        RAISE EXCEPTION 'an invoice line forgave usage in a merchant''s unit: settle or void those usage invoices before this upgrade';
    END IF;
END
$$;

ALTER TABLE billing.wallets DROP CONSTRAINT wallets_currency_unit_check;
ALTER TABLE billing.wallets ADD COLUMN overdraft bigint NOT NULL DEFAULT 0 CHECK (overdraft >= 0);
ALTER TABLE billing.wallets DROP CONSTRAINT wallets_opened_check;
ALTER TABLE billing.wallets ADD CONSTRAINT wallets_opened_check CHECK (opened_at IS NOT NULL OR (balance = 0 AND overdraft = 0));
ALTER TABLE billing.wallets ADD CONSTRAINT wallets_overdraft_unit_check CHECK (overdraft = 0 OR currency NOT IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR'));
COMMENT ON TABLE billing.wallets IS 'A customer''s credit in one currency or one of the merchant''s units, read in one row on the admission path: what its grants hold, a unit''s overdraft, when it opened and its low-balance alerts. Credit is a closed-loop offset against the merchant''s own invoices, never withdrawn or transferred; what a customer owes is receivables''. Its first movement opens it.';
COMMENT ON COLUMN billing.wallets.opened_at IS 'When the customer first held the currency or unit, NULL before.';
COMMENT ON COLUMN billing.wallets.overdraft IS 'What a unit''s usage took beyond its grants when it posted, settled by its next grants and reduced by a price fall; 0 in a real currency, whose excess is owed.';

ALTER TABLE billing.wallet_grants DROP CONSTRAINT wallet_grants_currency_unit_check;
COMMENT ON TABLE billing.wallet_grants IS 'Wallet grants: credit in a currency or the merchant''s unit added to a customer''s wallet (bought, given, imported, issued by an allowance or usage given back), each with its own expiry. Spending takes the lowest priority first, then the soonest expiry (none last), then the oldest. Its amount moves only by wallet_transactions naming it. Retention: permanent, never pruned.';

-- A unit's list price was what on-account purchases paid.
DROP INDEX billing.products_unit_list_price_key;

DROP INDEX billing.invoice_lines_forgiven_idx;
ALTER TABLE billing.invoice_lines DROP CONSTRAINT invoice_lines_usage_check;
ALTER TABLE billing.invoice_lines DROP COLUMN forgiven;
ALTER TABLE billing.invoice_lines ADD CONSTRAINT invoice_lines_usage_check CHECK (
    (metered_quantity IS NOT NULL) = (source LIKE 'metered:%')
    AND (metered_quantity IS NULL OR (price_id IS NOT NULL AND period_starts_at IS NOT NULL))
    AND (cell IS NULL OR metered_quantity IS NOT NULL)
    AND (running_charge_id IS NOT NULL) = (source = 'running_charge' AND period_starts_at IS NOT NULL)
    AND (period_starts_at IS NULL) = (metered_quantity IS NULL AND running_charge_id IS NULL)
    AND (period_starts_at IS NULL) = (period_ends_at IS NULL) AND period_ends_at > period_starts_at
);
COMMENT ON COLUMN billing.invoice_lines.source IS 'A usage line''s kind: metered:<meter>, running_charge, chargeback or price_drop (a fall credited to earlier invoices: positive on the draft it leaves, negative on each issued invoice it comes off); NULL on a priced line. Metered and price_drop lines are signed. An earlier build''s units:<unit> lines are units bought on account.';
