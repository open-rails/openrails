package guide

import (
	"context"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

// RaiseLimits gives one customer more room than its plan: a credit line and
// a larger weekly allowance.
func RaiseLimits(ctx context.Context, shop *openrails.Client, customer billing.CustomerID) error {
	// guide:customers
	c, err := shop.Customers().Get(ctx, customer) // settings, balances, contact; 404 if it never billed
	if err != nil {
		return err
	}
	_, err = shop.Customers().Update(ctx, c.ID, billing.UpdateCustomerParams{
		CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: 75_000_000}}, // $75 of arrears
		Reason:       "a year of on-time payments",                                 // recorded with who made the change
	})
	return err
	// guide:end
}
