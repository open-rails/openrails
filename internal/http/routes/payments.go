package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/service"
)

// paymentsRoutes is money that moved or tried to: payments and refunds,
// money the merchant received outside OpenRails, every authorization a PSP
// answered and rebill cycles.
var paymentsRoutes = []Route{
	{Method: POST, Path: "/v1/payments", Group: Admin, Auth: AuthMerchant, Name: "RecordExternalPayment", Level: LevelUpdate, Limit: middleware.AdminOperationOffChannel,
		Doc: "RecordExternalPayment records money the merchant received outside OpenRails for one invoice: for a usage " +
			"invoice any amount, which pays what it has due (the rest is the payer's: a charge.unexpected incident item " +
			"for staff to refund it, never credit), or another invoice's total. Recording the same TransactionID again " +
			"with the same terms answers the first payment; with other terms it is " +
			"billing.ErrIdempotencyKeyReused.",
		Request: billing.RecordExternalPaymentParams{}, Responses: []Reply{{200, billing.Payment{}}, {201, billing.Payment{}}}, Errors: codes("entitlement_required", "idempotency_key_reused", "invalid_param", "invoice_action_not_allowed", "invoice_has_recurring_line", "invoice_not_payable", "payment_in_progress", "payment_exceeds_due", "resource_not_found", "service_unavailable"), Handler: h(handlers.RecordExternalPayment), Service: (*service.Service).RecordExternalPaymentView},
	{Method: GET, Path: "/v1/payments", Group: Admin, Auth: AuthMerchant, Name: "ListPayments", Level: LevelRead,
		Doc:   "ListPayments is one page of the merchant's payments, newest first.",
		Query: billing.PaymentListParams{}, Responses: []Reply{{200, billing.ListPage[billing.Payment]{}}}, Errors: codes("invalid_cursor"), Handler: h(handlers.ListPayments), Service: (*service.Service).ListPayments},
	{Method: GET, Path: "/v1/payments/{id}", Group: Admin, Auth: AuthMerchant, Name: "GetPayment", Level: LevelRead,
		Doc:       "GetPayment reads one payment with its refunds.",
		Responses: []Reply{{200, billing.Payment{}}}, Errors: codes("invalid_param", "resource_not_found"), Handler: h(handlers.GetPayment), Service: (*service.Service).GetPayment},
	{Method: POST, Path: "/v1/payments/{id}/refunds", Group: Admin, Auth: AuthMerchant, Name: "RefundPayment", Level: LevelUpdate, IdempotencyKey: true,
		Doc: "RefundPayment refunds a charge through its rail. The returned refund has Status \"succeeded\" once the " +
			"provider confirmed it, or \"pending\" while the durable refund operation is parked (provider write " +
			"gates) or reconciling an uncertain provider outcome; it settles without another call. A provider " +
			"refusal is a StatusError and moves no money: its refund reads failed. idempotencyKey is required: a retry " +
			"with it returns the same refund and never refunds twice; the same key with other terms is " +
			"ErrIdempotencyKeyReused, whose metadata says what the key did (state, a RefundKeyState) and names the " +
			"refund it made (refund_id, absent when none). Send a new key only after no_effect: in_progress may still refund.",
		Request: billing.RefundPaymentParams{}, Responses: []Reply{{201, billing.Payment{}}, {202, billing.Payment{}}}, Errors: codes("idempotency_key_required", "idempotency_key_reused", "invalid_param", "payment_not_refundable", "rebill_terms_committed", "refund_failed", "refund_rail_unavailable", "refund_unsupported", "resource_conflict", "resource_not_found"),
		ErrorMetadata: map[string]any{"refund_id": billing.PaymentID{}, "state": billing.RefundKeyState("")}, Handler: h(handlers.RefundPayment), Service: (*service.Service).RefundPayment},
	{Method: GET, Path: "/v1/payment-attempts", Group: Admin, Auth: AuthMerchant, Name: "ListPaymentAttempts", Level: LevelRead,
		Doc:       "ListPaymentAttempts is one page of the merchant's payment attempts, newest first.",
		Query:     billing.PaymentAttemptListParams{},
		Responses: []Reply{{200, billing.ListPage[billing.PaymentAttempt]{}}}, Errors: codes("invalid_cursor"), Handler: h(handlers.ListPaymentAttempts)},
	{Method: GET, Path: "/v1/payment-attempts/{id}", Group: Admin, Auth: AuthMerchant, Name: "GetPaymentAttempt", Level: LevelRead,
		Doc:       "GetPaymentAttempt reads one payment attempt.",
		Responses: []Reply{{200, billing.PaymentAttempt{}}}, Errors: codes("invalid_param", "resource_not_found"), Handler: h(handlers.GetPaymentAttempt)},
	{Method: GET, Path: "/v1/disputes", Group: Admin, Auth: AuthMerchant, Name: "ListDisputes", Level: LevelRead,
		Doc:       "ListDisputes is one page of the merchant's disputes (inquiries, chargebacks, prevented disputes and fraud warnings), newest first.",
		Query:     billing.DisputeListParams{},
		Responses: []Reply{{200, billing.ListPage[billing.Dispute]{}}}, Errors: codes("invalid_cursor"), Handler: h(handlers.ListDisputes)},
	{Method: GET, Path: "/v1/disputes/{id}", Group: Admin, Auth: AuthMerchant, Name: "GetDispute", Level: LevelRead,
		Doc:       "GetDispute reads one dispute.",
		Responses: []Reply{{200, billing.Dispute{}}}, Errors: codes("invalid_param", "resource_not_found"), Handler: h(handlers.GetDispute)},
	{Method: GET, Path: "/v1/renewals", Group: Admin, Auth: AuthMerchant, Name: "ListRenewals", Level: LevelRead,
		Doc:       "ListRenewals is one page of the merchant's renewals, latest due first.",
		Query:     billing.RenewalListParams{},
		Responses: []Reply{{200, billing.ListPage[billing.Renewal]{}}}, Errors: codes("invalid_cursor"), Handler: h(handlers.ListRenewals)},
	{Method: GET, Path: "/v1/renewals/{id}", Group: Admin, Auth: AuthMerchant, Name: "GetRenewal", Level: LevelRead,
		Doc:       "GetRenewal reads one renewal with its attempts.",
		Responses: []Reply{{200, billing.Renewal{}}}, Errors: codes("invalid_param", "resource_not_found"), Handler: h(handlers.GetRenewal)},
	{Method: GET, Path: "/v1/me/payments", Group: Customer, Auth: AuthCustomer, MappedAllowed: true,
		Query: handlers.MyPaymentListQuery{}, Responses: []Reply{{200, billing.ListPage[billing.Payment]{}}}, Errors: codes("invalid_cursor"), Handler: h(handlers.ListMyPayments)},
}
