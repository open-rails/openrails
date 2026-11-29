-- An import's claims settle only on its provider's evidence, and what the
-- source did not record stays unknown.

-- A historical sale whose price its source never recorded names the product
-- it sold: a catalog line names its product, and its price when known.
ALTER TABLE billing.invoice_lines DROP CONSTRAINT invoice_lines_source_check;
ALTER TABLE billing.invoice_lines ADD CONSTRAINT invoice_lines_source_check CHECK (
    (source IS NULL) = (product_id IS NOT NULL AND ownership IS NOT NULL)
    AND (source IS NULL OR price_id IS NULL)
    AND source <> ''
);
COMMENT ON COLUMN billing.invoice_lines.price_id IS 'The price the line was sold at. NULL on a source line, and on an imported sale whose source recorded no price (it names its product).';
COMMENT ON COLUMN billing.unpriced_purchases.lines IS 'The lines as sold, without amounts: [{price_id, product_id, quantity, description, access_ends_at}]; price_id is absent on a line its source recorded no price for.';
