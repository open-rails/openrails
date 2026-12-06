package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing/ops"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/shared/apperr"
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
	if refuseRetiredControlsField(r) {
		return
	}
	var params ops.UpdateMerchantControlsParams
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

// refuseRetiredControlsField fails loudly when a client sends retired control
// keys such as rebills_held rather than letting them fall through as generic
// unknown fields or be silently ignored.
func refuseRetiredControlsField(r *httprequest.Request) bool {
	if ct := r.Header("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || (mediaType != "application/json" && !strings.HasSuffix(mediaType, "+json")) {
			return false
		}
	}
	var raw map[string]json.RawMessage
	if err := r.PeekJSON(&raw); err != nil {
		if !errors.Is(err, io.EOF) {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				r.APIError(httprequest.BindError(err))
				return true
			}
		}
		return false
	}
	for key := range raw {
		if strings.EqualFold(key, "rebills_held") {
			writeRefusal(r, apperr.Invalidf(`rebills_held was retired; use writes: "limited" to hold automated renewals and retries while allowing customer checkouts and cancellations, or writes: "full" to run them`).WithParam("rebills_held"), "change merchant controls failed")
			return true
		}
	}
	return false
}
