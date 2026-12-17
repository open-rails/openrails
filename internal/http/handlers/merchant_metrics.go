package handlers

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/billingauth"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/metrics"
	billingservice "github.com/open-rails/openrails/internal/service"
)

var errOpsAuthUnavailable = errors.New("operator metrics authorization unavailable")

// checkRootOps verifies that the caller holds root:metrics:read via root.
// A nil root fails closed with permission_required; non-gate errors are
// tagged so callers map them to authorization_unavailable.
func checkRootOps(r *httprequest.Request, root RootCan) error {
	if root == nil {
		return billingauth.Refusal(billing.CodePermissionRequired, "operator metrics need "+string(billing.RootMetricsRead))
	}
	err := root(r)
	if err == nil {
		return nil
	}
	var gate billingauth.GateError
	if errors.As(err, &gate) && gate.Code != "" {
		return err
	}
	return fmt.Errorf("%w: %w", errOpsAuthUnavailable, err)
}

// MerchantMetricsSchema handles GET /v1/metrics/schema: the registry
// dump (measures + formulas + dims + caveats + examples) —
// the client/LLM context document. Operator-group (ops) measures are
// included only when the caller holds root:metrics:read.
func MerchantMetricsSchema(root RootCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		includeOps, ok := callerIsRoot(r, root)
		if !ok {
			return
		}
		r.JSON(http.StatusOK, metrics.SchemaFor(includeOps))
	}
}

// MerchantMetricsQuery handles POST /v1/metrics/query. Validation errors
// come back all at once with corrective context (did-you-mean + valid lists).
// Days are the merchant's accounting timezone's; a relative range ends today
// there, on the deployment's clock. Operator-group (ops) measures require
// root:metrics:read.
func MerchantMetricsQuery(root RootCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		svc := r.State.MetricsService
		if svc == nil {
			r.ErrorCode(billing.CodeServiceUnavailable, "metrics service not configured")
			return
		}
		q, verr := metrics.DecodeQuery(r.Request.Body)
		if verr == nil {
			zone, err := svc.Zone(r.Request.Context())
			if err != nil {
				r.InternalError("metrics query failed", err)
				return
			}
			var plan *metrics.Plan
			plan, verr = metrics.ValidateIn(q, incidentNow(r), zone)
			if verr == nil {
				if plan.ReadsOps() {
					if err := checkRootOps(r, root); err != nil {
						refuseStaffCan(r, err)
						return
					}
				}
				if plan.ReadsUsage() {
					if err := r.State.RequireEventStore("a usage measure"); err != nil {
						writeRefusal(r, err, "metrics query refused")
						return
					}
				}
				res, err := svc.Execute(r.Request.Context(), plan)
				if err != nil {
					writeRefusal(r, err, "metrics query failed")
					return
				}
				r.JSON(http.StatusOK, res)
				return
			}
		}
		r.APIError(api.NewAPIError(http.StatusBadRequest, billing.ErrorTypeInvalidRequest, billing.CodeMetricsQueryInvalid, verr.Error()).
			WithMetadata(map[string]any{"errors": verr.Errors}))
	}
}

// MerchantMetricsBatch handles POST /v1/metrics/batch: each query's answer
// on its own line (application/x-ndjson) as soon as it is computed, the
// page's settlement first. A query's refusal is its own line; the batch is
// refused only as a whole body. Operator-group (ops) measures require
// root:metrics:read.
func MerchantMetricsBatch(root RootCan) func(r *httprequest.Request) {
	return func(r *httprequest.Request) {
		svc := r.State.MetricsService
		if svc == nil {
			r.ErrorCode(billing.CodeServiceUnavailable, "metrics service not configured")
			return
		}
		var params billing.QueryMetricsBatchParams
		if !r.BindJSON(&params) {
			return
		}
		if n := len(params.Queries); (n == 0 && params.Page == nil) || n > metrics.MaxBatch {
			r.APIError(api.NewAPIError(http.StatusBadRequest, billing.ErrorTypeInvalidRequest, billing.CodeInvalidParam,
				fmt.Sprintf("a batch asks a page or 1 to %d queries", metrics.MaxBatch)).WithParam("queries"))
			return
		}
		seen := map[string]bool{}
		for i, q := range params.Queries {
			if q.ID == "" || seen[q.ID] {
				r.APIError(api.NewAPIError(http.StatusBadRequest, billing.ErrorTypeInvalidRequest, billing.CodeInvalidParam,
					"each query has an id unique in the batch").WithParam(fmt.Sprintf("queries[%d].id", i)))
				return
			}
			seen[q.ID] = true
		}
		var opsChecked bool
		var opsErr error
		allow := func(plan *metrics.Plan) error {
			if plan.ReadsOps() {
				if !opsChecked {
					opsErr = checkRootOps(r, root)
					opsChecked = true
				}
				if opsErr != nil {
					return opsErr
				}
			}
			if plan.ReadsUsage() {
				return r.State.RequireEventStore("a usage measure")
			}
			return nil
		}
		line := r.Lines(http.StatusOK)
		settled := func(page metrics.Page) {
			out := billing.MetricsPageAnswer{Range: page.Range, Timezone: page.Timezone,
				Currencies: make([]catalog.Currency, len(page.Currencies)), Products: page.Products, ClearedProducts: page.ClearedProducts, Freshness: page.Freshness}
			for i, code := range page.Currencies {
				out.Currencies[i] = catalog.Currency(code)
			}
			if page.Currency != "" {
				code := catalog.Currency(page.Currency)
				out.Currency = &code
			}
			line(billing.MetricsBatchAnswer{Page: &out})
		}
		answer := func(a metrics.BatchAnswer) {
			out := billing.MetricsBatchAnswer{ID: &a.ID, Products: a.Products, Result: a.Result}
			if a.Currency != "" {
				code := catalog.Currency(a.Currency)
				out.Currency = &code
			}
			switch {
			case a.Invalid != nil:
				out.Error = &billing.ErrorDetails{Type: billing.ErrorTypeInvalidRequest, Code: billing.CodeMetricsQueryInvalid,
					Message: a.Invalid.Error(), Metadata: map[string]any{"errors": a.Invalid.Errors}}
			case a.Err != nil:
				var gate billingauth.GateError
				switch {
				case errors.As(a.Err, &gate) && gate.Code != "":
					details := billingauth.RefusalError(gate).ToResponse().Error
					out.Error = &details
				case errors.Is(a.Err, errOpsAuthUnavailable):
					r.Log.WarnContext(r.Request.Context(), "metrics batch: could not ask whether the caller holds root", logx.Err(a.Err), "request_id", r.RequestID(), "query", a.ID)
					details := api.Coded(billing.CodeAuthorizationUnavailable, "").ToResponse().Error
					out.Error = &details
				default:
					if refusal := billingservice.RefusalOf(a.Err); refusal != nil {
						details := refusal.ToResponse().Error
						out.Error = &details
					} else {
						r.Log.ErrorContext(r.Request.Context(), "metrics query failed", "error", a.Err, "request_id", r.RequestID(), "query", a.ID)
						out.Error = &billing.ErrorDetails{Type: billing.ErrorTypeAPI, Code: billing.CodeInternalError,
							Message: "metrics query failed", RequestID: r.RequestID()}
					}
				}
			}
			line(out)
		}
		err := svc.Batch(r.Request.Context(), incidentNow(r), params.Page, params.Queries, allow, settled, answer)
		var invalid *metrics.ValidationError
		switch {
		case err == nil:
		case errors.As(err, &invalid):
			r.APIError(api.NewAPIError(http.StatusBadRequest, billing.ErrorTypeInvalidRequest, billing.CodeMetricsQueryInvalid, invalid.Error()).
				WithParam("page.range").WithMetadata(map[string]any{"errors": invalid.Errors}))
		default:
			r.InternalError("metrics batch failed", err)
		}
	}
}

// MerchantRevenueReport handles GET /v1/revenue-report: an
// accounting month's revenue figures, read on the deployment's clock.
func MerchantRevenueReport(r *httprequest.Request) {
	svc := r.State.MetricsService
	if svc == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "metrics service not configured")
		return
	}
	var params billing.GetRevenueReportParams
	if !r.BindQuery(&params) {
		return
	}
	report, err := svc.RevenueReport(r.Request.Context(), params.Month, r.Clock.Now())
	if errors.Is(err, metrics.ErrRevenueMonth) || errors.Is(err, metrics.ErrRevenueMonthAhead) {
		r.APIError(api.NewAPIError(http.StatusBadRequest, billing.ErrorTypeInvalidRequest, billing.CodeInvalidParam, err.Error()).WithParam("month"))
		return
	}
	if err != nil {
		r.InternalError("revenue report failed", err)
		return
	}
	r.JSON(http.StatusOK, report)
}
