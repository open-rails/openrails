package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	httprequest "github.com/open-rails/openrails/internal/http/request"
)

// GetMyDraftCheckoutSession handles GET /v1/me/checkout-sessions/draft.
func GetMyDraftCheckoutSession(r *httprequest.Request) {
	actor, svc := invoiceActor(r, false), invoiceService(r)
	if actor == nil || svc == nil {
		return
	}
	draft, err := svc.GetDraftCheckoutSession(r.Request.Context(), *actor)
	writeDraft(r, draft, err)
}

// SetMyDraftLine handles PUT /v1/me/checkout-sessions/draft/lines/{price_id}.
func SetMyDraftLine(r *httprequest.Request) {
	var body billing.SetDraftLineParams
	if !r.BindJSON(&body) {
		return
	}
	price, err := billing.ParsePriceID(r.Param("price_id"))
	if err != nil || price.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "price not found"))
		return
	}
	actor, svc := invoiceActor(r, false), invoiceService(r)
	if actor == nil || svc == nil {
		return
	}
	draft, err := svc.SetDraftLine(r.Request.Context(), *actor, price, body)
	writeDraft(r, draft, err)
}

// DeleteMyDraftCheckoutSession handles DELETE /v1/me/checkout-sessions/draft.
func DeleteMyDraftCheckoutSession(r *httprequest.Request) {
	actor, svc := invoiceActor(r, false), invoiceService(r)
	if actor == nil || svc == nil {
		return
	}
	if err := svc.DeleteDraftCheckoutSession(r.Request.Context(), *actor); err != nil {
		writeRefusal(r, err, "invoice request failed")
		return
	}
	r.SuccessJSON(billing.DeleteResult{Deleted: true})
}

// SetMyDraftDiscount handles PUT /v1/me/checkout-sessions/draft/discount.
func SetMyDraftDiscount(r *httprequest.Request) {
	var body billing.SetDraftDiscountParams
	if !r.BindJSON(&body) {
		return
	}
	actor, svc := invoiceActor(r, false), invoiceService(r)
	if actor == nil || svc == nil {
		return
	}
	draft, err := svc.SetDraftDiscount(r.Request.Context(), *actor, body.DiscountCode)
	writeDraft(r, draft, err)
}

// DeleteMyDraftDiscount handles DELETE /v1/me/checkout-sessions/draft/discount.
func DeleteMyDraftDiscount(r *httprequest.Request) {
	actor, svc := invoiceActor(r, false), invoiceService(r)
	if actor == nil || svc == nil {
		return
	}
	draft, err := svc.SetDraftDiscount(r.Request.Context(), *actor, "")
	writeDraft(r, draft, err)
}

// SetMyDraftTaxAddress handles PUT /v1/me/checkout-sessions/draft/tax-address.
func SetMyDraftTaxAddress(r *httprequest.Request) {
	var body billing.TaxAddress
	if !r.BindJSON(&body) {
		return
	}
	actor, svc := invoiceActor(r, false), invoiceService(r)
	if actor == nil || svc == nil {
		return
	}
	draft, err := svc.SetDraftTaxAddress(r.Request.Context(), *actor, &body)
	writeDraft(r, draft, err)
}

// DeleteMyDraftTaxAddress handles DELETE /v1/me/checkout-sessions/draft/tax-address.
func DeleteMyDraftTaxAddress(r *httprequest.Request) {
	actor, svc := invoiceActor(r, false), invoiceService(r)
	if actor == nil || svc == nil {
		return
	}
	draft, err := svc.SetDraftTaxAddress(r.Request.Context(), *actor, nil)
	writeDraft(r, draft, err)
}

// UpdateMyDraftCheckoutSession handles PATCH /v1/me/checkout-sessions/draft.
func UpdateMyDraftCheckoutSession(r *httprequest.Request) {
	var body billing.UpdateCheckoutSessionParams
	if !r.BindJSON(&body) {
		return
	}
	if refuseCardNumber(r, body) {
		return
	}
	actor, svc := invoiceActor(r, false), invoiceService(r)
	if actor == nil || svc == nil {
		return
	}
	draft, err := svc.UpdateDraftShipping(r.Request.Context(), *actor, body)
	writeDraft(r, draft, err)
}

func writeDraft(r *httprequest.Request, draft *billing.CheckoutSession, err error) {
	if err != nil {
		writeRefusal(r, err, "invoice request failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, draft)
}
