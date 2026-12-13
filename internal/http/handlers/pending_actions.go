package handlers

import (
	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/service"
)

// ListPendingActions handles GET /v1/pending-actions.
func ListPendingActions(r *httprequest.Request) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	var params billing.PendingActionsParams
	if !r.BindQuery(&params) {
		return
	}
	page, ok := r.PageOf(service.PendingActionsPageSize)
	if !ok {
		return
	}
	params.PageRequest = page
	out, err := svc.ListPendingActions(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "list pending actions failed")
		return
	}
	r.SuccessJSON(out)
}

// ApprovePendingActions handles POST /v1/pending-actions/approve.
func ApprovePendingActions(r *httprequest.Request) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	var params billing.ApprovePendingActionsParams
	if !r.BindJSON(&params) {
		return
	}
	out, err := svc.ApprovePendingActions(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "approve pending actions failed")
		return
	}
	r.SuccessJSON(out)
}

// DiscardPendingActions handles POST /v1/pending-actions/discard.
func DiscardPendingActions(r *httprequest.Request) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	var params billing.DiscardPendingActionsParams
	if !r.BindJSON(&params) {
		return
	}
	out, err := svc.DiscardPendingActions(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "discard pending actions failed")
		return
	}
	r.SuccessJSON(out)
}
