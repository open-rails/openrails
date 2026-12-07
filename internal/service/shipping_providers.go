package service

import (
	"context"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ListShippingProviders lists the merchant's Vault-backed external shipping
// providers without secret values.
func (s *Service) ListShippingProviders(ctx context.Context) (billing.ListPage[billing.ShippingProviderConfig], error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.ShippingProviderConfig]{}, err
	}
	if s.rt == nil || s.rt.Merchants == nil {
		return billing.ListPage[billing.ShippingProviderConfig]{}, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "Merchant configuration unavailable")
	}
	items, err := s.rt.Merchants.ShippingProviderConfigurations(ctx, mid)
	if err != nil {
		return billing.ListPage[billing.ShippingProviderConfig]{}, err
	}
	return billing.ListPage[billing.ShippingProviderConfig]{Items: items}, nil
}

// SetShippingProvider creates or updates one merchant external shipping
// provider in Vault.
func (s *Service) SetShippingProvider(ctx context.Context, key string, p billing.SetShippingProviderParams) (*billing.ShippingProviderConfig, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if s.rt == nil || s.rt.Merchants == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "Merchant configuration unavailable")
	}
	res, err := s.rt.Merchants.SetShippingProviderConfiguration(ctx, mid, key, p)
	if err != nil {
		return nil, err
	}
	return &res, nil
}
