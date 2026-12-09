package handlers

import (
	"errors"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	billingservice "github.com/open-rails/openrails/internal/service"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ListMyMandates handles GET /v1/me/mandates: the customer's live charge
// mandates, newest first.
func ListMyMandates(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	page, ok := r.Page()
	if !ok {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.ListMandates(r.Request.Context(), billing.CustomerID(customer), page)
	if err != nil {
		writeRefusal(r, err, "listing mandates failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(out)
}

// RevokeMyMandate handles POST /v1/me/mandates/{id}/revoke: the
// merchant charges the card under it no more.
func RevokeMyMandate(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	id, err := billing.ParseMandateID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.ErrorCode(billing.CodeInvalidParam, "id is not a mandate id")
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.RevokeMandate(r.Request.Context(), billing.CustomerID(customer), id)
	if err != nil {
		writeRefusal(r, err, "revoking the mandate failed")
		return
	}
	r.SuccessJSON(out)
}

// ReconsentMyMandate handles POST /v1/me/mandates/{id}/reconsent: re-establishes
// a mandate awaiting the customer's fresh consent after its card's brand changed.
func ReconsentMyMandate(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	id, err := billing.ParseMandateID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.ErrorCode(billing.CodeInvalidParam, "id is not a mandate id")
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	ctx, cancel := r.Budget(editPaymentMethodTimeout)
	defer cancel()
	out, err := svc.ReconsentMandate(ctx, billing.CustomerID(customer), id, r.Header("Idempotency-Key"))
	if err != nil {
		writeMandateReconsentError(r, err)
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.SuccessJSON(out)
}

func writeMandateReconsentError(r *httprequest.Request, err error) {
	var appErr *apperr.Error
	if errors.Is(err, billingservice.ErrMandateNotFound) || errors.As(err, &appErr) {
		writeRefusal(r, err, "reconsenting the mandate failed")
		return
	}
	writePaymentMethodChangeError(r, err)
}
