package billing

import (
	"net/http"
	"sort"
)

// ErrorType is a refusal's category: ErrorDetails.Type.
type ErrorType string

// Error envelope types.
const (
	ErrorTypeInvalidRequest ErrorType = "invalid_request_error"
	ErrorTypeAuthentication ErrorType = "authentication_error"
	ErrorTypeAuthorization  ErrorType = "authorization_error"
	ErrorTypeCard           ErrorType = "card_error"
	ErrorTypeRateLimit      ErrorType = "rate_limit_error"
	ErrorTypeAPI            ErrorType = "api_error"
)

// ErrorCode is a wire error code: ErrorDetails.Code. Each one is registered
// (ErrorCodes) and has a constant; ErrorCodeFrom reads one from an error.
type ErrorCode string

// ErrorCodeInfo is a code's registration: the HTTP status and envelope type
// that always accompany it, and what it means. Codes are stable; messages are
// not.
type ErrorCodeInfo struct {
	Code    ErrorCode
	Status  int
	Type    ErrorType
	Meaning string
}

// Generic codes: what a refusal answers when nothing more specific applies.
const (
	CodeInvalidParam           ErrorCode = "invalid_param"
	CodeAuthenticationRequired ErrorCode = "authentication_required"
	CodeResourceAccessDenied   ErrorCode = "resource_access_denied"
	CodeResourceNotFound       ErrorCode = "resource_not_found"
	CodeResourceConflict       ErrorCode = "resource_conflict"
	CodePaymentFailed          ErrorCode = "payment_failed"
	CodeRateLimitExceeded      ErrorCode = "rate_limit_exceeded"
	CodeInternalError          ErrorCode = "internal_error"
	CodeServiceUnavailable     ErrorCode = "service_unavailable"
	// CodeProviderWritesDisabled: the merchant's write posture holds its
	// provider writes.
	CodeProviderWritesDisabled ErrorCode = "provider_writes_disabled"
	CodeIdempotencyKeyReused   ErrorCode = "idempotency_key_reused"
	CodeIdempotencyKeyInUse    ErrorCode = "idempotency_key_in_use"
	CodeInsufficientCredits    ErrorCode = "insufficient_credits"
	CodeInsufficientFunds      ErrorCode = "insufficient_funds"
	// CodeUsageNotPriced: a priced meter cannot price a usage event.
	CodeUsageNotPriced ErrorCode = "usage_not_priced"
	// CodeEventStoreRequired: the feature needs the event store, which the
	// deployment does not have (Deps.ClickHouse).
	CodeEventStoreRequired ErrorCode = "event_store_required"
	// Invoices.
	CodeAlreadyOwned                ErrorCode = "already_owned"
	CodeEntitlementRequired         ErrorCode = "entitlement_required"
	CodeLineUnavailable             ErrorCode = "line_unavailable"
	CodeQuantityNotAllowed          ErrorCode = "quantity_not_allowed"
	CodeTotalChanged                ErrorCode = "total_changed"
	CodeInvoiceNotPayable           ErrorCode = "invoice_not_payable"
	CodeInvoiceNotVoidable          ErrorCode = "invoice_not_voidable"
	CodeCheckoutSessionNotPayable   ErrorCode = "checkout_session_not_payable"
	CodeCheckoutSessionNotExpirable ErrorCode = "checkout_session_not_expirable"
	CodeCheckoutSessionNotDraft     ErrorCode = "checkout_session_not_draft"
	CodeCheckoutSessionNotEditable  ErrorCode = "checkout_session_not_editable"
	CodeInvoiceActionNotAllowed     ErrorCode = "invoice_action_not_allowed"
	CodePaymentOptionUnavailable    ErrorCode = "payment_option_unavailable"
	// Payments recorded outside OpenRails.
	CodePaymentExceedsDue       ErrorCode = "payment_exceeds_due"
	CodeInvoiceHasRecurringLine ErrorCode = "invoice_has_recurring_line"
	// Discounts and promo codes.
	CodeDiscountInvalid           ErrorCode = "discount_invalid"
	CodeDiscountExpired           ErrorCode = "discount_expired"
	CodeDiscountExhausted         ErrorCode = "discount_exhausted"
	CodeDiscountNotApplicable     ErrorCode = "discount_not_applicable"
	CodeDiscountCodeAlreadyExists ErrorCode = "discount_code_already_exists"
	// Credit notes and draft invoices.
	CodeCreditNoteExceedsInvoice ErrorCode = "credit_note_exceeds_invoice"
	CodeCreditNoteInvalid        ErrorCode = "credit_note_invalid"
	CodeInvoiceNotFinalized      ErrorCode = "invoice_not_finalized"
	// Tax calculation and manual tax rates.
	CodeTaxAddressRequired   ErrorCode = "tax_address_required"
	CodeTaxCalculationFailed ErrorCode = "tax_calculation_failed"
	CodeTaxRateConflict      ErrorCode = "tax_rate_conflict"
	// Customer saved addresses.
	CodeAddressNotFound      ErrorCode = "address_not_found"
	CodeAddressLimitExceeded ErrorCode = "address_limit_exceeded"
	// Shipping calculation and manual shipping rates.
	CodeShippingAddressRequired   ErrorCode = "shipping_address_required"
	CodeShippingOptionRequired    ErrorCode = "shipping_option_required"
	CodeShippingOptionUnavailable ErrorCode = "shipping_option_unavailable"
	CodeShippingNotConfigured     ErrorCode = "shipping_not_configured"
	CodeShippingCalculationFailed ErrorCode = "shipping_calculation_failed"
	CodeShippingRateConflict      ErrorCode = "shipping_rate_conflict"
	// Opt-in deployment-global network profiles ("Shop Pay" model).
	CodeNetworkCheckoutNotEnabled ErrorCode = "network_checkout_not_enabled"
	CodeNetworkProfileUnclaimed   ErrorCode = "network_profile_unclaimed"
	CodeNetworkProfileDeleting    ErrorCode = "network_profile_deleting"
	CodeNetworkTermsRequired      ErrorCode = "network_terms_required"
	CodeNetworkVaultUnavailable   ErrorCode = "network_vault_unavailable"
)

// Refusals of buying a product again while a canceled subscription to it is
// still paid; nothing is charged.
const (
	// CodeSubscriptionResumable: resume the canceled subscription instead.
	CodeSubscriptionResumable ErrorCode = "subscription_resumable"
	// CodeSubscriptionPaidThrough: buy again once its paid period ends.
	CodeSubscriptionPaidThrough ErrorCode = "subscription_paid_through"
)

// Scheduled changes and price migrations.
const (
	CodeScheduledChangeExists       ErrorCode = "scheduled_change_exists"
	CodePriceMigrationInProgress    ErrorCode = "price_migration_in_progress"
	CodePriceChangeCurrencyMismatch ErrorCode = "price_change_currency_mismatch"
	CodePriceChangeTargetArchived   ErrorCode = "price_change_target_archived"
)

// CodeCatalogBenefitOverlap: two recurring products would grant one
// entitlement outside a shared tier group.
const CodeCatalogBenefitOverlap ErrorCode = "catalog_benefit_overlap"

// CodeRevisionMismatch: an edit's expected_revision is not the object's
// current revision; metadata.revision is the current one.
const CodeRevisionMismatch ErrorCode = "revision_mismatch"

// Consumption codes.
const (
	// CodeMeterPriced: a metered price prices the meter, so its usage is
	// reported through a Gate, not consumed.
	CodeMeterPriced ErrorCode = "meter_priced"
	// CodeAllowanceNotGranted: the customer holds no metered entitlement on
	// the allowance's meter.
	CodeAllowanceNotGranted ErrorCode = "allowance_not_granted"
)

// Usage stream codes.
const (
	// CodeUsageExpired: an event a gate's stream resends that it could first
	// have sent longer ago than the event store keeps raw usage, or one the
	// events route takes dated that long ago with no copy found: an earlier
	// copy may have been stored and dropped since, so it is refused, not
	// billed.
	CodeUsageExpired ErrorCode = "usage_expired"
	// CodeUsageValueMissing: a usage event lacks the property a sum meter
	// that counts it reads as its value (its value_property, by default
	// value): it is refused, never counted as zero.
	CodeUsageValueMissing ErrorCode = "usage_value_missing"
	// CodeUsageEventNotFound: no active raw usage event matches (source, id)
	// within raw event retention.
	CodeUsageEventNotFound ErrorCode = "usage_event_not_found"
	// CodeUsageEventVoided: the usage event was already voided and cannot be
	// amended or voided again.
	CodeUsageEventVoided ErrorCode = "usage_event_voided"
	// CodeUsagePeriodClosed: an issued usage invoice already covers the
	// event's pricing period or timestamp; closed periods are immutable.
	CodeUsagePeriodClosed ErrorCode = "usage_period_closed"
	// CodeUsageAlreadyPosted: a void or downward amendment would reduce a
	// meter cell below the quantity or stated amount already posted to the
	// billing ledger.
	CodeUsageAlreadyPosted ErrorCode = "usage_already_posted"
	// CodeUsageBackfillNotFound: no usage backfill job matches the id.
	CodeUsageBackfillNotFound ErrorCode = "usage_backfill_not_found"
)

// CodePSPProbeLimited: the provider refused this login twice within the hour,
// or it is being checked, and the provider locks out repeated failed logins;
// it is not asked again before Retry-After.
const CodePSPProbeLimited ErrorCode = "psp_probe_limited"

// CodeProductInUse: a record refers to the product or one of its prices (a
// purchase, subscription, grant, access, pay URL, migration, provider write,
// or PSP link), so it is never deleted; archive it instead.
const CodeProductInUse ErrorCode = "product_in_use"

// Request-shape codes: the request never reached its operation.
const (
	// CodeUnknownField: the JSON body names a field the route does not
	// accept; param is the field.
	CodeUnknownField ErrorCode = "unknown_field"
	// CodeInvalidQuery: a query parameter is malformed or out of range;
	// param is the parameter.
	CodeInvalidQuery ErrorCode = "invalid_query"
	// CodeTooManyBuckets: a series' window at its interval holds more
	// buckets than it answers; param is interval.
	CodeTooManyBuckets ErrorCode = "too_many_buckets"
	// CodeUsageEventsExpired: a read by invoker reaches before the raw
	// usage events kept (Config.ClickHouse.EventsKeptDays); param is the
	// window's start.
	CodeUsageEventsExpired ErrorCode = "usage_events_expired"
	// CodeInvalidCursor: the list cursor is not one this list issued.
	CodeInvalidCursor        ErrorCode = "invalid_cursor"
	CodeUnsupportedMediaType ErrorCode = "unsupported_media_type"
	CodeRouteNotFound        ErrorCode = "route_not_found"
	CodeMethodNotAllowed     ErrorCode = "method_not_allowed"
	// CodeMerchantMismatch: the credential's merchant differs from the
	// request's expected merchant; no operation was executed.
	CodeMerchantMismatch ErrorCode = "merchant_mismatch"
)

// Authentication and authorization codes: why a credential was refused.
const (
	CodeCredentialExpired                    ErrorCode = "credential_expired"
	CodeCredentialRevoked                    ErrorCode = "credential_revoked"
	CodeServiceCredentialCustomerScopeDenied ErrorCode = "service_credential_customer_scope_denied"
	CodeHostPrincipalInvalid                 ErrorCode = "host_principal_invalid"
	CodePermissionRequired                   ErrorCode = "permission_required"
	CodeMerchantUnresolved                   ErrorCode = "merchant_unresolved"
	CodeCustomerIssuerMismatch               ErrorCode = "customer_issuer_mismatch"
	CodeInvokerScopedPrincipal               ErrorCode = "invoker_scoped_principal"
	CodeApplicationRequired                  ErrorCode = "application_required"
	CodeStepUpRequired                       ErrorCode = "step_up_required"
	CodeStepUpUnavailable                    ErrorCode = "step_up_unavailable"
	CodeAuthenticationUnavailable            ErrorCode = "authentication_unavailable"
	CodeAuthorizationUnavailable             ErrorCode = "authorization_unavailable"
	CodeCustomerSessionRequired              ErrorCode = "customer_session_required"
)

// Request transport codes.
const (
	CodeDatabaseBusy           ErrorCode = "database_busy"
	CodeIdempotencyKeyRequired ErrorCode = "idempotency_key_required"
	CodeCSRFOriginDenied       ErrorCode = "csrf_origin_denied"
	CodeCaptchaRequired        ErrorCode = "captcha_required"
	CodeCaptchaInvalid         ErrorCode = "captcha_invalid"
	CodeCardRequiresHTTPS      ErrorCode = "card_requires_https"
	CodeDirectCardNotEnabled   ErrorCode = "direct_card_not_enabled"
)

// Payment and payment-method codes.
const (
	CodePaymentMethodNotPSPVaulted     ErrorCode = "payment_method_not_psp_vaulted"
	CodePaymentMethodNotUsable         ErrorCode = "payment_method_not_usable"
	CodePaymentMethodDeleteUnsupported ErrorCode = "payment_method_delete_unsupported"
	CodePaymentMethodDeleteFailed      ErrorCode = "payment_method_delete_failed"
	CodePaymentMethodUpdateUnsupported ErrorCode = "payment_method_update_unsupported"
	CodePaymentMethodUpdateFailed      ErrorCode = "payment_method_update_failed"
	CodeProviderOutcomeUnknown         ErrorCode = "provider_outcome_unknown"
	CodeCardNotSaved                   ErrorCode = "card_not_saved"
	CodeCardAttemptsBlocked            ErrorCode = "card_attempts_blocked"
	CodeCardVaultCaptureUnavailable    ErrorCode = "card_vault_capture_unavailable"
	CodeCustomerPaymentUnsupported     ErrorCode = "customer_payment_unsupported"
	CodeInvalidPaymentMethod           ErrorCode = "invalid_payment_method"
	CodePaymentIdempotencyConflict     ErrorCode = "payment_idempotency_conflict"
	CodePaymentInProgress              ErrorCode = "payment_in_progress"
	CodePaymentNotRetryable            ErrorCode = "payment_not_retryable"
	CodeRefundRailUnavailable          ErrorCode = "refund_rail_unavailable"
	CodeRefundUnsupported              ErrorCode = "refund_unsupported"
	CodePaymentNotRefundable           ErrorCode = "payment_not_refundable"
	CodeRefundFailed                   ErrorCode = "refund_failed"
)

// Pay URL codes.
const (
	CodePayURLNotFound          ErrorCode = "pay_url_not_found"
	CodePayURLExpired           ErrorCode = "pay_url_expired"
	CodePayURLUnavailable       ErrorCode = "pay_url_unavailable"
	CodePayURLAttemptsExhausted ErrorCode = "pay_url_attempts_exhausted"
	CodeEmbedOriginsRequired    ErrorCode = "embed_origins_required"
)

// Subscription codes.
const (
	CodeSubscriptionNotActive                  ErrorCode = "subscription_not_active"
	CodeCancelUnsupportedOnRail                ErrorCode = "cancel_unsupported_on_rail"
	CodeRebillTermsCommitted                   ErrorCode = "rebill_terms_committed"
	CodeCustomerEmailRequired                  ErrorCode = "customer_email_required"
	CodeSolanaTransactionRefused               ErrorCode = "solana_transaction_refused"
	CodeSolanaRPCUnavailable                   ErrorCode = "solana_rpc_unavailable"
	CodeSubscriptionItemNotFound               ErrorCode = "subscription_item_not_found"
	CodeSubscriptionMultiItemUnsupportedOnRail ErrorCode = "subscription_multi_item_unsupported_on_rail"
	CodeSubscriptionItemCadenceMismatch        ErrorCode = "subscription_item_cadence_mismatch"
	CodeSubscriptionItemCannotRemovePrimary    ErrorCode = "subscription_item_cannot_remove_primary"
	CodeSubscriptionItemLimitExceeded          ErrorCode = "subscription_item_limit_exceeded"
	CodeSubscriptionItemCreditUnsupported      ErrorCode = "subscription_item_credit_unsupported"
)

// Credit and customer codes.
const (
	CodeCurrencyUnsupported            ErrorCode = "currency_unsupported"
	CodeMerchantUnitUnsupported        ErrorCode = "merchant_unit_unsupported"
	CodeInvalidSettlementStatusRequest ErrorCode = "invalid_settlement_status_request"
	CodeCustomerKeyTaken               ErrorCode = "customer_key_taken"
	CodeInvalidCustomerID              ErrorCode = "invalid_customer_id"
)

// Catalog and metering codes.
const (
	CodePriceKeyCadenceConflict   ErrorCode = "price_key_cadence_conflict"
	CodePriceNotSellable          ErrorCode = "price_not_sellable"
	CodeProviderPriceUnreadable   ErrorCode = "provider_price_unreadable"
	CodeProductTierGroupConflict  ErrorCode = "product_tier_group_conflict"
	CodeProductTierGroupInUse     ErrorCode = "product_tier_group_in_use"
	CodeCatalogRevisionConflict   ErrorCode = "catalog_revision_conflict"
	CodeCatalogManagedByFile      ErrorCode = "catalog_managed_by_file"
	CodeCatalogManagedByDashboard ErrorCode = "catalog_managed_by_dashboard"
	CodeCatalogApplyFailed        ErrorCode = "catalog_apply_failed"
	CodeUsageMeterInvalid         ErrorCode = "usage_meter_invalid"
	CodeMeterInUse                ErrorCode = "meter_in_use"
	CodeMeterPriceConflict        ErrorCode = "meter_price_conflict"
	CodeMeteredPriceOverlap       ErrorCode = "metered_price_overlap"
	CodePurchaseReviewResolved    ErrorCode = "purchase_review_resolved"
)

// Incident, merchant configuration and PSP codes.
const (
	CodeIncidentNotActionable ErrorCode = "incident_not_actionable"
	// CodePersonRequired: only a person acting in person, or the in-process
	// host, takes this action; an API key or service token does not.
	CodePersonRequired           ErrorCode = "person_required"
	CodeIncidentActionFailed     ErrorCode = "incident_action_failed"
	CodePSPExists                ErrorCode = "psp_exists"
	CodePSPKeyTaken              ErrorCode = "psp_key_taken"
	CodePSPCredentialsRejected   ErrorCode = "psp_credentials_rejected"
	CodePSPEnvironmentRefused    ErrorCode = "psp_environment_refused"
	CodePSPLastActive            ErrorCode = "psp_last_active"
	CodePSPClaimRequiresProof    ErrorCode = "psp_claim_requires_proof"
	CodeInvalidPSPReference      ErrorCode = "invalid_psp_reference"
	CodeMerchantConfigReadOnly   ErrorCode = "merchant_config_read_only"
	CodeConfigFieldLocked        ErrorCode = "config_field_locked"
	CodeDeploymentConfigReadOnly ErrorCode = "deployment_config_read_only"
	CodePlatformVaultUnavailable ErrorCode = "platform_vault_unavailable"
	CodePlatformVaultMixedClass  ErrorCode = "platform_vault_mixed_class"
	CodeWebhookAccountMismatch   ErrorCode = "webhook_account_mismatch"
	CodeMetricsQueryInvalid      ErrorCode = "metrics_query_invalid"
	CodeDashboardInvalid         ErrorCode = "dashboard_invalid"
)

// Billing import and archive codes.
const (
	CodeAsOfRequired                   ErrorCode = "as_of_required"
	CodeBillingArchiveUnavailable      ErrorCode = "billing_archive_unavailable"
	CodeBillingArchiveInvalidArtifact  ErrorCode = "billing_archive_invalid_artifact"
	CodeBillingArchiveMerchantMismatch ErrorCode = "billing_archive_merchant_mismatch"
	CodeBillingArchiveNotEmpty         ErrorCode = "billing_archive_not_empty"
	CodeBillingArchiveUnsupportedState ErrorCode = "billing_archive_unsupported_state"
	CodeBillingArchivePlatformCards    ErrorCode = "billing_archive_platform_cards"
	CodeBillingArchiveIntegrity        ErrorCode = "billing_archive_integrity"
)

const (
	invalid = ErrorTypeInvalidRequest
	authn   = ErrorTypeAuthentication
	authz   = ErrorTypeAuthorization
	card    = ErrorTypeCard
	limit   = ErrorTypeRateLimit
	fault   = ErrorTypeAPI
)

// errorCodes is the registry: every code the HTTP API answers. A code has one
// status and one type; add a code here before a handler or service names it.
var errorCodes = []ErrorCodeInfo{
	// Generic.
	{CodeInvalidParam, 400, invalid, "The request is malformed or a parameter is invalid; param names the parameter when known."},
	{CodeAuthenticationRequired, 401, authn, "No valid credential was presented."},
	{CodeResourceAccessDenied, 403, authz, "The credential may not access this resource."},
	{CodeResourceNotFound, 404, invalid, "The addressed resource does not exist in this merchant; param names the missing resource or parameter."},
	{CodeResourceConflict, 409, invalid, "The request conflicts with the resource's current state."},
	{CodePaymentFailed, 402, card, "The payment was not made."},
	{CodeRateLimitExceeded, 429, limit, "Too many requests; Retry-After says when to try again."},
	{CodeInternalError, 500, fault, "OpenRails failed; request_id identifies the failure in its logs."},
	{CodeServiceUnavailable, 503, fault, "A dependency is temporarily unavailable; retry."},
	{CodeProviderWritesDisabled, 503, fault, "Provider writes are off for the merchant, so it takes no payment; staff find why in the merchant's write posture."},
	{CodeIdempotencyKeyReused, 422, invalid, "The idempotency key already committed with different terms."},
	{CodeIdempotencyKeyInUse, 409, invalid, "The request first sent with this Idempotency-Key is still running; retry once it finishes."},
	{CodeInsufficientCredits, 402, invalid, "The customer's credit balance does not cover the operation."},
	{CodeInsufficientFunds, 402, card, "The payment instrument lacks funds."},
	{CodeDatabaseBusy, 503, fault, "No database connection is available; retry shortly."},

	// Request shape and transport.
	{CodeUnknownField, 400, invalid, "The JSON body names a field the route does not accept; param is the field."},
	{CodeInvalidQuery, 400, invalid, "A query parameter is malformed or out of range; param is the parameter."},
	{CodeTooManyBuckets, 400, invalid, "The window at the interval holds more buckets than a series answers (a usage series: 1,000); shorten the window or widen the interval. param is interval."},
	{CodeUsageEventsExpired, 400, invalid, "Usage by invoker reads raw usage events, kept as long as the deployment keeps them (7 days by default); the window starts before them. History by event type and meter reaches back further. param is the window's start."},
	{CodeInvalidCursor, 400, invalid, "The cursor is not one this list issued."},
	{CodeEventCursorExpired, 410, invalid, "The event cursor is no longer retained; resynchronize current state."},
	{CodeInvalidRequestBody, 400, invalid, "The request body could not be read or is not one JSON value."},
	{CodeRequestBodyTooLarge, 413, invalid, "The request body exceeds the deployment's cap."},
	{CodeUnsupportedMediaType, 415, invalid, "The request body is not application/json."},
	{CodeRouteNotFound, 404, invalid, "No route matches the path."},
	{CodeMethodNotAllowed, 405, invalid, "The path exists but not for this method; Allow lists its methods."},
	{CodeMerchantMismatch, 412, invalid, "The credential is bound to a different merchant than OpenRails-Expected-Merchant; the operation was not executed."},
	{CodeIdempotencyKeyRequired, 400, invalid, "The operation needs an idempotency key: the Idempotency-Key header, or the idempotency_key query parameter of a read that takes one."},
	{CodeCSRFOriginDenied, 403, authz, "A cookie-authenticated request came from an origin that is not allowed."},
	{CodeCaptchaRequired, 403, invalid, "The caller must solve a captcha and resend with its token."},
	{CodeCaptchaInvalid, 403, invalid, "The captcha token was rejected."},
	{CodeCardRequiresHTTPS, 400, invalid, "Card data is accepted only over HTTPS."},
	{CodeDirectCardNotEnabled, 403, invalid, "Direct card pass-through is disabled; configure pci_compliance: saq_d on the deployment or tokenize the card in the browser."},

	// Authentication.
	{CodeCredentialExpired, 401, authn, "The credential has expired."},
	{CodeCredentialRevoked, 401, authn, "The credential or its session was revoked."},
	{CodeHostPrincipalInvalid, 401, authn, "The in-process host principal is bound to no merchant, or names an invalid invoker."},
	{CodeAuthenticationUnavailable, 503, fault, "The credential could not be verified right now; retry."},
	{CodeStepUpRequired, 401, authn, "The operation needs a recent sign-in (RFC 9470: WWW-Authenticate insufficient_user_authentication with max_age); metadata carries the provider's challenge."},

	// Authorization.
	{CodePermissionRequired, 403, authz, "The credential lacks the permission the route requires."},
	{CodeMerchantUnresolved, 403, authz, "The credential is bound to no merchant here."},
	{CodeCustomerIssuerMismatch, 403, authz, "The customer belongs to another issuer's user with the same subject."},
	{CodeServiceCredentialCustomerScopeDenied, 403, authz, "The service credential may not act for this customer."},
	{CodeInvokerScopedPrincipal, 403, authz, "An invoker-scoped credential spends a customer's balance but may not manage the account."},
	{CodeApplicationRequired, 403, authz, "The route is your backend's: it takes an application's credential, never a person's."},
	{CodePersonRequired, 403, authz, "Only a person signed in, or the embedding host in process, may take this action; an API key or service token may not."},
	{CodeStepUpUnavailable, 403, authz, "The operation needs a recent sign-in and this credential cannot prove one."},
	{CodeAuthorizationUnavailable, 503, fault, "Permissions could not be checked right now; retry."},
	{CodeCustomerActionRequired, 403, authz, "Only the customer may take this action, through their own step."},
	{CodeCustomerSessionRequired, 403, authz, "The operation needs the customer's interactive session."},

	// Payments and payment methods.
	{CodeCardDeclined, 402, card, "The provider declined the card; metadata.decline_reason says why."},
	{CodePaymentMethodStale, 402, card, "The saved payment method can no longer be charged; collect the card again."},
	{CodePaymentProviderRejected, 502, fault, "The provider refused to process the charge for a gateway or account reason."},
	{CodePaymentMethodRequired, 400, invalid, "The charge names neither a saved payment method nor a new card token."},
	{CodePaymentDuplicateRefused, 409, invalid, "The provider refused an identical charge it had just made; retry after its duplicate window."},
	{CodePaymentMethodSameVault, 409, invalid, "The card is in the provider vault the subscription already bills."},
	{CodePaymentMethodPSPMismatch, 409, invalid, "The payment method is vaulted by another PSP than the subscription's."},
	{CodePaymentMethodNotPSPVaulted, 409, invalid, "The payment method is not held in the provider vault."},
	{CodePaymentMethodNotUsable, 409, invalid, "The payment method cannot be charged in its current state."},
	{CodePaymentMethodDeleteUnsupported, 400, invalid, "This payment method cannot be deleted through OpenRails."},
	{CodePaymentMethodDeleteFailed, 502, fault, "The provider could not delete the payment method."},
	{CodePaymentMethodUpdateUnsupported, 400, invalid, "This payment method cannot be updated through OpenRails."},
	{CodePaymentMethodUpdateFailed, 502, fault, "The provider could not update the payment method."},
	{CodeProviderOutcomeUnknown, 409, fault, "The provider did not confirm the outcome; read the resource before retrying."},
	{CodeCardNotSaved, 409, fault, "The card was not saved; enter it again."},
	{CodeCardAttemptsBlocked, 429, limit, "Too many declined card attempts; try again later."},
	{CodeBillingDetailsRequired, 400, invalid, "A billing detail the merchant's checkout.billing_fields require of a new card is missing; param names it."},
	{CodeCardVaultCaptureUnavailable, 503, fault, "The card vault cannot capture cards right now."},
	{CodeCustomerPaymentUnsupported, 400, invalid, "Customer-present payment is unsupported for this rail or method."},
	{CodeInvalidPaymentMethod, 400, invalid, "The payment method is not eligible for this operation."},
	{CodePaymentIdempotencyConflict, 409, invalid, "The idempotency key belongs to another payment request."},
	{CodePaymentInProgress, 409, invalid, "A payment is already unresolved; read the resource before retrying."},
	{CodePaymentNotRetryable, 409, invalid, "The resource is not payable now."},
	{CodeRefundRailUnavailable, 409, invalid, "The payment's rail cannot accept a refund right now."},
	{CodeRefundUnsupported, 400, invalid, "The payment's rail cannot refund it automatically."},
	{CodePaymentNotRefundable, 400, invalid, "The payment is not a completed rail charge, or the amount exceeds what remains refundable."},
	{CodeRefundFailed, 502, fault, "The provider refused the refund."},

	// Pay URLs.
	{CodePayURLNotFound, 404, invalid, "The pay URL is unknown or no longer valid."},
	{CodePayURLExpired, 410, invalid, "The pay URL expired; the merchant creates a new invoice."},
	{CodePayURLUnavailable, 400, invalid, "This deployment serves no checkout origin, or the invoice cannot take a pay URL."},
	{CodePayURLAttemptsExhausted, 409, invalid, "The pay URL took its most card attempts; the merchant creates a new invoice."},
	{CodeEmbedOriginsRequired, 400, invalid, "An embedded pay URL needs the origins that may frame it: the merchant's settings checkout.embed_origins."},

	// Invoices.
	{CodeAlreadyOwned, 409, invalid, "The customer already holds what a line buys; metadata.owned_by names the holder and metadata.hint says change or resume."},
	{CodeEntitlementRequired, 403, invalid, "A line's product sells only to customers who already hold its required entitlements; param names the line and metadata.missing the keys the customer lacks."},
	{CodeLineUnavailable, 422, invalid, "A line cannot be bought; param names it and metadata.code says why."},
	{CodeQuantityNotAllowed, 422, invalid, "A quantity was sent for a price that is not sold per seat."},
	{CodeTotalChanged, 409, invalid, "The total changed. Preview it again."},
	{CodeInvoiceNotPayable, 409, invalid, "The invoice takes no payment: it is paid or void."},
	{CodeInvoiceNotVoidable, 409, invalid, "An open merchant invoice can be voided while its payment is idle or awaiting the customer."},
	{CodeCheckoutSessionNotPayable, 409, invalid, "The checkout is complete or expired, or a draft, which is paid once frozen."},
	{CodeCheckoutSessionNotExpirable, 409, invalid, "The checkout is complete or a draft (deleted, not expired), or its payment is processing."},
	{CodeCheckoutSessionNotDraft, 409, invalid, "The checkout session is no longer a draft: it froze when its customer started to pay."},
	{CodeCheckoutSessionNotEditable, 409, invalid, "The checkout session can no longer be edited in its current state."},
	{CodeInvoiceActionNotAllowed, 409, invalid, "The invoice's origin or status does not allow this action."},
	{CodePaymentOptionUnavailable, 422, invalid, "No PSP that can take the invoice's lines accepts this payment."},
	{CodeInvoiceHasRecurringLine, 409, invalid, "An invoice with a recurring line is paid by the customer, whose card its renewals charge; it cannot be recorded as paid."},
	{CodePaymentExceedsDue, 409, invalid, "A recorded payment must equal the invoice's total."},

	// Subscriptions and tier changes.
	{CodeCatalogBenefitOverlap, 409, invalid, "Two recurring products would grant one entitlement outside a shared tier group; put them in one tier group."},
	{CodeSubscriptionNotActive, 409, invalid, "The subscription is not active."},
	{CodeCancelUnsupportedOnRail, 400, invalid, "This rail has no cancel operation."},
	{CodeSubscriptionResumable, 409, invalid, "A canceled subscription to this product is still paid and can be resumed; resume it instead of buying again."},
	{CodeSubscriptionPaidThrough, 409, invalid, "A canceled subscription to this product is still paid; buy again once its paid period ends."},
	{CodeRebillTermsCommitted, 409, invalid, "An accepted recurring payment owns the pending price terms."},
	{CodeSubscriptionChangeInFlight, 409, invalid, "Another unresolved change owns the subscription: read it back with its Idempotency-Key, or confirm it."},
	{CodeSubscriptionChangeRefused, 409, invalid, "The change was refused and not executed."},
	{CodeSubscriptionChangeIdempotencyConflict, 409, invalid, "The Idempotency-Key already names a different change."},
	{CodeSubscriptionChangeIdempotencyKeyRequired, 400, invalid, "A subscription change needs an Idempotency-Key."},
	{CodeSubscriptionChangeCycleUnknown, 422, invalid, "The target price has no positive billing cycle."},
	{CodeSubscriptionChangePeriodUnknown, 422, invalid, "The subscription has no valid current period."},
	{CodeSubscriptionChangeCreditExceedsPrice, 409, invalid, "The current plan's unused value exceeds the target price; change at period end."},
	{CodeSubscriptionChangeRenewalDue, 409, invalid, "The current period ended or its renewal is unresolved; the renewal settles first."},
	{CodeSubscriptionChangeAlreadyScheduled, 409, invalid, "A different period-end change is already scheduled."},
	{CodeSubscriptionChangeCadenceUnsupported, 409, invalid, "A provider-billed subscription can change only to a price of the same cadence."},
	{CodeSubscriptionChangeRequiresLinkedPlan, 409, invalid, "The target price has no plan on the subscription's PSP that this change can use."},
	{CodeSubscriptionChangeTargetInactive, 422, invalid, "The target price or its product is archived."},
	{CodeSubscriptionChangeUnsupportedOnRail, 400, invalid, "The subscription's rail cannot make this change."},
	{CodeSubscriptionChangeProviderConflict, 409, invalid, "The provider's copy of the subscription is missing or differs; reconcile it first."},
	{CodeStoredCredentialRequired, 409, invalid, "The card has no active agreement for a merchant-initiated charge; the customer makes this change."},
	{CodeCustomerEmailRequired, 400, invalid, "The rail needs the customer's verified email and username."},
	{CodeSolanaTransactionRefused, 400, invalid, "The wallet transaction could not be prepared or confirmed; the message says why."},
	{CodeSolanaRPCUnavailable, 502, fault, "The Solana RPC endpoints did not answer; retry."},
	{CodeScheduledChangeExists, 409, invalid, "The subscription already has a scheduled change."},
	{CodePriceMigrationInProgress, 409, invalid, "A live price migration already moves these prices' subscribers; cancel it first."},
	{CodePriceChangeCurrencyMismatch, 422, invalid, "The target price must be in the subscription's currency."},
	{CodePriceChangeTargetArchived, 422, invalid, "The target price is archived."},
	{CodeSubscriptionItemNotFound, 404, invalid, "The addressed subscription item does not exist on this subscription."},
	{CodeSubscriptionMultiItemUnsupportedOnRail, 409, invalid, "This subscription's rail or collection policy does not support multi-item mutations."},
	{CodeSubscriptionItemCadenceMismatch, 409, invalid, "The item's billing cadence must match the subscription's primary item."},
	{CodeSubscriptionItemCannotRemovePrimary, 409, invalid, "The subscription's primary item cannot be removed; cancel the subscription or change its base plan instead."},
	{CodeSubscriptionItemLimitExceeded, 409, invalid, "The subscription has reached the maximum number of live recurring items."},
	{CodeSubscriptionItemCreditUnsupported, 409, invalid, "Credit-granting products cannot be added or updated as subscription add-on items."},

	// Collection.
	{CodeDefaultPaymentMethodRequired, 400, invalid, "The customer has no default card."},
	{CodeDefaultPaymentMethodInvalid, 400, invalid, "The card cannot be the customer's default."},

	// Credits and admission.
	{CodeCurrencyUnsupported, 400, invalid, "The currency is not in OpenRails' registry."},
	{CodeMerchantUnitUnsupported, 400, invalid, "The currency is one of the merchant's own units, which the operation does not take: it takes a currency from OpenRails' registry."},
	{CodeInvalidSettlementStatusRequest, 400, invalid, "A settlement status read needs a customer and a price."},

	// Customers.
	{CodeCustomerKeyTaken, 409, invalid, "Another customer of the merchant holds the key."},
	{CodeInvalidCustomerID, 400, invalid, "The customer id is missing or malformed."},

	// Catalog and metering.
	{CodeProductInUse, 409, invalid, "Records refer to the product; archive it instead."},
	{CodePriceKeyCadenceConflict, 409, invalid, "The product's default price key is held by a price on another cadence."},
	{CodePriceNotSellable, 400, invalid, "None of the price's methods can sell it."},
	{CodeProviderPriceUnreadable, 502, fault, "The provider did not answer for its prices or a price's terms; retry."},
	{CodeProductTierGroupConflict, 409, invalid, "A customer holds live subscriptions to more than one product of the tier group."},
	{CodeProductTierGroupInUse, 409, invalid, "The tier group cannot change while a subscription has a plan change in flight."},
	{CodeRevisionMismatch, 409, invalid, "The object changed since the revision the edit expected; metadata.revision is the current one."},
	{CodeCatalogRevisionConflict, 409, invalid, "The catalog changed during the application; retry."},
	{CodeCatalogManagedByFile, 409, invalid, "The merchant's catalog comes from a file: change the file and apply it, or switch its catalog source to dashboard."},
	{CodeCatalogManagedByDashboard, 409, invalid, "The merchant's catalog is edited in the dashboard: edit it there, or switch its catalog source to file."},
	{CodeCatalogApplyFailed, 422, invalid, "Objects of the catalog document did not apply; the rest did. catalog_receipt names them in failed."},
	{CodeUsageMeterInvalid, 400, invalid, "The meter definition is invalid."},
	{CodeEventStoreRequired, 409, invalid, "The deployment has no event store (ClickHouse): usage reporting, the gate, metered prices, spend windows and usage history are off."},
	{CodeUsageNotPriced, 422, invalid, "A priced meter cannot price the usage (no matrix cell for its value, no metered price in its currency, or a meter only plans the customer does not hold price); param names the field."},
	{CodeMeterInUse, 409, invalid, "The meter is referenced and cannot change this way."},
	{CodeMeterPriceConflict, 409, invalid, "The meter and its metered price disagree."},
	{CodeMeteredPriceOverlap, 409, invalid, "A customer could hold two metered prices on one meter: plans that price a meter share one tier group at distinct tier ranks, and one product outside any tier group may price it."},
	{CodeMeterPriced, 409, invalid, "A metered price prices the meter: report its usage through a Gate."},
	{CodeAllowanceNotGranted, 409, invalid, "The customer holds no metered entitlement on the allowance's meter."},
	{CodeUsageExpired, 422, invalid, "The event could first have been sent longer ago than the event store keeps raw usage, less a day: a gate's resend, or an event dated that long ago on the events route. It is refused and not billed."},
	{CodeUsageValueMissing, 422, invalid, "The usage event lacks the property its sum meter reads as its value (value_property, by default value)."},
	{CodeUsageEventNotFound, 404, invalid, "No stored usage event matches the id and source within raw event retention."},
	{CodeUsageEventVoided, 409, invalid, "The usage event was already voided and cannot be amended or voided again."},
	{CodeUsagePeriodClosed, 409, invalid, "An issued usage invoice already closes the period covering this event; closed periods cannot be mutated."},
	{CodeUsageAlreadyPosted, 409, invalid, "The correction would reduce a meter cell below the quantity or stated amount already posted to the ledger."},
	{CodeUsageBackfillNotFound, 404, invalid, "No usage backfill job matches the id."},
	{CodePurchaseReviewResolved, 409, invalid, "The purchase review was already resolved."},

	// Incidents.
	{CodeIncidentNotActionable, 422, invalid, "The incident's type offers no such action, its item names nothing the action can act on, it holds kept provider facts that only fixing their cause places (dismiss one with why), or it holds work that its cause clearing releases."},
	{CodeIncidentActionFailed, 502, fault, "Running the incident's action failed; the incident stays open with the error as its reason."},
	{CodeExpectedCountMismatch, 409, invalid, "A release or discard of every operation a hold holds found another number held than its expect; it acted on none. Read the incident again."},
	{CodeIncidentFactsMoved, 409, invalid, "Re-checked before it ran, the incident's facts no longer hold (a charge already refunded or disputed at the PSP, a schedule already stopped, a subscription live again); nothing was sent. The incident resolves as its next read finds it."},

	// Merchant configuration and PSPs.
	{CodePSPImportInProgress, 409, invalid, "Another import of the PSP is pulling or applying; wait for it to finish."},
	{CodePSPExists, 409, invalid, "The account is already a PSP, of this merchant or another; update it instead."},
	{CodePSPKeyTaken, 409, invalid, "Another live PSP holds the key."},
	{CodePSPCredentialsRejected, 400, invalid, "The provider rejected the credentials, or answered that they are not in the PSP's declared environment."},
	{CodePSPEnvironmentRefused, 409, invalid, "A live PSP is refused where the deployment wires fake providers."},
	{CodePSPLastActive, 409, invalid, "The PSP is the last active one on its rail; pass allow_last to archive it."},
	{CodePSPClaimRequiresProof, 403, authz, "Claiming a provider account needs credentials that prove control of it."},
	{CodePSPProbeLimited, 429, limit, "The provider refused this login twice within the hour, or it is being checked, and it locks out repeated failed logins; Retry-After says when it may be checked again."},
	{CodeInvalidPSPReference, 400, invalid, "The PSP reference is invalid."},
	{CodeMerchantConfigReadOnly, 409, invalid, "The merchant's configuration is read from a file; change the file."},
	{CodeConfigFieldLocked, 409, invalid, "One or more requested deployment configuration fields are locked by a higher-precedence source (config file, secret file, or environment variable); metadata.locked_fields lists them."},
	{CodeDeploymentConfigReadOnly, 405, invalid, "Deployment configuration is read-only because Vault KV v2 is not configured for this deployment."},
	{CodePlatformVaultUnavailable, 409, invalid, "The deployment has no hosted vault for its posture, or this merchant's identity in it names another vault tenant; store the PSP's cards in its own vault or a declared card vault."},
	{CodePlatformVaultMixedClass, 409, invalid, "PSPs storing cards in the hosted vault mix live and test; the merchant's hosted vault holds one money class."},
	{CodeWebhookAccountMismatch, 400, invalid, "The webhook's account does not match its payload."},
	{CodeMetricsQueryInvalid, 400, invalid, "The metrics query is invalid; metadata.errors lists why."},
	{CodeDashboardInvalid, 400, invalid, "The dashboard is invalid; metadata.errors lists why."},

	// Billing import and archive.
	{CodeAsOfRequired, 400, invalid, "The import needs as_of, its RFC 3339 evidence horizon."},
	{CodeBillingArchiveUnavailable, 500, fault, "The billing archive operation failed."},
	{CodeBillingArchiveInvalidArtifact, 400, invalid, "The billing archive is invalid, incomplete or unsupported."},
	{CodeBillingArchiveMerchantMismatch, 409, invalid, "The archive's merchant is not the destination's."},
	{CodeBillingArchiveNotEmpty, 409, invalid, "The destination's billing state must be empty."},
	{CodeBillingArchiveUnsupportedState, 409, invalid, "The merchant has state that cannot safely be moved."},
	{CodeBillingArchivePlatformCards, 409, invalid, "The merchant holds cards in the platform vault; export or remove them first."},
	{CodeBillingArchiveIntegrity, 422, invalid, "The billing archive failed integrity validation."},

	// Discounts and promo codes.
	{CodeDiscountInvalid, 400, invalid, "The discount or promo code is invalid, archived or inactive; param names the field."},
	{CodeDiscountExpired, 400, invalid, "The discount or promo code has expired."},
	{CodeDiscountExhausted, 409, invalid, "The discount or promo code has reached its redemption limit."},
	{CodeDiscountNotApplicable, 400, invalid, "The discount or promo code does not apply to this customer, currency, subtotal or purchase."},
	{CodeDiscountCodeAlreadyExists, 409, invalid, "A promo code with that case-insensitive code already exists for this merchant."},

	// Credit notes and draft invoices.
	{CodeCreditNoteExceedsInvoice, 409, invalid, "The credit note total or line amount exceeds the remaining creditable or refundable balance on the invoice."},
	{CodeCreditNoteInvalid, 400, invalid, "The credit note request or allocation is invalid; param names the field."},
	{CodeInvoiceNotFinalized, 409, invalid, "The invoice is not finalized (draft or void) and cannot receive a credit note."},

	// Tax calculation and manual tax rates.
	{CodeTaxAddressRequired, 400, invalid, "A tax address is required by the merchant's tax settings before pricing or freezing this checkout."},
	{CodeTaxCalculationFailed, 503, fault, "External tax calculation failed and the merchant's tax fallback policy is fail_closed."},
	{CodeTaxRateConflict, 409, invalid, "An active manual tax rate already exists for this country, state, postal code prefix, and tax type."},

	// Customer saved addresses.
	{CodeAddressNotFound, 404, invalid, "No saved address with that id exists for this customer."},
	{CodeAddressLimitExceeded, 409, invalid, "The customer has reached the maximum number of saved addresses."},

	// Shipping calculation and manual shipping rates.
	{CodeShippingAddressRequired, 400, invalid, "A shipping address is required before calculating shipping for physical items."},
	{CodeShippingOptionRequired, 400, invalid, "A shipping option must be selected before freezing or paying for physical items."},
	{CodeShippingOptionUnavailable, 422, invalid, "No matching shipping option is available for this destination or selection."},
	{CodeShippingNotConfigured, 400, invalid, "The merchant's shipping mode is none, so products requiring shipping cannot be priced."},
	{CodeShippingCalculationFailed, 503, fault, "External shipping calculation failed and the merchant's shipping fallback policy is fail_closed."},
	{CodeShippingRateConflict, 409, invalid, "An active manual shipping rate already exists for this code, shipping profile, currency, country, state, and postal code prefix."},

	// Opt-in deployment-global network profiles ("Shop Pay" model).
	{CodeNetworkCheckoutNotEnabled, 403, authz, "The merchant has not opted into shared customer accounts (customer_account_mode = shared) for network checkout."},
	{CodeNetworkProfileUnclaimed, 403, authz, "This network operation requires a claimed profile with a verified subject."},
	{CodeNetworkProfileDeleting, 409, invalid, "The network profile is currently being deleted."},
	{CodeNetworkTermsRequired, 403, authz, "The actor must accept the required network terms version before continuing."},
	{CodeNetworkVaultUnavailable, 503, fault, "Network card vault operations require a configured VaultProvider."},

	// Customer links (openrails.app).
}

var errorCodeIndex = func() map[ErrorCode]ErrorCodeInfo {
	index := make(map[ErrorCode]ErrorCodeInfo, len(errorCodes))
	for _, c := range errorCodes {
		if _, dup := index[c.Code]; dup {
			panic("billing: error code registered twice: " + string(c.Code))
		}
		if c.Status < 400 || c.Status > 599 || http.StatusText(c.Status) == "" || c.Type == "" || c.Meaning == "" {
			panic("billing: incomplete error code: " + string(c.Code))
		}
		index[c.Code] = c
	}
	return index
}()

// ErrorCodes lists every registered error code, sorted by code.
func ErrorCodes() []ErrorCodeInfo {
	out := append([]ErrorCodeInfo(nil), errorCodes...)
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

// LookupErrorCode returns a code's registration.
func LookupErrorCode(code ErrorCode) (ErrorCodeInfo, bool) {
	c, ok := errorCodeIndex[code]
	return c, ok
}
