// Package renewals keeps a subscription's open renewal invoices with it: void
// when it ends, on its PSP when it moves. It imports no module, so the
// subscription writer can call it.
package renewals

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
)

// VoidEnded voids a canceled or deleted subscription's open renewal
// invoices the engine collects, each told to the host once (invoice.voided).
// Each write of a subscription's status or deletion calls it in its
// transaction; a live subscription's invoices are left alone.
func VoidEnded(ctx context.Context, q *gen.Queries, s gen.BillingSubscription) error {
	if s.Status != "canceled" && s.DeletedAt == nil {
		return nil
	}
	voided, err := q.VoidEndedRenewalInvoices(ctx, gen.VoidEndedRenewalInvoicesParams{MerchantID: s.MerchantID, SubscriptionID: s.ID})
	if err != nil {
		return fmt.Errorf("renewals: void subscription %s's renewals: %w", s.ID, err)
	}
	for _, v := range voided {
		data, err := json.Marshal(billing.InvoiceHostEvent{InvoiceID: billing.InvoiceID(v.ID), CustomerID: billing.CustomerID(v.CustomerID),
			Status: billing.InvoiceVoid, PaymentStatus: billing.PaymentIntentRequiresPaymentMethod, Amount: v.Total, Currency: catalog.Currency(v.Currency)})
		if err != nil {
			return err
		}
		if err := hostevents.Record(ctx, q, hostevents.Fact{MerchantID: s.MerchantID, EventType: string(billing.HostEventInvoiceVoided), SubjectType: "invoice",
			SubjectID: v.ID, Amount: &v.Total, Currency: &v.Currency, OccurredAt: *v.VoidedAt, Data: data, DedupeKey: "invoice.voided:" + v.ID.String()}); err != nil {
			return fmt.Errorf("renewals: invoice.voided %s: %w", v.ID, err)
		}
	}
	return nil
}

// Repoint moves a subscription's open engine renewal invoices on the PSP old
// was on to the one s is on, in the write's transaction. One whose collection
// is live stays: its attempt finishes where it runs. A moved invoice keeps
// its last_payment_error: the decline happened on the old PSP.
func Repoint(ctx context.Context, q *gen.Queries, old, s gen.BillingSubscription) error {
	if old.PspID == s.PspID {
		return nil
	}
	if err := q.RepointRenewalInvoices(ctx, gen.RepointRenewalInvoicesParams{MerchantID: s.MerchantID, SubscriptionID: s.ID, FromPspID: old.PspID, ToPspID: s.PspID}); err != nil {
		return fmt.Errorf("renewals: move subscription %s's renewals to PSP %s: %w", s.ID, s.PspID, err)
	}
	return nil
}
