package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/service"
)

var (
	shippingRateMutationErrors = codes(
		billing.CodeCurrencyUnsupported,
		billing.CodeInvalidParam,
		billing.CodeMerchantUnitUnsupported,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
		billing.CodeShippingRateConflict,
	)
	shippingRateReadErrors = codes(
		billing.CodeCurrencyUnsupported,
		billing.CodeInvalidCursor,
		billing.CodeInvalidParam,
		billing.CodeInvalidQuery,
		billing.CodeMerchantUnitUnsupported,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
)

// shippingRateRoutes manages built-in manual shipping zone rates for merchants
// using shipping.mode="manual" or fallback_on_error="manual".
var shippingRateRoutes = []Route{
	{Method: POST, Path: "/v1/shipping-rates", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "CreateShippingRate",
		Doc:     "CreateShippingRate creates an immutable manual shipping zone rate; code, profile, currency, destination scope, amounts, and delivery days are immutable after creation.",
		Request: billing.CreateShippingRateParams{}, Responses: []Reply{{201, billing.ShippingRate{}}},
		Errors: shippingRateMutationErrors, Handler: h(handlers.CreateShippingRate), Service: (*service.Service).CreateShippingRate},
	{Method: GET, Path: "/v1/shipping-rates", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "ListShippingRates",
		Doc:   "ListShippingRates lists the merchant's manual shipping rates, newest first.",
		Query: billing.ShippingRateListParams{}, Responses: []Reply{{200, billing.ListPage[billing.ShippingRate]{}}},
		Errors: shippingRateReadErrors, Handler: h(handlers.ListShippingRates), Service: (*service.Service).ListShippingRates},
	{Method: GET, Path: "/v1/shipping-rates/{id}", Group: MerchantConfig, Level: LevelRead, Auth: AuthMerchant, Name: "GetShippingRate",
		Doc:       "GetShippingRate reads one manual shipping rate.",
		Responses: []Reply{{200, billing.ShippingRate{}}},
		Errors:    shippingRateReadErrors, Handler: h(handlers.GetShippingRate), Service: (*service.Service).GetShippingRate},
	{Method: PATCH, Path: "/v1/shipping-rates/{id}", Group: MerchantConfig, Level: LevelUpdate, Auth: AuthMerchant, Name: "UpdateShippingRate",
		Doc:     "UpdateShippingRate updates mutable display_name, description, or active status on a manual shipping rate.",
		Request: billing.UpdateShippingRateParams{}, Responses: []Reply{{200, billing.ShippingRate{}}},
		Errors: shippingRateMutationErrors, Handler: h(handlers.UpdateShippingRate), Service: (*service.Service).UpdateShippingRate},
}
