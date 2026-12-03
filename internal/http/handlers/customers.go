package handlers

import (
	"errors"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/erasure"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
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

// EraseCustomer erases one customer's personal data and keeps its billing.
func EraseCustomer(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	mid, err := merchant.Require(r.Request.Context())
	if err != nil {
		writeRefusal(r, err, "merchant unresolved")
		return
	}
	if r.State.DestructiveAdmissions == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "")
		return
	}
	err = erasure.Customer(r.Request.Context(), r.State.DB, r.State.DestructiveAdmissions, mid, customer.UUID())
	if errors.Is(err, destructive.ErrDrainsBusy) {
		r.ErrorCode(billing.CodeServiceUnavailable, "the erasure drains are busy; retry later")
		return
	}
	if err != nil {
		writeRefusal(r, err, "customer erasure failed")
		return
	}
	r.NoContent()
}
