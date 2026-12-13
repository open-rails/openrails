// Package invoiceevent records an invoice's transitions for the host, in the
// transaction that makes them, and formats its document numbers.
package invoiceevent

import (
	"context"
	"encoding/json"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
)

// Enqueue records one invoice transition as a host event; invoice is the row as
// the transition leaves it.
func Enqueue(ctx context.Context, q *gen.Queries, invoice *gen.BillingInvoice, kind string, at time.Time, data hostevents.Invoice) error {
	data.InvoiceID = billing.InvoiceID(invoice.ID)
	data.CustomerID = billing.CustomerID(invoice.CustomerID)
	data.Status = billing.InvoiceStatus(invoice.Status)
	data.PaymentStatus = billing.PaymentIntentStatus(invoice.PaymentStatus)
	data.Amount = invoice.Total
	data.Currency = catalog.Currency(invoice.Currency)
	if data.Number == nil && invoice.Number != nil {
		data.Number = invoice.Number
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	dedupe := kind + ":" + invoice.ID.String()
	if kind == "invoice.requires_action" || kind == "invoice.payment_failed" {
		if invoice.CollectionID != nil {
			dedupe += ":" + invoice.CollectionID.String()
		} else if invoice.CollectionActionID != nil {
			dedupe += ":" + invoice.CollectionActionID.String()
		}
	}
	err = hostevents.Record(ctx, q, hostevents.Fact{MerchantID: invoice.MerchantID, EventType: kind, SubjectType: "invoice", SubjectID: invoice.ID,
		Amount: &invoice.Total, Currency: &invoice.Currency, OccurredAt: at, Data: raw, DedupeKey: dedupe})
	return err
}
