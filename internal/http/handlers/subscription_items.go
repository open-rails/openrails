package handlers

import (
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

func parseSubscriptionItemRouteIDs(r *httprequest.Request, needItem bool) (billing.SubscriptionID, billing.SubscriptionItemID, bool) {
	subID, err := billing.ParseSubscriptionID(r.Param("id"))
	if err != nil || subID.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid subscription ID").WithParam("id"))
		return billing.SubscriptionID{}, billing.SubscriptionItemID{}, false
	}
	if !needItem {
		return subID, billing.SubscriptionItemID{}, true
	}
	itemID, err := billing.ParseSubscriptionItemID(r.Param("item_id"))
	if err != nil || itemID.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid subscription item ID").WithParam("item_id"))
		return billing.SubscriptionID{}, billing.SubscriptionItemID{}, false
	}
	return subID, itemID, true
}

func requireCustomerUserID(r *httprequest.Request) (billing.CustomerID, bool) {
	user := r.GetUser()
	if user == nil || strings.TrimSpace(user.ID) == "" {
		r.ErrorCode(billing.CodeAuthenticationRequired, "authentication required")
		return billing.CustomerID{}, false
	}
	cid, err := billing.ParseCustomerID(user.ID)
	if err != nil || cid.IsZero() {
		r.ErrorCode(billing.CodeAuthenticationRequired, "authentication required")
		return billing.CustomerID{}, false
	}
	return cid, true
}

func bindRemoveSubscriptionItemParams(r *httprequest.Request) (billing.RemoveSubscriptionItemParams, bool) {
	var params billing.RemoveSubscriptionItemParams
	if !r.BindQuery(&params) {
		return params, false
	}
	if !r.BindOptionalJSON(&params) {
		return params, false
	}
	return params, true
}

func writeSubscriptionItemChangeResponse(r *httprequest.Request, resp *billing.SubscriptionItemChange) {
	if resp != nil && resp.Status == "processing" {
		r.JSON(http.StatusAccepted, resp)
		return
	}
	r.SuccessJSON(resp)
}

// -- Merchant staff handlers --------------------------------------------------

// AdminListSubscriptionItems lists live recurring items of one subscription.
func AdminListSubscriptionItems(r *httprequest.Request) {
	subID, _, ok := parseSubscriptionItemRouteIDs(r, false)
	if !ok {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	page, err := svc.ListSubscriptionItems(r.Request.Context(), subID)
	if err != nil {
		writeRefusal(r, err, "subscription item request failed")
		return
	}
	r.SuccessJSON(page)
}

// AdminAddSubscriptionItem adds a recurring add-on item to a subscription.
func AdminAddSubscriptionItem(r *httprequest.Request) {
	subID, _, ok := parseSubscriptionItemRouteIDs(r, false)
	if !ok {
		return
	}
	var params billing.AddSubscriptionItemParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.Header("Idempotency-Key"))
	resp, err := svc.AddSubscriptionItem(r.Request.Context(), subID, params, key)
	if err != nil {
		writeRefusal(r, err, "subscription item request failed")
		return
	}
	writeSubscriptionItemChangeResponse(r, resp)
}

// AdminPreviewSubscriptionItemChange quotes adding, updating, or removing a
// subscription item without mutating state.
func AdminPreviewSubscriptionItemChange(r *httprequest.Request) {
	subID, _, ok := parseSubscriptionItemRouteIDs(r, false)
	if !ok {
		return
	}
	var params billing.PreviewSubscriptionItemChangeParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	resp, err := svc.PreviewSubscriptionItemChange(r.Request.Context(), subID, params)
	if err != nil {
		writeRefusal(r, err, "subscription item request failed")
		return
	}
	r.SuccessJSON(resp)
}

// AdminUpdateSubscriptionItem updates a live subscription item's price, seats,
// or scheduled change.
func AdminUpdateSubscriptionItem(r *httprequest.Request) {
	subID, itemID, ok := parseSubscriptionItemRouteIDs(r, true)
	if !ok {
		return
	}
	var params billing.UpdateSubscriptionItemParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.Header("Idempotency-Key"))
	resp, err := svc.UpdateSubscriptionItem(r.Request.Context(), subID, itemID, params, key)
	if err != nil {
		writeRefusal(r, err, "subscription item request failed")
		return
	}
	writeSubscriptionItemChangeResponse(r, resp)
}

// AdminRemoveSubscriptionItem removes a non-primary subscription item at
// period_end or immediately.
func AdminRemoveSubscriptionItem(r *httprequest.Request) {
	subID, itemID, ok := parseSubscriptionItemRouteIDs(r, true)
	if !ok {
		return
	}
	params, ok := bindRemoveSubscriptionItemParams(r)
	if !ok {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.Header("Idempotency-Key"))
	resp, err := svc.RemoveSubscriptionItem(r.Request.Context(), subID, itemID, params, key)
	if err != nil {
		writeRefusal(r, err, "subscription item request failed")
		return
	}
	writeSubscriptionItemChangeResponse(r, resp)
}

// -- Customer self-service handlers -------------------------------------------

// ListMySubscriptionItems lists live recurring items on one of the customer's
// own subscriptions.
func ListMySubscriptionItems(r *httprequest.Request) {
	cid, ok := requireCustomerUserID(r)
	if !ok {
		return
	}
	subID, _, ok := parseSubscriptionItemRouteIDs(r, false)
	if !ok {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	page, err := svc.ListCustomerSubscriptionItems(r.Request.Context(), cid, subID)
	if err != nil {
		writeRefusal(r, err, "subscription item request failed")
		return
	}
	r.SuccessJSON(page)
}

// AddMySubscriptionItem adds a recurring add-on item to one of the customer's
// own subscriptions, prorating and charging the saved card if due.
func AddMySubscriptionItem(r *httprequest.Request) {
	cid, ok := requireCustomerUserID(r)
	if !ok {
		return
	}
	subID, _, ok := parseSubscriptionItemRouteIDs(r, false)
	if !ok {
		return
	}
	var params billing.AddSubscriptionItemParams
	if !r.BindJSON(&params) {
		return
	}
	if !customerInitiatedChargeAllowed(r) {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.Header("Idempotency-Key"))
	payer := verifiedPrincipal(r)
	r.SetHeader("Cache-Control", "no-store")
	resp, err := svc.AddCustomerSubscriptionItem(r.Request.Context(), cid, subID, params, key, &payer)
	if err != nil {
		writeRefusal(r, err, "subscription item request failed")
		return
	}
	writeSubscriptionItemChangeResponse(r, resp)
}

// PreviewMySubscriptionItemChange quotes adding, updating, or removing an item
// on one of the customer's own subscriptions without mutating state.
func PreviewMySubscriptionItemChange(r *httprequest.Request) {
	cid, ok := requireCustomerUserID(r)
	if !ok {
		return
	}
	subID, _, ok := parseSubscriptionItemRouteIDs(r, false)
	if !ok {
		return
	}
	var params billing.PreviewSubscriptionItemChangeParams
	if !r.BindJSON(&params) {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	resp, err := svc.PreviewCustomerSubscriptionItemChange(r.Request.Context(), cid, subID, params)
	if err != nil {
		writeRefusal(r, err, "subscription item request failed")
		return
	}
	r.SuccessJSON(resp)
}

// UpdateMySubscriptionItem updates an item's seats, price, or scheduled change
// on one of the customer's own subscriptions.
func UpdateMySubscriptionItem(r *httprequest.Request) {
	cid, ok := requireCustomerUserID(r)
	if !ok {
		return
	}
	subID, itemID, ok := parseSubscriptionItemRouteIDs(r, true)
	if !ok {
		return
	}
	var params billing.UpdateSubscriptionItemParams
	if !r.BindJSON(&params) {
		return
	}
	if !customerInitiatedChargeAllowed(r) {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.Header("Idempotency-Key"))
	payer := verifiedPrincipal(r)
	r.SetHeader("Cache-Control", "no-store")
	resp, err := svc.UpdateCustomerSubscriptionItem(r.Request.Context(), cid, subID, itemID, params, key, &payer)
	if err != nil {
		writeRefusal(r, err, "subscription item request failed")
		return
	}
	writeSubscriptionItemChangeResponse(r, resp)
}

// RemoveMySubscriptionItem schedules removal of a non-primary item at
// period_end on one of the customer's own subscriptions.
func RemoveMySubscriptionItem(r *httprequest.Request) {
	cid, ok := requireCustomerUserID(r)
	if !ok {
		return
	}
	subID, itemID, ok := parseSubscriptionItemRouteIDs(r, true)
	if !ok {
		return
	}
	params, ok := bindRemoveSubscriptionItemParams(r)
	if !ok {
		return
	}
	svc, ok := newAdminBillingService(r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.Header("Idempotency-Key"))
	resp, err := svc.RemoveCustomerSubscriptionItem(r.Request.Context(), cid, subID, itemID, params, key)
	if err != nil {
		writeRefusal(r, err, "subscription item request failed")
		return
	}
	writeSubscriptionItemChangeResponse(r, resp)
}
