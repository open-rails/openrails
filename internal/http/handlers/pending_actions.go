package handlers

import (
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/forecast"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// forecaster is the runtime's, or a refusal when the request has none.
func forecaster(r *httprequest.Request) (*forecast.Forecaster, bool) {
	if r.State == nil || r.State.DB == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "pending actions unavailable")
		return nil, false
	}
	return r.State.Forecaster(), true
}

// GetForecast handles GET /v1/merchant/forecast: what OpenRails would do for
// the merchant were its controls open, written nowhere.
func GetForecast(r *httprequest.Request) {
	f, ok := forecaster(r)
	if !ok {
		return
	}
	var params billing.ForecastParams
	if !r.BindQuery(&params) {
		return
	}
	var at time.Time
	if params.At != nil {
		at = *params.At
	}
	out, err := f.Forecast(r.Request.Context(), at)
	if err != nil {
		writeRefusal(r, err, "forecast failed")
		return
	}
	r.SuccessJSON(out)
}

// ListPendingActions handles GET /v1/merchant/pending-actions.
func ListPendingActions(r *httprequest.Request) {
	f, ok := forecaster(r)
	if !ok {
		return
	}
	var params billing.PendingActionListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	page, err := f.ListPendingActions(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "list pending actions failed")
		return
	}
	r.SuccessJSON(page)
}

// ApprovePendingActions handles POST /v1/merchant/pending-actions/approve.
func ApprovePendingActions(r *httprequest.Request) { decidePendingActions(r, forecast.Approve) }

// DenyPendingActions handles POST /v1/merchant/pending-actions/deny.
func DenyPendingActions(r *httprequest.Request) { decidePendingActions(r, forecast.Deny) }

func decidePendingActions(r *httprequest.Request, decision forecast.Decision) {
	f, ok := forecaster(r)
	if !ok {
		return
	}
	var params billing.PendingActionDecisionParams
	if !r.BindJSON(&params) {
		return
	}
	ctx := destructive.BindAdmissions(r.Request.Context(), r.State.DestructiveAdmissions)
	out, err := f.Decide(ctx, decision, params)
	if err != nil {
		writeRefusal(r, err, "decide pending actions failed")
		return
	}
	r.SuccessJSON(out)
}
