package models

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// IsMixedMembershipPeriod identifies a single paid recurring line with an
// attributable cash payment and a prepaid draw from checkout or renewal.
func IsMixedMembershipPeriod(invoice gen.BillingInvoice, lines []gen.BillingInvoiceLine, captured []gen.ListInvoiceRefundablePaymentsRow) bool {
	return invoice.Status == string(billing.InvoicePaid) && invoice.CreditedAmount > 0 &&
		len(captured) == 1 && invoice.PaymentID != nil && captured[0].ID == *invoice.PaymentID &&
		captured[0].Amount == invoice.Total-invoice.CreditedAmount &&
		len(lines) == 1 && (lines[0].BillingIntervalMonths != nil || lines[0].BillingIntervalHours != nil) &&
		(invoice.Origin == string(billing.InvoiceOriginCheckout) && invoice.CheckoutSessionID != nil ||
			invoice.Origin == string(billing.InvoiceOriginSubscription) && DerefStr(invoice.SubscriptionBillKind) == "renewal" &&
				invoice.CollectionOwner == string(billing.InvoiceCollectionEngine))
}
