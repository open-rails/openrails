package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/service"
)

// priceMigrationErrors are a price migration's refusals, created or
// previewed; a creation also refuses prices a live migration moves.
var (
	priceMigrationErrors       = codes("invalid_param", "price_change_currency_mismatch", "price_change_target_archived", "resource_not_found")
	priceMigrationCreateErrors = codes("invalid_param", "price_change_currency_mismatch", "price_change_target_archived", "price_migration_in_progress", "resource_not_found")
	subscriptionItemErrors     = codes(
		"already_owned", "card_declined", "customer_action_required", "customer_email_required",
		"default_payment_method_required", "entitlement_required",
		"idempotency_key_in_use", "idempotency_key_required", "idempotency_key_reused",
		"invalid_param", "payment_duplicate_refused", "payment_method_stale", "payment_provider_rejected",
		"price_change_currency_mismatch", "provider_writes_disabled", "quantity_not_allowed",
		"rebill_terms_committed", "resource_access_denied", "resource_conflict", "resource_not_found",
		"service_unavailable", "subscription_change_cycle_unknown", "subscription_change_idempotency_conflict",
		"subscription_change_idempotency_key_required", "subscription_change_in_flight",
		"subscription_change_period_unknown", "subscription_change_renewal_due",
		"subscription_change_target_inactive", "subscription_item_cadence_mismatch",
		"subscription_item_cannot_remove_primary", "subscription_item_credit_unsupported",
		"subscription_item_limit_exceeded",
		"subscription_multi_item_unsupported_on_rail", "subscription_not_active",
		"tax_address_required", "tax_calculation_failed",
	)
	customerSubscriptionItemErrors = append(codes("authentication_required"), subscriptionItemErrors...)
)

// subscriptionsRoutes is recurring agreements: reading, canceling, resuming
// and changing a subscription as the customer or as merchant staff, and the
// merchant's price migrations.
var subscriptionsRoutes = []Route{
	{Method: GET, Path: "/v1/subscriptions", Group: Admin, Auth: AuthMerchant, Name: "ListSubscriptions", Level: LevelRead,
		Doc:   "ListSubscriptions returns one page of the merchant's subscriptions. View renewing_soon selects active subscriptions renewing from UTC midnight today through UTC midnight seven days from today, soonest first by default. View awaiting_method selects past-due subscriptions waiting for a new payment method.",
		Query: billing.SubscriptionListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Subscription]{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query"), Handler: h(handlers.GetAdminSubscriptions), Service: (*service.Service).ListSubscriptions},
	{Method: GET, Path: "/v1/subscriptions/dunning-plan", Group: Admin, Auth: AuthMerchant, Name: "GetDunningPlan", Level: LevelRead,
		Doc: "GetDunningPlan returns the merchant's dunning recoverability and aging summary alongside the resumed " +
			"dunning backlog as the merchant's daily budget will take it.",
		Responses: []Reply{{200, billing.DunningPlan{}}}, Errors: codes(), Handler: h(handlers.GetDunningPlan)},
	{Method: GET, Path: "/v1/subscriptions/{id}", Group: Admin, Auth: AuthMerchant, Name: "GetSubscription", Level: LevelRead,
		Doc:       "GetSubscription reads one subscription.",
		Responses: []Reply{{200, billing.Subscription{}}}, Errors: codes("invalid_param", "resource_not_found"), Handler: h(handlers.GetAdminSubscription), Service: (*service.Service).GetSubscription},
	{Method: PATCH, Path: "/v1/subscriptions/{id}", Group: Admin, Auth: AuthMerchant, Name: "UpdateSubscription", Level: LevelUpdate,
		Doc: "UpdateSubscription updates mutable engine-owned subscription settings such as consolidate_with_usage, " +
			"returning the updated subscription. Provider-owned subscriptions refuse consolidate_with_usage=true.",
		Request: billing.UpdateSubscriptionParams{}, Responses: []Reply{{200, billing.Subscription{}}}, Errors: codes("invalid_param", "resource_not_found"), Handler: h(handlers.AdminUpdateSubscription), Service: (*service.Service).UpdateSubscription},
	{Method: GET, Path: "/v1/subscriptions/{id}/history", Group: Admin, Auth: AuthMerchant, Name: "GetSubscriptionHistory", Level: LevelRead,
		Doc: "GetSubscriptionHistory reads retained subscription evidence, newest first. It uses the merchant's " +
			"subscription read permission, including when embedded.",
		Query: billing.PageRequest{}, Responses: []Reply{{200, billing.SubscriptionHistory{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query", "resource_not_found"), Handler: h(handlers.GetSubscriptionHistory)},
	{Method: GET, Path: "/v1/subscriptions/{id}/explain", Group: Admin, Auth: AuthMerchant, Name: "ExplainSubscription", Level: LevelRead,
		Doc: "ExplainSubscription derives a subscription's state read-only from its primary facts and returns " +
			"the causal proof tree alongside parity and invariant checks.",
		Responses: []Reply{{200, billing.SubscriptionExplanation{}}}, Errors: codes("invalid_param", "resource_not_found"), Handler: h(handlers.ExplainSubscription)},
	{Method: POST, Path: "/v1/subscriptions/{id}/cancel", Group: Admin, Auth: AuthMerchant, Name: "CancelSubscription", Level: LevelUpdate,
		Doc: "CancelSubscription cancels at the end of the paid period or, with RevokeAccess, immediately, and " +
			"returns the subscription. Both stop provider billing. StopDunning ends a subscription in dunning now as a " +
			"payment that failed.",
		Request: handlers.AdminCancelSubscriptionRequest{}, Responses: []Reply{{200, billing.Subscription{}}}, Errors: codes("cancel_unsupported_on_rail", "invalid_param", "payment_in_progress", "resource_conflict", "subscription_not_active", "resource_not_found"), Handler: h(handlers.AdminCancelSubscription), Service: (*service.Service).CancelSubscription},
	{Method: POST, Path: "/v1/subscriptions/{id}/resume", Group: Admin, Auth: AuthMerchant, Name: "ResumeSubscription", Level: LevelUpdate,
		Doc: "ResumeSubscription undoes a scheduled cancel before the paid period ends and returns the " +
			"subscription.",
		Responses: []Reply{{200, billing.Subscription{}}}, Errors: codes("default_payment_method_required", "invalid_param", "payment_method_stale", "provider_writes_disabled", "service_unavailable", "solana_rpc_unavailable", "resource_not_found"), Handler: h(handlers.AdminResumeSubscription)},
	{Method: POST, Path: "/v1/subscriptions/{id}/change", Group: Admin, Auth: AuthMerchant, Name: "ChangeSubscription", Level: LevelUpdate, Limit: middleware.AdminOperationOffChannel, IdempotencyKey: true,
		Doc: "ChangeSubscription moves a subscription to another price of its tier group, to other seats of a " +
			"per-seat price, or both. As staff it charges nothing: the change applies at the next renewal. " +
			"idempotencyKey is required: reuse it until the change resolves; the same key replays it.",
		Request: handlers.ChangeSubscriptionRequest{}, Responses: []Reply{{200, billing.SubscriptionChange{}}, {202, billing.SubscriptionChange{}}}, Errors: codes("entitlement_required", "card_declined", "customer_action_required", "customer_email_required", "invalid_param", "payment_duplicate_refused", "payment_method_stale", "payment_provider_rejected", "price_change_currency_mismatch", "quantity_not_allowed", "rebill_terms_committed", "resource_conflict", "resource_not_found", "scheduled_change_exists", "service_unavailable", "subscription_change_already_scheduled", "subscription_change_credit_exceeds_price", "subscription_change_cycle_unknown", "subscription_change_idempotency_conflict", "subscription_change_idempotency_key_required", "subscription_change_in_flight", "subscription_change_period_unknown", "subscription_change_provider_conflict", "subscription_change_refused", "subscription_change_renewal_due", "subscription_change_requires_linked_plan", "subscription_change_target_inactive", "subscription_change_unsupported_on_rail", "subscription_item_cadence_mismatch", "subscription_not_active"), Handler: h(handlers.AdminChangeSubscription)},
	{Method: GET, Path: "/v1/subscriptions/{id}/change/options", Group: Admin, Auth: AuthMerchant, Name: "ListSubscriptionChangeOptions", Level: LevelRead,
		Doc: "ListSubscriptionChangeOptions lists the prices staff can change a subscription to, each with what " +
			"the customer would pay from the next renewal. A target the change would refuse is left out.",
		Responses: []Reply{{200, billing.ListPage[billing.SubscriptionChangeOption]{}}}, Errors: codes("customer_action_required", "invalid_param", "resource_conflict", "resource_not_found", "service_unavailable", "subscription_change_already_scheduled", "subscription_change_in_flight", "subscription_not_active"), Handler: h(handlers.AdminSubscriptionChangeOptions)},
	{Method: POST, Path: "/v1/subscriptions/{id}/change/preview", Group: Admin, Auth: AuthMerchant, Name: "PreviewSubscriptionChange", Level: LevelRead,
		Doc: "PreviewSubscriptionChange reports what changing a subscription's price or seats would charge and " +
			"when it would take effect, without changing anything. A staff change charges nothing and waits for " +
			"the next renewal.",
		Request: handlers.ChangeSubscriptionRequest{}, Responses: []Reply{{200, billing.SubscriptionChangePreview{}}}, Errors: codes("card_declined", "customer_action_required", "customer_email_required", "invalid_param", "payment_method_stale", "payment_provider_rejected", "price_change_currency_mismatch", "quantity_not_allowed", "resource_conflict", "resource_not_found", "service_unavailable", "subscription_change_already_scheduled", "subscription_change_credit_exceeds_price", "subscription_change_cycle_unknown", "subscription_change_in_flight", "subscription_change_period_unknown", "subscription_change_provider_conflict", "subscription_change_renewal_due", "subscription_change_requires_linked_plan", "subscription_change_target_inactive", "subscription_change_unsupported_on_rail", "subscription_item_cadence_mismatch", "subscription_not_active"), Handler: h(handlers.AdminPreviewSubscriptionChange)},
	{Method: GET, Path: "/v1/subscriptions/{id}/items", Group: Admin, Auth: AuthMerchant, Name: "ListSubscriptionItems", Level: LevelRead,
		Doc:       "ListSubscriptionItems lists the live recurring items of one subscription in position order.",
		Responses: []Reply{{200, billing.ListPage[billing.SubscriptionItem]{}}}, Errors: codes("invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.AdminListSubscriptionItems), Service: (*service.Service).ListSubscriptionItems},
	{Method: POST, Path: "/v1/subscriptions/{id}/items", Group: Admin, Auth: AuthMerchant, Name: "AddSubscriptionItem", Level: LevelUpdate, Limit: middleware.AdminOperationOffChannel, IdempotencyKey: true,
		Doc: "AddSubscriptionItem adds a recurring add-on item to an active engine subscription. Staff requests " +
			"never initiate an off-session charge: pass proration_behavior=\"none\" to add immediately with $0 due now.",
		Request: billing.AddSubscriptionItemParams{}, Responses: []Reply{{200, billing.SubscriptionItemChange{}}, {202, billing.SubscriptionItemChange{}}}, Errors: subscriptionItemErrors, Handler: h(handlers.AdminAddSubscriptionItem), Service: (*service.Service).AddSubscriptionItem},
	{Method: POST, Path: "/v1/subscriptions/{id}/items/preview", Group: Admin, Auth: AuthMerchant, Name: "PreviewSubscriptionItemChange", Level: LevelRead,
		Doc:     "PreviewSubscriptionItemChange quotes adding, updating, or removing a subscription item without mutating state.",
		Request: billing.PreviewSubscriptionItemChangeParams{}, Responses: []Reply{{200, billing.SubscriptionItemChangePreview{}}}, Errors: subscriptionItemErrors, Handler: h(handlers.AdminPreviewSubscriptionItemChange), Service: (*service.Service).PreviewSubscriptionItemChange},
	{Method: PATCH, Path: "/v1/subscriptions/{id}/items/{item_id}", Group: Admin, Auth: AuthMerchant, Name: "UpdateSubscriptionItem", Level: LevelUpdate, Limit: middleware.AdminOperationOffChannel, IdempotencyKey: true,
		Doc: "UpdateSubscriptionItem updates a live subscription item's price, seats, or scheduled change. Staff " +
			"requests never initiate an off-session charge.",
		Request: billing.UpdateSubscriptionItemParams{}, Responses: []Reply{{200, billing.SubscriptionItemChange{}}, {202, billing.SubscriptionItemChange{}}}, Errors: subscriptionItemErrors, Handler: h(handlers.AdminUpdateSubscriptionItem), Service: (*service.Service).UpdateSubscriptionItem},
	{Method: DELETE, Path: "/v1/subscriptions/{id}/items/{item_id}", Group: Admin, Auth: AuthMerchant, Name: "RemoveSubscriptionItem", Level: LevelUpdate, Limit: middleware.AdminOperationOffChannel, IdempotencyKey: true,
		Doc: "RemoveSubscriptionItem schedules removal of a non-primary subscription item at period_end, or " +
			"removes it immediately when effective=\"now\" (with optional revoke_access).",
		Query: billing.RemoveSubscriptionItemParams{}, Responses: []Reply{{200, billing.SubscriptionItemChange{}}}, Errors: subscriptionItemErrors, Handler: h(handlers.AdminRemoveSubscriptionItem), Service: (*service.Service).RemoveSubscriptionItem},
	{Method: PUT, Path: "/v1/subscriptions/{id}/payment-method", Group: Admin, Auth: AuthMerchant, Name: "SetSubscriptionPaymentMethod", Level: LevelUpdate,
		Doc: "SetSubscriptionPaymentMethod gives a subscription its own card, another of the customer's saved " +
			"cards, or with a nil PaymentMethodID makes it follow the customer's default card, " +
			"and returns the subscription. Staff selection preserves the retry schedule and does not resume " +
			"stopped dunning; it is not an immediate collection request.",
		Request: handlers.UpdateSubscriptionPaymentMethodBody{}, Responses: []Reply{{200, billing.Subscription{}}}, Errors: codes("card_declined", "default_payment_method_required", "invalid_param", "payment_method_not_psp_vaulted", "payment_method_psp_mismatch", "payment_method_same_vault", "payment_method_stale", "payment_provider_rejected", "rebill_terms_committed", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.AdminUpdateSubscriptionPaymentMethod)},
	{Method: POST, Path: "/v1/price-migrations", Group: CatalogAdmin, Auth: AuthMerchant, Name: "CreatePriceMigration", Level: LevelUpdate,
		Doc: "CreatePriceMigration moves the subscribers of one price, or of every version of a price key, to " +
			"another price at each one's renewal: one rule, applied as each renews. The same request again answers " +
			"the same migration; prices a live migration already moves are refused.",
		Request: billing.CreatePriceMigrationParams{}, Responses: []Reply{{201, billing.PriceMigration{}}}, Errors: priceMigrationCreateErrors, Handler: h(handlers.CreatePriceMigration), Service: (*service.Service).CreatePriceMigration},
	{Method: POST, Path: "/v1/price-migrations/preview", Group: CatalogAdmin, Auth: AuthMerchant, Name: "PreviewPriceMigration", Level: LevelRead,
		Doc:     "PreviewPriceMigration answers what CreatePriceMigration would do, writing nothing.",
		Request: billing.CreatePriceMigrationParams{}, Responses: []Reply{{200, billing.PriceMigrationPreview{}}}, Errors: priceMigrationErrors, Handler: h(handlers.PreviewPriceMigration), Service: (*service.Service).PreviewPriceMigration},
	{Method: GET, Path: "/v1/price-migrations", Group: CatalogAdmin, Auth: AuthMerchant, Name: "ListPriceMigrations", Level: LevelRead,
		Doc:   "ListPriceMigrations lists the merchant's price migrations, newest first.",
		Query: billing.PriceMigrationListParams{}, Responses: []Reply{{200, billing.ListPage[billing.PriceMigration]{}}}, Errors: codes("invalid_cursor", "invalid_param", "invalid_query"), Handler: h(handlers.ListPriceMigrations), Service: (*service.Service).ListPriceMigrations},
	{Method: GET, Path: "/v1/price-migrations/{id}", Group: CatalogAdmin, Auth: AuthMerchant, Name: "GetPriceMigration", Level: LevelRead,
		Doc:       "GetPriceMigration reads one price migration with its moves counted.",
		Responses: []Reply{{200, billing.PriceMigration{}}}, Errors: codes("invalid_param", "resource_not_found"), Handler: h(handlers.GetPriceMigration), Service: (*service.Service).GetPriceMigration},
	{Method: POST, Path: "/v1/price-migrations/{id}/cancel", Group: CatalogAdmin, Auth: AuthMerchant, Name: "CancelPriceMigration", Level: LevelUpdate,
		Doc:       "CancelPriceMigration stops the migration's moves not yet applied or pushed.",
		Responses: []Reply{{200, billing.PriceMigrationCancel{}}}, Errors: codes("invalid_param", "resource_not_found"), Handler: h(handlers.CancelPriceMigration), Service: (*service.Service).CancelPriceMigration},
	{Method: POST, Path: "/v1/me/subscriptions/{id}/cancel", Group: Customer, Auth: AuthCustomer, Bucket: "subscriptions", MaxBodyBytes: bucketMaxBodyBytes, MappedAllowed: true, MappedSensitive: true,
		Request: handlers.CustomerCancelSubscriptionParams{}, Responses: []Reply{{200, billing.Subscription{}}}, Errors: codes("authentication_required", "cancel_unsupported_on_rail", "invalid_param", "payment_in_progress", "service_unavailable", "solana_rpc_unavailable", "solana_transaction_refused", "subscription_not_active", "resource_not_found"), Handler: h(handlers.CancelSubscription)},
	{Method: POST, Path: "/v1/me/subscriptions/{id}/resume", Group: Customer, Auth: AuthCustomer, Bucket: "subscriptions", MaxBodyBytes: bucketMaxBodyBytes, MappedAllowed: true, MappedSensitive: true,
		Responses: []Reply{{200, billing.Subscription{}}}, Errors: codes("authentication_required", "default_payment_method_required", "invalid_param", "payment_method_stale", "provider_writes_disabled", "service_unavailable", "solana_rpc_unavailable", "resource_not_found"), Handler: h(handlers.ResumeSubscription)},
	{Method: PUT, Path: "/v1/me/subscriptions/{id}/payment-method", Group: Customer, Auth: AuthCustomer, Bucket: "subscriptions", MaxBodyBytes: bucketMaxBodyBytes, MappedAllowed: true, MappedSensitive: true,
		Request: handlers.UpdateSubscriptionPaymentMethodBody{}, Responses: []Reply{{200, billing.Subscription{}}}, Errors: codes("authentication_required", "card_declined", "default_payment_method_required", "invalid_param", "payment_method_not_psp_vaulted", "payment_method_psp_mismatch", "payment_method_same_vault", "payment_method_stale", "payment_provider_rejected", "rebill_terms_committed", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.SetSubscriptionPaymentMethod)},
	{Method: GET, Path: "/v1/me/subscriptions", Group: Customer, Auth: AuthCustomer, MappedAllowed: true,
		Query: handlers.MySubscriptionListQuery{}, Responses: []Reply{{200, billing.ListPage[billing.Subscription]{}}}, Errors: codes("authentication_required", "invalid_cursor", "invalid_query"), Handler: h(handlers.GetMySubscriptions)},
	{Method: GET, Path: "/v1/me/subscriptions/{id}", Group: Customer, Auth: AuthCustomer, MappedAllowed: true,
		Responses: []Reply{{200, billing.Subscription{}}}, Errors: codes("authentication_required", "invalid_param", "resource_not_found"), Handler: h(handlers.GetSubscription)},
	{Method: POST, Path: "/v1/me/subscriptions/{id}/retry-now", Group: Customer, Auth: AuthCustomer, Bucket: "subscriptions", MaxBodyBytes: bucketMaxBodyBytes,
		Request: billing.RetrySubscriptionNowParams{}, Responses: []Reply{{200, billing.SubscriptionRetryNowResult{}}, {202, billing.SubscriptionRetryNowResult{}}}, Errors: codes("authentication_required", "card_attempts_blocked", "card_declined", "customer_action_required", "customer_payment_unsupported", "invalid_param", "invalid_payment_method", "payment_idempotency_conflict", "payment_in_progress", "payment_not_retryable", "payment_provider_rejected", "rebill_terms_committed", "resource_conflict", "resource_not_found", "service_unavailable", "subscription_item_cadence_mismatch"), Handler: h(handlers.RetryMySubscriptionNow)},
	{Method: POST, Path: "/v1/me/subscriptions/{id}/change", Group: Customer, Auth: AuthCustomer, IdempotencyKey: true, Bucket: "subscriptions", MaxBodyBytes: bucketMaxBodyBytes,
		Request: handlers.CustomerChangeSubscriptionParams{}, Responses: []Reply{{200, billing.SubscriptionChange{}}, {202, billing.SubscriptionChange{}}}, Errors: codes("entitlement_required", "authentication_required", "card_declined", "customer_action_required", "customer_email_required", "invalid_param", "payment_duplicate_refused", "payment_method_stale", "payment_provider_rejected", "price_change_currency_mismatch", "provider_writes_disabled", "quantity_not_allowed", "rebill_terms_committed", "resource_conflict", "resource_not_found", "scheduled_change_exists", "service_unavailable", "solana_rpc_unavailable", "solana_transaction_refused", "subscription_change_already_scheduled", "subscription_change_credit_exceeds_price", "subscription_change_cycle_unknown", "subscription_change_idempotency_conflict", "subscription_change_idempotency_key_required", "subscription_change_in_flight", "subscription_change_period_unknown", "subscription_change_provider_conflict", "subscription_change_refused", "subscription_change_renewal_due", "subscription_change_requires_linked_plan", "subscription_change_target_inactive", "subscription_change_unsupported_on_rail", "subscription_item_cadence_mismatch", "subscription_not_active"), Handler: h(handlers.ChangeSubscription)},
	{Method: POST, Path: "/v1/me/subscriptions/{id}/confirm", Group: Customer, Auth: AuthCustomer, Bucket: "subscriptions", MaxBodyBytes: bucketMaxBodyBytes,
		Responses: []Reply{{200, billing.SubscriptionChange{}}, {202, billing.SubscriptionChange{}}}, Errors: codes("authentication_required", "card_declined", "customer_session_required", "invalid_param", "payment_provider_rejected", "resource_conflict", "resource_not_found", "service_unavailable", "subscription_change_refused"), Handler: h(handlers.ConfirmSubscriptionChange)},
	{Method: GET, Path: "/v1/me/subscriptions/{id}/change/options", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.ListPage[billing.SubscriptionChangeOption]{}}}, Errors: codes("authentication_required", "invalid_param", "resource_conflict", "service_unavailable", "subscription_change_in_flight", "subscription_not_active", "resource_not_found"), Handler: h(handlers.SubscriptionChangeOptions)},
	{Method: POST, Path: "/v1/me/subscriptions/{id}/change/preview", Group: Customer, Auth: AuthCustomer, Bucket: "subscriptions", MaxBodyBytes: bucketMaxBodyBytes,
		Request: handlers.PreviewSubscriptionChangeParams{}, Responses: []Reply{{200, billing.SubscriptionChangePreview{}}}, Errors: codes("authentication_required", "card_declined", "customer_email_required", "invalid_param", "payment_method_stale", "payment_provider_rejected", "price_change_currency_mismatch", "quantity_not_allowed", "resource_conflict", "resource_not_found", "service_unavailable", "subscription_change_already_scheduled", "subscription_change_credit_exceeds_price", "subscription_change_cycle_unknown", "subscription_change_in_flight", "subscription_change_period_unknown", "subscription_change_provider_conflict", "subscription_change_renewal_due", "subscription_change_requires_linked_plan", "subscription_change_target_inactive", "subscription_change_unsupported_on_rail", "subscription_item_cadence_mismatch", "subscription_not_active"), Handler: h(handlers.PreviewSubscriptionChange)},
	{Method: GET, Path: "/v1/me/subscriptions/{id}/items", Group: Customer, Auth: AuthCustomer,
		Responses: []Reply{{200, billing.ListPage[billing.SubscriptionItem]{}}}, Errors: codes("authentication_required", "invalid_param", "resource_not_found", "service_unavailable"), Handler: h(handlers.ListMySubscriptionItems)},
	{Method: POST, Path: "/v1/me/subscriptions/{id}/items", Group: Customer, Auth: AuthCustomer, IdempotencyKey: true, Bucket: "subscriptions", MaxBodyBytes: bucketMaxBodyBytes,
		Request: billing.AddSubscriptionItemParams{}, Responses: []Reply{{200, billing.SubscriptionItemChange{}}, {202, billing.SubscriptionItemChange{}}}, Errors: customerSubscriptionItemErrors, Handler: h(handlers.AddMySubscriptionItem)},
	{Method: POST, Path: "/v1/me/subscriptions/{id}/items/preview", Group: Customer, Auth: AuthCustomer, Bucket: "subscriptions", MaxBodyBytes: bucketMaxBodyBytes,
		Request: billing.PreviewSubscriptionItemChangeParams{}, Responses: []Reply{{200, billing.SubscriptionItemChangePreview{}}}, Errors: customerSubscriptionItemErrors, Handler: h(handlers.PreviewMySubscriptionItemChange)},
	{Method: PATCH, Path: "/v1/me/subscriptions/{id}/items/{item_id}", Group: Customer, Auth: AuthCustomer, IdempotencyKey: true,
		Request: billing.UpdateSubscriptionItemParams{}, Responses: []Reply{{200, billing.SubscriptionItemChange{}}, {202, billing.SubscriptionItemChange{}}}, Errors: customerSubscriptionItemErrors, Handler: h(handlers.UpdateMySubscriptionItem)},
	{Method: DELETE, Path: "/v1/me/subscriptions/{id}/items/{item_id}", Group: Customer, Auth: AuthCustomer, IdempotencyKey: true, Bucket: "subscriptions", MaxBodyBytes: bucketMaxBodyBytes,
		Query: billing.RemoveSubscriptionItemParams{}, Responses: []Reply{{200, billing.SubscriptionItemChange{}}}, Errors: customerSubscriptionItemErrors, Handler: h(handlers.RemoveMySubscriptionItem)},
}
