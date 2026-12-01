// Package postgresmigrations embeds OpenRails' PostgreSQL migrations.
package postgresmigrations

import (
	"embed"
	"strings"

	delivery "github.com/open-rails/user-intelligence/delivery/postgres"
)

//go:embed *.up.sql
var FS embed.FS

// IncludeSharedDDL composes the CRM receipt table into the authored baseline.
// The same expanded SQL is migrated and fingerprinted.
func IncludeSharedDDL(sql string) string {
	return strings.Replace(sql, "-- crm:delivery_receipts", delivery.SchemaSQL("billing")+`
ALTER TABLE billing.delivery_receipts
    ADD CONSTRAINT delivery_receipts_merchant_fkey FOREIGN KEY (scope_id) REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    ADD CONSTRAINT delivery_receipts_customer_fkey FOREIGN KEY (scope_id, subject_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE,
    ADD CONSTRAINT delivery_receipts_email_check CHECK (channel = 'email');
COMMENT ON TABLE billing.delivery_receipts IS 'CRM delivery outcomes for billing email. Retention: rows are deleted two years (731 days) after created_at.';
`, 1)
}
