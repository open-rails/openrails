package handlers

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	billingservice "github.com/open-rails/openrails/internal/service"
)

func GetMyInvoiceCollection(r *httprequest.Request) {
	actor := invoiceActor(r, false)
	if actor == nil {
		return
	}
	readInvoiceCollection(r, actor)
}

func GetInvoiceCollection(r *httprequest.Request) { readInvoiceCollection(r, nil) }

func readInvoiceCollection(r *httprequest.Request, actor *billingservice.InvoiceActor) {
	id, ok := invoiceID(r)
	if !ok {
		return
	}
	var query billing.GetPaymentIntentParams
	if !r.BindQuery(&query) {
		return
	}
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	receipt, err := svc.GetInvoiceCollection(r.Request.Context(), actor, id, query.IdempotencyKey)
	if err != nil {
		writeRefusal(r, err, "invoice request failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, receipt)
}

func GetMyCheckoutCollection(r *httprequest.Request) {
	actor := invoiceActor(r, false)
	if actor != nil {
		readCheckoutCollection(r, actor)
	}
}

func GetCheckoutSessionCollection(r *httprequest.Request) {
	readCheckoutCollection(r, nil)
}

func readCheckoutCollection(r *httprequest.Request, actor *billingservice.InvoiceActor) {
	id, ok := checkoutSessionID(r)
	if !ok {
		return
	}
	var query billing.GetPaymentIntentParams
	if !r.BindQuery(&query) {
		return
	}
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	result, err := svc.GetCheckoutSessionCollection(r.Request.Context(), actor, id, query.IdempotencyKey)
	if err != nil {
		writeRefusal(r, err, "invoice request failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, result)
}
