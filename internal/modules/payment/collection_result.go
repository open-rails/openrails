package payment

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
)

// SetCheckouts supplies the other payable that collections can pay.
func (s *CollectionService) SetCheckouts(checkouts *checkout.Service) {
	s.checkouts = checkouts
	if sale := s.saleService(); sale != nil {
		sale.Checkouts = checkouts
	}
}

func (s *CollectionService) settleCollection(ctx context.Context, d *db.DB, collection gen.BillingProviderIntent, charge invoices.Charge) (invoices.Outcome, error) {
	if collection.CheckoutSessionID != nil && s.checkouts != nil {
		return s.checkouts.Settle(ctx, d, *collection.CheckoutSessionID, &charge)
	}
	if collection.InvoiceID != nil && s.invoices != nil {
		return s.invoices.Paid(ctx, d, *collection.InvoiceID, charge)
	}
	return "", errors.New("collection payable is unavailable")
}

// pspOf and customerOf are a collection's PSP and customer, which every
// collection has (provider_intents_collection_check).
func pspOf(c gen.BillingProviderIntent) uuid.UUID      { return models.DerefUUID(c.PspID) }
func customerOf(c gen.BillingProviderIntent) uuid.UUID { return models.DerefUUID(c.CustomerID) }

// stripeCheckoutCollection reports a collection paid on Stripe Checkout.
func stripeCheckoutCollection(c gen.BillingProviderIntent) bool {
	return c.IntentType == models.CollectionStripeCheckout
}

// ccbillCollection reports a collection paid on a CCBill FlexForm.
func ccbillCollection(c gen.BillingProviderIntent) bool {
	return c.IntentType == models.CollectionCCBillFlexForm
}
