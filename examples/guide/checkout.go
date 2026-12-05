package guide

import (
	"context"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

// Checkout prepares a purchase and returns its hosted payment URL.
func Checkout(ctx context.Context, shop *openrails.Client, customer billing.CustomerID, price billing.PriceID, key string) (string, error) {
	// guide:checkout
	// key is made when the buyer decides, stored, and resent on every retry.
	session, err := shop.Checkouts().Create(ctx, billing.CreateCheckoutSessionParams{
		CustomerID: customer,
		Lines:      []billing.LineParams{{PriceID: price}},
		PayURL: &billing.CheckoutPayURLParams{
			SuccessURL: "https://shop.example/thanks?checkout={CHECKOUT_SESSION_ID}",
			CancelURL:  new("https://shop.example/cart"),
		},
	}, openrails.WithIdempotencyKey(key))
	if err != nil {
		return "", err
	}
	return *session.PayURL, nil // redirect the buyer there
	// guide:end
}
