package openrails

import (
	"context"
	"iter"

	"github.com/open-rails/openrails/billing"
)

// Subscriptions is the merchant's subscriptions.
type Subscriptions struct{ c *Client }

// Subscriptions is the handle's subscription operations.
func (c *Client) Subscriptions() Subscriptions { return Subscriptions{c} }

// List lists subscriptions, newest first.
func (g Subscriptions) List(ctx context.Context, params billing.SubscriptionListParams) iter.Seq2[billing.Subscription, error] {
	return paged[billing.SubscriptionListParams, billing.Subscription](ctx, g.c, "GET /v1/subscriptions", &params, &params.Cursor)
}

// Get reads a subscription.
func (g Subscriptions) Get(ctx context.Context, id billing.SubscriptionID) (*billing.Subscription, error) {
	return call[*billing.Subscription](ctx, g.c, "GET /v1/subscriptions/{id}", []string{id.String()}, "", nil)
}

// Cancel ends a subscription from the server side (a ban, fraud): at period
// end, at once with params.RevokeAccess; params.StopDunning ends one in
// dunning.
func (g Subscriptions) Cancel(ctx context.Context, id billing.SubscriptionID, params billing.CancelSubscriptionParams) (*billing.Subscription, error) {
	return call[*billing.Subscription](ctx, g.c, "POST /v1/subscriptions/{id}/cancel", []string{id.String()}, "", params)
}
