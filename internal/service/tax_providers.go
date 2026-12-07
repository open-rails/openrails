package service

import (
	"context"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ListTaxProviders lists the merchant's Vault-backed external tax providers without secret values.
func (s *Service) ListTaxProviders(ctx context.Context) (billing.ListPage[billing.TaxProviderConfig], error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.TaxProviderConfig]{}, err
	}
	if s.rt == nil || s.rt.Merchants == nil {
		return billing.ListPage[billing.TaxProviderConfig]{}, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "Merchant configuration unavailable")
	}
	items, err := s.rt.Merchants.TaxProviderConfigurations(ctx, mid)
	if err != nil {
		return billing.ListPage[billing.TaxProviderConfig]{}, err
	}
	return billing.ListPage[billing.TaxProviderConfig]{Items: items}, nil
}

// SetTaxProvider creates or updates one merchant external tax provider in Vault.
func (s *Service) SetTaxProvider(ctx context.Context, key string, p billing.SetTaxProviderParams) (*billing.TaxProviderConfig, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if s.rt == nil || s.rt.Merchants == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "Merchant configuration unavailable")
	}
	res, err := s.rt.Merchants.SetTaxProviderConfiguration(ctx, mid, key, p)
	if err != nil {
		return nil, err
	}
	return &res, nil
}
