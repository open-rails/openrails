package handlers

import (
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/forecast"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// forecaster is the runtime's, or a refusal when the request has none.
func forecaster(r *httprequest.Request) (*forecast.Forecaster, bool) {
	if r.State == nil || r.State.DB == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "forecast unavailable")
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
