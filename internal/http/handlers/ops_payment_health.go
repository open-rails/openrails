package handlers

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/signals"
)

// OpsPaymentHealthReader reads the cross-merchant deployment payment health
// rollup for the trailing window. When nil, the handler queries r.State.DB via
// signals.DeploymentPaymentHealth.
type OpsPaymentHealthReader func(ctx context.Context, now time.Time, last string) (billing.DeploymentPaymentHealth, error)

// GetDeploymentPaymentHealth handles GET /v1/deployment/payment-health: a root-only
// cross-merchant rollup of rail health, client portal failures, checkout
// funnel by surface, and top degraded merchants over the trailing window.
func GetDeploymentPaymentHealth(read OpsPaymentHealthReader) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		var params billing.DeploymentPaymentHealthParams
		if !r.BindQuery(&params) {
			return
		}
		if _, _, err := signals.ParseDeploymentHealthWindow(params.Last); err != nil {
			r.APIError(api.NewAPIError(http.StatusBadRequest, billing.ErrorTypeInvalidRequest, billing.CodeInvalidParam, err.Error()).WithParam("last"))
			return
		}
		now := incidentNow(r)
		var (
			res billing.DeploymentPaymentHealth
			err error
		)
		if read != nil {
			res, err = read(r.Request.Context(), now, params.Last)
		} else {
			if r.State == nil || r.State.DB == nil {
				r.ErrorCode(billing.CodeServiceUnavailable, "database not configured")
				return
			}
			res, err = signals.DeploymentPaymentHealth(r.Request.Context(), r.State.DB, now, params.Last)
		}
		if errors.Is(err, signals.ErrInvalidDeploymentHealthWindow) {
			r.APIError(api.NewAPIError(http.StatusBadRequest, billing.ErrorTypeInvalidRequest, billing.CodeInvalidParam, err.Error()).WithParam("last"))
			return
		}
		if err != nil {
			r.InternalError("deployment payment health failed", err)
			return
		}
		r.JSON(http.StatusOK, res)
	}
}
