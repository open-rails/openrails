package handlers

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/modules/money"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// RefundPayment (POST /admin/payments/{id}/refunds) refunds a charge: 201
// once its provider confirmed it, 202 while its durable intent finishes it.
func RefundPayment(r *httprequest.Request) {
	id, err := billing.ParsePaymentID(r.Param("id"))
	if err != nil {
		r.ErrorCode(billing.CodeInvalidParam, "invalid payment ID")
		return
	}
	var req billing.RefundPaymentParams
	if !r.BindJSON(&req) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	refund, settled, err := svc.RefundPayment(r.Request.Context(), r.Header("Idempotency-Key"), id, req)
	if err != nil {
		writeRefusal(r, err, "refund request failed")
		return
	}
	status := http.StatusAccepted
	if settled {
		status = http.StatusCreated
	}
	r.JSON(status, refund)
}

// writeAdminRefundError answers a refused refund by its code; anything else
// is an internal failure.
func writeAdminRefundError(r *httprequest.Request, err error) {
	var refusal *api.APIError
	if errors.As(err, &refusal) {
		r.APIError(refusal)
		return
	}
	writeRefusal(r, err, "refund request failed")
}

// ListPayments (GET /admin/payments) is one page of the merchant's
// payments, newest first.
func ListPayments(r *httprequest.Request) {
	var params billing.PaymentListParams
	if !bindList(r, &params, &params.PageRequest) || !checkPaymentList(r, &params) {
		return
	}
	var ok bool
	if params.IDs, ok = listIDs(r, params.IDs); !ok {
		return
	}
	writePaymentPage(r, params, true)
}

// MyPaymentListQuery is a customer's own payments' query.
type MyPaymentListQuery struct {
	billing.PageRequest
	SubscriptionID billing.SubscriptionID `form:"subscription_id"`
	InvoiceID      billing.InvoiceID      `form:"invoice_id"`
	Status         billing.PaymentStatus  `form:"status"`
	Rail           string                 `form:"rail"`
	Kind           billing.PaymentKind    `form:"kind"`
	TransactionID  string                 `form:"transaction_id"`
}

// ListMyPayments (GET /me/payments) is one page of the caller's payments,
// newest first.
func ListMyPayments(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	var query MyPaymentListQuery
	if !bindList(r, &query, &query.PageRequest) {
		return
	}
	params := billing.PaymentListParams{PageRequest: query.PageRequest, CustomerID: billing.CustomerID(customer), SubscriptionID: query.SubscriptionID,
		InvoiceID: query.InvoiceID, Status: query.Status, Rail: billing.Rail(query.Rail), Kind: query.Kind, TransactionID: query.TransactionID}
	if !checkPaymentList(r, &params) {
		return
	}
	writePaymentPage(r, params, false)
}

// checkPaymentList refuses a filter naming no status or kind there is.
func checkPaymentList(r *httprequest.Request, params *billing.PaymentListParams) bool {
	params.Rail, params.TransactionID = billing.Rail(strings.TrimSpace(string(params.Rail))), strings.TrimSpace(params.TransactionID)
	switch params.Status {
	case "", billing.PaymentPending, billing.PaymentSucceeded, billing.PaymentFailed, billing.PaymentRefunded, billing.PaymentPartiallyRefunded:
	default:
		r.APIError(api.Coded(billing.CodeInvalidQuery, "status is invalid").WithParam("status"))
		return false
	}
	switch params.Kind {
	case "", billing.PaymentCharge, billing.PaymentRefund, billing.PaymentChargeback, billing.PaymentDisputeReversal:
	default:
		r.APIError(api.Coded(billing.CodeInvalidQuery, "kind is invalid").WithParam("kind"))
		return false
	}
	return true
}

// writePaymentPage answers one page of payments; a staff page names each
// payment's customer.
func writePaymentPage(r *httprequest.Request, params billing.PaymentListParams, staff bool) {
	page, err := r.State.PaymentService.ListPage(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "failed to list payments")
		return
	}
	charges := make([]uuid.UUID, 0, len(page.Items))
	for _, p := range page.Items {
		if p.Amount > 0 && p.RefundedPaymentID == nil {
			charges = append(charges, p.ID)
		}
	}
	refunded, err := r.State.PaymentService.RefundTotals(r.Request.Context(), charges)
	if err != nil {
		r.InternalError("failed to read payment refunds", err)
		return
	}
	out := billing.ListPage[billing.Payment]{Items: make([]billing.Payment, 0, len(page.Items)), Next: page.Next}
	for _, p := range page.Items {
		out.Items = append(out.Items, billingservice.PaymentRefunded(p, refunded[p.ID]))
	}
	if staff {
		customers := make([]billing.CustomerID, len(out.Items))
		for i, p := range out.Items {
			customers[i] = p.CustomerID
		}
		contacts := customerContacts(r, customers)
		for i := range out.Items {
			out.Items[i].CustomerContact = contacts[out.Items[i].CustomerID]
		}
	}
	r.SuccessJSON(out)
}

// GetPayment (GET /admin/payments/{id}) reads one payment with its
// refunds.
func GetPayment(r *httprequest.Request) {
	id, err := billing.ParsePaymentID(r.Param("id"))
	if err != nil {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid payment id").WithParam("id"))
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	payment, err := svc.GetPayment(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "payment read failed")
		return
	}
	r.SuccessJSON(payment)
}

// RecordExternalPayment (POST /admin/payments) records money received outside
// OpenRails for one invoice: 201 with the payment, 200 when the
// same transaction_id was already recorded with the same terms, and 422
// idempotency_key_reused when it was recorded with other terms.
func RecordExternalPayment(r *httprequest.Request) {
	var req billing.RecordExternalPaymentParams
	if !r.BindJSON(&req) {
		return
	}
	req.TransactionID = strings.TrimSpace(req.TransactionID)
	switch {
	case req.InvoiceID.IsZero():
		r.APIError(api.Coded(billing.CodeInvalidParam, "invoice_id required").WithParam("invoice_id"))
		return
	case req.Amount <= 0:
		r.APIError(api.Coded(billing.CodeInvalidParam, "amount must be positive").WithParam("amount"))
		return
	case req.TransactionID == "" || len(req.TransactionID) > 255 || cardguard.ContainsPAN(req.TransactionID):
		r.APIError(api.Coded(billing.CodeInvalidParam, "transaction_id of 1-255 bytes without card data is required").WithParam("transaction_id"))
		return
	case req.PaidAt != nil && req.PaidAt.After(r.Clock.Now().Add(time.Minute)):
		r.APIError(api.Coded(billing.CodeInvalidParam, "paid_at must not be in the future").WithParam("paid_at"))
		return
	}
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	payment, created, err := svc.RecordPayment(r.Request.Context(), req)
	switch {
	case err == nil:
	case db.IsNotFound(err):
		r.ErrorCode(billing.CodeResourceNotFound, "invoice not found")
		return
	case errors.Is(err, billing.ErrIdempotencyKeyReused):
		r.ErrorCode(billing.CodeIdempotencyKeyReused, "transaction_id was already recorded with other terms")
		return
	case errors.Is(err, money.ErrPaymentExceedsDue):
		r.ErrorCode(billing.CodePaymentExceedsDue, err.Error())
		return
	default:
		writeInvoiceError(r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeRecordedPayment(r, status, payment.ID)
}

func writeRecordedPayment(r *httprequest.Request, status int, id uuid.UUID) {
	payment, refunds, err := r.State.PaymentService.GetByIDWithDetails(r.Request.Context(), id)
	if err != nil {
		r.InternalError("failed to read the recorded payment", err)
		return
	}
	if refunds == nil {
		refunds = []*models.Payment{}
	}
	r.JSON(status, billingservice.PaymentView(payment, refunds))
}

// refundService is the request's refund service.
func refundService(r *httprequest.Request) *billingservice.Service {
	svc, _ := billingservice.New(r.Log, r.State)
	return svc
}
