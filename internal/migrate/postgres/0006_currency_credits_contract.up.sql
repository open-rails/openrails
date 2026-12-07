-- Credit may be a real currency as well as a merchant's unit: a closed-loop,
-- non-withdrawable offset against the merchant's own invoices. What a unit's
-- grants cannot pay is an overdraft its next grants settle; no unit is bought
-- on account and no usage is forgiven.

ALTER TABLE billing.wallets DROP CONSTRAINT wallets_currency_unit_check;
ALTER TABLE billing.wallets ADD COLUMN overdraft bigint NOT NULL DEFAULT 0 CHECK (overdraft >= 0);
ALTER TABLE billing.wallets DROP CONSTRAINT wallets_opened_check;
ALTER TABLE billing.wallets ADD CONSTRAINT wallets_opened_check CHECK (opened_at IS NOT NULL OR (balance = 0 AND overdraft = 0));
COMMENT ON TABLE billing.wallets IS 'A customer''s credit in one currency or one of the merchant''s units, read in one row on the admission path: what its grants hold, a unit''s overdraft, when it opened and its low-balance alerts. Credit is a closed-loop offset against the merchant''s own invoices, never withdrawn or transferred; what a customer owes is receivables''. Its first movement opens it.';
COMMENT ON COLUMN billing.wallets.opened_at IS 'When the customer first held the currency or unit, NULL before.';
COMMENT ON COLUMN billing.wallets.overdraft IS 'What a unit''s usage took beyond its grants when it posted, settled by its grants live then or its next ones and reduced by a price fall; 0 in a real currency, whose excess is owed.';

ALTER TABLE billing.wallet_grants DROP CONSTRAINT wallet_grants_currency_unit_check;
COMMENT ON TABLE billing.wallet_grants IS 'Wallet grants: credit in a currency or the merchant''s unit added to a customer''s wallet (bought, given, imported, issued by an allowance or usage given back), each with its own expiry. Spending takes the lowest priority first, then the soonest expiry (none last), then the oldest. Its amount moves only by wallet_transactions naming it. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.wallet_grants.source_id IS 'The funding''s own id: the caller''s key, or the payment that bought the grant. Unique per customer. Usage given back names <posting>:<grant drawn>:<grant the credit first came from>, or the posting alone for what no draw explains.';
COMMENT ON COLUMN billing.wallet_grants.paid_amount IS 'What was paid for the grant, in paid_currency (a registry currency); 0 for a free grant, which has no paid_currency. Its amount is worth paid_amount - floor(paid_amount * consumed / amount). Usage given back in a currency is worth what the grant its credit first came from was (source_id), at face when no draw explains it.';

-- A unit's list price was what on-account purchases paid.
DROP INDEX billing.products_unit_list_price_key;

-- What credit paid of each usage line as it posted, and of a fall what came
-- back as credit: a period's fall gives back credit for what credit paid and
-- cash for the rest. Before this, only a merchant's unit had credit.
ALTER TABLE billing.invoice_lines ADD COLUMN credit bigint;
UPDATE billing.invoice_lines l
SET credit = CASE WHEN EXISTS (SELECT 1 FROM billing.wallets w WHERE w.merchant_id = l.merchant_id AND w.customer_id = l.customer_id AND w.currency = i.currency)
    THEN l.amount - COALESCE(l.forgiven, 0) ELSE 0 END
FROM billing.invoices i
WHERE i.merchant_id = l.merchant_id AND i.id = l.invoice_id AND (l.metered_quantity IS NOT NULL OR l.running_charge_id IS NOT NULL);
ALTER TABLE billing.invoice_lines ADD CONSTRAINT invoice_lines_credit_check CHECK ((credit IS NOT NULL) = (metered_quantity IS NOT NULL OR running_charge_id IS NOT NULL));
COMMENT ON COLUMN billing.invoice_lines.credit IS 'Of a metered or running charge line''s amount, what credit paid as it posted, and of a fall what came back as credit (negative); the rest was owed, or in a merchant''s unit overdrawn. NULL on any other line.';

-- Forgiveness is gone: what a line forgave becomes a line of its own, so the
-- invoice's lines still sum to its total.
ALTER TABLE billing.invoice_lines DROP CONSTRAINT invoice_lines_amount_check;
ALTER TABLE billing.invoice_lines ADD CONSTRAINT invoice_lines_amount_check CHECK (
    (NOT provider_amount AND unit_amount >= 0 AND amount = (unit_amount * COALESCE(quantity, 1)))
    OR (provider_amount AND (amount >= 0 OR source = 'provider_adjustment'))
    OR (metered_quantity IS NOT NULL AND NOT provider_amount AND amount = unit_amount)
    OR (source IN ('price_drop', 'forgiven') AND NOT provider_amount AND quantity IS NULL AND amount = unit_amount)
);
WITH forgiven AS (
    SELECT l.merchant_id, l.invoice_id, l.customer_id, -l.forgiven AS amount, l.created_at,
           (SELECT max(x."position") FROM billing.invoice_lines x WHERE x.merchant_id = l.merchant_id AND x.invoice_id = l.invoice_id)
               + row_number() OVER (PARTITION BY l.merchant_id, l.invoice_id ORDER BY l."position") AS "position"
    FROM billing.invoice_lines l
    WHERE l.forgiven <> 0
), line AS (
    INSERT INTO billing.invoice_lines (merchant_id, invoice_id, customer_id, "position", description, unit_amount, amount, source, created_at)
    SELECT merchant_id, invoice_id, customer_id, "position", 'usage forgiven', amount, amount, 'forgiven', created_at FROM forgiven
    RETURNING merchant_id, id, amount, created_at
)
INSERT INTO billing.usage_line_postings (merchant_id, line_id, amount, posted_at)
SELECT merchant_id, id, amount, created_at FROM line;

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
CREATE INDEX invoice_lines_usage_period_idx ON billing.invoice_lines (merchant_id, customer_id, period_starts_at) WHERE metered_quantity IS NOT NULL;
COMMENT ON COLUMN billing.invoice_lines.source IS 'A usage line''s kind: metered:<meter>, running_charge, chargeback or price_drop (a fall''s cash moved to earlier invoices: positive on the draft it leaves, negative on each issued invoice it comes off); NULL on a priced line. Metered and price_drop lines are signed. An earlier build''s units:<unit> lines are units bought on account, and its forgiven lines what a merchant''s unit forgave.';

-- A fall's credit comes back on the draft it posts to, which then may have
-- paid less than nothing: amount_paid is below zero when credit given back
-- passes the credit its own lines took.
ALTER TABLE billing.invoices DROP CONSTRAINT invoices_usage_check;
ALTER TABLE billing.invoices ADD CONSTRAINT invoices_usage_check CHECK (
    (origin = 'usage') = (amount_paid IS NOT NULL AND tax IS NOT NULL AND billing_contacts IS NOT NULL)
    AND (amount_paid IS NULL OR amount_paid <= total)
    AND (status <> 'paid' OR amount_paid IS NULL OR amount_paid = total)
    AND (status <> 'draft' OR (origin = 'usage' AND number IS NULL AND next_collection_attempt_at IS NULL))
);
COMMENT ON COLUMN billing.invoices.amount_paid IS 'What of a usage invoice''s total is paid: the credit its postings drew less what a fall gave back as credit (below zero when that passes its own), its payments and remittances; the total less what it still has due. Complete once it is the total.';
