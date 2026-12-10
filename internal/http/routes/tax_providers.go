package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/merchants"
)

// taxProviderRoutes manages per-merchant Vault-backed external tax provider
// configurations (<prefix>/merchants/<merchant_id>/tax_providers/<key>).
var taxProviderRoutes = []Route{
	{Method: GET, Path: "/v1/tax-providers", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListTaxProviders",
		Doc:       "ListTaxProviders lists the merchant's Vault-backed external tax provider configurations without secret values.",
		Responses: []Reply{{200, billing.ListPage[billing.TaxProviderConfig]{}}},
		Errors:    codes("service_unavailable"), Handler: h(handlers.ListTaxProviders), Service: (*merchants.Service).TaxProviderConfigurations},
	{Method: PUT, Path: "/v1/tax-providers/{key}", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "SetTaxProvider", When: FeatureMerchantConfigManages,
		Doc:     "SetTaxProvider creates or updates one merchant external tax provider in Vault at its explicit CAS revision. Credentials are write-only and never returned.",
		Request: billing.SetTaxProviderParams{}, Responses: []Reply{{200, billing.TaxProviderConfig{}}},
		Errors: codes("invalid_param", "resource_conflict", "revision_mismatch", "service_unavailable"), Handler: h(handlers.SetTaxProvider), Service: (*merchants.Service).SetTaxProviderConfiguration},
}
