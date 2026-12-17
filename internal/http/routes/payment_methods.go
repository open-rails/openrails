package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
)

// paymentMethodsRoutes is saved cards, with the agreements on them, for the
// customer and merchant staff, and the customer's one default card.
// A card is saved in one call; one the bank asks to authenticate is
// confirmed after.
var paymentMethodsRoutes = []Route{
	{Method: GET, Path: "/v1/customers/{customer_id}/payment-methods", Group: Admin, Auth: AuthMerchant, Name: "ListPaymentMethods", Level: LevelRead,
		Doc:   "ListPaymentMethods is one page of a customer's saved cards, newest first.",
		Query: billing.PaymentMethodListParams{}, Responses: []Reply{{200, billing.ListPage[billing.PaymentMethod]{}}}, Errors: codes("invalid_cursor", "invalid_param"), Handler: h(handlers.ListCustomerPaymentMethods)},
	{Method: DELETE, Path: "/v1/customers/{customer_id}/payment-methods/{id}", Group: Admin, Auth: AuthMerchant, Name: "DeletePaymentMethod", Level: LevelUpdate,
		Doc: "DeletePaymentMethod removes an owned unused card only after its holder confirms deletion. Existing " +
			"subscriptions and accepted payments block removal; retries recover the same operation and financial " +
			"records remain available.",
		Responses: []Reply{{200, billing.DeleteResult{}}}, Errors: codes("invalid_param", "payment_method_delete_failed", "payment_method_delete_unsupported", "rate_limit_exceeded", "resource_conflict", "resource_not_found", "service_unavailable"),
		ErrorMetadata: paymentMethodRemovalMetadata, Handler: h(handlers.DeleteCustomerPaymentMethod)},
	{Method: PUT, Path: "/v1/me/default-payment-method", Group: Customer, Auth: AuthCustomer,
		Request: billing.SetDefaultPaymentMethodParams{}, Responses: []Reply{{200, billing.DefaultPaymentMethod{}}}, Errors: codes("authentication_required", "card_declined", "default_payment_method_invalid", "invalid_param", "payment_method_not_psp_vaulted", "payment_method_psp_mismatch", "payment_method_same_vault", "payment_method_stale", "payment_method_update_failed", "payment_provider_rejected", "rebill_terms_committed", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.SetDefaultPaymentMethod)},
	{Method: GET, Path: "/v1/me/payment-methods", Group: Customer, Auth: AuthCustomer, PayURL: PayURLSavedCards, Bucket: "payment-methods", MaxBodyBytes: bucketMaxBodyBytes, MappedAllowed: true,
		Query: billing.PageRequest{}, Responses: []Reply{{200, billing.ListPage[billing.PaymentMethod]{}}}, Errors: codes("invalid_cursor"), Handler: h(handlers.ListPaymentMethods)},
	{Method: POST, Path: "/v1/me/payment-methods", Group: Customer, Auth: AuthCustomer, Bucket: "payment-methods", MaxBodyBytes: bucketMaxBodyBytes, MappedAllowed: true, MappedSensitive: true,
		Request: billing.CreatePaymentMethodParams{}, IdempotencyKey: true, Responses: []Reply{{201, billing.PaymentMethod{}}}, Errors: codes("billing_details_required", "card_attempts_blocked", "card_declined", "card_not_saved", "card_requires_https", "direct_card_not_enabled", "idempotency_key_in_use", "idempotency_key_reused", "invalid_param", "payment_duplicate_refused", "payment_method_stale", "payment_provider_rejected", "provider_outcome_unknown", "resource_conflict", "service_unavailable"), Handler: h(handlers.CreatePaymentMethod)},
	{Method: PATCH, Path: "/v1/me/payment-methods/{id}", Group: Customer, Auth: AuthCustomer, Bucket: "payment-methods", MaxBodyBytes: bucketMaxBodyBytes,
		Request: billing.UpdatePaymentMethodParams{}, Responses: []Reply{{200, billing.PaymentMethod{}}}, Errors: codes("card_requires_https", "invalid_param", "payment_method_not_usable", "payment_method_update_unsupported", "payment_provider_rejected", "provider_outcome_unknown", "resource_not_found", "service_unavailable"), Handler: h(handlers.UpdatePaymentMethod)},
	{Method: DELETE, Path: "/v1/me/payment-methods/{id}", Group: Customer, Auth: AuthCustomer, Bucket: "payment-methods", MaxBodyBytes: bucketMaxBodyBytes, MappedAllowed: true, MappedSensitive: true,
		Responses: []Reply{{200, billing.DeleteResult{}}}, Errors: codes("invalid_param", "payment_method_delete_failed", "payment_method_delete_unsupported", "rate_limit_exceeded", "resource_conflict", "resource_not_found", "service_unavailable"),
		ErrorMetadata: paymentMethodRemovalMetadata, Handler: h(handlers.DeletePaymentMethod)},
	{Method: POST, Path: "/v1/me/payment-methods/{id}/confirm", Group: Customer, Auth: AuthCustomer, Bucket: "payment-methods", MaxBodyBytes: bucketMaxBodyBytes, MappedAllowed: true, MappedSensitive: true,
		Request: billing.ConfirmPaymentMethodParams{}, Responses: []Reply{{200, billing.PaymentMethod{}}}, Errors: codes("card_declined", "invalid_param", "payment_method_stale", "payment_provider_rejected", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.ConfirmPaymentMethod)},
	{Method: POST, Path: "/v1/me/stripe/billing-portal-sessions", Group: Customer, Auth: AuthCustomer, When: FeatureStripePortal,
		Responses: []Reply{{200, handlers.StripePortalSession{}}}, Errors: codes("invalid_param", "resource_not_found", "route_not_found"), Handler: h(handlers.CreateStripePortalSession)},
}

// paymentMethodRemovalMetadata is a card DELETE's 503 service_unavailable:
// the removal accepted but not confirmed.
var paymentMethodRemovalMetadata = map[string]any{"removal": billing.PaymentMethodRemoval{}}
