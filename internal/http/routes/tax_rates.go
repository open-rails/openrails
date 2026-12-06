package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
)

var (
	taxRateMutationErrors = codes(
		billing.CodeInvalidParam,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
		billing.CodeTaxRateConflict,
	)
	taxRateReadErrors = codes(
		billing.CodeInvalidCursor,
		billing.CodeInvalidParam,
		billing.CodeInvalidQuery,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
)

// taxRateRoutes manages built-in manual tax rates for merchants using tax.mode="manual".
var taxRateRoutes = []Route{
	{Method: POST, Path: "/v1/tax-rates", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "CreateTaxRate",
		Doc:     "CreateTaxRate creates a manual tax rate for a jurisdiction scope; rate_ppm and jurisdiction fields are immutable after creation.",
		Request: billing.CreateTaxRateParams{}, Responses: []Reply{{201, billing.TaxRate{}}},
		Errors: taxRateMutationErrors, Handler: h(handlers.CreateTaxRate)},
	{Method: GET, Path: "/v1/tax-rates", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListTaxRates",
		Doc:   "ListTaxRates lists the merchant's manual tax rates, newest first.",
		Query: billing.TaxRateListParams{}, Responses: []Reply{{200, billing.ListPage[billing.TaxRate]{}}},
		Errors: taxRateReadErrors, Handler: h(handlers.ListTaxRates)},
	{Method: GET, Path: "/v1/tax-rates/{id}", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "GetTaxRate",
		Doc:       "GetTaxRate reads one manual tax rate.",
		Responses: []Reply{{200, billing.TaxRate{}}},
		Errors:    taxRateReadErrors, Handler: h(handlers.GetTaxRate)},
	{Method: PATCH, Path: "/v1/tax-rates/{id}", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "UpdateTaxRate",
		Doc:     "UpdateTaxRate updates mutable display_name or active status on a manual tax rate.",
		Request: billing.UpdateTaxRateParams{}, Responses: []Reply{{200, billing.TaxRate{}}},
		Errors: taxRateMutationErrors, Handler: h(handlers.UpdateTaxRate)},
}
