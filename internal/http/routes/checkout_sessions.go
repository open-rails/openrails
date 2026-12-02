package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
)

var (
	checkoutReadErrors   = codes("resource_not_found", "service_unavailable")
	checkoutExpireErrors = codes("checkout_session_not_expirable", "resource_not_found", "service_unavailable")
	checkoutPayErrors    = codes(append(append([]billing.ErrorCode{}, invoicePayErrors...), "checkout_session_not_payable")...)
)

var checkoutSessionRoutes = []Route{
	{Method: POST, Path: "/v1/me/checkout-sessions", Group: Customer, Auth: AuthCustomer, IdempotencyKey: true,
		Request: billing.CreateMyCheckoutSessionParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}, {201, billing.CheckoutSession{}}},
		Errors: invoiceCreateErrors, Handler: h(handlers.CreateMyCheckoutSession)},
	{Method: GET, Path: "/v1/me/checkout-sessions/{id}", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutReadErrors, Handler: h(handlers.GetMyCheckoutSession)},
	{Method: POST, Path: "/v1/me/checkout-sessions/{id}/pay", Group: Customer, Auth: AuthCustomer, IdempotencyKey: true,
		Request: billing.PayInvoiceParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutPayErrors,
		Handler: h(handlers.PayMyCheckoutSession)},
	{Method: POST, Path: "/v1/me/checkout-sessions/{id}/confirm", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutPayErrors, Handler: h(handlers.ConfirmMyCheckoutSession)},
	{Method: POST, Path: "/v1/me/checkout-sessions/{id}/expire", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutExpireErrors, Handler: h(handlers.ExpireMyCheckoutSession)},
	{Method: POST, Path: "/v1/app/checkout-sessions", Group: App, Auth: AuthApplication, Permission: needCheckoutSessions,
		Name: "CreateCheckoutSession", IdempotencyKey: true, Doc: "CreateCheckoutSession prepares a customer's purchase.",
		Request: billing.CreateCheckoutSessionParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}, {201, billing.CheckoutSession{}}},
		Errors: invoiceCreateErrors, Handler: h(handlers.CreateMerchantCheckoutSession)},
	{Method: POST, Path: "/v1/app/checkout-sessions/{id}/expire", Group: App, Auth: AuthApplication, Permission: needCheckoutSessions,
		Name: "ExpireCheckoutSession", Args: []any{billing.CheckoutSessionID{}}, Doc: "ExpireCheckoutSession abandons an open purchase.",
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutExpireErrors, Handler: h(handlers.ExpireMerchantCheckoutSession)},
	{Method: GET, Path: "/v1/admin/checkout-sessions/{id}", Group: Admin, Auth: AuthMerchant, Level: LevelRead,
		Name: "GetCheckoutSession", Args: []any{billing.CheckoutSessionID{}}, Doc: "GetCheckoutSession reads a customer purchase.",
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutReadErrors, Handler: h(handlers.GetCheckoutSession)},
}
