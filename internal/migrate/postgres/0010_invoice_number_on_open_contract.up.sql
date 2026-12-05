-- An invoice is numbered when it is finalized (issued open or paid) and keeps
-- its number through paid, void and uncollectible; a draft has none. Each
-- merchant numbers its invoices from its own counter, in commit order with no
-- gaps, replacing the schema-wide sequence. A contract migration: an earlier
-- build opens invoices unnumbered and numbers them from that sequence.

-- Fail, and run again at the next start, rather than queue traffic behind a lock.
SET LOCAL lock_timeout = '5s';

CREATE TABLE billing.invoice_counters (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    last_number bigint NOT NULL CHECK (last_number >= 0),
    PRIMARY KEY (merchant_id)
);
COMMENT ON TABLE billing.invoice_counters IS 'Each merchant''s invoice numbering, created by its first invoice. Finalizing an invoice takes the next number under this row''s lock, held until its transaction ends: a merchant''s numbers follow one another in commit order, and a rolled-back finalization takes none.';
COMMENT ON COLUMN billing.invoice_counters.last_number IS 'The last number issued; every numbered invoice of the merchant is at most this.';

-- The ALTER below needs ACCESS EXCLUSIVE: take it first, as a weaker lock
-- upgraded later could deadlock with a reader about to write. Unnumbered
-- finalized invoices take numbers past their merchant's highest, in creation
-- order, and each merchant's counter starts at its highest; numbered invoices
-- keep theirs.
LOCK TABLE billing.invoices IN ACCESS EXCLUSIVE MODE;
WITH highest AS (
    SELECT merchant_id, max(number) AS number
    FROM billing.invoices
    WHERE number IS NOT NULL
    GROUP BY merchant_id
), unnumbered AS (
    SELECT merchant_id, id, row_number() OVER (PARTITION BY merchant_id ORDER BY created_at, id) AS place
    FROM billing.invoices
    WHERE status IN ('open', 'paid', 'uncollectible') AND number IS NULL
), numbered AS (
    UPDATE billing.invoices i
    SET number = COALESCE(h.number, 0) + u.place
    FROM unnumbered u
    LEFT JOIN highest h ON h.merchant_id = u.merchant_id
    WHERE i.merchant_id = u.merchant_id AND i.id = u.id
    RETURNING i.merchant_id, i.number
)
INSERT INTO billing.invoice_counters (merchant_id, last_number)
SELECT merchant_id, max(number)
FROM (SELECT merchant_id, number FROM highest UNION ALL SELECT merchant_id, number FROM numbered) n
GROUP BY merchant_id;

-- One ALTER validates both checks in one scan. NOT VALID and a later VALIDATE
-- would gain nothing in this one transaction: its ACCESS EXCLUSIVE lock is
-- held until it commits.
ALTER TABLE billing.invoices
    DROP CONSTRAINT invoices_number_check,
    DROP CONSTRAINT invoices_paid_check,
    ADD CONSTRAINT invoices_number_check CHECK (
        (number IS NULL OR number >= 1)
        AND (status <> 'draft' OR number IS NULL)
        AND (status NOT IN ('open', 'paid', 'uncollectible') OR number IS NOT NULL)
    ),
    ADD CONSTRAINT invoices_paid_check CHECK ((status = 'paid') = (completed_at IS NOT NULL));
COMMENT ON COLUMN billing.invoices.number IS 'The invoice number, the merchant''s next from invoice_counters when the invoice is finalized (issued open or paid), kept through paid, void and uncollectible; NULL on a draft, and on a void invoice an earlier build never numbered. Unique per merchant. Numbers an earlier build took from a schema-wide sequence keep their gaps.';

DROP SEQUENCE billing.invoice_number_seq;
