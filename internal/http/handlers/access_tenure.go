package handlers

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

func GetAccessTenure(r *httprequest.Request) {
	customer := customerIDParam(r.Param("customer_id"))
	if customer.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid customer_id").WithParam("customer_id"))
		return
	}
	accessTenure(r, customer)
}

func SelfAccessTenure(r *httprequest.Request) {
	if customer, ok := selfAccountCustomer(r); ok {
		accessTenure(r, billing.CustomerID(customer))
	}
}

func accessTenure(r *httprequest.Request, customer billing.CustomerID) {
	var params billing.GetAccessTenureParams
	if !r.BindQuery(&params) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.AccessTenure(r.Request.Context(), customer, params)
	if err != nil {
		writeRefusal(r, err, "failed to read access tenure")
		return
	}
	r.SuccessJSON(out)
}
