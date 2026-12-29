package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// ListProductAccess is one page of product-access windows, newest first:
// of the customers ?customer_id= and the products ?product_id= name (comma
// separated, any when absent); ?live=true keeps those live now, ?ids reads
// named ones.
func ListProductAccess(r *httprequest.Request) {
	var params billing.EntitlementGrantListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.ListProductAccess(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "failed to list product access")
		return
	}
	r.SuccessJSON(out)
}

// CreateProductAccess grants one product free to one customer.
func CreateProductAccess(r *httprequest.Request) {
	var req billing.CreateEntitlementGrantParams
	if !r.BindJSON(&req) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	granted, err := svc.CreateProductAccess(r.Request.Context(), r.Header("Idempotency-Key"), req)
	if err != nil {
		writeRefusal(r, err, "failed to grant product access")
		return
	}
	r.JSON(http.StatusCreated, granted)
}

// CreateProductAccessBatch grants a batch of products free, across any
// customers, all or none in one transaction.
func CreateProductAccessBatch(r *httprequest.Request) {
	var req billing.CreateEntitlementGrantBatchParams
	if !r.BindJSON(&req) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	granted, err := svc.GrantProductAccess(r.Request.Context(), r.Header("Idempotency-Key"), req.Items)
	if err != nil {
		writeRefusal(r, err, "failed to grant product access")
		return
	}
	r.JSON(http.StatusCreated, billing.CreateEntitlementGrantBatchResult{Items: granted})
}

// RequestAccessRenewal transitions a batch of customers onto a finite grace
// period for one product, optionally attaching a grandfathered discount and
// queuing an access_renewal_required notice.
func RequestAccessRenewal(r *httprequest.Request) {
	var req billing.RequestAccessRenewalParams
	if !r.BindJSON(&req) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	result, err := svc.RequestAccessRenewal(r.Request.Context(), r.Header("Idempotency-Key"), req)
	if err != nil {
		writeRefusal(r, err, "failed to request access renewal")
		return
	}
	r.SuccessJSON(result)
}

// RevokeProductAccess revokes a product-access window with the reason; a window
// not yet started is removed. Revoking again changes nothing.
func RevokeProductAccess(r *httprequest.Request) {
	id, err := billing.ParseEntitlementGrantID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid entitlement grant id").WithParam("id"))
		return
	}
	var params billing.RevokeEntitlementGrantParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	if err := svc.RevokeProductAccess(r.Request.Context(), id, params); err != nil {
		writeRefusal(r, err, "failed to revoke product access")
		return
	}
	r.SuccessJSON(billing.DeleteResult{ID: id.String(), Deleted: true})
}
