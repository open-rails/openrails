package handlers

import (
	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// GetMerchantControls handles GET /v1/merchant/controls.
func GetMerchantControls(r *httprequest.Request) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.MerchantControls(r.Request.Context())
	if err != nil {
		writeRefusal(r, err, "read merchant controls failed")
		return
	}
	r.SuccessJSON(out)
}

// UpdateMerchantControls handles PATCH /v1/merchant/controls: the person
// deciding is who the change records.
func UpdateMerchantControls(r *httprequest.Request) {
	var params billing.UpdateMerchantControlsParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.UpdateMerchantControls(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "change merchant controls failed")
		return
	}
	r.SuccessJSON(out)
}
