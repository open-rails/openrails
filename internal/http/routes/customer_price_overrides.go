package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/modules/catalog"
)

var (
	customerPriceOverrideReadErrors = withCustomer(
		billing.CodeInvalidCursor,
		billing.CodeInvalidParam,
		billing.CodeInvalidQuery,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
	customerPriceOverrideWriteErrors = withCustomer(
		billing.CodeCurrencyUnsupported,
		billing.CodeInvalidParam,
		billing.CodeResourceConflict,
		billing.CodeResourceNotFound,
		billing.CodeServiceUnavailable,
	)
)

// customerPriceOverridesRoutes manages bi-temporal per-customer negotiated
// metered rate overrides without cloning catalog products.
var customerPriceOverridesRoutes = []Route{
	{Method: POST, Path: "/v1/customers/{customer_id}/price-overrides", Group: Admin, Auth: AuthMerchant, Name: "CreateCustomerPriceOverride", Level: LevelUpdate,
		Doc:     "CreateCustomerPriceOverride creates a bi-temporal per-customer negotiated metered rate override without modifying the merchant's catalog.",
		Request: billing.CreateCustomerPriceOverrideParams{}, Responses: []Reply{{201, billing.CustomerPriceOverride{}}},
		Errors: customerPriceOverrideWriteErrors, Handler: h(handlers.CreateCustomerPriceOverride), Service: (*catalog.CustomerPriceOverrideService).Create},
	{Method: GET, Path: "/v1/customers/{customer_id}/price-overrides", Group: Admin, Auth: AuthMerchant, Name: "ListCustomerPriceOverrides", Level: LevelRead,
		Doc:   "ListCustomerPriceOverrides lists a customer's metered price overrides, newest first, with optional meter, effective_at, as_of, and include_superseded filters.",
		Query: billing.CustomerPriceOverrideListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CustomerPriceOverride]{}}},
		Errors: customerPriceOverrideReadErrors, Handler: h(handlers.ListCustomerPriceOverrides), Service: (*catalog.CustomerPriceOverrideService).List},
	{Method: GET, Path: "/v1/customers/{customer_id}/price-overrides/{id}", Group: Admin, Auth: AuthMerchant, Name: "GetCustomerPriceOverride", Level: LevelRead,
		Doc:       "GetCustomerPriceOverride reads one customer price override.",
		Responses: []Reply{{200, billing.CustomerPriceOverride{}}},
		Errors:    customerPriceOverrideReadErrors, Handler: h(handlers.GetCustomerPriceOverride), Service: (*catalog.CustomerPriceOverrideService).Get},
	{Method: POST, Path: "/v1/customers/{customer_id}/price-overrides/{id}/supersede", Group: Admin, Auth: AuthMerchant, Name: "SupersedeCustomerPriceOverride", Level: LevelUpdate,
		Doc:     "SupersedeCustomerPriceOverride retires an active customer price override and optionally creates an atomic replacement linked via superseded_by.",
		Request: billing.SupersedeCustomerPriceOverrideParams{}, Responses: []Reply{{200, billing.CustomerPriceOverride{}}},
		Errors: customerPriceOverrideWriteErrors, Handler: h(handlers.SupersedeCustomerPriceOverride), Service: (*catalog.CustomerPriceOverrideService).Supersede},
}
