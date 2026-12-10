package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// PreviewPSPRouting handles POST /v1/psps/routing-preview: which PSP a
// purchase for this price would use, and why every other PSP was passed over,
// without creating a session.
func PreviewPSPRouting(r *httprequest.Request) {
	var req billing.PreviewPSPRoutingParams
	if !r.BindJSON(&req) {
		return
	}
	if r.State == nil || r.State.Collector == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "billing service unavailable")
		return
	}
	out, err := r.State.Collector.PreviewPSPRouting(r.Request.Context(), req)
	if err != nil {
		writeRefusal(r, err, "PSP routing preview failed")
		return
	}
	r.JSON(http.StatusOK, out)
}
