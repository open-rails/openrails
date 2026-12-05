-- Assign sequential invoice numbers when an invoice is finalized (issued open
-- or paid) rather than only when paid, preserving the assigned number across
-- paid, void, and uncollectible transitions. Draft usage invoices remain
-- unnumbered until issued.

ALTER TABLE billing.invoices DROP CONSTRAINT invoices_paid_check;
ALTER TABLE billing.invoices DROP CONSTRAINT invoices_number_check;

-- Ensure billing.invoice_number_seq is past any existing invoice number before
-- backfilling unnumbered open and uncollectible rows.
SELECT setval('billing.invoice_number_seq'::regclass, m.max_number)
FROM (SELECT COALESCE(max(number), 0) AS max_number FROM billing.invoices) m
WHERE m.max_number >= (SELECT last_value FROM billing.invoice_number_seq)
  AND EXISTS (SELECT 1 FROM billing.invoices WHERE status IN ('open', 'uncollectible') AND number IS NULL);

-- Backfill existing open and uncollectible invoices in deterministic order,
-- advancing billing.invoice_number_seq so subsequent allocations never collide.
WITH unnumbered AS MATERIALIZED (
    SELECT merchant_id, id
    FROM billing.invoices
    WHERE status IN ('open', 'uncollectible') AND number IS NULL
    ORDER BY merchant_id, created_at, id
), numbered AS (
    SELECT merchant_id, id, nextval('billing.invoice_number_seq'::regclass) AS number
    FROM unnumbered
)
UPDATE billing.invoices i
SET number = n.number
FROM numbered n
WHERE i.merchant_id = n.merchant_id AND i.id = n.id;

ALTER TABLE billing.invoices ADD CONSTRAINT invoices_number_check CHECK (
    (number IS NULL OR number >= 1)
    AND (status <> 'draft' OR number IS NULL)
    AND (status NOT IN ('open', 'paid', 'uncollectible') OR number IS NOT NULL)
);

ALTER TABLE billing.invoices ADD CONSTRAINT invoices_paid_check CHECK (
    (status = 'paid') = (completed_at IS NOT NULL)
);

COMMENT ON SEQUENCE billing.invoice_number_seq IS 'Source of invoices.number, one per schema, starting at 1001. A number is taken when an invoice is finalized (issued open or paid); nextval never blocks and is not rolled back, so numbers may skip or arrive out of order. Unique per merchant by invoices_number_key. A restore raises it past the restored numbers.';
COMMENT ON COLUMN billing.invoices.number IS 'The invoice number, taken from invoice_number_seq when the invoice is finalized (issued open or paid) and preserved across subsequent transitions; NULL on draft invoices; unique per merchant, not consecutive.';
