-- A customer's invoice profile, the invoice_ columns of billing.customers:
-- net-N terms, collection method and the document fields copied onto its usage
-- invoices. A NULL collection method has none.

-- name: SetCustomerInvoiceProfile :exec
UPDATE billing.customers SET
    invoice_net_terms_days = sqlc.narg(net_terms_days)::int,
    invoice_collection_method = sqlc.narg(collection_method)::text,
    invoice_po_number = sqlc.narg(po_number)::text,
    invoice_tax = sqlc.narg(tax)::jsonb,
    invoice_billing_contacts = sqlc.narg(billing_contacts)::jsonb,
    invoice_memo = sqlc.narg(memo)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: ListCustomerInvoiceProfiles :many
SELECT id AS customer_id, invoice_net_terms_days::int AS net_terms_days, invoice_collection_method::text AS collection_method,
       invoice_po_number AS po_number, invoice_tax AS tax, invoice_billing_contacts AS billing_contacts, invoice_memo AS memo
FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(customer_ids)::uuid[]) AND invoice_collection_method IS NOT NULL;
