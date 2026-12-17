package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/service"
)

var (
	checkoutReadErrors     = codes("resource_not_found", "service_unavailable")
	checkoutExpireErrors   = codes("checkout_session_not_expirable", "resource_not_found", "service_unavailable")
	checkoutShippingErrors = []billing.ErrorCode{
		billing.CodeShippingAddressRequired,
		billing.CodeShippingOptionRequired,
		billing.CodeShippingOptionUnavailable,
		billing.CodeShippingNotConfigured,
		billing.CodeShippingCalculationFailed,
	}
	checkoutPayErrors      = codes(append(append(append([]billing.ErrorCode{}, invoicePayErrors...), checkoutShippingErrors...), "checkout_session_not_payable")...)
	checkoutDiscountErrors = []billing.ErrorCode{
		billing.CodeDiscountInvalid,
		billing.CodeDiscountExpired,
		billing.CodeDiscountExhausted,
		billing.CodeDiscountNotApplicable,
	}
	checkoutTaxErrors = []billing.ErrorCode{
		billing.CodeTaxAddressRequired,
		billing.CodeTaxCalculationFailed,
	}
	checkoutPreviewErrors        = codes(append(append(append(append([]billing.ErrorCode{}, invoiceLineErrors...), checkoutDiscountErrors...), checkoutTaxErrors...), append(checkoutShippingErrors, billing.CodeResourceNotFound)...)...)
	checkoutCreateErrors         = codes(append(append(append(append([]billing.ErrorCode{}, invoiceCreateErrors...), checkoutDiscountErrors...), checkoutTaxErrors...), append(checkoutShippingErrors, "checkout_session_not_draft", "revision_mismatch", billing.CodeResourceNotFound)...)...)
	merchantCheckoutCreateErrors = codes(append(append(append(append([]billing.ErrorCode{}, invoiceCreateErrors...), checkoutDiscountErrors...), checkoutTaxErrors...), append(checkoutShippingErrors, billing.CodeResourceNotFound)...)...)
	checkoutUpdateErrors         = codes(append(append([]billing.ErrorCode{billing.CodeInvalidParam, billing.CodeResourceNotFound, billing.CodeResourceConflict, billing.CodeCheckoutSessionNotPayable, billing.CodeAlreadyOwned, billing.CodeEntitlementRequired, billing.CodeLineUnavailable, billing.CodeServiceUnavailable}, checkoutTaxErrors...), checkoutShippingErrors...)...)
	draftDiscountErrors          = codes(append([]billing.ErrorCode{billing.CodeInvalidParam, billing.CodeResourceNotFound, billing.CodeServiceUnavailable}, checkoutDiscountErrors...)...)
	draftTaxAddressErrors        = codes(append([]billing.ErrorCode{billing.CodeInvalidParam, billing.CodeResourceNotFound, billing.CodeServiceUnavailable}, checkoutTaxErrors...)...)
	draftShippingErrors          = codes(append(append([]billing.ErrorCode{billing.CodeInvalidParam, billing.CodeResourceNotFound, billing.CodeServiceUnavailable}, checkoutTaxErrors...), checkoutShippingErrors...)...)
)

// checkoutSessionRoutes include the customer's draft: their cart, kept across
// the merchant's sites and priced on every read, frozen by creating a session
// with its draft_id.
var checkoutSessionRoutes = []Route{
	{Method: POST, Path: "/v1/me/checkout-sessions", Group: Customer, Auth: AuthCustomer, IdempotencyKey: true, Bucket: "purchase", MaxBodyBytes: bucketMaxBodyBytes,
		Request: billing.CreateMyCheckoutSessionParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}, {201, billing.CheckoutSession{}}},
		Errors: checkoutCreateErrors, Handler: h(handlers.CreateMyCheckoutSession)},
	{Method: GET, Path: "/v1/me/checkout-sessions/draft", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutReadErrors, Handler: h(handlers.GetMyDraftCheckoutSession)},
	{Method: PATCH, Path: "/v1/me/checkout-sessions/draft", Group: Customer, Auth: AuthCustomer, MappedAllowed: true, MappedSensitive: true,
		Request: billing.UpdateCheckoutSessionParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: draftShippingErrors, Handler: h(handlers.UpdateMyDraftCheckoutSession)},
	{Method: PUT, Path: "/v1/me/checkout-sessions/draft/lines/{price_id}", Group: Customer, Auth: AuthCustomer,
		Request: billing.SetDraftLineParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.SetMyDraftLine)},
	{Method: DELETE, Path: "/v1/me/checkout-sessions/draft", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.DeleteResult{}}}, Errors: codes("service_unavailable"), Handler: h(handlers.DeleteMyDraftCheckoutSession)},
	{Method: PUT, Path: "/v1/me/checkout-sessions/draft/discount", Group: Customer, Auth: AuthCustomer,
		Request: billing.SetDraftDiscountParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: draftDiscountErrors, Handler: h(handlers.SetMyDraftDiscount)},
	{Method: DELETE, Path: "/v1/me/checkout-sessions/draft/discount", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: codes("resource_not_found", "service_unavailable"), Handler: h(handlers.DeleteMyDraftDiscount)},
	{Method: PUT, Path: "/v1/me/checkout-sessions/draft/tax-address", Group: Customer, Auth: AuthCustomer,
		Request: billing.TaxAddress{}, Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: draftTaxAddressErrors, Handler: h(handlers.SetMyDraftTaxAddress)},
	{Method: DELETE, Path: "/v1/me/checkout-sessions/draft/tax-address", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: draftTaxAddressErrors, Handler: h(handlers.DeleteMyDraftTaxAddress)},
	{Method: POST, Path: "/v1/me/checkout-sessions/preview", Group: Customer, Auth: AuthCustomer, MappedAllowed: true,
		Request: billing.PreviewMyCheckoutSessionParams{}, Responses: []Reply{{200, billing.Preview{}}}, Errors: checkoutPreviewErrors, Handler: h(handlers.PreviewMyCheckoutSession)},
	{Method: GET, Path: "/v1/me/checkout-sessions", Group: Customer, Auth: AuthCustomer, MappedAllowed: true,
		Query: handlers.MyCheckoutSessionListQuery{}, Responses: []Reply{{200, billing.ListPage[billing.CheckoutSession]{}}}, Errors: codes("invalid_param", "invalid_cursor", "invalid_query", "service_unavailable"),
		Handler: h(handlers.ListMyCheckoutSessions)},
	{Method: GET, Path: "/v1/me/checkout-sessions/{id}", Group: Customer, Auth: AuthCustomer, PayURL: PayURLCheckoutSession, MappedAllowed: true,
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutReadErrors, Handler: h(handlers.GetMyCheckoutSession)},
	{Method: PATCH, Path: "/v1/me/checkout-sessions/{id}", Group: Customer, Auth: AuthCustomer, PayURL: PayURLCheckoutSession, MappedAllowed: true, MappedSensitive: true,
		Request: billing.UpdateCheckoutSessionParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutUpdateErrors, Handler: h(handlers.UpdateMyCheckoutSession)},
	{Method: GET, Path: "/v1/me/checkout-sessions/{id}/payment-intent", Group: Customer, Auth: AuthCustomer, MappedAllowed: true,
		Query: billing.GetPaymentIntentParams{}, Responses: []Reply{{200, billing.PaymentIntent{}}}, Errors: codes("idempotency_key_required", "invalid_param", "invalid_query", "resource_not_found", "service_unavailable"),
		Handler: h(handlers.GetMyCheckoutCollection)},
	{Method: POST, Path: "/v1/me/checkout-sessions/{id}/pay", Group: Customer, Auth: AuthCustomer, PayURL: PayURLCheckoutSession, IdempotencyKey: true, SubmitsCheckout: true, Bucket: "purchase", MaxBodyBytes: bucketMaxBodyBytes, MappedAllowed: true, MappedSensitive: true,
		Request: billing.PayParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutPayErrors,
		Handler: h(handlers.PayMyCheckoutSession)},
	{Method: POST, Path: "/v1/me/checkout-sessions/{id}/confirm", Group: Customer, Auth: AuthCustomer, PayURL: PayURLCheckoutSession, Bucket: "purchase", MaxBodyBytes: bucketMaxBodyBytes, MappedAllowed: true, MappedSensitive: true,
		Request: billing.ConfirmParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutPayErrors, Handler: h(handlers.ConfirmMyCheckoutSession)},
	{Method: POST, Path: "/v1/me/checkout-sessions/{id}/expire", Group: Customer, Auth: AuthCustomer, MappedAllowed: true, MappedSensitive: true,
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutExpireErrors, Handler: h(handlers.ExpireMyCheckoutSession)},
	{Method: POST, Path: "/v1/me/portal-failures", Group: Customer, Auth: AuthCustomer, PayURL: PayURLMerchant, NoConn: true,
		Request: billing.ReportPortalFailureParams{}, Responses: []Reply{{204, nil}}, Errors: codes("invalid_param", "service_unavailable"), Handler: h(handlers.ReportMyPortalFailure)},
	{Method: GET, Path: "/v1/checkout-sessions/{id}/solana-pay", Group: Payment, Auth: AuthPublic, Merchant: MerchantCheckoutSession, When: FeatureSolana,
		Responses: []Reply{{200, handlers.SolanaPayGetResponse{}}}, Errors: codes("checkout_session_not_payable", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.GetCheckoutSolanaPay)},
	{Method: POST, Path: "/v1/checkout-sessions/{id}/solana-pay", Group: Payment, Auth: AuthPublic, Merchant: MerchantCheckoutSession, When: FeatureSolana, Bucket: "purchase", MaxBodyBytes: bucketMaxBodyBytes,
		Request: handlers.SolanaPayPostRequest{}, Responses: []Reply{{200, handlers.SolanaPayPostResponse{}}}, Errors: codes("already_owned", "entitlement_required", "invalid_param", "checkout_session_not_payable", "line_unavailable", "quantity_not_allowed", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.PostCheckoutSolanaPay)},
	{Method: POST, Path: "/v1/checkout-sessions", Group: App, Auth: AuthApplication, Permission: needCheckoutSessions,
		Name: "CreateCheckoutSession", IdempotencyKey: true, Doc: "CreateCheckoutSession prepares a customer's purchase.",
		Request: billing.CreateCheckoutSessionParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}, {201, billing.CheckoutSession{}}},
		Errors: merchantCheckoutCreateErrors, Handler: h(handlers.CreateMerchantCheckoutSession), Service: (*service.Service).CreateMerchantCheckoutSession},
	{Method: POST, Path: "/v1/checkout-sessions/preview", Group: App, Auth: AuthApplication, Permission: needCheckoutSessions,
		Name: "PreviewCheckoutSession", Level: LevelRead, Doc: "PreviewCheckoutSession prices a customer's purchase before creating it.",
		Request: billing.PreviewParams{}, Responses: []Reply{{200, billing.Preview{}}}, Errors: checkoutPreviewErrors, Handler: h(handlers.PreviewMerchantCheckoutSession), Service: (*service.Service).PreviewMerchantCheckoutSession},
	{Method: GET, Path: "/v1/checkout-sessions/{id}/payment-intent", Group: App, Auth: AuthApplication, Permission: needCheckoutSessions,
		Name:  "GetCheckoutSessionPaymentIntent",
		Doc:   "GetCheckoutSessionPaymentIntent reads the payment intent the original checkout payment key made, by its idempotency_key query parameter.",
		Query: billing.GetPaymentIntentParams{}, Responses: []Reply{{200, billing.PaymentIntent{}}}, Errors: codes("idempotency_key_required", "invalid_param", "invalid_query", "resource_not_found", "service_unavailable"),
		Handler: h(handlers.GetCheckoutSessionCollection)},
	{Method: POST, Path: "/v1/checkout-sessions/{id}/expire", Group: App, Auth: AuthApplication, Permission: needCheckoutSessions,
		Name: "ExpireCheckoutSession", Doc: "ExpireCheckoutSession abandons an open purchase.",
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutExpireErrors, Handler: h(handlers.ExpireMerchantCheckoutSession), Service: (*service.Service).ExpireCheckoutSession},
	{Method: PATCH, Path: "/v1/checkout-sessions/{id}", Group: App, Auth: AuthApplication, Permission: needCheckoutSessions,
		Name: "UpdateCheckoutSession", Doc: "UpdateCheckoutSession binds a customer to a pre-login checkout session or updates its shipping and billing details.",
		Request: billing.UpdateMerchantCheckoutSessionParams{}, Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutUpdateErrors, Handler: h(handlers.UpdateMerchantCheckoutSession), Service: (*service.Service).UpdateMerchantCheckoutSession},
	{Method: GET, Path: "/v1/checkout-sessions", Group: Admin, Auth: AuthMerchant, Level: LevelRead,
		Name: "ListCheckoutSessions", Doc: "ListCheckoutSessions pages the merchant's purchases, newest first.",
		Query: billing.CheckoutSessionListParams{}, Responses: []Reply{{200, billing.ListPage[billing.CheckoutSession]{}}}, Errors: codes("invalid_param", "invalid_cursor", "invalid_query", "service_unavailable"),
		Handler: h(handlers.ListCheckoutSessions), Service: (*service.Service).ListCheckoutSessions},
	{Method: GET, Path: "/v1/checkout-sessions/{id}", Group: Admin, Auth: AuthMerchant, Level: LevelRead,
		Name: "GetCheckoutSession", Doc: "GetCheckoutSession reads a customer purchase.",
		Responses: []Reply{{200, billing.CheckoutSession{}}}, Errors: checkoutReadErrors, Handler: h(handlers.GetCheckoutSession), Service: (*service.Service).GetMerchantCheckoutSession},
}
