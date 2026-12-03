package guide

import (
	"context"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

// CancelAll stops renewal of a customer's active subscriptions; each keeps
// access to the end of its paid period.
func CancelAll(ctx context.Context, shop *openrails.Client, customer billing.CustomerID) error {
	// guide:subscriptions
	subs := shop.Subscriptions()
	for sub, err := range subs.List(ctx, billing.SubscriptionListParams{CustomerID: customer, Status: billing.SubscriptionActive}) {
		if err != nil {
			return err
		}
		_, err := subs.Cancel(ctx, sub.ID, billing.CancelSubscriptionParams{
			Reason: "customer request", // RevokeAccess: true would also end access now
		})
		if err != nil {
			return err
		}
	}
	return nil
	// guide:end
}
