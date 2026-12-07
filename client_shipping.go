package openrails

import (
	"context"
	"iter"

	"github.com/open-rails/openrails/billing"
)

// ShippingRates manages built-in manual shipping zone rates for merchants
// using shipping.mode="manual" or fallback_on_error="manual".
type ShippingRates struct{ c *Client }

// ShippingRates is the handle's manual shipping rate operations.
func (c *Client) ShippingRates() ShippingRates { return ShippingRates{c} }

// Create creates an immutable manual shipping zone rate.
func (g ShippingRates) Create(ctx context.Context, params billing.CreateShippingRateParams) (*billing.ShippingRate, error) {
	return call[*billing.ShippingRate](ctx, g.c, "POST /v1/shipping-rates", nil, "", params)
}

// Get reads one manual shipping rate.
func (g ShippingRates) Get(ctx context.Context, id billing.ShippingRateID) (*billing.ShippingRate, error) {
	return call[*billing.ShippingRate](ctx, g.c, "GET /v1/shipping-rates/{id}", []string{id.String()}, "", nil)
}

// List lists the merchant's manual shipping rates, newest first.
func (g ShippingRates) List(ctx context.Context, params billing.ShippingRateListParams) iter.Seq2[billing.ShippingRate, error] {
	return paged[billing.ShippingRateListParams, billing.ShippingRate](ctx, g.c, "GET /v1/shipping-rates", &params, &params.Cursor)
}

// Update updates mutable fields (display_name, description, active) on a manual shipping rate.
func (g ShippingRates) Update(ctx context.Context, id billing.ShippingRateID, params billing.UpdateShippingRateParams) (*billing.ShippingRate, error) {
	return call[*billing.ShippingRate](ctx, g.c, "PATCH /v1/shipping-rates/{id}", []string{id.String()}, "", params)
}
