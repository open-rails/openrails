package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// AmendUsageEvent handles PUT /v1/usage/events/{id}.
func AmendUsageEvent(r *httprequest.Request) {
	var params billing.AmendUsageEventParams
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
	out, replayed, err := svc.AmendUsageEvent(
		r.Request.Context(),
		r.Header("Idempotency-Key"),
		r.Param("id"),
		params,
		func(c billing.CustomerID) bool { return serviceCustomerScopeAllows(r, c) },
	)
	if err != nil {
		writeRefusal(r, err, "usage event amend failed")
		return
	}
	if replayed {
		r.SetHeader("Idempotent-Replayed", "true")
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, out)
}

// VoidUsageEvent handles POST /v1/usage/events/{id}/void.
func VoidUsageEvent(r *httprequest.Request) {
	var params billing.VoidUsageEventParams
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
	out, replayed, err := svc.VoidUsageEvent(
		r.Request.Context(),
		r.Header("Idempotency-Key"),
		r.Param("id"),
		params,
		func(c billing.CustomerID) bool { return serviceCustomerScopeAllows(r, c) },
	)
	if err != nil {
		writeRefusal(r, err, "usage event void failed")
		return
	}
	if replayed {
		r.SetHeader("Idempotent-Replayed", "true")
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, out)
}

// CreateUsageBackfill handles POST /v1/usage/backfills.
func CreateUsageBackfill(r *httprequest.Request) {
	var params billing.CreateUsageBackfillParams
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
	out, replayed, err := svc.CreateUsageBackfill(
		r.Request.Context(),
		r.Header("Idempotency-Key"),
		params,
		func(c billing.CustomerID) bool { return serviceCustomerScopeAllows(r, c) },
	)
	if err != nil {
		writeRefusal(r, err, "usage backfill failed")
		return
	}
	stampRefusals(r, out.Refused)
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
		r.SetHeader("Idempotent-Replayed", "true")
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(status, out)
}

// GetUsageBackfill handles GET /v1/usage/backfills/{id}.
func GetUsageBackfill(r *httprequest.Request) {
	id, err := billing.ParseUsageBackfillID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "No usage backfill job matches the id.").WithParam("id"))
		return
	}
	if !requireMerchantRoutePrincipal(r) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.GetUsageBackfill(r.Request.Context(), id)
	if err != nil {
		writeRefusal(r, err, "usage backfill read failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, out)
}

// ApplyUsageBackfill handles POST /v1/usage/backfills/{id}/apply.
func ApplyUsageBackfill(r *httprequest.Request) {
	id, err := billing.ParseUsageBackfillID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "No usage backfill job matches the id.").WithParam("id"))
		return
	}
	var params billing.ApplyUsageBackfillParams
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
	out, replayed, err := svc.ApplyUsageBackfill(
		r.Request.Context(),
		r.Header("Idempotency-Key"),
		id,
		params,
		func(c billing.CustomerID) bool { return serviceCustomerScopeAllows(r, c) },
	)
	if err != nil {
		writeRefusal(r, err, "usage backfill apply failed")
		return
	}
	if replayed {
		r.SetHeader("Idempotent-Replayed", "true")
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, out)
}

// DiscardUsageBackfill handles POST /v1/usage/backfills/{id}/discard.
func DiscardUsageBackfill(r *httprequest.Request) {
	id, err := billing.ParseUsageBackfillID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "No usage backfill job matches the id.").WithParam("id"))
		return
	}
	var params billing.DiscardUsageBackfillParams
	if !r.BindOptionalJSON(&params) {
		return
	}
	if !requireMerchantRoutePrincipal(r) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.DiscardUsageBackfill(r.Request.Context(), id, params)
	if err != nil {
		writeRefusal(r, err, "usage backfill discard failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, out)
}
