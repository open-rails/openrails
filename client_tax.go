package openrails

import (
	"context"
	"iter"

	"github.com/open-rails/openrails/billing"
)

// TaxRates manages built-in manual tax rates for merchants using tax.mode="manual".
type TaxRates struct{ c *Client }

// TaxRates is the handle's manual tax rate operations.
func (c *Client) TaxRates() TaxRates { return TaxRates{c} }

// Create creates a manual tax rate for a jurisdiction scope.
func (g TaxRates) Create(ctx context.Context, params billing.CreateTaxRateParams) (*billing.TaxRate, error) {
	return call[*billing.TaxRate](ctx, g.c, "POST /v1/tax-rates", nil, "", params)
}

// Get reads one manual tax rate.
func (g TaxRates) Get(ctx context.Context, id billing.TaxRateID) (*billing.TaxRate, error) {
	return call[*billing.TaxRate](ctx, g.c, "GET /v1/tax-rates/{id}", []string{id.String()}, "", nil)
}

// List lists the merchant's manual tax rates, newest first.
func (g TaxRates) List(ctx context.Context, params billing.TaxRateListParams) iter.Seq2[billing.TaxRate, error] {
	return paged[billing.TaxRateListParams, billing.TaxRate](ctx, g.c, "GET /v1/tax-rates", &params, &params.Cursor)
}

// Update updates mutable fields (display_name, active) on a manual tax rate.
func (g TaxRates) Update(ctx context.Context, id billing.TaxRateID, params billing.UpdateTaxRateParams) (*billing.TaxRate, error) {
	return call[*billing.TaxRate](ctx, g.c, "PATCH /v1/tax-rates/{id}", []string{id.String()}, "", params)
}
