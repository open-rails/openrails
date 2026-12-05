package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
)

// The customer's charge mandates: what the merchant may charge its cards
// for without it, each revoked on its own.
var mandatesRoutes = []Route{
	{Method: GET, Path: "/v1/me/mandates", Group: Customer, Auth: AuthCustomer,
		Query: billing.PageRequest{}, Responses: []Reply{{200, billing.ListPage[billing.Mandate]{}}}, Errors: codes("invalid_cursor"), Handler: h(handlers.ListMyMandates)},
	{Method: POST, Path: "/v1/me/mandates/{id}/revoke", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.MandateRevocation{}}},
		Errors:    codes("cancel_unsupported_on_rail", "invalid_param", "resource_not_found", "service_unavailable", "subscription_not_active"),
		Handler:   h(handlers.RevokeMyMandate)},
}
