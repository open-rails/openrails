package handlers

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// ListDuplicateResolutions handles GET /v1/duplicate-resolutions.
func ListDuplicateResolutions(r *httprequest.Request) {
	var params billing.DuplicateResolutionListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.ListDuplicateResolutions(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "duplicate resolutions list failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(out)
}

// GetDuplicateResolution handles GET /v1/duplicate-resolutions/{id}.
func GetDuplicateResolution(r *httprequest.Request) {
	id, err := billing.ParseDuplicateResolutionID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "Duplicate resolution not found.").WithParam("duplicate_resolution"))
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.GetDuplicateResolution(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "duplicate resolution read failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(out)
}

// ConvertDuplicateResolutionToRefund handles POST /v1/duplicate-resolutions/{id}/convert-to-refund.
func ConvertDuplicateResolutionToRefund(r *httprequest.Request) {
	id, err := billing.ParseDuplicateResolutionID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "Duplicate resolution not found.").WithParam("duplicate_resolution"))
		return
	}
	var body billing.ConvertDuplicateResolutionToRefundParams
	if r.Request.ContentLength != 0 && !r.BindJSON(&body) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.ConvertDuplicateResolutionToRefund(r.Request.Context(), r.Header("Idempotency-Key"), id, body)
	if err != nil {
		writeRefusal(r, err, "duplicate resolution refund conversion failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(out)
}
