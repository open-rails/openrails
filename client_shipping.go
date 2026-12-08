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

// ShippingProviders manages per-merchant Vault-backed external shipping providers.
type ShippingProviders struct{ c *Client }

// ShippingProviders is the handle's external shipping provider operations.
func (c *Client) ShippingProviders() ShippingProviders { return ShippingProviders{c} }

// List reads the merchant's Vault-backed external shipping provider
// configurations without returning secret values.
func (g ShippingProviders) List(ctx context.Context) iter.Seq2[billing.ShippingProviderConfig, error] {
	return func(yield func(billing.ShippingProviderConfig, error) bool) {
		page, err := call[billing.ListPage[billing.ShippingProviderConfig]](ctx, g.c, "GET /v1/shipping-providers", nil, "", nil)
		if err != nil {
			yield(billing.ShippingProviderConfig{}, err)
			return
		}
		for _, item := range page.Items {
			if !yield(item, nil) {
				return
			}
		}
	}
}

// Set creates or updates one merchant external shipping provider in Vault at
// its explicit CAS expected_revision.
func (g ShippingProviders) Set(ctx context.Context, key string, params billing.SetShippingProviderParams) (*billing.ShippingProviderConfig, error) {
	return call[*billing.ShippingProviderConfig](ctx, g.c, "PUT /v1/shipping-providers/{key}", []string{key}, "", params)
}
