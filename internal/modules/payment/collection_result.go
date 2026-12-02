package payment

import (
	"context"
	"errors"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
)

// SetCheckouts supplies the other payable that collection attempts can pay.
func (s *CollectionAttemptService) SetCheckouts(checkouts *checkout.Service) {
	s.checkouts = checkouts
	if sale := s.saleService(); sale != nil {
		sale.Checkouts = checkouts
	}
}

func (s *CollectionAttemptService) settleCollectionAttempt(ctx context.Context, d *db.DB, attempt gen.BillingCollectionAttempt, charge invoices.Charge) (invoices.Outcome, error) {
	if attempt.CheckoutSessionID != nil && s.checkouts != nil {
		return s.checkouts.Settle(ctx, d, *attempt.CheckoutSessionID, &charge)
	}
	if attempt.InvoiceID != nil && s.invoices != nil {
		return s.invoices.Paid(ctx, d, *attempt.InvoiceID, charge)
	}
	return "", errors.New("collection attempt payable is unavailable")
}
