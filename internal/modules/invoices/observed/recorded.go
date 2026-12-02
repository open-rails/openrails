package observed

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// recorded is the bill an invoice records, as a replay of it presents it.
func recorded(ctx context.Context, q *gen.Queries, invoice gen.BillingInvoice) (Bill, error) {
	lines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: invoice.MerchantID, InvoiceIds: []uuid.UUID{invoice.ID}})
	if err != nil {
		return Bill{}, err
	}
	if invoice.PspID == nil {
		return Bill{}, ErrConflict
	}
	b := Bill{PSPID: *invoice.PspID, CustomerID: invoice.CustomerID, SubscriptionID: invoice.SubscriptionID, Owner: invoice.CollectionOwner,
		Kind: models.DerefStr(invoice.SubscriptionBillKind), SourceKind: models.DerefStr(invoice.SourceKind), SourceKey: models.DerefStr(invoice.SourceKey),
		Currency: invoice.Currency, Total: invoice.Total}
	switch {
	case invoice.Origin != "subscription":
		b.Kind = "purchase"
	case b.Kind == "":
		b.Kind = KindUnknown
	}
	if invoice.SourceKind == nil {
		b.ExistingInvoiceID = &invoice.ID
	}
	if invoice.PeriodStartsAt != nil && invoice.PeriodEndsAt != nil && invoice.DueAt != nil {
		b.PeriodStart, b.PeriodEnd, b.DueAt = *invoice.PeriodStartsAt, *invoice.PeriodEndsAt, *invoice.DueAt
	}
	for _, l := range lines {
		b.Lines = append(b.Lines, Line{PriceID: l.PriceID, ProductID: l.ProductID, Description: l.Description, Quantity: models.DerefIntPtr(l.Quantity),
			UnitAmount: l.UnitAmount, Amount: l.Amount, Source: models.DerefStr(l.Source), BillingIntervalHours: models.DerefIntPtr(l.BillingIntervalHours),
			AccessDurationHours: models.DerefIntPtr(l.AccessDurationHours), ProviderAccessDefault: l.ProviderAccessDefault,
			Ownership: models.DerefStr(l.Ownership), ClaimKey: models.DerefStr(l.ClaimKey)})
	}
	return b, nil
}

// receiptInvoice is the invoice holding the subscription's recorded charge
// with this provider transaction id; ok is false when none does.
func receiptInvoice(ctx context.Context, q *gen.Queries, sub *models.Subscription, transactionID string) (gen.BillingInvoice, bool, error) {
	rail := string(sub.Rail)
	p, err := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: sub.MerchantID, PspID: &sub.PspID,
		Channel: string(models.ChannelRail), Rail: &rail, TransactionID: transactionID})
	if db.IsNotFound(err) || err == nil && p.InvoiceID == nil {
		return gen.BillingInvoice{}, false, nil
	}
	if err != nil {
		return gen.BillingInvoice{}, false, err
	}
	invoice, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: sub.MerchantID, ID: *p.InvoiceID})
	return invoice, err == nil, err
}

// declineInvoice is the invoice of the renewal a recorded provider decline
// attempted; ok is false when none records it. due is that renewal's, zero
// without an attempt.
func declineInvoice(ctx context.Context, q *gen.Queries, sub *models.Subscription, transactionID string) (gen.BillingInvoice, bool, error) {
	due, err := q.GetAttemptRenewalDue(ctx, gen.GetAttemptRenewalDueParams{MerchantID: sub.MerchantID, PspID: sub.PspID, TransactionID: transactionID, SubscriptionID: sub.ID})
	if db.IsNotFound(err) {
		return gen.BillingInvoice{}, false, nil
	}
	if err != nil {
		return gen.BillingInvoice{}, false, err
	}
	day := due.UTC().Truncate(24 * time.Hour)
	invoice, err := q.GetCycleInvoice(ctx, gen.GetCycleInvoiceParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, DayStart: day, DayEnd: day.Add(24 * time.Hour)})
	if db.IsNotFound(err) {
		return gen.BillingInvoice{PeriodStartsAt: &due}, false, nil
	}
	return invoice, err == nil, err
}
