package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/modules/customersessions"
)

// customerSessionsRoutes manages short-lived opaque browser customer sessions
// (csess_) and the public buyer pricing-table read.
var customerSessionsRoutes = []Route{
	{Method: POST, Path: "/v1/customer-sessions", Group: Admin, Auth: AuthMerchant, Name: "CreateCustomerSession", Level: LevelUpdate,
		Doc: "CreateCustomerSession mints a short-lived opaque browser session secret (csess_) for one existing customer, " +
			"scoped strictly to /v1/me/* routes. The client_secret is returned once; only its SHA-256 digest is stored.",
		Request: billing.CreateCustomerSessionParams{}, Responses: []Reply{{201, billing.CustomerSession{}}},
		Errors: codes("invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.CreateCustomerSession), Service: (*customersessions.Service).Create},
	{Method: DELETE, Path: "/v1/customer-sessions/{id}", Group: Admin, Auth: AuthMerchant, Name: "RevokeCustomerSession", Level: LevelUpdate,
		Doc:       "RevokeCustomerSession revokes an active customer session immediately so its bearer secret is refused on subsequent /v1/me/* calls.",
		Responses: []Reply{{200, billing.DeleteResult{}}},
		Errors:    codes("invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.RevokeCustomerSession), Service: (*customersessions.Service).Revoke},
	{Method: GET, Path: "/v1/merchants/{slug}/pricing", Group: Payment, Auth: AuthPublic, Merchant: MerchantSlug, Name: "GetPublicPricing",
		Doc: "GetPublicPricing reads an active merchant's buyer-safe public pricing table without a credential: " +
			"only active non-archived products and buyer-facing fixed prices, never internal provider identifiers, merchant configuration, or secrets.",
		Responses: []Reply{{200, billing.PublicPricingTable{}}},
		Errors:    codes("resource_not_found", "service_unavailable"), Handler: h(handlers.GetPublicPricing)},
}
