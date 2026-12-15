package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/modules/catalog"
)

// CreateCustomerPriceOverride handles POST /v1/customers/{customer_id}/price-overrides.
func CreateCustomerPriceOverride(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	var req billing.CreateCustomerPriceOverrideParams
	if !r.BindJSON(&req) {
		return
	}
	answerCustomerPriceOverride(r, http.StatusCreated, func(svc *catalog.CustomerPriceOverrideService) (*billing.CustomerPriceOverride, error) {
		return svc.Create(r.Request.Context(), customer, req)
	})
}

// ListCustomerPriceOverrides handles GET /v1/customers/{customer_id}/price-overrides.
func ListCustomerPriceOverrides(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	var params billing.CustomerPriceOverrideListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	answerCustomerPriceOverride(r, http.StatusOK, func(svc *catalog.CustomerPriceOverrideService) (billing.ListPage[billing.CustomerPriceOverride], error) {
		return svc.List(r.Request.Context(), customer, params)
	})
}

// GetCustomerPriceOverride handles GET /v1/customers/{customer_id}/price-overrides/{id}.
func GetCustomerPriceOverride(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	id, ok := customerPriceOverrideIDParam(r, "id")
	if !ok {
		return
	}
	answerCustomerPriceOverride(r, http.StatusOK, func(svc *catalog.CustomerPriceOverrideService) (*billing.CustomerPriceOverride, error) {
		return svc.Get(r.Request.Context(), customer, id)
	})
}

// SupersedeCustomerPriceOverride handles POST /v1/customers/{customer_id}/price-overrides/{id}/supersede.
func SupersedeCustomerPriceOverride(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	id, ok := customerPriceOverrideIDParam(r, "id")
	if !ok {
		return
	}
	var req billing.SupersedeCustomerPriceOverrideParams
	if !r.BindJSON(&req) {
		return
	}
	answerCustomerPriceOverride(r, http.StatusOK, func(svc *catalog.CustomerPriceOverrideService) (*billing.CustomerPriceOverride, error) {
		return svc.Supersede(r.Request.Context(), customer, id, req)
	})
}

func customerPriceOverrideService(r *httprequest.Request) (*catalog.CustomerPriceOverrideService, bool) {
	if r.State == nil || r.State.CustomerPriceOverrides == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "customer price overrides unavailable")
		return nil, false
	}
	return r.State.CustomerPriceOverrides, true
}

func answerCustomerPriceOverride[T any](r *httprequest.Request, status int, op func(*catalog.CustomerPriceOverrideService) (T, error)) {
	svc, ok := customerPriceOverrideService(r)
	if !ok {
		return
	}
	out, err := op(svc)
	if err != nil {
		writeRefusal(r, err, "customer price override operation failed")
		return
	}
	r.JSON(status, out)
}

func customerPriceOverrideIDParam(r *httprequest.Request, name string) (billing.CustomerPriceOverrideID, bool) {
	id, err := billing.ParseCustomerPriceOverrideID(r.Param(name))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "Customer price override not found.").WithParam(name))
		return billing.CustomerPriceOverrideID{}, false
	}
	return id, true
}
