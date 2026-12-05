package handlers

import (
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
)

// ListAllowances is one page of the merchant's allowances, by key.
func ListAllowances(r *httprequest.Request) {
	page, ok := r.Page()
	if !ok {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	out, err := svc.ListAllowances(r.Request.Context(), page)
	if err != nil {
		writeRefusal(r, err, "catalog operation failed")
		return
	}
	r.JSON(http.StatusOK, out)
}

// GetAllowance reads the allowance under the path's key.
func GetAllowance(r *httprequest.Request) {
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	out, err := svc.GetAllowance(r.Request.Context(), r.Param("key"))
	if err != nil {
		writeRefusal(r, err, "catalog operation failed")
		return
	}
	r.JSON(http.StatusOK, out)
}

// SetAllowance declares the allowance under the path's key whole.
func SetAllowance(r *httprequest.Request) {
	var params billing.SetAllowanceParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	out, err := svc.SetAllowance(r.Request.Context(), r.Param("key"), params)
	if err != nil {
		writeRefusal(r, err, "catalog operation failed")
		return
	}
	r.JSON(http.StatusOK, out)
}

// ListCustomerAllowances is where ?customer_id= stands on every allowance.
func ListCustomerAllowances(r *httprequest.Request) {
	var query billing.CustomerAllowanceListParams
	if !r.BindQuery(&query) {
		return
	}
	id := query.CustomerID
	if id.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidCustomerID, "").WithParam("customer_id"))
		return
	}
	if !requireServiceCustomerScope(r, id) {
		return
	}
	listCustomerAllowances(r, billing.CustomerID(id))
}

// ListMyAllowances is where the signed-in customer stands on every allowance:
// its own read issues what its credit allowances owe first.
func ListMyAllowances(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.ListMyAllowances(r.Request.Context(), customer)
	if err != nil {
		writeRefusal(r, err, "allowance read failed")
		return
	}
	r.SuccessJSON(out)
}

func listCustomerAllowances(r *httprequest.Request, customer billing.CustomerID) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.ListCustomerAllowances(r.Request.Context(), customer)
	if err != nil {
		writeRefusal(r, err, "allowance read failed")
		return
	}
	r.SuccessJSON(out)
}

// RefillCustomerAllowance refills a customer's allowance now. The staff
// action audit records who refilled it and why.
func RefillCustomerAllowance(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	var params billing.RefillCustomerAllowanceParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, refilled, err := svc.RefillCustomerAllowance(r.Request.Context(), billing.CustomerID(customer), params)
	if err != nil {
		writeRefusal(r, err, "allowance refill failed")
		return
	}
	fields := []any{"actor", resolveActorIdentity(r), "event", "admin_allowance_refill", "customer_id", customer.String(),
		"allowance", strings.TrimSpace(params.Allowance), "source_id", strings.TrimSpace(params.SourceID), "reason", strings.TrimSpace(params.Reason),
		"window_starts_at", out.WindowStartsAt, "replayed", !refilled, "request_id", r.RequestID()}
	if mid, found := merchant.FromContext(r.Request.Context()); found {
		fields = append(fields, "merchant_id", mid.String())
	}
	r.Log.With(fields...).InfoContext(r.Request.Context(), "admin allowance refill processed")
	r.SuccessJSON(out)
}

// SyncUsage is a gate's usage sync: its events are taken, its usage holds
// are replaced and each view it names is answered. The sync answers 200;
// each refused event carries its own error.
func SyncUsage(r *httprequest.Request) {
	var params billing.SyncUsageParams
	if !r.BindJSON(&params) {
		return
	}
	if !requireMerchantRoutePrincipal(r) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.SyncUsage(r.Request.Context(), params, func(c billing.CustomerID) bool { return serviceCustomerScopeAllows(r, c) })
	if err != nil {
		writeRefusal(r, err, "usage sync failed")
		return
	}
	stampRefusals(r, out.Refused)
	r.JSON(http.StatusOK, out)
}

// CreateUsageEvents takes a batch of usage events: 200, each refused event
// carrying its own error.
func CreateUsageEvents(r *httprequest.Request) {
	var params billing.CreateUsageEventsParams
	if !r.BindJSON(&params) {
		return
	}
	if !requireMerchantRoutePrincipal(r) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.CreateUsageEvents(r.Request.Context(), params, func(c billing.CustomerID) bool { return serviceCustomerScopeAllows(r, c) })
	if err != nil {
		writeRefusal(r, err, "usage events failed")
		return
	}
	stampRefusals(r, out.Refused)
	r.JSON(http.StatusOK, out)
}

// stampRefusals names the request in each refused event's error.
func stampRefusals(r *httprequest.Request, refused []billing.UsageEventRefusal) {
	for i := range refused {
		if refused[i].Error != nil {
			refused[i].Error.RequestID = r.RequestID()
		}
	}
}

// Consume decides a strict admission exactly: 201 with the consumption, 200
// with a replay, a refusal, or nothing taken.
func Consume(r *httprequest.Request) {
	var params billing.AdmitParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, created, err := svc.Consume(r.Request.Context(), r.Header("Idempotency-Key"), params)
	if err != nil {
		writeRefusal(r, err, "consumption failed")
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	r.JSON(status, out)
}

// ReverseConsumption reverses a consumption: its units count no more.
func ReverseConsumption(r *httprequest.Request) {
	id, err := billing.ParseConsumptionID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "id must be a consumption id (csm_…)").WithParam("id"))
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.ReverseConsumption(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "consumption reversal failed")
		return
	}
	r.JSON(http.StatusOK, out)
}
