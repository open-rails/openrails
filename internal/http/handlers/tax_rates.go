package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// CreateTaxRate handles POST /v1/tax-rates.
func CreateTaxRate(r *httprequest.Request) {
	var req billing.CreateTaxRateParams
	if !r.BindJSON(&req) {
		return
	}
	answerTaxRate(r, http.StatusCreated, func(svc *billingservice.Service) (*billing.TaxRate, error) {
		return svc.CreateTaxRate(r.Request.Context(), req)
	})
}

// ListTaxRates handles GET /v1/tax-rates.
func ListTaxRates(r *httprequest.Request) {
	var params billing.TaxRateListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	answerTaxRate(r, http.StatusOK, func(svc *billingservice.Service) (billing.ListPage[billing.TaxRate], error) {
		return svc.ListTaxRates(r.Request.Context(), params)
	})
}

// GetTaxRate handles GET /v1/tax-rates/{id}.
func GetTaxRate(r *httprequest.Request) {
	id, ok := taxRateIDParam(r)
	if !ok {
		return
	}
	answerTaxRate(r, http.StatusOK, func(svc *billingservice.Service) (*billing.TaxRate, error) {
		return svc.GetTaxRate(r.Request.Context(), id)
	})
}

// UpdateTaxRate handles PATCH /v1/tax-rates/{id}.
func UpdateTaxRate(r *httprequest.Request) {
	id, ok := taxRateIDParam(r)
	if !ok {
		return
	}
	var req billing.UpdateTaxRateParams
	if !r.BindJSON(&req) {
		return
	}
	answerTaxRate(r, http.StatusOK, func(svc *billingservice.Service) (*billing.TaxRate, error) {
		return svc.UpdateTaxRate(r.Request.Context(), id, req)
	})
}

func answerTaxRate[T any](r *httprequest.Request, status int, op func(*billingservice.Service) (T, error)) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := op(svc)
	if err != nil {
		writeRefusal(r, err, "tax rate operation failed")
		return
	}
	r.JSON(status, out)
}

func taxRateIDParam(r *httprequest.Request) (billing.TaxRateID, bool) {
	id, err := billing.ParseTaxRateID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "Tax rate not found.").WithParam("id"))
		return billing.TaxRateID{}, false
	}
	return id, true
}
