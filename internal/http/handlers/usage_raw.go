package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// IngestRawUsage handles POST /v1/usage/raw: validates pure decoupled telemetry
// events strictly in memory and writes accepted rows directly to ClickHouse
// raw_usage_events with zero PostgreSQL transactions or locks.
func IngestRawUsage(r *httprequest.Request) {
	var params billing.IngestRawUsageParams
	if !r.BindJSON(&params) {
		return
	}
	if !requireMerchantRoutePrincipal(r) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.IngestRawUsage(r.Request.Context(), params, func(c billing.CustomerID) bool { return serviceCustomerScopeAllows(r, c) })
	if err != nil {
		writeRefusal(r, err, "raw usage ingest failed")
		return
	}
	stampRefusals(r, out.Refusals)
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, out)
}

// ListUsageRatingFailures handles GET /v1/usage/rating-failures.
func ListUsageRatingFailures(r *httprequest.Request) {
	if !requireMerchantRoutePrincipal(r) {
		return
	}
	var params billing.UsageRatingFailureListParams
	if !r.BindQuery(&params) {
		return
	}
	var ok bool
	if params.PageRequest, ok = r.Page(); !ok {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	page, err := svc.ListUsageRatingFailures(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "usage rating failures list failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(page)
}
