package handlers

import (
	"errors"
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
// Proposals it approves need what ApproveProposals and each change's own
// route need, asked of can before anything runs.
func ApprovePendingActions(can StaffCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) { decidePendingActions(r, forecast.Approve, can) }
}

// DenyPendingActions handles POST /v1/merchant/pending-actions/deny.
// Proposals it denies are dismissed, needing what DismissProposals needs.
func DenyPendingActions(can StaffCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) { decidePendingActions(r, forecast.Deny, can) }
}

// The proposal routes whose guard a pending-actions decision of proposals
// meets.
const (
	approveProposalsRoute = "POST /v1/merchant/pending-actions/proposals/approve"
	dismissProposalsRoute = "POST /v1/merchant/pending-actions/proposals/dismiss"
)

func decidePendingActions(r *httprequest.Request, decision forecast.Decision, can StaffCan) {
	f, ok := forecaster(r)
	if !ok {
		return
	}
	var params billing.PendingActionDecisionParams
	if !r.BindJSON(&params) {
		return
	}
	by := forecast.Decider{Actor: personActor(r)}
	if len(params.Proposals) > 0 && !params.DryRun {
		route := approveProposalsRoute
		if decision == forecast.Deny {
			route = dismissProposalsRoute
		}
		if err := can(r, route, 1); err != nil {
			refuseStaffCan(r, err)
			return
		}
		if decision == forecast.Approve {
			by.Authorize = changeAuthorizer(r, can)
		}
	}
	ctx := destructive.BindAdmissions(r.Request.Context(), r.State.DestructiveAdmissions)
	out, err := f.Decide(ctx, decision, params, by)
	if err != nil {
		var refused staffCanRefusal
		if errors.As(err, &refused) {
			refuseStaffCan(r, refused.err)
			return
		}
		writeRefusal(r, err, "decide pending actions failed")
		return
	}
	r.SuccessJSON(out)
}
