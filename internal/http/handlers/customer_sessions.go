package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// CreateCustomerSession handles POST /v1/customer-sessions.
func CreateCustomerSession(r *httprequest.Request) {
	var req billing.CreateCustomerSessionParams
	if !r.BindJSON(&req) {
		return
	}
	answerCustomerSession(r, http.StatusCreated, func(svc *billingservice.Service) (*billing.CustomerSession, error) {
		return svc.CreateCustomerSession(r.Request.Context(), req)
	})
}

// RevokeCustomerSession handles DELETE /v1/customer-sessions/{id}.
func RevokeCustomerSession(r *httprequest.Request) {
	id, err := billing.ParseCustomerSessionID(r.Param("id"))
	if err != nil {
		id = billing.CustomerSessionID{}
	}
	answerCustomerSession(r, http.StatusOK, func(svc *billingservice.Service) (*billing.DeleteResult, error) {
		return svc.RevokeCustomerSession(r.Request.Context(), id)
	})
}

func answerCustomerSession[T any](r *httprequest.Request, status int, op func(*billingservice.Service) (T, error)) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := op(svc)
	if err != nil {
		writeRefusal(r, err, "customer session operation failed")
		return
	}
	r.JSON(status, out)
}
