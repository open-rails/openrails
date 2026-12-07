package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// ListShippingProviders handles GET /v1/shipping-providers.
func ListShippingProviders(r *httprequest.Request) {
	svc, id, ok := pspContext(r)
	if !ok {
		return
	}
	items, err := svc.ShippingProviderConfigurations(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "Shipping provider configuration unavailable")
		return
	}
	r.JSON(http.StatusOK, billing.ListPage[billing.ShippingProviderConfig]{Items: items})
}

// SetShippingProvider handles PUT /v1/shipping-providers/{key}.
func SetShippingProvider(r *httprequest.Request) {
	svc, id, ok := pspContext(r)
	if !ok {
		return
	}
	var request billing.SetShippingProviderParams
	if !r.BindJSON(&request) {
		return
	}
	value, err := svc.SetShippingProviderConfiguration(r.Request.Context(), id, r.Param("key"), request)
	if err != nil {
		writeRefusal(r, err, "Shipping provider configuration failed")
		return
	}
	r.JSON(http.StatusOK, value)
}
