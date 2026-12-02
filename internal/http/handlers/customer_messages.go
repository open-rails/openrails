package handlers

import (
	"errors"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	delivery "github.com/open-rails/user-intelligence/delivery/postgres"
)

// ListCustomerMessages handles GET /v1/admin/customers/{customer_id}/messages:
// the customer's message log, newest first.
func ListCustomerMessages(r *httprequest.Request) {
	customer, ok := commerceCustomer(r, customerIDParam(r.Param("customer_id")))
	if !ok {
		return
	}
	var query billing.CustomerMessageListParams
	if !bindList(r, &query, &query.PageRequest) {
		return
	}
	ctx := r.Request.Context()
	mid, err := merchant.Require(ctx)
	if err != nil {
		r.InternalError("customer messages unavailable", err)
		return
	}
	params := delivery.Page{ScopeID: mid.UUID(), SubjectID: customer.UUID()}
	limit, ok := keyset(r, query.PageRequest, &params.AfterAt, &params.AfterID)
	if !ok {
		return
	}
	params.Limit = pagination.Fetch(limit)
	q := r.State.DB.Gen(ctx)
	rows, err := db.MessageReceipts(q).List(ctx, q.DBTX(), params)
	if err != nil {
		r.InternalError("customer messages could not be listed", err)
		return
	}
	page := pagination.Cut(rows, limit, func(m delivery.Receipt) any { return pagination.TimeID{At: m.CreatedAt, ID: m.ID} })
	r.SuccessJSON(pagination.Map(page, customerMessageToAPI))
}

func customerMessageToAPI(m delivery.Receipt) billing.CustomerMessage {
	out := billing.CustomerMessage{
		ID: billing.CustomerMessageID(m.ID), CustomerID: billing.CustomerID(m.SubjectID), EventID: billing.NotificationID(m.SourceID),
		EventType: m.Category, Channel: billing.MessageChannel(m.Channel), Status: billing.MessageStatus(m.Status), Attempts: int(m.Attempts),
		Recipient: m.Address, CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
	}
	if m.LastErrorCode != nil {
		code := billing.MessageError(*m.LastErrorCode)
		out.LastError = &code
	}
	if m.SentAt != nil {
		at := m.SentAt.UTC()
		out.SentAt = &at
	}
	return out
}

func messageService(r *httprequest.Request) (*messages.Service, bool) {
	if r.State == nil || r.State.Messages == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "customer messages are not configured")
		return nil, false
	}
	return r.State.Messages, true
}

// PreviewMessage handles POST /v1/merchant/messages/preview.
func PreviewMessage(r *httprequest.Request) {
	svc, ok := messageService(r)
	if !ok {
		return
	}
	var in billing.PreviewMessageParams
	if !r.BindJSON(&in) {
		return
	}
	out, err := svc.Preview(r.Request.Context(), in.EventType, in.Language, in.Template)
	if err != nil {
		writeRefusal(r, err, "message preview failed")
		return
	}
	r.SuccessJSON(out)
}

// CreateTestMessage handles POST /v1/merchant/messages/test.
func CreateTestMessage(r *httprequest.Request) {
	svc, ok := messageService(r)
	if !ok {
		return
	}
	var in billing.CreateTestMessageParams
	if !r.BindJSON(&in) {
		return
	}
	out, err := svc.Test(r.Request.Context(), in.EventType, in.Language, in.Template)
	if err != nil {
		var limited *apperr.Error
		if errors.As(err, &limited) && limited.Code == billing.CodeRateLimitExceeded {
			r.SetHeader("Retry-After", fmt.Sprint(limited.Metadata["retry_after_seconds"]))
		}
		setRetryAfter(r, err)
		writeRefusal(r, err, "test message failed")
		return
	}
	r.SuccessJSON(out)
}
