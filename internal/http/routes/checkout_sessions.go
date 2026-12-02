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
	{Method: POST, Path: "/v1/me/checkout-sessions/preview", Group: Customer, Auth: AuthCustomer,
		Request: billing.PreviewMyInvoiceParams{}, Responses: []Reply{{200, billing.InvoicePreview{}}}, Errors: invoiceLineErrors, Handler: h(handlers.PreviewMyCheckoutSession)},
	{Method: GET, Path: "/v1/me/checkout-sessions", Group: Customer, Auth: AuthCustomer,
		Query: billing.CheckoutSessionListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CheckoutSession]{}}}, Errors: codes("invalid_param", "invalid_cursor", "invalid_query", "service_unavailable"),
		Handler: h(handlers.ListMyCheckoutSessions)},
	{Method: GET, Path: "/v1/me/checkout-sessions/{id}", Group: Customer, Auth: AuthCustomer, PayURL: PayURLCheckoutSession,
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutReadErrors, Handler: h(handlers.GetMyCheckoutSession)},
	{Method: GET, Path: "/v1/me/checkout-sessions/{id}/collection-attempt", Group: Customer, Auth: AuthCustomer, IdempotencyKey: true,
		Responses: []Reply{{200, billing.CollectionAttempt{}}}, Errors: codes("idempotency_key_required", "invalid_param", "resource_not_found", "service_unavailable"),
		Handler: h(handlers.GetMyCheckoutCollectionAttempt)},
	{Method: POST, Path: "/v1/me/checkout-sessions/{id}/pay", Group: Customer, Auth: AuthCustomer, PayURL: PayURLCheckoutSession, IdempotencyKey: true, SubmitsCheckout: true,
		Request: billing.PayInvoiceParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutPayErrors,
		Handler: h(handlers.PayMyCheckoutSession)},
	{Method: POST, Path: "/v1/me/checkout-sessions/{id}/confirm", Group: Customer, Auth: AuthCustomer, PayURL: PayURLCheckoutSession,
		Request: billing.ConfirmInvoiceParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutPayErrors, Handler: h(handlers.ConfirmMyCheckoutSession)},
	{Method: POST, Path: "/v1/me/checkout-sessions/{id}/expire", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutExpireErrors, Handler: h(handlers.ExpireMyCheckoutSession)},
	{Method: POST, Path: "/v1/me/checkout-sessions/{id}/pay-url-failure", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{204, nil}}, Errors: checkoutReadErrors, Handler: h(handlers.ReportMyCheckoutPayURLFailure)},
	{Method: GET, Path: "/v1/checkout-sessions/{id}/solana-pay", Group: Payment, Auth: AuthPublic, Merchant: MerchantCheckoutSession, When: FeatureSolana,
		Responses: []Reply{{200, handlers.SolanaPayGetResponse{}}}, Errors: codes("checkout_session_not_payable", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.GetCheckoutSolanaPay)},
	{Method: POST, Path: "/v1/checkout-sessions/{id}/solana-pay", Group: Payment, Auth: AuthPublic, Merchant: MerchantCheckoutSession, When: FeatureSolana,
		Request: handlers.SolanaPayPostRequest{}, Responses: []Reply{{200, handlers.SolanaPayPostResponse{}}}, Errors: codes("invalid_param", "checkout_session_not_payable", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.PostCheckoutSolanaPay)},
	{Method: POST, Path: "/v1/app/checkout-sessions", Group: App, Auth: AuthApplication, Permission: needCheckoutSessions,
		Name: "CreateCheckoutSession", IdempotencyKey: true, Doc: "CreateCheckoutSession prepares a customer's purchase.",
		Request: billing.CreateCheckoutSessionParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}, {201, billing.CheckoutSession{}}},
		Errors: invoiceCreateErrors, Handler: h(handlers.CreateMerchantCheckoutSession)},
	{Method: POST, Path: "/v1/app/checkout-sessions/preview", Group: App, Auth: AuthApplication, Permission: needCheckoutSessions,
		Name: "PreviewCheckoutSession", Level: LevelRead, Doc: "PreviewCheckoutSession prices a customer's purchase before creating it.",
		Request: billing.PreviewInvoiceParams{}, Responses: []Reply{{200, billing.InvoicePreview{}}}, Errors: invoiceLineErrors, Handler: h(handlers.PreviewMerchantCheckoutSession)},
	{Method: GET, Path: "/v1/app/checkout-sessions/{id}/collection-attempt", Group: App, Auth: AuthApplication, Permission: needCheckoutSessions,
		Name: "GetCheckoutCollectionAttempt", Args: []any{billing.CheckoutSessionID{}}, IdempotencyKey: true,
		Doc:       "GetCheckoutCollectionAttempt reads the attempt for the original checkout payment key.",
		Responses: []Reply{{200, billing.CollectionAttempt{}}}, Errors: codes("idempotency_key_required", "invalid_param", "resource_not_found", "service_unavailable"),
		Handler: h(handlers.GetCheckoutCollectionAttempt)},
	{Method: POST, Path: "/v1/app/checkout-sessions/{id}/expire", Group: App, Auth: AuthApplication, Permission: needCheckoutSessions,
		Name: "ExpireCheckoutSession", Args: []any{billing.CheckoutSessionID{}}, Doc: "ExpireCheckoutSession abandons an open purchase.",
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutExpireErrors, Handler: h(handlers.ExpireMerchantCheckoutSession)},
	{Method: GET, Path: "/v1/admin/checkout-sessions", Group: Admin, Auth: AuthMerchant, Level: LevelRead,
		Name: "ListCheckoutSessions", Doc: "ListCheckoutSessions pages the merchant's purchases, newest first.",
		Query: billing.CheckoutSessionListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CheckoutSession]{}}}, Errors: codes("invalid_param", "invalid_cursor", "invalid_query", "service_unavailable"),
		Handler: h(handlers.ListCheckoutSessions)},
	{Method: GET, Path: "/v1/admin/checkout-sessions/{id}", Group: Admin, Auth: AuthMerchant, Level: LevelRead,
		Name: "GetCheckoutSession", Args: []any{billing.CheckoutSessionID{}}, Doc: "GetCheckoutSession reads a customer purchase.",
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutReadErrors, Handler: h(handlers.GetCheckoutSession)},
}
