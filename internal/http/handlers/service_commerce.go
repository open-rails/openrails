package handlers

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// commerceCustomer requires a customer id and the caller's scope over it.
func commerceCustomer(r *httprequest.Request, customerID billing.CustomerID) (billing.CustomerID, bool) {
	id := serviceCustomer(customerID)
	if id == nil {
		r.APIError(api.Coded(billing.CodeInvalidParam, "valid customer_id required").WithParam("customer_id"))
		return billing.CustomerID{}, false
	}
	if !requireServiceCustomerScope(r, *id) {
		return billing.CustomerID{}, false
	}
	return *id, true
}
