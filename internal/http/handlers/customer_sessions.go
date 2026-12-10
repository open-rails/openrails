package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/customersessions"
)

// CreateCustomerSession handles POST /v1/customer-sessions.
func CreateCustomerSession(r *httprequest.Request) {
	var req billing.CreateCustomerSessionParams
	if !r.BindJSON(&req) {
		return
	}
	answerCustomerSession(r, http.StatusCreated, func(svc *customersessions.Service, mid billing.MerchantID) (*billing.CustomerSession, error) {
		return svc.Create(r.Request.Context(), mid, req)
	})
}

// RevokeCustomerSession handles DELETE /v1/customer-sessions/{id}.
func RevokeCustomerSession(r *httprequest.Request) {
	id, err := billing.ParseCustomerSessionID(r.Param("id"))
	if err != nil {
		id = billing.CustomerSessionID{}
	}
	answerCustomerSession(r, http.StatusOK, func(svc *customersessions.Service, mid billing.MerchantID) (*billing.DeleteResult, error) {
		return svc.Revoke(r.Request.Context(), mid, id)
	})
}

func answerCustomerSession[T any](r *httprequest.Request, status int, op func(*customersessions.Service, billing.MerchantID) (T, error)) {
	if r.State == nil || r.State.CustomerSessions == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "customer sessions unavailable")
		return
	}
	mid, err := merchant.Require(r.Request.Context())
	if err != nil {
		writeRefusal(r, err, "customer session operation failed")
		return
	}
	out, err := op(r.State.CustomerSessions, mid)
	if err != nil {
		writeRefusal(r, err, "customer session operation failed")
		return
	}
	r.JSON(status, out)
}
