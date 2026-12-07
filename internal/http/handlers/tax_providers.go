package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// ListTaxProviders handles GET /v1/tax-providers.
func ListTaxProviders(r *httprequest.Request) {
	svc, id, ok := pspContext(r)
	if !ok {
		return
	}
	items, err := svc.TaxProviderConfigurations(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "Tax provider configuration unavailable")
		return
	}
	r.JSON(http.StatusOK, billing.ListPage[billing.TaxProviderConfig]{Items: items})
}

// SetTaxProvider handles PUT /v1/tax-providers/{key}.
func SetTaxProvider(r *httprequest.Request) {
	svc, id, ok := pspContext(r)
	if !ok {
		return
	}
	var request billing.SetTaxProviderParams
	if !r.BindJSON(&request) {
		return
	}
	value, err := svc.SetTaxProviderConfiguration(r.Request.Context(), id, r.Param("key"), request)
	if err != nil {
		writeRefusal(r, err, "Tax provider configuration failed")
		return
	}
	r.JSON(http.StatusOK, value)
}
