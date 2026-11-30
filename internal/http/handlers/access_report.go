package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/accessreport"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// accessReports is the runtime's, or a refusal when the request has none.
func accessReports(r *httprequest.Request) (*accessreport.Reports, bool) {
	if r.State == nil || r.State.DB == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "access reports unavailable")
		return nil, false
	}
	return r.State.AccessReports(), true
}

// StartAccessReport handles POST /v1/merchant/access-report.
func StartAccessReport(r *httprequest.Request) {
	reports, ok := accessReports(r)
	if !ok {
		return
	}
	out, err := reports.Start(r.Request.Context(), personActor(r))
	if err != nil {
		writeRefusal(r, err, "start access report failed")
		return
	}
	r.JSON(http.StatusAccepted, out)
}

// GetAccessReport handles GET /v1/merchant/access-report.
func GetAccessReport(r *httprequest.Request) {
	reports, ok := accessReports(r)
	if !ok {
		return
	}
	out, err := reports.Get(r.Request.Context())
	if err != nil {
		writeRefusal(r, err, "read access report failed")
		return
	}
	r.SuccessJSON(out)
}

// ListAccessReportLines handles GET /v1/merchant/access-report/lines.
func ListAccessReportLines(r *httprequest.Request) {
	reports, ok := accessReports(r)
	if !ok {
		return
	}
	var params billing.AccessReportLineListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	page, err := reports.Lines(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "list access report lines failed")
		return
	}
	r.SuccessJSON(page)
}
