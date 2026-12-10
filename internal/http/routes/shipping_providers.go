package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/merchants"
)

// shippingProviderRoutes manages per-merchant Vault-backed external shipping
// provider configurations (<prefix>/merchants/<merchant_id>/shipping_providers/<key>).
var shippingProviderRoutes = []Route{
	{Method: GET, Path: "/v1/shipping-providers", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListShippingProviders",
		Doc:       "ListShippingProviders lists the merchant's Vault-backed external shipping provider configurations without secret values.",
		Responses: []Reply{{200, billing.ListPage[billing.ShippingProviderConfig]{}}},
		Errors:    codes("service_unavailable"), Handler: h(handlers.ListShippingProviders), Service: (*merchants.Service).ShippingProviderConfigurations},
	{Method: PUT, Path: "/v1/shipping-providers/{key}", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "SetShippingProvider", When: FeatureMerchantConfigManages,
		Doc:     "SetShippingProvider creates or updates one merchant external shipping provider in Vault at its explicit CAS revision. Credentials are write-only and never returned.",
		Request: billing.SetShippingProviderParams{}, Responses: []Reply{{200, billing.ShippingProviderConfig{}}},
		Errors: codes("invalid_param", "resource_conflict", "revision_mismatch", "service_unavailable"), Handler: h(handlers.SetShippingProvider), Service: (*merchants.Service).SetShippingProviderConfiguration},
}
