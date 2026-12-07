package checkout

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices"
)

func (s *Collector) settleCollection(ctx context.Context, d *db.DB, collection gen.BillingPaymentCollection, charge invoices.Charge) (invoices.Outcome, error) {
	if collection.CheckoutSessionID != nil && s.sessions != nil {
		return s.sessions.Settle(ctx, d, *collection.CheckoutSessionID, &charge)
	}
	if collection.InvoiceID != nil && s.deps.invoices != nil {
		return s.deps.invoices.Paid(ctx, d, *collection.InvoiceID, charge)
	}
	return "", errors.New("collection payable is unavailable")
}

// pspOf and customerOf are a collection's PSP and customer.
func pspOf(c gen.BillingPaymentCollection) uuid.UUID      { return c.PspID }
func customerOf(c gen.BillingPaymentCollection) uuid.UUID { return c.CustomerID }

// stripeCheckoutCollection reports a collection paid on Stripe Checkout.
func stripeCheckoutCollection(c gen.BillingPaymentCollection) bool {
	return c.CollectionType == models.CollectionStripeCheckout
}

// ccbillCollection reports a collection paid on a CCBill FlexForm.
func ccbillCollection(c gen.BillingPaymentCollection) bool {
	return c.CollectionType == models.CollectionCCBillFlexForm
}
