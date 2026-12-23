package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// ListCustomers lists the merchant's customers, newest first.
func ListCustomers(r *httprequest.Request) {
	var params billing.CustomerListParams
	if !r.BindQuery(&params) {
		return
	}
	var ok bool
	if params.PageRequest, ok = r.Page(); !ok {
		return
	}
	if params.IDs, ok = listIDs(r, params.IDs); !ok {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	page, err := svc.ListCustomers(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "customer list failed")
		return
	}
	r.SuccessJSON(page)
}

// GetCustomer reads one customer.
func GetCustomer(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.GetCustomer(r.Request.Context(), customer)
	if err != nil {
		writeRefusal(r, err, "customer read failed")
		return
	}
	r.SuccessJSON(out)
}

// DeleteCustomer is the customer's account deletion: its live
// subscriptions canceled, its personal data erased, its billing kept.
func DeleteCustomer(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	var params billing.DeleteCustomerParams
	if !r.BindOptionalJSON(&params) {
		return
	}
	result, err := svc.DeleteCustomer(r.Request.Context(), customer, params)
	if err != nil {
		writeRefusal(r, err, "customer deletion failed")
		return
	}
	if result.State == billing.CustomerErasureHeld {
		r.JSON(http.StatusAccepted, result)
		return
	}
	r.SuccessJSON(result)
}

// CreateCustomer ensures one customer exists and returns the customer record.
func CreateCustomer(r *httprequest.Request) {
	var params billing.CreateCustomerParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.CreateCustomer(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "customer create failed")
		return
	}
	r.JSON(http.StatusCreated, out)
}

// EnsureCustomers makes the customers the body names that OpenRails has not
// billed yet.
func EnsureCustomers(r *httprequest.Request) {
	var params billing.EnsureCustomersParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	if err := svc.EnsureCustomers(r.Request.Context(), params.CustomerIDs); err != nil {
		writeRefusal(r, err, "customer ensure failed")
		return
	}
	r.SuccessJSON(billing.EnsureCustomersResult{CustomerIDs: params.CustomerIDs})
}
