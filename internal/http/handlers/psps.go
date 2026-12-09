package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// ListPSPs handles GET /v1/psps.
func ListPSPs(r *httprequest.Request) {
	var params billing.PSPListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	answerPSP(r, http.StatusOK, func(svc *billingservice.Service) (*billing.ListPage[billing.PSP], error) {
		return svc.ListPSPs(r.Request.Context(), params)
	})
}

// GetPSP handles GET /v1/psps/{id}.
func GetPSP(r *httprequest.Request) {
	answerPSP(r, http.StatusOK, func(svc *billingservice.Service) (*billing.PSP, error) {
		return svc.GetPSP(r.Request.Context(), pspIDParam(r))
	})
}

// CreatePSP handles POST /v1/psps.
func CreatePSP(r *httprequest.Request) {
	var req billing.CreatePSPParams
	if !r.BindJSON(&req) {
		return
	}
	answerPSP(r, http.StatusCreated, func(svc *billingservice.Service) (*billing.PSP, error) {
		return svc.CreatePSP(r.Request.Context(), req)
	})
}

// UpdatePSP handles PATCH /v1/psps/{id}.
func UpdatePSP(r *httprequest.Request) {
	var req billing.UpdatePSPParams
	if !r.BindJSON(&req) {
		return
	}
	answerPSP(r, http.StatusOK, func(svc *billingservice.Service) (*billing.PSP, error) {
		return svc.UpdatePSP(r.Request.Context(), pspIDParam(r), req)
	})
}

// DeletePSP handles DELETE /v1/psps/{id}.
func DeletePSP(r *httprequest.Request) {
	id := pspIDParam(r)
	answerPSP(r, http.StatusOK, func(svc *billingservice.Service) (billing.DeleteResult, error) {
		if err := svc.DeletePSP(r.Request.Context(), id); err != nil {
			return billing.DeleteResult{}, err
		}
		return billing.DeleteResult{ID: id.String(), Deleted: true}, nil
	})
}

// answerPSP writes a PSP operation's answer with status, or its refusal.
func answerPSP[T any](r *httprequest.Request, status int, op func(*billingservice.Service) (T, error)) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := op(svc)
	if err != nil {
		writeRefusal(r, err, "PSP operation failed")
		return
	}
	r.JSON(status, out)
}

// pspIDParam is the path's PSP id; the zero id, which the service refuses,
// when it does not parse.
func pspIDParam(r *httprequest.Request) billing.PSPID {
	id, err := billing.ParsePSPID(r.Param("id"))
	if err != nil {
		return billing.PSPID{}
	}
	return id
}

func pspContext(r *httprequest.Request) (*merchants.Service, billing.MerchantID, bool) {
	if r.State == nil || r.State.Merchants == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "PSP configuration unavailable")
		return nil, billing.MerchantID{}, false
	}
	id, ok := merchant.FromContext(r.Request.Context())
	if !ok {
		r.ErrorCode(billing.CodeInternalError, "merchant context missing")
		return nil, billing.MerchantID{}, false
	}
	return r.State.Merchants, id, true
}
