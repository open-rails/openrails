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

// Update updates mutable engine-owned subscription settings such as
// consolidate_with_usage and returns the updated subscription.
func (g Subscriptions) Update(ctx context.Context, id billing.SubscriptionID, params billing.UpdateSubscriptionParams) (*billing.Subscription, error) {
	return call[*billing.Subscription](ctx, g.c, "PATCH /v1/subscriptions/{id}", []string{id.String()}, "", params)
}

// Cancel ends a subscription from the server side (a ban, fraud): at period
// end, at once with params.RevokeAccess; params.StopDunning ends one in
// dunning.
func (g Subscriptions) Cancel(ctx context.Context, id billing.SubscriptionID, params billing.CancelSubscriptionParams) (*billing.Subscription, error) {
	return call[*billing.Subscription](ctx, g.c, "POST /v1/subscriptions/{id}/cancel", []string{id.String()}, "", params)
}

// ListItems lists the live recurring items of a subscription in position order.
func (g Subscriptions) ListItems(ctx context.Context, id billing.SubscriptionID) iter.Seq2[billing.SubscriptionItem, error] {
	return func(yield func(billing.SubscriptionItem, error) bool) {
		page, err := call[billing.ListPage[billing.SubscriptionItem]](ctx, g.c, "GET /v1/subscriptions/{id}/items", []string{id.String()}, "", nil)
		if err != nil {
			yield(billing.SubscriptionItem{}, err)
			return
		}
		for _, item := range page.Items {
			if !yield(item, nil) {
				return
			}
		}
	}
}

// CreateItem adds a recurring add-on item to an active engine subscription. Pass
// WithIdempotencyKey (required) so retries replay the same change.
func (g Subscriptions) CreateItem(ctx context.Context, id billing.SubscriptionID, params billing.AddSubscriptionItemParams, opts ...CallOption) (*billing.SubscriptionItemChange, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call[*billing.SubscriptionItemChange](ctx, g.c, "POST /v1/subscriptions/{id}/items", []string{id.String()}, key, params)
}

// UpdateItem updates a live subscription item's price, seats, or scheduled
// change. Pass WithIdempotencyKey (required) so retries replay the same change.
func (g Subscriptions) UpdateItem(ctx context.Context, id billing.SubscriptionID, itemID billing.SubscriptionItemID, params billing.UpdateSubscriptionItemParams, opts ...CallOption) (*billing.SubscriptionItemChange, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call[*billing.SubscriptionItemChange](ctx, g.c, "PATCH /v1/subscriptions/{id}/items/{item_id}", []string{id.String(), itemID.String()}, key, params)
}

// DeleteItem removes a non-primary subscription item (at period_end by default,
// or immediately when params.Effective is "now"). Pass WithIdempotencyKey
// (required) so retries replay the same change.
func (g Subscriptions) DeleteItem(ctx context.Context, id billing.SubscriptionID, itemID billing.SubscriptionItemID, params billing.RemoveSubscriptionItemParams, opts ...CallOption) (*billing.SubscriptionItemChange, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call[*billing.SubscriptionItemChange](ctx, g.c, "DELETE /v1/subscriptions/{id}/items/{item_id}", []string{id.String(), itemID.String()}, key, params)
}

// PreviewItemChange quotes adding, updating, or removing a subscription item
// without mutating state.
func (g Subscriptions) PreviewItemChange(ctx context.Context, id billing.SubscriptionID, params billing.PreviewSubscriptionItemChangeParams) (*billing.SubscriptionItemChangePreview, error) {
	return call[*billing.SubscriptionItemChangePreview](ctx, g.c, "POST /v1/subscriptions/{id}/items/preview", []string{id.String()}, "", params)
}
