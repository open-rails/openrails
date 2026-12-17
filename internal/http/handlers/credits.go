package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	billingservice "github.com/open-rails/openrails/internal/service"
)

// customerParam reads the {customer_id} path value of a merchant route.
func customerParam(r *httprequest.Request) (billing.CustomerID, bool) {
	id, err := billing.ParseCustomerID(r.Param("customer_id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidCustomerID, "").WithParam("customer_id"))
		return billing.CustomerID{}, false
	}
	return id, requireServiceCustomerScope(r, id)
}

// customerRefParam reads the {customer_id} path value of a merchant route
// that names a customer by its id or by the merchant's key for it.
func customerRefParam(r *httprequest.Request) (billing.CustomerID, bool) {
	if !requireMerchantRoutePrincipal(r) {
		return billing.CustomerID{}, false
	}
	svc, ok := billingService(r)
	if !ok {
		return billing.CustomerID{}, false
	}
	id, err := svc.CustomerByRef(r.Request.Context(), r.Param("customer_id"))
	if err != nil {
		writeRefusal(r, err, "customer lookup failed")
		return id, false
	}
	return id, true
}

// requireServiceCustomerScope refuses a merchant route the staff gate did
// not authorize. Staff act on any customer of their merchant.
func requireServiceCustomerScope(r *httprequest.Request, _ billing.CustomerID) bool {
	return requireMerchantRoutePrincipal(r)
}

// serviceCustomerScopeAllows reports what requireServiceCustomerScope would
// decide, without answering.
func serviceCustomerScopeAllows(r *httprequest.Request, _ billing.CustomerID) bool {
	_, ok := r.Staff()
	return ok
}

// requireMerchantRoutePrincipal is a merchant handler's own check that the
// staff gate authorized the request.
func requireMerchantRoutePrincipal(r *httprequest.Request) bool {
	if _, ok := r.Staff(); ok {
		return true
	}
	r.ErrorCode(billing.CodeAuthenticationRequired, "")
	return false
}

// billingService is the request's singleton billing service, or an answered 500.
func billingService(r *httprequest.Request) (*billingservice.Service, bool) {
	svc, err := billingservice.For(r.Log, r.State)
	if err != nil {
		r.InternalError("billing service unavailable", err)
		return nil, false
	}
	return svc, true
}

// CreateWalletGrant grants prepaid credit to one customer. It answers 201, or
// 200 when the grant replayed one already made.
func CreateWalletGrant(r *httprequest.Request) {
	var params billing.CreateCreditGrantParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	grant, err := svc.CreateWalletGrant(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "wallet grant failed")
		return
	}
	status := http.StatusCreated
	if grant.Replayed {
		status = http.StatusOK
	}
	r.JSON(status, grant)
}

// CreateWalletGrants grants prepaid credit across customers, all or none.
// It answers 201, or 200 when every grant replayed one already made.
func CreateWalletGrants(r *httprequest.Request) {
	var params billing.CreateCreditGrantBatchParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	grants, err := svc.CreateWalletGrants(r.Request.Context(), params.Items)
	if err != nil {
		writeRefusal(r, err, "wallet grant failed")
		return
	}
	status := http.StatusOK
	for _, grant := range grants {
		if !grant.Replayed {
			status = http.StatusCreated
		}
	}
	r.JSON(status, billing.CreateCreditGrantBatchResult{Items: grants})
}

// ListWalletGrants lists a customer's wallet grants, newest first.
func ListWalletGrants(r *httprequest.Request) {
	var params billing.CreditGrantListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	var ok bool
	if params.IDs, ok = listIDs(r, params.IDs); !ok {
		return
	}
	if params.IDs == nil {
		id := params.CustomerID
		if id.IsZero() {
			r.APIError(api.Coded(billing.CodeInvalidCustomerID, "customer_id is required").WithParam("customer_id"))
			return
		}
		if !requireServiceCustomerScope(r, id) {
			return
		}
		params.CustomerID = id
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	page, err := svc.ListWalletGrants(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "wallet grant list failed")
		return
	}
	r.SuccessJSON(page)
}

func walletGrantParam(r *httprequest.Request) (billing.CreditGrantID, bool) {
	id, err := billing.ParseCreditGrantID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid credit grant id").WithParam("id"))
		return billing.CreditGrantID{}, false
	}
	return id, requireMerchantRoutePrincipal(r)
}

// GetWalletGrant reads one wallet grant.
func GetWalletGrant(r *httprequest.Request) {
	id, ok := walletGrantParam(r)
	if !ok {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	grant, err := svc.GetWalletGrant(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "wallet grant read failed")
		return
	}
	r.SuccessJSON(grant)
}

// ListWalletTransactions lists a customer's wallet transactions in one currency.
func ListWalletTransactions(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	var params billing.CreditTransactionListParams
	if !bindList(r, &params, &params.PageRequest) {
		return
	}
	if params.IDs, ok = listIDs(r, params.IDs); !ok {
		return
	}
	listWalletTransactions(r, customer, params)
}

// MyWalletTransactionListQuery is a customer's own wallet transactions' query.
type MyWalletTransactionListQuery struct {
	billing.PageRequest
	Currency string `form:"currency"`
}

func listWalletTransactions(r *httprequest.Request, customer billing.CustomerID, params billing.CreditTransactionListParams) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	page, err := svc.ListWalletTransactions(r.Request.Context(), customer, params)
	if err != nil {
		writeRefusal(r, err, "wallet transaction list failed")
		return
	}
	r.SuccessJSON(page)
}

// GetWallet returns a customer's wallet in one currency, with what it owes
// there.
func GetWallet(r *httprequest.Request) {
	customer, ok := customerParam(r)
	if !ok {
		return
	}
	var q billing.GetCreditBalanceParams
	if !r.BindQuery(&q) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	wallet, err := svc.GetWallet(r.Request.Context(), customer, string(q.Currency))
	if err != nil {
		writeRefusal(r, err, "wallet read failed")
		return
	}
	r.SuccessJSON(wallet)
}
