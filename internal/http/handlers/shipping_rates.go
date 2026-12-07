package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// CreateShippingRate handles POST /v1/shipping-rates.
func CreateShippingRate(r *httprequest.Request) {
	var req billing.CreateShippingRateParams
	if !r.BindJSON(&req) {
		return
	}
	answerShippingRate(r, http.StatusCreated, func(svc *billingservice.Service) (*billing.ShippingRate, error) {
		return svc.CreateShippingRate(r.Request.Context(), req)
	})
}

// ListShippingRates handles GET /v1/shipping-rates.
func ListShippingRates(r *httprequest.Request) {
	var params billing.ShippingRateListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	answerShippingRate(r, http.StatusOK, func(svc *billingservice.Service) (billing.ListPage[billing.ShippingRate], error) {
		return svc.ListShippingRates(r.Request.Context(), params)
	})
}

// GetShippingRate handles GET /v1/shipping-rates/{id}.
func GetShippingRate(r *httprequest.Request) {
	id, ok := shippingRateIDParam(r)
	if !ok {
		return
	}
	answerShippingRate(r, http.StatusOK, func(svc *billingservice.Service) (*billing.ShippingRate, error) {
		return svc.GetShippingRate(r.Request.Context(), id)
	})
}

// UpdateShippingRate handles PATCH /v1/shipping-rates/{id}.
func UpdateShippingRate(r *httprequest.Request) {
	id, ok := shippingRateIDParam(r)
	if !ok {
		return
	}
	var req billing.UpdateShippingRateParams
	if !r.BindJSON(&req) {
		return
	}
	answerShippingRate(r, http.StatusOK, func(svc *billingservice.Service) (*billing.ShippingRate, error) {
		return svc.UpdateShippingRate(r.Request.Context(), id, req)
	})
}

func answerShippingRate[T any](r *httprequest.Request, status int, op func(*billingservice.Service) (T, error)) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := op(svc)
	if err != nil {
		writeRefusal(r, err, "shipping rate operation failed")
		return
	}
	r.JSON(status, out)
}

func shippingRateIDParam(r *httprequest.Request) (billing.ShippingRateID, bool) {
	id, err := billing.ParseShippingRateID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "Shipping rate not found.").WithParam("id"))
		return billing.ShippingRateID{}, false
	}
	return id, true
}
