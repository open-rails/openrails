package handlers

import (
	"errors"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

func ListMeters(r *httprequest.Request) {
	page, ok := r.Page()
	if !ok {
		return
	}
	if r.State == nil || r.State.LedgerService == nil {
		r.ErrorCode(billing.CodeInternalError, "billing service unavailable")
		return
	}
	out, err := r.State.LedgerService.ListUsageMeters(r.Request.Context(), page)
	if err != nil {
		writeMeteringError(r, err)
		return
	}
	r.JSON(http.StatusOK, out)
}

func GetMeter(r *httprequest.Request) {
	meter, ok := loadMeter(r)
	if !ok {
		return
	}
	r.JSON(http.StatusOK, meter)
}

// QueryMeter aggregates a meter's deduplicated raw usage events by declared
// dimensions, customer, and calendar time buckets.
func QueryMeter(r *httprequest.Request) {
	key, ok := meterKeyParam(r, "key")
	if !ok {
		return
	}
	var params billing.QueryMeterParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	out, err := svc.QueryMeter(r.Request.Context(), key, params)
	if err != nil {
		writeRefusal(r, err, "meter query failed")
		return
	}
	r.SuccessJSON(out)
}

// SetMeter declares the meter under the path's key.
func SetMeter(r *httprequest.Request) {
	var params billing.SetMeterParams
	if !r.BindJSON(&params) {
		return
	}
	key, ok := meterKeyParam(r, "key")
	if !ok {
		return
	}
	meter := catalogrules.Meter{Key: key, EventType: params.EventType, ValueProperty: params.ValueProperty, Aggregation: params.Aggregation, Unit: params.Unit, Dimensions: params.Dimensions}
	if err := catalogrules.ValidateMeter("meter", &meter); err != nil {
		writeMeteringValidationError(r, billing.CodeUsageMeterInvalid, err)
		return
	}
	svc, ok := catalogManager(r)
	if !ok {
		return
	}
	if err := svc.SetUsageMeter(r.Request.Context(), meter, params.ExpectedRevision); err != nil {
		writeMeteringError(r, err)
		return
	}
	stored, err := r.State.LedgerService.GetUsageMeter(r.Request.Context(), meter.Key)
	if err != nil {
		writeMeteringError(r, err)
		return
	}
	r.JSON(http.StatusOK, stored)
}

func meterKeyParam(r *httprequest.Request, name string) (string, bool) {
	key := r.Param(name)
	if err := syntax.ValidateApplicationKey(key, "meter"); err != nil {
		r.APIError(invalidParam(name, err.Error()))
		return "", false
	}
	return key, true
}

func loadMeter(r *httprequest.Request) (*billing.Meter, bool) {
	key, ok := meterKeyParam(r, "key")
	if !ok {
		return nil, false
	}
	if r.State == nil || r.State.LedgerService == nil {
		r.ErrorCode(billing.CodeInternalError, "billing service unavailable")
		return nil, false
	}
	meter, err := r.State.LedgerService.GetUsageMeter(r.Request.Context(), key)
	if err != nil {
		writeMeteringError(r, err)
		return nil, false
	}
	return meter, true
}

func writeMeteringValidationError(r *httprequest.Request, code billing.ErrorCode, err error) {
	r.APIError(api.NewAPIError(http.StatusBadRequest, billing.ErrorTypeInvalidRequest, code, err.Error()))
}

func writeMeteringError(r *httprequest.Request, err error) {
	var status int
	var code billing.ErrorCode
	switch {
	case errors.Is(err, ledger.ErrUsageMeterNotFound):
		r.APIError(api.NewAPIError(http.StatusNotFound, billing.ErrorTypeInvalidRequest, billing.CodeResourceNotFound, err.Error()).WithParam("usage_meter"))
		return
	case errors.Is(err, ledger.ErrMeterInUse):
		status, code = http.StatusConflict, billing.CodeMeterInUse
	case errors.Is(err, ledger.ErrMeterPriceConflict):
		status, code = http.StatusConflict, billing.CodeMeterPriceConflict
	default:
		writeRefusal(r, err, "metering operation failed")
		return
	}
	r.APIError(api.NewAPIError(status, billing.ErrorTypeInvalidRequest, code, err.Error()))
}
