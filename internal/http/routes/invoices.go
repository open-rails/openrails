package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/service"
)

// invoicesRoutes are purchases. The customer previews, buys in one
// call (create with a payment), or creates it with its embedded pay URL on
// the checkout origin (create with a pay URL), pays, confirms after
// next_action, cancels and reads; paying needs the customer in person and an Idempotency-Key, and
// a failed payment answers 402 card_error with the invoice. The merchant's
// backend creates unpaid invoices for a customer to pay (/v1/invoices);
// staff inspect them, record external payments, waive usage debt or mark it
// uncollectible. Staff never initiate saved-card collection.
var (
	invoiceReadErrors   = codes("resource_not_found", "service_unavailable")
	invoiceLineErrors   = codes("already_owned", "invalid_param", "line_unavailable", "quantity_not_allowed", "resource_not_found", "service_unavailable", "tax_address_required", "tax_calculation_failed")
	invoicePayErrors    = codes("already_owned", "billing_details_required", "card_attempts_blocked", "card_declined", "card_requires_https", "customer_action_required", "customer_email_required", "direct_card_not_enabled", "entitlement_required", "idempotency_key_in_use", "idempotency_key_required", "idempotency_key_reused", "invalid_param", "invoice_not_payable", "payment_in_progress", "total_changed", "payment_failed", "payment_method_psp_mismatch", "payment_method_stale", "payment_option_unavailable", "payment_provider_rejected", "resource_conflict", "resource_not_found", "service_unavailable")
	invoiceCreateErrors = codes(append(append([]billing.ErrorCode{}, invoicePayErrors...), "embed_origins_required", "customer_session_required", "insufficient_credits", "pay_url_unavailable", "line_unavailable", "quantity_not_allowed", "tax_address_required", "tax_calculation_failed")...)
	usageActionErrors   = codes("invoice_action_not_allowed", "resource_not_found", "service_unavailable")
)

var invoicesRoutes = []Route{
	{Method: GET, Path: "/v1/me/invoices", Group: Customer, Auth: AuthCustomer, MappedAllowed: true,
		Query: handlers.MyInvoiceListQuery{}, Responses: []Reply{{200, billing.ListPage[billing.Invoice]{}}}, Errors: codes("invalid_cursor", "invalid_query", "service_unavailable"), Handler: h(handlers.ListMyInvoices)},
	{Method: GET, Path: "/v1/me/invoices/{id}", Group: Customer, Auth: AuthCustomer, PayURL: PayURLInvoice, MappedAllowed: true,
		Responses: []Reply{{200, billing.Invoice{}}}, Errors: invoiceReadErrors, Handler: h(handlers.GetMyInvoice)},
	{Method: GET, Path: "/v1/me/invoices/{id}/payment-intent", Group: Customer, Auth: AuthCustomer, MappedAllowed: true,
		Query: billing.GetPaymentIntentParams{}, Responses: []Reply{{200, billing.PaymentIntent{}}}, Errors: codes("idempotency_key_required", "invalid_param", "invalid_query", "resource_not_found", "service_unavailable"), Handler: h(handlers.GetMyInvoiceCollection)},
	{Method: POST, Path: "/v1/me/invoices/{id}/pay", Group: Customer, Auth: AuthCustomer, PayURL: PayURLInvoice, IdempotencyKey: true, Bucket: "purchase", MaxBodyBytes: bucketMaxBodyBytes, MappedAllowed: true, MappedSensitive: true,
		Request: billing.PayParams{}, Responses: []Reply{{200, billing.Invoice{}}}, Errors: invoicePayErrors, Handler: h(handlers.PayMyInvoice)},
	{Method: POST, Path: "/v1/me/invoices/{id}/confirm", Group: Customer, Auth: AuthCustomer, PayURL: PayURLInvoice, Bucket: "purchase", MaxBodyBytes: bucketMaxBodyBytes, MappedAllowed: true, MappedSensitive: true,
		Request: billing.ConfirmParams{}, Responses: []Reply{{200, billing.Invoice{}}}, Errors: codes("card_declined", "customer_action_required", "customer_session_required", "invalid_param", "payment_failed", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.ConfirmMyInvoice)},
	// A wallet's Solana Pay transaction request for an invoice awaiting it: the
	// label, then the transaction for the wallet's account. No credential:
	// a Solana Pay link is opened by the wallet, not the customer's session,
	// and the invoice names its merchant.
	{Method: GET, Path: "/v1/invoices/{id}/solana-pay", Group: Payment, Auth: AuthPublic, Merchant: MerchantInvoice, When: FeatureSolana,
		Responses: []Reply{{200, handlers.SolanaPayGetResponse{}}}, Errors: codes("invoice_not_payable", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.GetInvoiceSolanaPay)},
	{Method: POST, Path: "/v1/invoices/{id}/solana-pay", Group: Payment, Auth: AuthPublic, Merchant: MerchantInvoice, When: FeatureSolana, Bucket: "purchase", MaxBodyBytes: bucketMaxBodyBytes,
		Request: handlers.SolanaPayPostRequest{}, Responses: []Reply{{200, handlers.SolanaPayPostResponse{}}}, Errors: codes("invalid_param", "invoice_not_payable", "resource_conflict", "resource_not_found", "service_unavailable"), Handler: h(handlers.PostInvoiceSolanaPay)},
	{Method: POST, Path: "/v1/invoices/preview", Group: App, Auth: AuthApplication, Permission: needInvoices, Name: "PreviewInvoice", Level: LevelRead,
		Doc: "PreviewInvoice prices lines for one customer, as a merchant invoice would freeze them: per-line " +
			"refusals, the total and what can pay it.",
		Request: billing.PreviewParams{}, Responses: []Reply{{200, billing.Preview{}}}, Errors: invoiceLineErrors, Handler: h(handlers.PreviewMerchantInvoice), Service: (*service.Service).PreviewMerchantInvoice},
	{Method: GET, Path: "/v1/invoices/{id}/payment-intent", Group: App, Auth: AuthApplication, Permission: needInvoices, Name: "GetInvoicePaymentIntent",
		Doc: "GetInvoicePaymentIntent reads the payment intent one payment request made on the invoice, by its idempotency_key " +
			"query parameter (the original POST /v1/me/invoices/{id}/pay Idempotency-Key). It does not look up renewal " +
			"or usage collections, retry or perform a provider write.",
		Query: billing.GetPaymentIntentParams{}, Responses: []Reply{{200, billing.PaymentIntent{}}}, Errors: codes("idempotency_key_required", "invalid_param", "invalid_query", "resource_not_found", "service_unavailable"), Handler: h(handlers.GetInvoiceCollection)},
	{Method: POST, Path: "/v1/invoices", Group: App, Auth: AuthApplication, Permission: needInvoices, Name: "CreateInvoice", IdempotencyKey: true,
		Doc: "CreateInvoice creates a merchant invoice: an unpaid invoice for one customer, which they pay on your site " +
			"(POST /v1/me/invoices/{id}/pay, or billing-ui's InvoicePayURL). Set auto_finalize=false to create an " +
			"editable pre-finalization draft invoice. With collection_method charge_automatically " +
			"the customer's default card is charged at once, and a decline retried on your dunning policy; it waits for a " +
			"card while they have none, and stays open, charged no more, once the policy is spent. An invoice in one of " +
			"the merchant's own units is paid from the customer's balance in it as it is created (insufficient_credits " +
			"when the balance does not cover it). idempotencyKey is required: a retry with it answers the same invoice.",
		Request: billing.CreateInvoiceParams{}, Responses: []Reply{{200, billing.Invoice{}}, {201, billing.Invoice{}}},
		Errors: codes("already_owned", "embed_origins_required", "entitlement_required", "idempotency_key_in_use", "idempotency_key_required", "idempotency_key_reused", "insufficient_credits", "invalid_param", "line_unavailable", "quantity_not_allowed", "resource_not_found", "service_unavailable", "tax_address_required", "tax_calculation_failed"), Handler: h(handlers.CreateMerchantInvoice), Service: (*service.Service).CreateMerchantInvoice},
	{Method: PATCH, Path: "/v1/invoices/{id}", Group: App, Auth: AuthApplication, Permission: needInvoices, Name: "UpdateInvoice",
		Doc:     "UpdateInvoice updates lines, memo, due_at, or metadata on an editable draft merchant invoice; returns 409 once finalized.",
		Request: billing.UpdateInvoiceParams{}, Responses: []Reply{{200, billing.Invoice{}}},
		Errors: codes("already_owned", "entitlement_required", "invalid_param", "invoice_action_not_allowed", "line_unavailable", "quantity_not_allowed", "resource_not_found", "service_unavailable", "tax_address_required", "tax_calculation_failed"), Handler: h(handlers.UpdateDraftInvoice), Service: (*service.Service).UpdateDraftInvoice},
	{Method: DELETE, Path: "/v1/invoices/{id}", Group: App, Auth: AuthApplication, Permission: needInvoices, Name: "DeleteInvoice",
		Doc:       "DeleteInvoice deletes an editable draft merchant invoice and its lines; returns 409 once finalized.",
		Responses: []Reply{{200, billing.DeleteResult{}}},
		Errors:    codes("invalid_param", "invoice_action_not_allowed", "resource_not_found", "service_unavailable"), Handler: h(handlers.DeleteDraftInvoice), Service: (*service.Service).DeleteDraftInvoice},
	{Method: POST, Path: "/v1/invoices/{id}/finalize", Group: App, Auth: AuthApplication, Permission: needInvoices, Name: "FinalizeInvoice",
		Doc:     "FinalizeInvoice atomically assigns a sequential invoice number, sets finalized_at, transitions a draft merchant invoice to open (or paid if zero-total or unit-funded), optionally attaches a pay URL, and emits invoice.finalized.",
		Request: billing.FinalizeInvoiceParams{}, Responses: []Reply{{200, billing.Invoice{}}},
		Errors: codes("embed_origins_required", "insufficient_credits", "invalid_param", "invoice_action_not_allowed", "pay_url_unavailable", "resource_not_found", "service_unavailable", "tax_address_required", "tax_calculation_failed"), Handler: h(handlers.FinalizeDraftInvoice), Service: (*service.Service).FinalizeInvoice},
	{Method: POST, Path: "/v1/invoices/{id}/void", Group: App, Auth: AuthApplication, Permission: needInvoices, Name: "VoidInvoice",
		Doc:       "VoidInvoice voids an open invoice you issued.",
		Responses: []Reply{{200, billing.Invoice{}}}, Errors: codes("invoice_not_voidable", "resource_not_found", "service_unavailable"), Handler: h(handlers.VoidMerchantInvoice), Service: (*service.Service).VoidMerchantInvoice},
	{Method: GET, Path: "/v1/invoices", Group: Admin, Auth: AuthMerchant, Name: "ListInvoices", Level: LevelRead,
		Doc: "ListInvoices is one page of the merchant's invoices, newest first. Imported true matches source kinds beginning with import_. Status paid with PriceID answers " +
			"whether a customer bought a price.",
		Query: billing.InvoiceListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Invoice]{}}}, Errors: codes("invalid_cursor", "invalid_query", "service_unavailable"), Handler: h(handlers.ListInvoices), Service: (*service.Service).ListMerchantInvoices},
	{Method: GET, Path: "/v1/invoices/{id}", Group: Admin, Auth: AuthMerchant, Name: "GetInvoice", Level: LevelRead,
		Doc:       "GetInvoice reads one invoice. Staff never pay, so it carries no next_action.",
		Responses: []Reply{{200, billing.Invoice{}}}, Errors: invoiceReadErrors, Handler: h(handlers.GetInvoice), Service: (*service.Service).GetMerchantInvoice},
	{Method: POST, Path: "/v1/invoices/{id}/waive-balance", Group: Admin, Auth: AuthMerchant, Name: "WaiveInvoiceBalance", Level: LevelUpdate,
		Doc: "WaiveInvoiceBalance forgives the unpaid balance of a usage invoice. Existing payments remain recorded. " +
			"Repeating it changes nothing.",
		Responses: []Reply{{200, billing.Invoice{}}}, Errors: usageActionErrors, Handler: h(handlers.WaiveInvoiceBalance)},
	{Method: POST, Path: "/v1/invoices/{id}/mark-uncollectible", Group: Admin, Auth: AuthMerchant, Name: "MarkInvoiceUncollectible", Level: LevelUpdate,
		Doc: "MarkInvoiceUncollectible stops scheduled collection while retaining the debt. A customer payment can " +
			"reopen it. Repeating it changes nothing.",
		Responses: []Reply{{200, billing.Invoice{}}}, Errors: usageActionErrors, Handler: h(handlers.MarkInvoiceUncollectible)},
}
