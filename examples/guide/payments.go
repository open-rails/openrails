package guide

import (
	"context"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

// RefundInFull returns a payment through its PSP and ends the access it bought.
func RefundInFull(ctx context.Context, shop *openrails.Client, payment billing.PaymentID, key string) (*billing.Payment, error) {
	// guide:refund
	// key: one per refund decision; a retry with it refunds once
	return shop.Payments().Refund(ctx, key, payment, billing.RefundPaymentParams{
		Full:         true,
		RefundReason: billing.RefundRequestedByCustomer,
		Reason:       "canceled within the first day",
		RevokeAccess: true,
	})
	// guide:end
}
