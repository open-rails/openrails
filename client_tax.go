package openrails

import (
	"context"

	"github.com/open-rails/openrails/billing"
)

// TaxProviders manages per-merchant Vault-backed external tax providers.
type TaxProviders struct{ c *Client }

// TaxProviders is the handle's external tax provider operations.
func (c *Client) TaxProviders() TaxProviders { return TaxProviders{c} }

// List reads the merchant's Vault-backed external tax provider configurations
// without returning secret values.
func (g TaxProviders) List(ctx context.Context) ([]billing.TaxProviderConfig, error) {
	page, err := call[billing.ListPage[billing.TaxProviderConfig]](ctx, g.c, "GET /v1/tax-providers", nil, "", nil)
	if err != nil {
		return nil, err
	}
	return page.Items, nil
}

// Set creates or updates one merchant external tax provider in Vault at its
// explicit CAS expected_revision.
func (g TaxProviders) Set(ctx context.Context, key string, params billing.SetTaxProviderParams) (*billing.TaxProviderConfig, error) {
	return call[*billing.TaxProviderConfig](ctx, g.c, "PUT /v1/tax-providers/{key}", []string{key}, "", params)
}
