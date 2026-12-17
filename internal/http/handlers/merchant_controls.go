package handlers

import (
	"strings"

	"github.com/open-rails/openrails/billing/ops"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// GetMerchantControls handles GET /v1/controls.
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

// UpdateMerchantControls handles PATCH /v1/controls: the person
// deciding is who the change records.
func UpdateMerchantControls(r *httprequest.Request) {
	var body updateMerchantControlsBody
	if !r.BindJSON(&body) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.UpdateMerchantControls(r.Request.Context(), body.UpdateMerchantControlsParams)
	if err != nil {
		writeRefusal(r, err, "change merchant controls failed")
		return
	}
	r.SuccessJSON(out)
}

type retiredControlFieldError struct {
	param   string
	message string
}

func (e retiredControlFieldError) Error() string                 { return e.message }
func (e retiredControlFieldError) ClientSafeBindMessage() string { return e.message }
func (e retiredControlFieldError) ClientSafeBindParam() string   { return e.param }

type updateMerchantControlsBody struct {
	ops.UpdateMerchantControlsParams
}

// UnmarshalJSON rejects retired control keys such as rebills_held loudly
// during the single strict JSON decode rather than double-decoding the body.
func (b *updateMerchantControlsBody) UnmarshalJSON(raw []byte) error {
	var params ops.UpdateMerchantControlsParams
	if err := httprequest.DecodeStrict(raw, &params); err != nil {
		if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok && strings.EqualFold(strings.Trim(field, `"`), "rebills_held") {
			return retiredControlFieldError{
				param:   "rebills_held",
				message: `rebills_held was retired; use writes: "limited" to hold automated renewals and retries while allowing customer checkouts and cancellations, or writes: "full" to run them`,
			}
		}
		return err
	}
	b.UpdateMerchantControlsParams = params
	return nil
}
