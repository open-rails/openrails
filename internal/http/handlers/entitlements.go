package handlers

import (
	"time"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// ListEntitlements is one page of the keys customers hold at ?at= (zero:
// now), by customer then key: of the customers ?customer_id= names (comma
// separated), only ?entitlement= keys (repeated) and keys under ?prefix=.
// Without customer_id, the one ?entitlement= key's holders.
func ListEntitlements(r *httprequest.Request) {
	var params billing.EntitlementListParams
	if bindList(r, &params, &params.PageRequest) {
		listEntitlements(r, params)
	}
}

// MyEntitlementListQuery is a customer's own keys' query.
type MyEntitlementListQuery struct {
	billing.PageRequest
	Prefix string    `form:"prefix"`
	At     time.Time `form:"at"`
}

// SelfListEntitlements is one page of the customer's own keys.
func SelfListEntitlements(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	var query MyEntitlementListQuery
	if !bindList(r, &query, &query.PageRequest) {
		return
	}
	listEntitlements(r, billing.EntitlementListParams{PageRequest: query.PageRequest, CustomerIDs: []billing.CustomerID{billing.CustomerID(customer)}, Prefix: query.Prefix, At: query.At})
}

func listEntitlements(r *httprequest.Request, params billing.EntitlementListParams) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.ListEntitlements(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "failed to list entitlements")
		return
	}
	r.SuccessJSON(out)
}

// AppCheckEntitlements answers an application's content gate: which of the
// requested keys the body's customer holds, the keys they hold under each
// requested prefix, at one instant (zero: now), and each key's tenure when
// asked. A current exact-key check with include_validity also answers
// evaluated_at and valid_until.
func AppCheckEntitlements(r *httprequest.Request) {
	var req billing.CheckEntitlementsParams
	if !r.BindJSON(&req) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.CheckEntitlements(r.Request.Context(), req)
	if err != nil {
		writeRefusal(r, err, "entitlement check failed")
		return
	}
	r.SuccessJSON(out)
}
